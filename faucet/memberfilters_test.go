package faucet_test

import (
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

func TestPrivateMembershipMatchesAtIngestAcrossWaitPollAndDelivery(t *testing.T) {
	t.Parallel()
	db := postgresDB(t)
	store := pgstore.New(db)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, `INSERT INTO faucet_service_clients (client_id, resource, grants, scopes, created_at)
		VALUES ('ci', 'https://example.org/github/mcp', ARRAY['all','members:7'], ARRAY['events:read','events:subscribe'], now())`)
	require.NoError(t, err)
	p, err := faucet.NewService(faucet.ServiceClient{ClientID: "ci", Grants: []string{"all", "members:7"}}, faucet.AllScopes())
	require.NoError(t, err)
	configure := func(d *faucet.Deps) {
		d.Store = store
		d.MemberOrg = faucet.Owner{ID: 7, Login: "coder"}
		asCaller(p, nil)(d)
	}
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

	// This principal passed its access check before revocation. The write
	// must refuse it without telling the caller to retry a store failure.
	_, err = db.ExecContext(ctx, `UPDATE faucet_service_clients SET grants = ARRAY['all'] WHERE client_id = 'ci'`)
	require.NoError(t, err)
	denied := d.subscribeError(&rawParams{Name: "pr.activity", Arguments: raw(ep.args), Delivery: deliveryTo(url, ep.secret)})
	require.EqualValues(t, codeForbidden, denied.Code)
	require.Equal(t, faucet.ErrMembershipAccess.Error(), denied.Message)
}
