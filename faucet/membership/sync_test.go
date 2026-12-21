package membership_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet/membership"
)

const (
	installation = `{"id":37,"account":{"id":42,"login":"Coder","type":"Organization"},"target_type":"Organization","permissions":{"members":"read","contents":"read"}}`
	access       = `{"token":"installation","permissions":{"members":"read","metadata":"read"}}`
)

type snapshot struct {
	start     time.Time
	timeErr   error
	calls     int
	orgID     int64
	checkedAt time.Time
	ids       []int64
	err       error
}

func (s *snapshot) MemberSyncTime(context.Context) (time.Time, error) {
	return s.start, s.timeErr
}

func (s *snapshot) SaveMembers(_ context.Context, orgID int64, checkedAt time.Time, ids []int64) error {
	s.calls++
	s.orgID, s.checkedAt, s.ids = orgID, checkedAt, ids
	return s.err
}

func TestMembershipSyncSavesOnlyIDsAfterTheLastPage(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 6, 5, 10, 0, 0, 123, time.FixedZone("local", 3600))
	key, err := testKey()
	require.NoError(t, err)
	checkApp := func(r *http.Request) {
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		signed, err := jwt.ParseSigned(bearer, []jose.SignatureAlgorithm{jose.RS256})
		var claims jwt.Claims
		if !ok || err != nil || signed.Claims(&key.PublicKey, &claims) != nil {
			t.Error("GitHub did not get a signed App JWT")
			return
		}
		assert.Equal(t, "13", claims.Issuer)
		assert.Equal(t, start.Add(-time.Minute).Unix(), claims.IssuedAt.Time().Unix())
		assert.True(t, claims.Expiry.Time().After(start))
		assert.LessOrEqual(t, claims.Expiry.Time().Sub(claims.IssuedAt.Time()), 10*time.Minute)
	}
	var calls atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/orgs/coder/installation":
			checkApp(r)
			_, _ = io.WriteString(w, installation)
		case "POST /api/v3/app/installations/37/access_tokens":
			checkApp(r)
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			assert.JSONEq(t, `{"permissions":{"members":"read"}}`, string(body))
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, access)
		case "GET /api/v3/orgs/coder/members":
			assert.True(t, r.Header.Get("Authorization") == "Bearer installation")
			assert.Equal(t, "100", r.URL.Query().Get("per_page"))
			switch r.URL.Query().Get("page") {
			case "1":
				w.Header().Set("Link", fmt.Sprintf(`<https://%s/api/v3/organizations/42/members?per_page=100&page=2>; rel="next"`, r.Host))
				_, _ = io.WriteString(w, `[{"id":801,"login":"private"}]`)
			case "2":
				w.Header().Set("Link", fmt.Sprintf(`<https://%s/api/v3/organizations/42/members?per_page=100&page=1>; rel="prev"`, r.Host))
				_, _ = io.WriteString(w, `[{"id":902}]`)
			default:
				t.Error("unexpected page")
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Error("unexpected GitHub endpoint")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(api.Close)
	c := config(t)
	c.BaseURL, c.Client = api.URL+"/api/v3/", api.Client()
	syncer, err := membership.New(c)
	require.NoError(t, err)
	got := snapshot{start: start}
	res, err := syncer.Sync(t.Context(), &got)
	require.NoError(t, err)
	require.Equal(t, membership.Result{CheckedAt: start.UTC(), Members: 2}, res)
	require.EqualValues(t, 4, calls.Load())
	require.Equal(t, snapshot{start: start, calls: 1, orgID: 42, checkedAt: start.UTC(), ids: []int64{801, 902}}, got)
}

type reply struct {
	status   int
	body     string
	link     string
	location string
}

func syncReplies(t *testing.T, store membership.Store, replies ...reply) error {
	t.Helper()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(replies) {
			t.Error("unexpected extra request")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		res := replies[i]
		if res.link != "" {
			w.Header().Set("Link", strings.ReplaceAll(res.link, "{api}", "http://"+r.Host))
		}
		if res.location != "" {
			w.Header().Set("Location", res.location)
		}
		if res.status != 0 {
			w.WriteHeader(res.status)
		}
		_, _ = io.WriteString(w, res.body)
	}))
	t.Cleanup(api.Close)
	c := config(t)
	c.BaseURL = api.URL
	syncer, err := membership.New(c)
	require.NoError(t, err)
	_, err = syncer.Sync(t.Context(), store)
	require.Equal(t, len(replies), int(calls.Load()))
	return err
}

func TestMembershipNeverSavesAnIncompleteList(t *testing.T) {
	t.Parallel()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("request reached another host")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(elsewhere.Close)
	found := reply{body: installation}
	issued := reply{status: http.StatusCreated, body: access}
	first := reply{body: `[{"id":801}]`, link: `<{api}/orgs/coder/members?page=2>; rel="next"`}
	oversize := strings.Repeat(" ", 1<<20)
	for name, replies := range map[string][]reply{
		"installation revoked":   {{status: http.StatusNotFound, body: "hidden-response"}},
		"bad installation ID":    {{body: strings.Replace(installation, `"id":37`, `"id":0`, 1)}},
		"login changed hands":    {{body: strings.Replace(installation, `"id":42`, `"id":43`, 1)}},
		"different login":        {{body: strings.Replace(installation, "Coder", "hidden-response", 1)}},
		"user account":           {{body: strings.Replace(installation, "Organization", "User", 1)}},
		"wrong target":           {{body: strings.Replace(installation, `"target_type":"Organization"`, `"target_type":"User"`, 1)}},
		"no members permission":  {{body: strings.Replace(installation, "members", "issues", 1)}},
		"oversize installation":  {{body: installation + oversize}},
		"not created":            {found, {body: access}},
		"missing token":          {found, {status: 201, body: `{"permissions":{"members":"read"}}`}},
		"bad header":             {found, {status: 201, body: strings.Replace(access, "installation", `hidden-response\n`, 1)}},
		"missing scope":          {found, {status: 201, body: `{"token":"hidden-response"}`}},
		"extra permission":       {found, {status: 201, body: strings.Replace(access, "metadata", "issues", 1)}},
		"oversize token reply":   {found, {status: 201, body: access + oversize}},
		"same host redirect":     {{status: 302, location: "/hidden-response"}},
		"token redirect":         {found, {status: 307, location: elsewhere.URL}},
		"members redirect":       {found, issued, {status: 302, location: "/hidden-response"}},
		"bad location":           {found, issued, {status: 302, location: "%zzhidden-response"}},
		"missing ID":             {found, issued, {body: `[{"login":"hidden-response"}]`}},
		"negative ID":            {found, issued, {body: `[{"id":-1}]`}},
		"duplicate across pages": {found, issued, first, {body: `[{"id":801}]`}},
		"null":                   {found, issued, {body: `null`}},
		"too many members":       {found, issued, {body: members(1, 101)}},
		"oversize members":       {found, issued, {body: `[]` + oversize}},
		"trailing data":          {found, issued, {body: `[]hidden-response`}},
		"truncated last page":    {found, issued, first, {body: `[{"id":2}`}},
		"rate limit mid-list":    {found, issued, first, {status: 429, body: "hidden-response"}},
		"empty first with next":  {found, issued, {body: `[]`, link: first.link}},
		"last before nonempty":   {found, issued, first, {body: `[{"id":802}]`, link: `<{api}/members?page=1>; rel="last"`}},
		"announced page empty":   {found, issued, first, {body: `[]`}},
		"malformed link":         {found, issued, {body: first.body, link: "hidden-response"}},
		"off-base link":          {found, issued, {body: first.body, link: `<` + elsewhere.URL + `/members?page=2>; rel="next"`}},
		"missing page number":    {found, issued, {body: first.body, link: `<{api}/members>; rel="next"`}},
		"skipped page":           {found, issued, {body: first.body, link: `<{api}/members?page=3>; rel="next"`}},
		"more than page limit":   {found, issued, {body: first.body, link: `<{api}/members?page=101>; rel="last"`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var got snapshot
			err := syncReplies(t, &got, replies...)
			require.Error(t, err)
			require.False(t, strings.Contains(fmt.Sprintf("%+v", err), "hidden-response"))
			require.Zero(t, got.calls)
		})
	}
}

func members(start, count int) string {
	var entries []string
	for n := range count {
		entries = append(entries, fmt.Sprintf(`{"id":%d}`, start+n))
	}
	return "[" + strings.Join(entries, ",") + "]"
}

func TestMembershipChecksPastAFullPageWithoutLinks(t *testing.T) {
	t.Parallel()
	var got snapshot
	err := syncReplies(t, &got, reply{body: installation}, reply{status: 201, body: access},
		reply{body: members(1, 100)}, reply{body: `[{"id":101}]`})
	require.NoError(t, err)
	require.Equal(t, 1, got.calls)
	require.Len(t, got.ids, 101)
	require.EqualValues(t, 101, got.ids[100])
}

func TestMembershipProbesPastAnExactMultipleOfThePageSize(t *testing.T) {
	t.Parallel()
	var got snapshot
	err := syncReplies(t, &got, reply{body: installation}, reply{status: 201, body: access},
		reply{body: members(1, 100)},
		reply{body: `[]`, link: `<{api}/orgs/coder/members?page=1>; rel="last"`})
	require.NoError(t, err)
	require.Len(t, got.ids, 100)
}

func TestMembershipBoundsAListWithNoLastPage(t *testing.T) {
	t.Parallel()
	replies := []reply{{body: installation}, {status: 201, body: access}}
	for page := range 100 {
		replies = append(replies, reply{body: members(page*100+1, 100)})
	}
	var got snapshot
	require.Error(t, syncReplies(t, &got, replies...))
	require.Zero(t, got.calls)
}

func TestMembershipNeedsTheEventClockBeforeItCallsGitHub(t *testing.T) {
	t.Parallel()
	got := snapshot{timeErr: errors.New("hidden-store-detail")}
	err := syncReplies(t, &got)
	require.ErrorContains(t, err, "sync time")
	require.NotContains(t, err.Error(), "hidden-store-detail")
	require.Zero(t, got.calls)
}

func TestMembershipSavesAnEmptyRosterAndReportsAStoreFailure(t *testing.T) {
	t.Parallel()
	got := snapshot{err: errors.New("hidden-store-detail")}
	err := syncReplies(t, &got, reply{body: installation}, reply{status: 201, body: access}, reply{body: `[]`})
	require.Error(t, err)
	require.False(t, strings.Contains(err.Error(), "hidden-store-detail"))
	require.Equal(t, 1, got.calls)
	require.Empty(t, got.ids)
}
