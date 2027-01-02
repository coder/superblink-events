package faucet_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
)

func TestPrivateMembershipRequiresItsOwnServiceGrant(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		grants []string
		login  string
	}{
		"user":                 {nil, "coder"},
		"repository grants":    {[]string{"all", "org:coder#7"}, "coder"},
		"another organization": {[]string{"all", "members:8"}, "coder"},
		"wrong login":          {[]string{"all", "members:7"}, "other"},
		"disabled":             {[]string{"all", "members:7"}, "coder"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			configure := func(d *faucet.Deps) {
				if name != "disabled" {
					d.MemberOrg = faucet.Owner{ID: 7, Login: "coder"}
				}
				if tc.grants != nil {
					p, err := faucet.NewService(faucet.ServiceClient{ClientID: "ci", Grants: tc.grants}, faucet.AllScopes())
					require.NoError(t, err)
					asCaller(p, nil)(d)
				}
			}
			h := newWebhookHarness(t, configure)
			w := newWaitHarness(t, configure)
			for _, filter := range []string{"author_member_of", "sender_member_of"} {
				a := repoArgs(filter, []string{tc.login})
				denied := h.pollError(pollParams("pr.activity", a, nil))
				require.EqualValues(t, codeForbidden, denied.Code)
				require.Equal(t, faucet.ErrMembershipAccess.Error(), denied.Message)
				require.EqualValues(t, codeForbidden, h.subscribeError(&rawParams{Name: "pr.activity", Arguments: raw(a), Delivery: deliveryTo(callbackURL, newSecret(t, 32))}).Code)
				a["types"] = []string{"pr.activity"}
				require.Contains(t, w.call(a).failure(t), "access")
			}
			require.Empty(t, h.rows())
		})
	}
}

func memberService(t *testing.T, db *sql.DB) (*pgstore.Store, func(*faucet.Deps)) {
	t.Helper()
	store := pgstore.New(db)
	ctx := t.Context()
	owner := faucet.Owner{ID: 7, Login: "octo"}
	require.NoError(t, store.RecordOwner(ctx, owner))
	require.NoError(t, store.RecordRepository(ctx, faucet.Repository{ID: repoID, OwnerID: owner.ID, OwnerLogin: owner.Login, FullName: testRepo}, time.Now()))
	_, err := db.ExecContext(ctx, `INSERT INTO faucet_service_clients (client_id, resource, grants, scopes, created_at)
		VALUES ('ci', 'https://example.org/github/mcp', ARRAY[$1::text,'members:7'], ARRAY['events:read','events:subscribe'], now())`, "repo:"+testRepo)
	require.NoError(t, err)
	p, err := faucet.NewService(faucet.ServiceClient{ClientID: "ci", Grants: []string{"repo:" + testRepo, "members:7"}}, faucet.AllScopes())
	require.NoError(t, err)
	return store, func(d *faucet.Deps) {
		d.Store = store
		d.MemberOrg = faucet.Owner{ID: 7, Login: "coder"}
		asCaller(p, nil)(d)
	}
}

func TestPrivateMembershipMatchesAtIngestAcrossWaitPollAndDelivery(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), postgresDB(t)
	store, configure := memberService(t, db)
	d := newDeliverHarness(t, configure)
	d.ledgerSkip = true
	ep := d.endpoint("/members", "sender_member_of", []string{"Coder", "coder"})
	url := d.rcv.url(ep.path)
	d.subscribe(&rawParams{Name: "pr.activity", Arguments: raw(ep.args), Delivery: deliveryTo(url, ep.secret)})
	d.advance(time.Second)
	send := func(guid string, author, sender int64) {
		t.Helper()
		body := mutate(t, "pull_request_closed", func(doc map[string]any) {
			member(t, doc, "repository")["id"] = repoID
			member(t, doc, "repository", "owner")["id"] = 7
			member(t, doc, "pull_request")["author_association"] = "CONTRIBUTOR"
			member(t, doc, "pull_request", "user")["id"] = author
			member(t, doc, "sender")["id"] = sender
		})
		rr := httptest.NewRecorder()
		d.svc.WebhookHandler().ServeHTTP(rr, newRequest(http.MethodPost, body, "pull_request", guid))
		require.Equal(t, http.StatusOK, rr.Code)
	}
	send("no-snapshot", 11, 11)
	checked, err := store.MemberSyncTime(ctx)
	require.NoError(t, err)
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{11}))
	send("member-author", 11, 22)
	send("member-sender", 22, 11)
	checked, err = store.MemberSyncTime(ctx)
	require.NoError(t, err)
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{22}))

	poll := func(a ...any) pollOutcome { return d.poll(pollParams("pr.activity", repoArgs(a...), cursorOf("v2.0"))) }
	byAuthor := poll("author_member_of", []string{"CODER"})
	require.Equal(t, []string{"member-author"}, byAuthor.eventIDs())
	require.Equal(t, []string{"member-sender"}, poll("sender_member_of", []string{"coder"}).eventIDs())
	require.Empty(t, poll("author_member_of", []string{"coder"}, "sender_member_of", []string{"coder"}).Events)
	for _, e := range poll().Events {
		require.NotContains(t, e.Data, "sender_member_of")
		require.NotContains(t, e.Data, "author_member_of")
	}
	w := newWaitHarness(t, configure)
	failure := w.call(args("repo", testRepo, "types", []string{"pr.activity", "ci.runs"}, "sender_member_of", []string{"coder"})).failure(t)
	require.Contains(t, failure, "sender_member_of")
	require.Equal(t, []int64{2}, waitIDs(t, w, []string{"pr.activity"}, "author_member_of", []string{"coder"}))
	require.Equal(t, 1, d.deliverDue().Delivered)
	received := d.rcv.requests(ep.path)
	require.Len(t, received, 1)
	data := received[0].body(t).Data
	require.EqualValues(t, 11, data["sender_id"])
	require.NotContains(t, data, "sender_member_of")
	_, err = d.call(methodUnsubscribe, &rawParams{Name: "pr.activity", Arguments: raw(repoArgs("sender_member_of", []string{"CODER"})), Delivery: raw(map[string]any{"url": url})})
	require.NoError(t, err)

	// The authorizer already accepted this target. The write must still
	// reject a concurrent change to either grant, before queuing anything.
	for _, remaining := range []string{"all", "members:7"} {
		_, err = db.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY[$1::text] WHERE client_id = 'ci'`, remaining)
		require.NoError(t, err)
		denied := d.subscribeError(&rawParams{Name: "pr.activity", Arguments: raw(ep.args), Delivery: deliveryTo(url, ep.secret)})
		require.EqualValues(t, codeForbidden, denied.Code)
		require.Equal(t, faucet.ErrMembershipAccess.Error(), denied.Message)
	}
	send("after-revocation", 11, 22)
	require.Zero(t, d.deliverDue().Delivered)
	require.Len(t, d.rcv.requests(ep.path), 1)
}

func TestMembershipCannotBeReadFromPublicFields(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"author_member_of", "sender_member_of"} {
		filter := faucet.EventFilter{Target: faucet.AllTarget(), Fields: []faucet.FieldFilter{{Field: name}}}
		require.Error(t, filter.Validate())
	}
	for _, invalid := range []faucet.MembershipFilter{{Author: true}, {OrgID: 7}, {OrgID: -1, Sender: true}} {
		filter := faucet.EventFilter{Target: faucet.AllTarget(), Membership: invalid}
		require.Error(t, filter.Validate())
	}
}

type renameDuringVerification struct {
	store     *pgstore.Store
	reuseName bool
}

func (v renameDuringVerification) VerifyCallback(ctx context.Context, _ faucet.CallbackRequest) error {
	repo := faucet.Repository{ID: repoID, OwnerID: 7, OwnerLogin: "octo", FullName: "octo/renamed"}
	if err := v.store.RecordRepository(ctx, repo, time.Now()); err != nil || !v.reuseName {
		return err
	}
	repo.ID, repo.FullName = otherRepoID, testRepo
	return v.store.RecordRepository(ctx, repo, time.Now())
}

// A subscription keeps its repository when the repository is renamed and
// another one takes its name, also when that happens between the access check
// and the write, which checks the grants again.
func TestAMembershipSubscriptionFollowsItsRepositoryThroughARename(t *testing.T) {
	t.Parallel()
	for name, reuse := range map[string]bool{"renamed": false, "renamed and the name reused": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, db := t.Context(), postgresDB(t)
			store, configure := memberService(t, db)
			_, err := db.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY[$1::text,'members:7'] WHERE client_id = 'ci'`, fmt.Sprintf("repo:%s#%d", testRepo, repoID))
			require.NoError(t, err)
			d := newDeliverHarness(t, configure)
			d.ledgerSkip = true
			ep := d.endpoint("/members", "sender_member_of", []string{"coder"})
			params := &rawParams{Name: "pr.activity", Arguments: raw(ep.args), Delivery: deliveryTo(d.rcv.url(ep.path), ep.secret)}
			sub := d.subscribe(params)
			renew := newWebhookHarness(t, configure, func(deps *faucet.Deps) {
				deps.Clock = d.clock
				deps.Webhook.AllowInsecureLoopback = true
				deps.Webhook.Callbacks = renameDuringVerification{store: store, reuseName: reuse}
			})
			params.Delivery = deliveryTo(d.rcv.url(ep.path), newSecret(t, 32))
			require.Equal(t, sub.ID, renew.subscribe(params).ID)
			var target int64
			require.NoError(t, db.QueryRowContext(ctx, `SELECT repo_id FROM faucet_subscriptions`).Scan(&target))
			require.EqualValues(t, repoID, target)
			require.Empty(t, d.rcv.envelopesOf(ep.path, "terminated"))
		})
	}
}

func TestMembershipRevocationDropsThePendingRetry(t *testing.T) {
	t.Parallel()
	ctx, db := t.Context(), postgresDB(t)
	store, configure := memberService(t, db)
	d := newDeliverHarness(t, configure)
	d.ledgerSkip = true
	ep := d.endpoint("/members", "sender_member_of", []string{"coder"})
	d.subscribe(&rawParams{Name: "pr.activity", Arguments: raw(ep.args), Delivery: deliveryTo(d.rcv.url(ep.path), ep.secret)})
	checked, err := store.MemberSyncTime(ctx)
	require.NoError(t, err)
	require.NoError(t, store.SaveMembers(ctx, 7, checked, []int64{11}))
	_, _, err = store.InsertEvent(ctx, faucet.Event{Source: "github", DeliveryID: "pending", Type: "pr.closed",
		RepoID: repoID, OwnerID: 7, RepoName: testRepo, Data: raw(map[string]int{"sender_id": 11})})
	require.NoError(t, err)
	d.rcv.answer(ep.path, always(http.StatusServiceUnavailable))
	require.Equal(t, 1, d.deliverDue().Retried)
	d.rcv.answer(ep.path, always(http.StatusOK))

	_, err = db.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY[$1::text] WHERE client_id = 'ci'`, "repo:"+testRepo)
	require.NoError(t, err)
	_, claimed, err := store.ClaimDelivery(ctx, d.clock.Now().Add(time.Minute), time.Minute, nil)
	require.NoError(t, err)
	require.False(t, claimed, "the retry was still queued after revocation")
	remaining, err := store.DeleteSubscriptionsOf(ctx, "svc:ci")
	require.NoError(t, err)
	require.Zero(t, remaining)
}
