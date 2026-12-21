package faucet_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

// gitHubAuthorAssociations are the values of author-association in GitHub's
// REST API description (github/rest-api-description), which its webhooks send
// as they are.
var gitHubAuthorAssociations = []string{"COLLABORATOR", "CONTRIBUTOR", "FIRST_TIMER", "FIRST_TIME_CONTRIBUTOR", "MANNEQUIN", "MEMBER", "NONE", "OWNER"}

var (
	ciFailedOnMain   = []any{"actions", []string{"completed"}, "head_branch", []string{"main"}, "conclusion", []string{"failure", "timed_out"}}
	prsIntoMain      = []any{"actions", []string{"opened", "reopened", "ready_for_review", "synchronize"}, "base_branch", []string{"main"}}
	reviewsByMembers = []any{"author_association", []string{"MEMBER"}}
	reviewAccounts   = []any{"sender_login", []string{"OCTO[BOT]"}, "sender_id", []string{"77", "78"}, "author_login", []string{"monalisa"}, "author_id", []string{"33"}}
	prsByAuthors     = []any{"author_login", []string{"codertocat", "Dependabot[bot]"}}
)

// openedBy edits a recorded pull_request payload so that login opened the
// pull request. Codertocat, who opened the sample, stays its sender.
func openedBy(t *testing.T, login string) func(doc map[string]any) {
	return func(doc map[string]any) {
		member(t, doc, "pull_request", "user")["login"] = login
	}
}

// authoredAs edits a recorded payload so that GitHub relates the author of the
// event to the repository as association, or sends no author_association for
// it when association is empty. The author is that of the review, of the
// comment, of the comment that started the thread, or of the pull request.
// Every other author_association of the sample, such as that of the pull
// request of a review, keeps the OWNER that GitHub sent. A thread gains a
// reply by an OWNER, as the author of a thread is the author of its first
// comment.
func authoredAs(t *testing.T, event, association string) func(doc map[string]any) {
	set := func(author map[string]any) {
		if association == "MEMBER" {
			author["user"] = map[string]any{"login": "MonaLisa", "id": 33}
		}
		if association == "" {
			delete(author, "author_association")
			return
		}
		author["author_association"] = association
	}
	return func(doc map[string]any) {
		switch event {
		case "pull_request_review":
			set(member(t, doc, "review"))
		case "issue_comment", "pull_request_review_comment":
			set(member(t, doc, "comment"))
		case "pull_request_review_thread":
			thread := member(t, doc, "thread")
			comments, ok := thread["comments"].([]any)
			require.True(t, ok)
			root, ok := comments[0].(map[string]any)
			require.True(t, ok)
			require.NotContains(t, root, "in_reply_to_id", "the sample's thread starts with its first comment")
			reply := maps.Clone(root)
			reply["id"], reply["in_reply_to_id"], reply["author_association"] = 284312631, root["id"], "OWNER"
			set(root)
			thread["comments"] = append(comments, reply)
		case "pull_request":
			set(member(t, doc, "pull_request"))
		default:
			t.Fatalf("no author of a %s event", event)
		}
	}
}

// The recorded samples run CI on master and open the pull request from
// changes into master. runOn and prInto edit a sample to the branch and the
// conclusion that a case needs, and leave the rest as GitHub sent it.
func runOn(t *testing.T, branch, conclusion string) func(doc map[string]any) {
	return func(doc map[string]any) {
		run := member(t, doc, "workflow_run")
		run["head_branch"], run["conclusion"] = branch, conclusion
	}
}

func prInto(t *testing.T, base, head string) func(doc map[string]any) {
	return func(doc map[string]any) {
		member(t, doc, "pull_request", "base")["ref"] = base
		member(t, doc, "pull_request", "head")["ref"] = head
	}
}

type matched struct{ first, second faucet.Event }

func storeRuns(ctx context.Context, t *testing.T, store faucet.Store) matched {
	t.Helper()
	run := func(guid string, edits ...func(map[string]any)) faucet.Event {
		return storePayload(ctx, t, store, "workflow_run", mutate(t, "workflow_run_completed", edits...), guid)
	}
	failed := run("failed-on-main", runOn(t, "main", "failure"))
	run("passed-on-main", runOn(t, "main", "success"))
	run("failed-on-dev", runOn(t, "dev", "failure"))
	timedOut := run("timed-out-on-main", runOn(t, "main", "timed_out"))
	run("failed-on-main-of-a-fork", runOn(t, "main", "failure"), headIn(t, "workflow_run", forkRepo))
	storePayload(ctx, t, store, "pull_request", mutate(t, "pull_request_opened", prInto(t, "main", "feature")), "opened-into-main")
	return matched{failed, timedOut}
}

func storePullRequests(ctx context.Context, t *testing.T, store faucet.Store) matched {
	t.Helper()
	pr := func(fixtureName, guid string, edits ...func(map[string]any)) faucet.Event {
		return storePayload(ctx, t, store, "pull_request", mutate(t, fixtureName, edits...), guid)
	}
	opened := pr("pull_request_opened", "opened-into-main", prInto(t, "main", "feature"))
	pr("pull_request_opened", "opened-into-master")
	pr("pull_request_labeled", "labeled-into-main", prInto(t, "main", "feature"))
	pushed := pr("pull_request_synchronize", "pushed-into-main", prInto(t, "main", "feature"))
	pr("pull_request_closed", "closed-into-main", prInto(t, "main", "feature"))
	storePayload(ctx, t, store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "main", "failure")), "failed-on-main")
	return matched{opened, pushed}
}

// storePullRequestsByAuthors stores a pull request that Codertocat opened and
// a push to one that dependabot[bot] opened, around pull requests that others
// opened, though Codertocat sent every event.
func storePullRequestsByAuthors(ctx context.Context, t *testing.T, store faucet.Store) matched {
	t.Helper()
	pr := func(fixtureName, guid string, edits ...func(map[string]any)) faucet.Event {
		return storePayload(ctx, t, store, "pull_request", mutate(t, fixtureName, edits...), guid)
	}
	opened := pr("pull_request_opened", "opened-by-codertocat")
	pr("pull_request_labeled", "labeled-of-monalisa", openedBy(t, "monalisa"))
	pr("pull_request_opened", "opened-by-a-login-that-starts-alike", openedBy(t, "codertocat-fan"))
	pushed := pr("pull_request_synchronize", "pushed-to-the-bots", openedBy(t, "dependabot[bot]"))
	pr("pull_request_opened", "opened-by-a-user-named-like-the-bot", openedBy(t, "dependabot"))
	storePayload(ctx, t, store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "main", "failure")), "failed-on-main")
	return matched{opened, pushed}
}

// storeReviews stores an approval and a dismissal by a member, around an
// approval by an account with no tie to the repository and one by its owner.
func storeReviews(ctx context.Context, t *testing.T, store faucet.Store) matched {
	t.Helper()
	review := func(fixtureName, guid, association string) faucet.Event {
		return storePayload(ctx, t, store, "pull_request_review", mutate(t, fixtureName, authoredAs(t, "pull_request_review", association)), guid)
	}
	approved := review("pull_request_review_submitted", "approved-by-a-member", "MEMBER")
	review("pull_request_review_submitted", "approved-by-a-stranger", "NONE")
	review("pull_request_review_submitted", "approved-by-the-owner", "OWNER")
	dismissed := review("pull_request_review_dismissed", "dismissed-of-a-member", "MEMBER")
	return matched{approved, dismissed}
}

func storeReviewAccounts(ctx context.Context, t *testing.T, store faucet.Store) matched {
	t.Helper()
	review := func(guid, sender string, senderID int, author string, authorID int) faucet.Event {
		payload := mutate(t, "pull_request_review_submitted", func(doc map[string]any) {
			doc["sender"] = map[string]any{"login": sender, "id": senderID}
			member(t, doc, "review")["user"] = map[string]any{"login": author, "id": authorID}
		})
		return storePayload(ctx, t, store, "pull_request_review", payload, guid)
	}
	first := review("first", "octo[bot]", 77, "MonaLisa", 33)
	review("other-sender", "octo", 77, "MonaLisa", 33)
	review("other-sender-id", "octo[bot]", 79, "MonaLisa", 33)
	review("other-author", "octo[bot]", 77, "Mona", 33)
	review("other-author-id", "octo[bot]", 77, "MonaLisa", 34)
	second := review("second", "octo[bot]", 78, "MonaLisa", 33)
	return matched{first, second}
}

func TestPollWithFieldFiltersReturnsOnlyTheMatchingEventsPageByPage(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		family    string
		arguments []any
		store     func(context.Context, *testing.T, faucet.Store) matched
	}{
		"CI failed on main":       {"ci.runs", ciFailedOnMain, storeRuns},
		"pull requests into main": {"pr.activity", prsIntoMain, storePullRequests},
		"reviews by members":      {"pr.reviews", reviewsByMembers, storeReviews},
		"pull requests by author": {"pr.activity", prsByAuthors, storePullRequestsByAuthors},
		"review accounts":         {"pr.reviews", reviewAccounts, storeReviewAccounts},
		"exact review accounts":   {"pr.review_submitted", reviewAccounts, storeReviewAccounts},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newEventsHarness(t)
			start := h.headCursor(repoArgs())
			want := tc.store(h.ctx, t, h.store)
			arguments := repoArgs(tc.arguments...)

			all := h.poll(pollParams(tc.family, arguments, cursorOf(start)))
			require.Equal(t, []string{want.first.DeliveryID, want.second.DeliveryID}, all.eventIDs())
			require.False(t, all.HasMore)

			params := pollParams(tc.family, arguments, cursorOf(start))
			params.MaxEvents = raw(1)
			first := h.poll(params)
			require.Equal(t, []string{want.first.DeliveryID}, first.eventIDs())
			require.True(t, first.HasMore, "a page of one says that a match is left")
			params.Cursor = cursorOf(first.Cursor)
			second := h.poll(params)
			require.Equal(t, []string{want.second.DeliveryID}, second.eventIDs())
			require.False(t, second.HasMore, "and none after the second, though events that do not match follow it")
			params.Cursor = cursorOf(second.Cursor)
			require.Empty(t, h.poll(params).Events)
		})
	}
}

func TestASubscriptionWithFieldFiltersIsDeliveredOnlyTheMatchingEvents(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		family    string
		arguments []any
		store     func(context.Context, *testing.T, faucet.Store) matched
		field     string
	}{
		"CI failed on main":       {"ci.runs", ciFailedOnMain, storeRuns, "conclusion"},
		"pull requests into main": {"pr.activity", prsIntoMain, storePullRequests, "action"},
		"reviews by members":      {"pr.reviews", reviewsByMembers, storeReviews, "state"},
		"pull requests by author": {"pr.activity", prsByAuthors, storePullRequestsByAuthors, "author_login"},
		"review accounts":         {"pr.reviews", reviewAccounts, storeReviewAccounts, "sender_id"},
		"exact review accounts":   {"pr.review_submitted", reviewAccounts, storeReviewAccounts, "sender_id"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			d := newDeliverHarness(t)
			ep := d.endpoint("/hook", tc.arguments...)
			d.subscribe(&rawParams{Name: tc.family, Arguments: raw(ep.args), Delivery: deliveryTo(d.rcv.url(ep.path), ep.secret)})
			d.advance(time.Second)
			want := tc.store(d.ctx, t, d.store)

			require.Equal(t, 2, d.deliverDue().Delivered)
			var got []any
			for _, r := range d.rcv.requests(ep.path) {
				body := r.body(t)
				require.Equal(t, tc.family, body.Name)
				got = append(got, body.Data[tc.field])
			}
			require.ElementsMatch(t, []any{fieldOf(t, want.first, tc.field), fieldOf(t, want.second, tc.field)}, got)
		})
	}
}

// fieldOf reads a field of an event as the webhook body carries it.
func fieldOf(t *testing.T, ev faucet.Event, field string) any {
	t.Helper()
	var data map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	if field == "action" {
		return map[string]string{"pr.opened": "opened", "pr.synchronize": "synchronize"}[ev.Type]
	}
	return data[field]
}

func TestAFilteredSubscriptionGetsItsEventPastMoreThanAPageOfOthers(t *testing.T) {
	t.Parallel()

	d := newDeliverHarness(t)
	ep := d.endpoint("/hook", ciFailedOnMain...)
	d.subscribe(&rawParams{Name: "ci.runs", Arguments: raw(ep.args), Delivery: deliveryTo(d.rcv.url(ep.path), ep.secret)})
	d.advance(time.Second)
	passed := mutate(t, "workflow_run_completed", runOn(t, "main", "success"))
	for i := range faucet.MaxPendingDeliveries + 1 {
		storePayload(d.ctx, t, d.store, "workflow_run", passed, fmt.Sprintf("passed-%d", i))
	}
	storePayload(d.ctx, t, d.store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "main", "failure")), "failed")

	require.Equal(t, 1, d.deliverDue().Delivered, "the store filters before the page limit, so one run reads past every passing run")
	require.Equal(t, "failure", d.rcv.requests(ep.path)[0].body(t).Data["conclusion"])
}

func TestAHeadBranchFilterNeverMatchesABranchOfAFork(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	start := h.headCursor(repoArgs())
	ours := storePayload(h.ctx, t, h.store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "main", "failure")), "run-on-main")
	storePayload(h.ctx, t, h.store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "main", "failure"), headIn(t, "workflow_run", forkRepo)), "run-edited-to-a-forks-main")
	ourPR := storePayload(h.ctx, t, h.store, "pull_request", mutate(t, "pull_request_opened", prInto(t, "master", "main")), "pr-from-main")
	storePayload(h.ctx, t, h.store, "pull_request", mutate(t, "pull_request_opened", prInto(t, "master", "main"), headIn(t, "pull_request", forkRepo)), "pr-edited-to-come-from-a-forks-main")
	storePayload(h.ctx, t, h.store, "pull_request", mutate(t, "pull_request_opened", prInto(t, "master", "main"), headIn(t, "pull_request", nil)), "pr-edited-to-come-from-a-deleted-forks-main")
	h.insert(repoID, "ci.run_completed", "")

	onMain := repoArgs("head_branch", []string{"main"})
	require.Equal(t, []string{ours.DeliveryID}, h.poll(pollParams("ci.runs", onMain, cursorOf(start))).eventIDs(),
		"a fork's main is not ours, and an event stored before from_fork existed does not match either")
	require.Equal(t, []string{ourPR.DeliveryID}, h.poll(pollParams("pr.activity", onMain, cursorOf(start))).eventIDs())
}

func TestReorderedOrRepeatedFilterValuesAddressTheSameSubscription(t *testing.T) {
	t.Parallel()

	h := newWebhookHarness(t)
	secret := newSecret(t, 32)
	subscribeWith := func(arguments map[string]any) subscribed {
		t.Helper()
		return h.subscribe(&rawParams{Name: "ci.runs", Arguments: raw(arguments), Delivery: deliveryTo(callbackURL, secret)})
	}

	sorted := subscribeWith(repoArgs("head_branch", []string{"main", "release"}, "conclusion", []string{"failure", "timed_out"}))
	shuffled := repoArgs("conclusion", []string{"timed_out", "failure", "timed_out"}, "head_branch", []string{"release", "main", "main"})
	require.Equal(t, sorted.ID, subscribeWith(shuffled).ID)
	require.Len(t, h.rows(), 1)

	other := subscribeWith(repoArgs("head_branch", []string{"main"}, "conclusion", []string{"failure", "timed_out"}))
	require.NotEqual(t, sorted.ID, other.ID, "other values are another subscription")
	require.Len(t, h.rows(), 2)

	_, err := h.call(methodUnsubscribe, &rawParams{Name: "ci.runs", Arguments: raw(shuffled), Delivery: raw(map[string]any{"url": callbackURL})})
	require.NoError(t, err)
	rows := h.rows()
	require.Len(t, rows, 1, "unsubscribe reads the filters as subscribe does")
	require.Equal(t, other.ID, rows[0].KeyHash.ID())
}

func TestASubscriptionWithoutFieldFiltersKeepsItsKey(t *testing.T) {
	t.Parallel()

	h := newWebhookHarness(t)
	secret := newSecret(t, 32)
	for spelled, arguments := range map[string]map[string]any{
		`{"repo":"octo/repo"}`:                         repoArgs(),
		`{"repo":"octo/repo","pr":7}`:                  repoArgs("pr", 7),
		`{"repo":"octo/repo","actions":["completed"]}`: repoArgs("actions", []string{"completed"}),
	} {
		sub := h.subscribe(&rawParams{Name: "ci.runs", Arguments: raw(arguments), Delivery: deliveryTo(callbackURL, secret)})
		require.Equal(t, faucet.NewSubscriptionKeyHash("octocat", callbackURL, "ci.runs", json.RawMessage(spelled)).ID(), sub.ID,
			"arguments without field filters are spelled as before them")
	}
}

func TestAFieldFilterThatTheNameDoesNotOfferIsInvalidParams(t *testing.T) {
	t.Parallel()

	h := newWebhookHarness(t)
	secret := newSecret(t, 32)
	for name, params := range map[string]struct {
		event     string
		arguments map[string]any
	}{
		"an unknown filter":          {"ci.runs", repoArgs("branch", []string{"main"})},
		"a filter of another family": {"ci.runs", repoArgs("base_branch", []string{"main"})},
		"a head branch of check runs, which name no head repository": {"ci.checks", repoArgs("head_branch", []string{"main"})},
		"a head branch of jobs":                         {"ci.jobs", repoArgs("head_branch", []string{"main"})},
		"a head branch of check suites":                 {"ci.suites", repoArgs("head_branch", []string{"main"})},
		"a conclusion of statuses, which have a state":  {"ci.statuses", repoArgs("conclusion", []string{"failure"})},
		"a conclusion for pull requests":                {"pr.activity", repoArgs("conclusion", []string{"failure"})},
		"a head branch of statuses":                     {"ci.statuses", repoArgs("head_branch", []string{"main"})},
		"a head branch of reviews":                      {"pr.reviews", repoArgs("head_branch", []string{"main"})},
		"an author association of CI runs":              {"ci.runs", repoArgs("author_association", []string{"MEMBER"})},
		"an author association that GitHub never sends": {"pr.reviews", repoArgs("author_association", []string{"member"})},
		"an author login of CI runs":                    {"ci.runs", repoArgs("author_login", []string{"Codertocat"})},
		"an author ID of CI runs":                       {"ci.run_completed", repoArgs("author_id", []string{"4"})},
		"a sender ID as a number":                       {"ci.runs", repoArgs("sender_id", []int{4})},
		"a sender ID of zero":                           {"ci.runs", repoArgs("sender_id", []string{"0"})},
		"a negative author ID":                          {"pr.reviews", repoArgs("author_id", []string{"-1"})},
		"a decimal point":                               {"pr.reviews", repoArgs("author_id", []string{"1.0"})},
		"a leading zero":                                {"pr.comments", repoArgs("sender_id", []string{"04"})},
		"a sender login with spaces":                    {"pr.comments", repoArgs("sender_login", []string{"octo cat"})},
		"a filter for an exact type":                    {"ci.run_completed", repoArgs("head_branch", []string{"main"})},
		"no value":                                      {"ci.runs", repoArgs("head_branch", []string{})},
		"a value that is not a list":                    {"ci.runs", repoArgs("head_branch", "main")},
		"values that are not strings":                   {"ci.runs", repoArgs("conclusion", []int{1})},
		"a known filter beside an unknown one":          {"ci.runs", repoArgs("conclusion", []string{"failure"}, "status", []string{"completed"})},
	} {
		require.EqualValues(t, codeInvalidParams, h.pollError(pollParams(params.event, params.arguments, nil)).Code, "poll with %s", name)
		require.EqualValues(t, codeInvalidParams, h.subscribeError(&rawParams{
			Name: params.event, Arguments: raw(params.arguments), Delivery: deliveryTo(callbackURL, secret),
		}).Code, "subscribe with %s", name)
	}
	requireNothingStored(t, h, "a refused subscribe")
}

type inputProperties struct {
	Name        string `json:"name"`
	InputSchema struct {
		Properties map[string]struct {
			Items struct {
				Type    string   `json:"type"`
				Enum    []string `json:"enum"`
				Pattern string   `json:"pattern"`
			} `json:"items"`
		} `json:"properties"`
	} `json:"inputSchema"`
	PayloadSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	} `json:"payloadSchema"`
}

func TestEventsListSeparatesPublicFieldsAndPrivateMembershipFilters(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	res, err := h.call(methodList, nil)
	require.NoError(t, err)
	var events []inputProperties
	require.NoError(t, json.Unmarshal(res.fields["events"], &events))
	want := map[string][]string{
		"ci.runs":            {"conclusion", "head_branch"},
		"ci.jobs":            {"conclusion"},
		"ci.checks":          {"conclusion"},
		"ci.suites":          {"conclusion"},
		"pr.activity":        {"author_association", "base_branch", "head_branch"},
		"pr.reviews":         {"author_association"},
		"pr.comments":        {"author_association"},
		"pr.review_comments": {"author_association"},
		"pr.review_threads":  {"author_association"},
	}
	fieldFilters := []string{"author_member_of", "sender_member_of", "author_association", "author_login", "author_id", "sender_login", "sender_id", "base_branch", "conclusion", "head_branch"}
	for _, e := range events {
		want[e.Name] = append(want[e.Name], "sender_login", "sender_id")
		if strings.HasPrefix(e.Name, "pr.") {
			want[e.Name] = append(want[e.Name], "author_login", "author_id", "author_member_of", "sender_member_of")
		}
		var offered []string
		for property := range e.InputSchema.Properties {
			if slices.Contains(fieldFilters, property) {
				offered = append(offered, property)
				if property == "author_member_of" || property == "sender_member_of" {
					require.NotContains(t, e.PayloadSchema.Properties, property)
					require.NotEmpty(t, e.InputSchema.Properties[property].Items.Pattern)
					continue
				}
				field := property
				if property == "author_login" && e.Name != "pr.activity" && e.Name != "pr.closed" {
					field = "user_login"
				}
				require.Contains(t, e.PayloadSchema.Properties, field, "%s offers %s, a field of its data", e.Name, property)
				items := e.InputSchema.Properties[property].Items
				require.Equal(t, "string", items.Type)
				switch property {
				case "author_association":
					require.ElementsMatch(t, gitHubAuthorAssociations, items.Enum, "%s takes only the values that GitHub sends", e.Name)
				case "author_id", "sender_id":
					require.NotEmpty(t, items.Pattern)
				case "author_login", "sender_login":
					require.Empty(t, items.Enum)
					require.Equal(t, gitHubLogin, items.Pattern, "%s takes only what can be a GitHub login", e.Name)
				default:
					require.Empty(t, items.Enum, "%s takes any %s", e.Name, property)
					require.Empty(t, items.Pattern, "%s takes any %s", e.Name, property)
				}
			}
		}
		require.ElementsMatch(t, want[e.Name], offered, e.Name)
	}
}

func waitIDs(t *testing.T, h *waitHarness, types []string, filters ...any) []int64 {
	t.Helper()
	res := h.call(args(append([]any{"repo", testRepo, "types", types, "cursor", "v2.0"}, filters...)...)).success(t)
	ids := make([]int64, len(res.Events))
	for i, ev := range res.Events {
		ids[i] = ev.ID
	}
	return ids
}

func TestWaitWithFieldFiltersReturnsOnlyTheMatchingEvents(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		family    string
		arguments []any
		store     func(context.Context, *testing.T, faucet.Store) matched
	}{
		"CI failed on main":       {"ci.runs", ciFailedOnMain, storeRuns},
		"pull requests into main": {"pr.activity", prsIntoMain, storePullRequests},
		"reviews by members":      {"pr.reviews", reviewsByMembers, storeReviews},
		"pull requests by author": {"pr.activity", prsByAuthors, storePullRequestsByAuthors},
		"review accounts":         {"pr.reviews", reviewAccounts, storeReviewAccounts},
		"exact review accounts":   {"pr.review_submitted", reviewAccounts, storeReviewAccounts},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newWaitHarness(t)
			want := tc.store(h.ctx, t, h.store)
			require.Equal(t, []int64{want.first.ID, want.second.ID}, waitIDs(t, h, []string{tc.family}, tc.arguments...))
		})
	}
}

func TestWaitWithAFieldFilterLeavesTheNamesThatDoNotOfferItWhole(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	failed := storePayload(h.ctx, t, h.store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "dev", "failure")), "failed")
	storePayload(h.ctx, t, h.store, "workflow_run", mutate(t, "workflow_run_completed", runOn(t, "dev", "success")), "passed")
	opened := storeDelivery(h.ctx, t, h.store, "pull_request", "pull_request_opened", "opened")
	closed := storeDelivery(h.ctx, t, h.store, "pull_request", "pull_request_closed", "closed")

	require.Equal(t, []int64{failed.ID, opened.ID, closed.ID}, waitIDs(t, h, []string{"ci.runs", "pr.activity"}, "conclusion", []string{"failure"}),
		"conclusion narrows ci.runs, and pr.activity, which has no conclusion, stays whole")
	require.Equal(t, []int64{closed.ID}, waitIDs(t, h, []string{"pr.activity", "pr.closed"}, "base_branch", []string{"release"}),
		"base_branch narrows pr.activity, and pr.closed, an exact type, offers no base_branch and stays whole")
	require.Equal(t, []int64{failed.ID}, waitIDs(t, h, []string{"ci.runs", "pr.activity"}, "conclusion", []string{"failure"}, "author_login", []string{"monalisa"}),
		"author_login narrows pr.activity, whose pull requests Codertocat opened, and ci.runs, which has no author_login, stays whole")

	for name, filters := range map[string][]any{
		"a filter of another family":    {"types", []string{"ci.runs"}, "base_branch", []string{"main"}},
		"a filter and only exact types": {"types", []string{"ci.run_completed"}, "head_branch", []string{"main"}},
		"a filter of none of several":   {"types", []string{"pr.activity", "pr.reviews"}, "conclusion", []string{"failure"}},
		"an author login of CI runs":    {"types", []string{"ci.runs"}, "author_login", []string{"codertocat"}},
		"an author ID of checks":        {"types", []string{"ci.checks", "ci.check_completed"}, "author_id", []string{"7"}},
	} {
		require.Contains(t, h.call(args(append([]any{"repo", testRepo, "cursor", "v2.0"}, filters...)...)).failure(t), "is a filter of none of the names in types", name)
	}
}

func TestWaitMatchesTheSenderAcrossCIAndPRsAndTheAuthorOnlyOnPRs(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	run := storeDelivery(h.ctx, t, h.store, "workflow_run", "workflow_run_completed", "run")
	pr := storeDelivery(h.ctx, t, h.store, "pull_request", "pull_request_closed", "closed")
	review := storeDelivery(h.ctx, t, h.store, "pull_request_review", "pull_request_review_submitted", "review")
	otherPR := storePayload(h.ctx, t, h.store, "pull_request", mutate(t, "pull_request_closed", openedBy(t, "monalisa")), "other-pr")
	otherReview := storePayload(h.ctx, t, h.store, "pull_request_review", mutate(t, "pull_request_review_submitted", authoredAs(t, "pull_request_review", "MEMBER")), "other-review")

	names := []string{"ci.runs", "ci.run_completed", "pr.activity", "pr.closed", "pr.review_submitted"}
	require.Equal(t, []int64{run.ID}, waitIDs(t, h, names, "sender_id", []string{"15669918"}))
	login := []string{"codertocat"}
	require.Equal(t, []int64{run.ID, pr.ID, review.ID, otherPR.ID, otherReview.ID}, waitIDs(t, h, names, "author_login", login),
		"an existing mixed wait leaves the exact pr.closed and pr.review_submitted names whole")
	require.Equal(t, []int64{pr.ID, review.ID, otherReview.ID}, waitIDs(t, h, []string{"pr.activity", "pr.reviews"}, "author_login", login),
		"the login limits PRs, not reviews, in a wait that previously accepted it")
	require.Equal(t, []int64{review.ID}, waitIDs(t, h, []string{"pr.reviews"}, "author_login", login))
	require.Equal(t, []int64{pr.ID, review.ID}, waitIDs(t, h, []string{"pr.closed", "pr.reviews"}, "author_login", login))
	require.Equal(t, []int64{pr.ID, review.ID, otherPR.ID}, waitIDs(t, h, []string{"pr.activity", "pr.reviews"}, "author_id", []string{"21031067"}))
}

func TestAnOlderReviewStillMatchesByAuthorLoginButNotByMissingIDs(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	start := h.headCursor(repoArgs())
	review := h.insert(repoID, "pr.review_submitted", "")
	poll := func(field, value string) []string {
		return h.poll(pollParams("pr.reviews", repoArgs(field, []string{value}), cursorOf(start))).eventIDs()
	}
	require.Equal(t, []string{review.DeliveryID}, poll("author_login", "Octocat"))
	require.Empty(t, poll("author_id", "1"))
	require.Empty(t, poll("sender_id", "1"))
	require.Empty(t, poll("sender_login", "Octocat"))
}

func TestAConclusionFilterMatchesOnlyTheCIEventsThatEndedSo(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		family, event, unfinished, finished, conclusion string
	}{
		{"ci.runs", "workflow_run", "workflow_run_requested", "workflow_run_completed", "success"},
		{"ci.jobs", "workflow_job", "workflow_job_queued", "workflow_job_completed", "failure"},
		{"ci.checks", "check_run", "check_run_created", "check_run_completed", "success"},
		{"ci.suites", "check_suite", "", "check_suite_completed", "success"},
	} {
		t.Run(tc.family, func(t *testing.T) {
			t.Parallel()

			h := newEventsHarness(t)
			start := h.headCursor(repoArgs())
			if tc.unfinished != "" {
				storeDelivery(h.ctx, t, h.store, tc.event, tc.unfinished, "unfinished")
			}
			finished := storeDelivery(h.ctx, t, h.store, tc.event, tc.finished, "finished")

			conclusion := func(values ...string) []string {
				t.Helper()
				return h.poll(pollParams(tc.family, repoArgs("conclusion", values), cursorOf(start))).eventIDs()
			}
			require.Equal(t, []string{finished.DeliveryID}, conclusion(tc.conclusion, "null", ""),
				"an event whose conclusion is still null matches no value")
			require.Empty(t, conclusion("neutral"))
		})
	}
}

func TestAuthorFiltersMatchTheAuthorOfEachFamily(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ family, event, fixture string }{
		{"pr.activity", "pull_request", "pull_request_opened"},
		{"pr.reviews", "pull_request_review", "pull_request_review_submitted"},
		{"pr.comments", "issue_comment", "issue_comment_created_on_pr"},
		{"pr.review_comments", "pull_request_review_comment", "pull_request_review_comment_created"},
		{"pr.review_threads", "pull_request_review_thread", "pull_request_review_thread_resolved"},
	} {
		t.Run(tc.family, func(t *testing.T) {
			t.Parallel()

			h := newEventsHarness(t)
			start := h.headCursor(repoArgs())
			authored := func(association string) faucet.Event {
				return storePayload(h.ctx, t, h.store, tc.event, mutate(t, tc.fixture, authoredAs(t, tc.event, association)), "by-"+association)
			}
			byAMember, byAStranger := authored("MEMBER"), authored("NONE")
			association := func(values ...string) []string {
				t.Helper()
				return h.poll(pollParams(tc.family, repoArgs("author_association", values), cursorOf(start))).eventIDs()
			}
			require.Equal(t, []string{byAMember.DeliveryID}, association("MEMBER"))
			accounts := repoArgs("author_login", []string{"monalisa"}, "author_id", []string{"33"}, "sender_login", []string{"codertocat"}, "sender_id", []string{"21031067"})
			require.Equal(t, []string{byAMember.DeliveryID}, h.poll(pollParams(tc.family, accounts, cursorOf(start))).eventIDs())
			require.Equal(t, []string{byAStranger.DeliveryID}, association("NONE"))
			require.Equal(t, []string{byAMember.DeliveryID, byAStranger.DeliveryID}, association("NONE", "MEMBER"))
			require.Empty(t, association("OWNER"), "the other accounts of the sample are owners, and none of them is the author")
		})
	}
}

func TestAnAuthorAssociationFilterNeverMatchesAnEventStoredWithoutTheField(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	start := h.headCursor(repoArgs())
	for _, tc := range []struct{ family, oldType, event, fixture string }{
		{"pr.reviews", "pr.review_submitted", "pull_request_review", "pull_request_review_submitted"},
		{"pr.comments", "pr.comment_created", "issue_comment", "issue_comment_created_on_pr"},
		{"pr.activity", "pr.closed", "pull_request", "pull_request_closed"},
	} {
		old := h.insert(repoID, tc.oldType, "")
		current := storeDelivery(h.ctx, t, h.store, tc.event, tc.fixture, tc.fixture)
		poll := func(arguments map[string]any) []string {
			t.Helper()
			return h.poll(pollParams(tc.family, arguments, cursorOf(start))).eventIDs()
		}
		require.Equal(t, []string{old.DeliveryID, current.DeliveryID}, poll(repoArgs()))
		require.Equal(t, []string{current.DeliveryID}, poll(repoArgs("author_association", gitHubAuthorAssociations)),
			"an event of %s stored before author_association existed matches no value", tc.family)
	}
}

func TestTheWaitRefusesAnAuthorAssociationThatGitHubNeverSends(t *testing.T) {
	t.Parallel()

	w := newWaitHarness(t)
	storePayload(w.ctx, t, w.store, "pull_request_review", mutate(t, "pull_request_review_submitted", authoredAs(t, "pull_request_review", "MEMBER")), "by-a-member")
	failure := w.call(args("repo", testRepo, "types", []string{"pr.reviews"}, "cursor", "v2.0", "author_association", []string{"member"})).failure(t)
	require.Contains(t, failure, "author_association")
	require.Empty(t, w.store.pollQueries(), "the refused wait read nothing")
	require.Len(t, waitIDs(t, w, []string{"pr.reviews"}, "author_association", []string{"MEMBER"}), 1)
}

// gitHubLogin is the form of a GitHub login: that of an owner
// (faucet/internal/githubapi), and the [bot] that ends the login of an app's
// bot.
const gitHubLogin = `^[A-Za-z0-9][A-Za-z0-9_-]{0,38}(\[[Bb][Oo][Tt]\])?$`

func TestAnAuthorLoginFilterMatchesTheLoginThatOpenedThePullRequestInAnyCase(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	start := h.headCursor(repoArgs())
	opened := func(login string) faucet.Event {
		return storePayload(h.ctx, t, h.store, "pull_request", mutate(t, "pull_request_opened", openedBy(t, login)), "opened-by-"+login)
	}
	byCodertocat, byMonalisa, byTheBot := opened("Codertocat"), opened("monalisa"), opened("dependabot[bot]")
	login := func(values ...string) []string {
		t.Helper()
		return h.poll(pollParams("pr.activity", repoArgs("author_login", values), cursorOf(start))).eventIDs()
	}
	require.Equal(t, []string{byCodertocat.DeliveryID}, login("codertocat"), "Codertocat sent all three, and only the author counts")
	require.Equal(t, []string{byMonalisa.DeliveryID}, login("MonaLisa"))
	require.Equal(t, []string{byTheBot.DeliveryID}, login("Dependabot[bot]"))
	require.Equal(t, []string{byTheBot.DeliveryID}, login("DEPENDABOT[BOT]"), "the [bot] of a login matches in any case too")
	require.Equal(t, []string{byCodertocat.DeliveryID, byMonalisa.DeliveryID, byTheBot.DeliveryID}, login("CODERTOCAT", "monalisa", "dependabot[bot]"))
	require.Empty(t, login("dependabot"), "the login of an app's bot ends in [bot]")
	require.Empty(t, login("codertocat-fan", "mona"), "a login matches whole")
}

func TestAnAuthorLoginFilterNeverMatchesAnEventStoredWithoutTheField(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	start := h.headCursor(repoArgs())
	old := h.insert(repoID, "pr.closed", "")
	current := storeDelivery(h.ctx, t, h.store, "pull_request", "pull_request_closed", "closed")
	poll := func(arguments map[string]any) []string {
		t.Helper()
		return h.poll(pollParams("pr.activity", arguments, cursorOf(start))).eventIDs()
	}
	require.Equal(t, []string{old.DeliveryID, current.DeliveryID}, poll(repoArgs()))
	require.Equal(t, []string{current.DeliveryID}, poll(repoArgs("author_login", []string{"codertocat"})),
		"an event stored without author_login matches no login")
}

func TestAnAuthorLoginFilterAndTheOtherFiltersMustAllMatch(t *testing.T) {
	t.Parallel()

	h := newEventsHarness(t)
	start := h.headCursor(repoArgs())
	pr := func(fixtureName, guid string, edits ...func(map[string]any)) faucet.Event {
		return storePayload(h.ctx, t, h.store, "pull_request", mutate(t, fixtureName, edits...), guid)
	}
	openedIntoMain := pr("pull_request_opened", "opened-into-main", prInto(t, "main", "feature"))
	labeledIntoMain := pr("pull_request_labeled", "labeled-into-main", prInto(t, "main", "feature"))
	openedIntoRelease := pr("pull_request_opened", "opened-into-release", prInto(t, "release", "feature"))
	pr("pull_request_opened", "opened-into-main-by-monalisa", prInto(t, "main", "feature"), openedBy(t, "monalisa"))
	poll := func(filters ...any) []string {
		t.Helper()
		arguments := repoArgs(slices.Concat([]any{"author_login", []string{"codertocat"}}, filters)...)
		return h.poll(pollParams("pr.activity", arguments, cursorOf(start))).eventIDs()
	}

	require.Equal(t, []string{openedIntoMain.DeliveryID, openedIntoRelease.DeliveryID}, poll("actions", []string{"opened"}))
	require.Equal(t, []string{openedIntoMain.DeliveryID, labeledIntoMain.DeliveryID}, poll("base_branch", []string{"main"}))
	require.Equal(t, []string{openedIntoMain.DeliveryID}, poll("actions", []string{"opened"}, "base_branch", []string{"main"}))
}

func TestWaitRejectsInvalidAccountFiltersBeforeReading(t *testing.T) {
	t.Parallel()

	h := newWaitHarness(t)
	for field, values := range map[string][]string{
		"author_id": {"0"}, "sender_id": {"+1"}, "sender_login": {"x[bot]y"},
	} {
		failure := h.call(args("repo", testRepo, "types", []string{"pr.reviews"}, "cursor", "v2.0", field, values)).failure(t)
		require.Contains(t, failure, field)
	}
	require.Empty(t, h.store.pollQueries())
}

func TestAnAuthorLoginFilterTakesOnlyWhatCanBeAGitHubLogin(t *testing.T) {
	t.Parallel()

	h := newWebhookHarness(t)
	w := newWaitHarness(t)
	secret := newSecret(t, 32)
	for _, login := range []string{"Codertocat", "a", strings.Repeat("a", 39), "monalisa_octo", "dependabot[bot]", "copilot-swe-agent[bot]"} {
		h.poll(pollParams("pr.activity", repoArgs("author_login", []string{login}), nil))
		opened := storePayload(w.ctx, t, w.store, "pull_request", mutate(t, "pull_request_opened", openedBy(t, login)), "opened-by-"+login)
		require.Equal(t, []int64{opened.ID}, waitIDs(t, w, []string{"pr.activity"}, "author_login", []string{login}), login)
	}
	reads := len(w.store.pollQueries())
	for _, login := range []string{"-bad", "a b", "x[bot]y", "[bot]", "_underscore", strings.Repeat("a", 40), "", "codertocat@example.com", "Codertocat\n"} {
		arguments := repoArgs("author_login", []string{login})
		require.EqualValues(t, codeInvalidParams, h.pollError(pollParams("pr.activity", arguments, nil)).Code, "poll with %q", login)
		require.EqualValues(t, codeInvalidParams, h.subscribeError(&rawParams{
			Name: "pr.activity", Arguments: raw(arguments), Delivery: deliveryTo(callbackURL, secret),
		}).Code, "subscribe with %q", login)
		failure := w.call(args("repo", testRepo, "types", []string{"pr.activity"}, "cursor", "v2.0", "author_login", []string{login})).failure(t)
		require.Contains(t, failure, "author_login", "wait with %q", login)
	}
	requireNothingStored(t, h, "a refused subscribe")
	require.Len(t, w.store.pollQueries(), reads, "a refused wait reads nothing")
}

func TestAuthorLoginsThatDifferOnlyInCaseOrderOrRepeatsAddressTheSameSubscription(t *testing.T) {
	t.Parallel()

	h := newWebhookHarness(t)
	secret := newSecret(t, 32)
	params := func(logins ...string) *rawParams {
		return &rawParams{Name: "pr.activity", Arguments: raw(repoArgs("author_login", logins)), Delivery: deliveryTo(callbackURL, secret)}
	}

	first := h.subscribe(params("ThomasK33", "dependabot[bot]"))
	require.Equal(t, first.ID, h.subscribe(params("Dependabot[bot]", "thomask33", "THOMASK33")).ID)
	require.Len(t, h.rows(), 1)

	other := h.subscribe(params("ThomasK33"))
	require.NotEqual(t, first.ID, other.ID, "other logins are another subscription")
	require.Len(t, h.rows(), 2)

	end := params("DEPENDABOT[bot]", "thomasK33")
	end.Delivery = raw(map[string]any{"url": callbackURL})
	_, err := h.call(methodUnsubscribe, end)
	require.NoError(t, err)
	rows := h.rows()
	require.Len(t, rows, 1, "unsubscribe reads the logins as subscribe does")
	require.Equal(t, other.ID, rows[0].KeyHash.ID())
}

func TestEveryFamilyMatchesTheSenderIndependentlyOfTheAuthor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ family, event, fixture string }{
		{"ci.runs", "workflow_run", "workflow_run_completed"},
		{"ci.jobs", "workflow_job", "workflow_job_completed"},
		{"ci.checks", "check_run", "check_run_completed"},
		{"ci.suites", "check_suite", "check_suite_completed"},
		{"ci.statuses", "status", "status_success"},
		{"pr.activity", "pull_request", "pull_request_opened"},
		{"pr.reviews", "pull_request_review", "pull_request_review_submitted"},
		{"pr.comments", "issue_comment", "issue_comment_created_on_pr"},
		{"pr.review_comments", "pull_request_review_comment", "pull_request_review_comment_created"},
		{"pr.review_threads", "pull_request_review_thread", "pull_request_review_thread_resolved"},
	} {
		t.Run(tc.family, func(t *testing.T) {
			t.Parallel()
			h := newEventsHarness(t)
			start := h.headCursor(repoArgs())
			for i, guid := range []string{"other-id", "matching-id"} {
				body := mutate(t, tc.fixture, func(doc map[string]any) {
					doc["sender"] = map[string]any{"login": "triage[bot]", "id": 9007199254740992 + int64(i)}
				})
				storePayload(h.ctx, t, h.store, tc.event, body, guid)
			}
			a := repoArgs("sender_login", []string{"Triage[BOT]"}, "sender_id", []string{"9007199254740993"})
			require.Equal(t, []string{"matching-id"}, h.poll(pollParams(tc.family, a, cursorOf(start))).eventIDs())
		})
	}
}

func TestSenderListsAddressTheSameSubscriptionAfterCanonicalization(t *testing.T) {
	t.Parallel()
	h := newWebhookHarness(t)
	secret := newSecret(t, 32)
	subscribe := func(logins, ids []string) string {
		a := repoArgs("sender_login", logins, "sender_id", ids)
		return h.subscribe(&rawParams{Name: "ci.statuses", Arguments: raw(a), Delivery: deliveryTo(callbackURL, secret)}).ID
	}
	id := subscribe([]string{"MonaLisa", "triage[bot]"}, []string{"7", "8"})
	require.Equal(t, id, subscribe([]string{"Triage[BOT]", "monalisa", "MONALISA"}, []string{"8", "7", "7"}))
	require.Len(t, h.rows(), 1)
	require.NotEqual(t, id, subscribe([]string{"MonaLisa", "triage[bot]"}, []string{"7"}))
}
