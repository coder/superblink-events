package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

// The repository of octokit/webhooks' recorded pull_request payloads.
const recordedRepo = "Codertocat/Hello-World"

// prHook is a callback endpoint that records every request it gets and
// answers 200, after hold returns when hold is set.
type prHook struct {
	*httptest.Server
	mu   sync.Mutex
	got  []prHookRequest
	hold func()
}

type prHookRequest struct {
	header http.Header
	body   []byte
}

func newPRHook(t *testing.T) *prHook {
	t.Helper()
	h := &prHook{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.got = append(h.got, prHookRequest{header: r.Header.Clone(), body: body})
		hold := h.hold
		h.mu.Unlock()
		if hold != nil {
			hold()
		}
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *prHook) requests() []prHookRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]prHookRequest(nil), h.got...)
}

func (h *prHook) holdWith(hold func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hold = hold
}

// newSendingServer is faucet built from its environment with webhook delivery
// on and extra set, as run builds it, over a scratch database. Only the
// callback checks change, so that the deliveries reach hook on loopback.
func newSendingServer(t *testing.T, hook *prHook, extra map[string]string) *loginServer {
	t.Helper()
	env := map[string]string{
		envDatabaseURL: "postgres://localhost/faucet", envSecret: testSecret, envPublicURL: testOrigin,
		envWebhookKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32)), envWebhookOrigins: "https://hooks.example.test",
	}
	for k, v := range extra {
		env[k] = v
	}
	cfg, err := loadConfig(func(name string) string { return env[name] })
	require.NoError(t, err)
	require.NotNil(t, cfg.webhook)
	cfg.webhook.Callbacks, err = faucet.NewCallbackAllowlist([]string{hook.URL}, true)
	require.NoError(t, err)
	cfg.webhook.AllowInsecureLoopback = true
	cfg.webhook.Client = faucet.NewHTTPClient(faucet.HTTPClientOptions{AllowInsecureLoopback: true})
	return newLoginServer(t, func(c *loginConfig) { c.webhook = cfg.webhook })
}

// recordedPayload is a recorded GitHub delivery from faucet's testdata.
func recordedPayload(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile("../../faucet/testdata/" + name + ".json")
	require.NoError(t, err)
	return body
}

// postStored posts a signed delivery and returns faucet's answer.
func (s *loginServer) postStored(event, delivery string, body []byte) (int, string, error) {
	mac := hmac.New(sha256.New, []byte(testSecret))
	_, _ = mac.Write(body)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.URL+"/webhook/github", bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	resp, err := s.Client().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer), err
}

// subscribedToPRs makes the recorded repository known to faucet, by the
// delivery that opened its pull request, and subscribes the hook to its
// pr.activity as a service granted the repository. It returns the
// subscriber's secret.
func subscribedToPRs(t *testing.T, srv *loginServer, hook *prHook) string {
	t.Helper()
	srv.post(t, "pull_request", "opened", recordedPayload(t, "pull_request_opened"))
	return subscribeToPRs(t, srv, "superblink", hook.URL+"/superblink")
}

// subscribeToPRs subscribes url to the recorded repository's pr.activity as
// the service client, which is granted the repository, and returns the
// subscriber's secret.
func subscribeToPRs(t *testing.T, srv *loginServer, client, url string) string {
	t.Helper()
	secret := srv.client(t, client, "/github/mcp", bothScopes, "repo:"+recordedRepo)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	session := connectSubscriber(ctx, t, &testServer{Server: srv.Server, mcpPath: "/github/mcp"}, srv.token(t, client, secret))
	hookSecret := "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{4}, 32))
	_, err := mcp.CallCustomMethod[*subscribeParams, *eventsResult](ctx, session, "events/subscribe", &subscribeParams{
		Name: "pr.activity", Arguments: map[string]any{"repo": recordedRepo},
		Delivery: map[string]any{"mode": "webhook", "url": url, "secret": hookSecret},
	})
	require.NoError(t, err)
	return hookSecret
}

var webhookIDShape = regexp.MustCompile(`^msg_[A-Za-z0-9_-]{22}$`)

// requireSigned checks that a request is a delivery of the recorded push,
// signed with secret, and returns its webhook-id.
func requireSigned(t *testing.T, g prHookRequest, secret string) string {
	t.Helper()
	verifier, err := standardwebhooks.NewWebhook(secret)
	require.NoError(t, err)
	require.NoError(t, verifier.VerifyIgnoringTimestamp(g.body, g.header))
	var body struct {
		EventID string `json:"eventId"`
		Name    string `json:"name"`
		Data    struct {
			Action string `json:"action"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(g.body, &body))
	id := g.header.Get("webhook-id")
	require.Regexp(t, webhookIDShape, id)
	require.Equal(t, id, body.EventID)
	require.Equal(t, "pr.activity", body.Name)
	require.Equal(t, "synchronize", body.Data.Action)
	return id
}

func (s *loginServer) queuedDeliveries(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRowContext(context.Background(), `SELECT count(*) FROM faucet_deliveries`).Scan(&n))
	return n
}

func (s *loginServer) deliverDue(t *testing.T) faucet.DeliverResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	res, err := s.svc.DeliverDue(ctx)
	require.NoError(t, err)
	return res
}

// ingestDelivered adds up what the runs at ingest delivered, by their summary
// lines: the webhook's answer says only stored.
func ingestDelivered(logs string) (runs, delivered int) {
	field := regexp.MustCompile(`\bdelivered=(\d+)`)
	for line := range strings.Lines(logs) {
		if !strings.Contains(line, "deliveries run at ingest") {
			continue
		}
		runs++
		if m := field.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[1])
			delivered += n
		}
	}
	return runs, delivered
}

func TestAPushIsDeliveredToItsSubscriberBeforeGitHubGetsItsAnswer(t *testing.T) {
	t.Parallel()
	hook := newPRHook(t)
	srv := newSendingServer(t, hook, nil)
	secret := subscribedToPRs(t, srv, hook)

	status, answer, err := srv.postStored("pull_request", "update-branch", recordedPayload(t, "pull_request_synchronize"))
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "stored\n", answer)

	got := hook.requests()
	require.Len(t, got, 1, "the delivery reached the endpoint before faucet answered GitHub, with no /cron/deliver")
	requireSigned(t, got[0], secret)
	require.Zero(t, srv.queuedDeliveries(t), "nothing stays queued")
	require.Zero(t, srv.deliverDue(t).Claimed)
	require.Len(t, hook.requests(), 1)
}

// Only two requests at a time go to one origin, so while two workers send to
// it the others find nothing to claim. Each push still reaches every
// subscriber there before faucet answers GitHub.
func TestAPushReachesEverySubscriberOfOneOriginBeforeGitHubGetsItsAnswer(t *testing.T) {
	t.Parallel()
	const subscribers, pushes = 8, 10
	hook := newPRHook(t)
	srv := newSendingServer(t, hook, nil)
	srv.post(t, "pull_request", "opened", recordedPayload(t, "pull_request_opened"))
	for i := range subscribers {
		subscribeToPRs(t, srv, fmt.Sprintf("subscriber-%d", i), fmt.Sprintf("%s/hook-%d", hook.URL, i))
	}
	body := recordedPayload(t, "pull_request_synchronize")

	for push := range pushes {
		status, answer, err := srv.postStored("pull_request", fmt.Sprintf("push-%d", push), body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, "stored\n", answer)
		require.Zero(t, srv.queuedDeliveries(t), "push %d: the webhook request sent every delivery that it queued", push)
		require.Len(t, hook.requests(), (push+1)*subscribers)
	}
}

func TestAPushWaitsForTheScheduledRunWhenSendOnIngestIsOff(t *testing.T) {
	t.Parallel()
	hook := newPRHook(t)
	srv := newSendingServer(t, hook, map[string]string{"FAUCET_WEBHOOK_SEND_ON_INGEST": "false"})
	secret := subscribedToPRs(t, srv, hook)

	srv.post(t, "pull_request", "update-branch", recordedPayload(t, "pull_request_synchronize"))
	require.Empty(t, hook.requests())
	require.Equal(t, 1, srv.deliverDue(t).Delivered)
	got := hook.requests()
	require.Len(t, got, 1)
	requireSigned(t, got[0], secret)
}

func TestTheScheduledRunLeavesAloneTheDeliveryThatAWebhookIsSending(t *testing.T) {
	t.Parallel()
	hook := newPRHook(t)
	srv := newSendingServer(t, hook, nil)
	secret := subscribedToPRs(t, srv, hook)
	inFlight, release := make(chan struct{}), make(chan struct{})
	var arrived sync.Once
	releaseOnce := sync.OnceFunc(func() { close(release) })
	// A failed test releases the request too, or closing the hook would wait
	// for it.
	t.Cleanup(releaseOnce)
	hook.holdWith(func() {
		arrived.Do(func() { close(inFlight) })
		<-release
	})

	type answer struct {
		status int
		body   string
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		status, body, err := srv.postStored("pull_request", "update-branch", recordedPayload(t, "pull_request_synchronize"))
		answered <- answer{status, body, err}
	}()
	select {
	case <-inFlight:
	case <-time.After(testTimeout):
		t.Fatal("the webhook's run sent nothing")
	}
	res := srv.deliverDue(t)
	require.Zero(t, res.Claimed, "the webhook's run holds the lease")
	require.Zero(t, res.Sent)
	require.Len(t, hook.requests(), 1)

	releaseOnce()
	got := <-answered
	require.NoError(t, got.err)
	require.Equal(t, http.StatusOK, got.status)
	require.Equal(t, "stored\n", got.body)
	require.Zero(t, srv.deliverDue(t).Claimed)
	requests := hook.requests()
	require.Len(t, requests, 1, "one request for the delivery")
	requireSigned(t, requests[0], secret)
}

func TestEveryPushIsSentOnceWhileWebhooksAndScheduledRunsOverlap(t *testing.T) {
	t.Parallel()
	const pushes = 24
	hook := newPRHook(t)
	srv := newSendingServer(t, hook, nil)
	secret := subscribedToPRs(t, srv, hook)
	body := recordedPayload(t, "pull_request_synchronize")
	logged := len(srv.logs.String())

	stop := make(chan struct{})
	type cronRuns struct {
		delivered int
		err       error
	}
	looped := make(chan cronRuns, 1)
	go func() {
		var runs cronRuns
		defer func() { looped <- runs }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			res, err := srv.svc.DeliverDue(context.Background())
			if err != nil {
				runs.err = err
				return
			}
			runs.delivered += res.Delivered
		}
	}()
	var wg sync.WaitGroup
	errs := make(chan error, pushes)
	for i := range pushes {
		wg.Go(func() {
			status, answer, err := srv.postStored("pull_request", fmt.Sprintf("push-%d", i), body)
			if err == nil && (status != http.StatusOK || answer != "stored\n") {
				err = fmt.Errorf("push %d answered %d %q", i, status, answer)
			}
			errs <- err
		})
	}
	wg.Wait()
	close(stop)
	cron := <-looped
	require.NoError(t, cron.err)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	cron.delivered += srv.deliverDue(t).Delivered

	perID := map[string]int{}
	for _, g := range hook.requests() {
		perID[requireSigned(t, g, secret)]++
	}
	require.Len(t, perID, pushes, "every push reached the endpoint")
	for id, n := range perID {
		require.Equal(t, 1, n, "webhook-id %s was sent once", id)
	}
	runs, delivered := ingestDelivered(srv.logs.String()[logged:])
	t.Logf("delivered at ingest %d, by the scheduled runs %d", delivered, cron.delivered)
	require.Equal(t, pushes, runs, "every stored push ran a send at ingest")
	require.Equal(t, pushes, delivered+cron.delivered, "the runs at ingest and the scheduled runs delivered each push once between them")
	require.Zero(t, srv.queuedDeliveries(t))
}
