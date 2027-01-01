package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3"
	"github.com/coder/superblink-events/faucet"
)

// sourceServer is a server with webhook delivery on and the source notes,
// which the operator's command added with its secret.
type sourceServer struct {
	*loginServer
	source faucet.Source
	secret string
}

func newSourceServer(t *testing.T) *sourceServer {
	t.Helper()
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{7}, 32))
	require.NoError(t, err)
	callbacks, err := faucet.NewCallbackAllowlist([]string{"https://hooks.example.test"}, false)
	require.NoError(t, err)
	srv := newLoginServer(t, func(c *loginConfig) {
		c.webhook = &faucet.WebhookDeps{Key: key, Callbacks: callbacks, SendOnIngest: true}
	})
	ctx := context.Background()
	require.NoError(t, publishSourceKey(ctx, key, srv.store, time.Now(), slog.Make()))
	s := &sourceServer{loginServer: srv, secret: testSourceSecret(1)}
	command := sourcesCommand{store: srv.store, now: time.Now(), stdin: strings.NewReader(s.secret), stdout: io.Discard, stderr: io.Discard}
	require.NoError(t, command.run(ctx, []string{"add", "notes"}))
	s.source, err = srv.store.SourceByName(ctx, "notes")
	require.NoError(t, err)
	return s
}

func (s *sourceServer) send(t *testing.T, name, id, body string) (status int, answer string) {
	t.Helper()
	signer, err := standardwebhooks.NewWebhook(s.secret)
	require.NoError(t, err)
	now := time.Now()
	signature, err := signer.Sign(id, now, []byte(body))
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.URL+"/webhook/"+name, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("webhook-signature", signature)
	resp, err := s.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, strings.TrimSpace(string(got))
}

func (s *sourceServer) events(t *testing.T) []faucet.Event {
	t.Helper()
	page, err := s.store.PollEvents(context.Background(), faucet.PollQuery{EventFilter: faucet.EventFilter{Target: faucet.SourceTarget(s.source.ID)}, Limit: 100})
	require.NoError(t, err)
	return page.Events
}

func TestTheServerStoresTheWebhooksOfASource(t *testing.T) {
	t.Parallel()
	s := newSourceServer(t)
	for _, want := range []string{"stored", "duplicate"} {
		status, answer := s.send(t, "notes", "msg_1", `{"event_type":"note.created","data":{"id":"n1"}}`)
		require.Equal(t, http.StatusOK, status)
		require.Equal(t, want, answer)
	}
	events := s.events(t)
	require.Len(t, events, 1)
	require.Equal(t, "notes", events[0].Type)
	require.JSONEq(t, `{"event_type":"note.created","data":{"id":"n1"}}`, string(events[0].Data))

	for _, name := range []string{"scans", "github2"} {
		status, answer := s.send(t, name, "msg_2", `{}`)
		require.Equal(t, http.StatusUnauthorized, status)
		require.Equal(t, "invalid signature", answer)
	}
	status, _ := s.send(t, "github", "msg_2", `{}`)
	require.Equal(t, http.StatusUnauthorized, status, "GitHub's own route")
	s.deliver(t, "d-1")
	require.Len(t, s.events(t), 1, "a GitHub event is on no line of a source")

	_, err := s.store.RemoveSource(context.Background(), s.source.ID)
	require.NoError(t, err)
	status, _ = s.send(t, "notes", "msg_3", `{}`)
	require.Equal(t, http.StatusUnauthorized, status)
}

// A payload that Postgres refused would come again with every retry.
func TestPostgresTakesEveryPayloadThatTheReceiverDoes(t *testing.T) {
	t.Parallel()
	s := newSourceServer(t)
	deep := func(n int) string { return strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n) }
	for name, body := range map[string]string{
		"nul":           `{"a":"x\u0000","\u0000":1}`,
		"half-pair":     `{"a":"\ud83d","b":"\ude00","c":"\ud83d\ude00"}`,
		"not-utf8":      "{\"a\":\"\xff\xc3\"}",
		"numbers":       `{"a":1e308,"b":-0.0,"c":123456789012345678901234567890,"d":1e-400}`,
		"same-key":      `{"a":1,"a":2}`,
		"deep":          deep(9_000),
		"deep-array":    `{"a":` + strings.Repeat("[", 9_000) + strings.Repeat("]", 9_000) + `}`,
		"many-keys":     `{` + strings.TrimSuffix(strings.Repeat(`"k":1,`, 30_000), ",") + `}`,
		"a-long-string": `{"a":"` + strings.Repeat("x", 250_000) + `"}`,
	} {
		status, answer := s.send(t, "notes", name, body)
		require.Equal(t, "stored", answer, name)
		require.Equal(t, http.StatusOK, status, name)
	}
	for _, ev := range s.events(t) {
		require.True(t, json.Valid(ev.Data))
	}
	// Postgres writes a number out in full, and takes no more than 16,383
	// digits after the point.
	for name, body := range map[string]string{
		"too-deep":       deep(20_000),
		"tiny":           `{"a":1e-20000}`,
		"long-fraction":  `{"a":0.` + strings.Repeat("1", 20_000) + `}`,
		"long-and-small": `{"a":` + strings.Repeat("1", 20_000) + `e-20000}`,
		"many-tiny":      `{"a":[` + strings.TrimSuffix(strings.Repeat("1e-900,", 30_000), ",") + `]}`,
	} {
		status, answer := s.send(t, "notes", name, body)
		require.Equal(t, http.StatusBadRequest, status, name+": "+answer)
	}
}

func TestWithoutAWebhookKeyEverySourceAnswers503(t *testing.T) {
	t.Parallel()
	s := &sourceServer{loginServer: newLoginServer(t), secret: testSourceSecret(1)}
	_, err := s.store.AddSource(context.Background(), "notes", time.Now())
	require.NoError(t, err)
	for _, name := range []string{"notes", "scans"} {
		status, answer := s.send(t, name, "msg_1", `{}`)
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Equal(t, "webhook sources are not configured", answer)
	}
}
