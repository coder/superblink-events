package membership

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet/internal/githubapi"
)

const (
	membersPerPage = 100
	maxPages       = 100
)

// Result describes the complete roster read by one sync.
type Result struct {
	// CheckedAt is the UTC start of the sync, before any request to GitHub.
	CheckedAt time.Time
	// Members is the number of account IDs in the roster.
	Members int
}

// Sync saves one complete list. A failed read leaves the last snapshot alone.
func (s *Syncer) Sync(ctx context.Context, store Store) (Result, error) {
	if store == nil {
		return Result{}, xerrors.New("membership needs a store")
	}
	checkedAt, err := store.MemberSyncTime(ctx)
	if err != nil {
		return Result{}, xerrors.New("could not read membership sync time")
	}
	checkedAt = checkedAt.UTC()
	token, err := s.installationToken(ctx, checkedAt)
	if err != nil {
		return Result{}, err
	}
	ids, err := s.members(ctx, token)
	if err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := store.SaveMembers(ctx, s.orgID, checkedAt, ids); err != nil {
		return Result{}, xerrors.New("could not save GitHub organization members")
	}
	return Result{CheckedAt: checkedAt, Members: len(ids)}, nil
}

var headerToken = regexp.MustCompile(`^[[:graph:]]+$`)

func (s *Syncer) installationToken(ctx context.Context, now time.Time) (string, error) {
	app, err := jwt.Signed(s.signer).Claims(jwt.Claims{
		Issuer:   s.appID,
		IssuedAt: jwt.NewNumericDate(now.Add(-time.Minute)), // GitHub allows for clock skew.
		Expiry:   jwt.NewNumericDate(now.Add(5 * time.Minute)),
	}).Serialize()
	if err != nil {
		return "", xerrors.New("cannot sign the GitHub App JWT")
	}
	var installation struct {
		ID         int64  `json:"id"`
		TargetType string `json:"target_type"`
		Account    struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"account"`
		Permissions map[string]string `json:"permissions"`
	}
	if _, err := s.call(ctx, http.MethodGet, "/orgs/"+s.login+"/installation", app, &installation); err != nil {
		return "", xerrors.Errorf("find the GitHub App installation: %w", err)
	}
	account := installation.Account
	if installation.ID <= 0 || account.Type != "Organization" || installation.TargetType != "" && installation.TargetType != "Organization" ||
		account.ID != s.orgID || !githubapi.ValidOwner(account.Login) || !strings.EqualFold(account.Login, s.login) {
		return "", xerrors.New("GitHub App installation does not match the configured organization")
	}
	if installation.Permissions["members"] != "read" {
		return "", xerrors.New("GitHub App installation needs members:read")
	}

	var access struct {
		Token       string            `json:"token"`
		Permissions map[string]string `json:"permissions"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installation.ID)
	if _, err := s.call(ctx, http.MethodPost, path, app, &access); err != nil {
		return "", xerrors.Errorf("get the GitHub App installation token: %w", err)
	}
	if len(access.Token) > 1024 || !headerToken.MatchString(access.Token) || access.Permissions["members"] != "read" {
		return "", xerrors.New("GitHub returned no valid installation token with members:read")
	}
	// GitHub includes metadata:read even when the App requests only members.
	for name, level := range access.Permissions {
		if level != "read" || name != "members" && name != "metadata" {
			return "", xerrors.New("GitHub returned an installation token with extra permissions")
		}
	}
	return access.Token, nil
}

func (s *Syncer) members(ctx context.Context, token string) ([]int64, error) {
	ids := []int64{}
	seen := make(map[int64]bool)
	last := 0
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/orgs/%s/members?per_page=%d&page=%d", s.login, membersPerPage, page)
		var members []struct {
			ID int64 `json:"id"`
		}
		header, err := s.call(ctx, http.MethodGet, path, token, &members)
		if err != nil {
			return nil, xerrors.Errorf("list GitHub organization members: %w", err)
		}
		linked, err := s.lastPage(header, page, len(members) == 0)
		if err != nil {
			return nil, err
		}
		last = max(last, linked)
		if members == nil || len(members) > membersPerPage || len(members) == 0 && page <= last {
			return nil, xerrors.New("GitHub returned an invalid member page")
		}
		for _, member := range members {
			if member.ID <= 0 || seen[member.ID] {
				return nil, xerrors.New("GitHub returned an invalid or repeated member ID")
			}
			seen[member.ID] = true
			ids = append(ids, member.ID)
		}
		if len(members) < membersPerPage && page >= last {
			return ids, nil
		}
	}
	return nil, xerrors.New("GitHub organization members exceeded the page limit")
}

var pageLink = regexp.MustCompile(`^<([^>]+)>\s*;\s*rel="(next|last|first|prev)"$`)

// lastPage uses Link only to tell how many pages GitHub promised. All requests
// use the configured base and consecutive page numbers, never a URL from Link.
func (s *Syncer) lastPage(header http.Header, page int, empty bool) (int, error) {
	last := 0
	for _, line := range header.Values("Link") {
		for part := range strings.SplitSeq(line, ",") {
			m := pageLink.FindStringSubmatch(strings.TrimSpace(part))
			if m == nil {
				return 0, xerrors.New("GitHub returned a malformed pagination link")
			}
			if m[2] == "first" || m[2] == "prev" {
				continue
			}
			u, err := url.Parse(m[1])
			if err != nil || u.Scheme != s.base.Scheme || u.Host != s.base.Host || u.User != nil || !strings.HasPrefix(u.Path, s.base.Path+"/") {
				return 0, xerrors.New("GitHub returned a pagination link outside the API base")
			}
			n, err := strconv.Atoi(u.Query().Get("page"))
			// Probing past a full final page can return an empty page
			// with a last link back to the page we just read.
			if empty && page > 1 && m[2] == "last" && n == page-1 && err == nil {
				continue
			}
			if err != nil || n < page || n > maxPages || m[2] == "next" && n != page+1 {
				return 0, xerrors.New("GitHub returned an invalid member page number")
			}
			last = max(last, n)
		}
	}
	return last, nil
}

// call never returns a URL, a transport error or response text. Each can
// contain a credential or information about a private member.
func (s *Syncer) call(ctx context.Context, method, path, bearer string, out any) (http.Header, error) {
	var body io.Reader
	want := http.StatusOK
	if method == http.MethodPost {
		body = strings.NewReader(`{"permissions":{"members":"read"}}`)
		want = http.StatusCreated
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base.String()+path, body)
	if err != nil {
		return nil, xerrors.New("cannot build GitHub request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "coder-superblink-events")
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, xerrors.New("GitHub request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return nil, xerrors.Errorf("GitHub answered with status %d", resp.StatusCode)
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, githubapi.MaxResponseBytes+1))
	if err != nil || len(answer) > githubapi.MaxResponseBytes || json.Unmarshal(answer, out) != nil {
		return nil, xerrors.New("invalid or oversized GitHub response")
	}
	return resp.Header, nil
}
