package faucet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/storetest"
)

func (s *fakeStore) nowLocked() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

type fakeRepo struct {
	repo   faucet.Repository
	seenAt time.Time
	// inDoubt is set once deliveries disagree about the owner.
	inDoubt bool
	deleted bool
}

// fakeFormerName is a full name, in lower case, that the repository id had.
type fakeFormerName struct {
	id     int64
	name   string
	leftAt time.Time
}

// fakeSubRepos are the repositories that a subscription's names meant.
type fakeSubRepos struct {
	principal string
	repos     faucet.NamedRepos
	usedAt    time.Time
}

type fakeRepoOwner struct {
	login       string
	quarantined bool
}

func (s *fakeStore) RecordRepository(_ context.Context, repo faucet.Repository, seenAt time.Time) error {
	if err := repo.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repoWrites++
	if s.repoErr != nil {
		return s.repoErr
	}
	i := slices.IndexFunc(s.repos, func(r fakeRepo) bool { return r.repo.ID == repo.ID })
	if i < 0 {
		s.repos = append(s.repos, fakeRepo{repo: repo, seenAt: seenAt})
		return nil
	}
	held := s.repos[i]
	if !seenAt.After(faucet.RepositorySeenLate) || held.seenAt.After(seenAt) || held.repo == repo && seenAt.Sub(held.seenAt) < faucet.RepositorySeenInterval {
		return nil
	}
	if held.repo.OwnerID != repo.OwnerID {
		if s.formerOwners == nil {
			s.formerOwners = map[[2]int64]bool{}
		}
		s.formerOwners[[2]int64{repo.ID, held.repo.OwnerID}] = true
		if held.inDoubt || s.formerOwners[[2]int64{repo.ID, repo.OwnerID}] {
			s.repos[i].inDoubt = true
			return faucet.ErrOwnerInDoubt
		}
	}
	for _, name := range []string{strings.ToLower(held.repo.FullName), strings.ToLower(s.currentNameLocked(held.repo))} {
		if name == "" || name == strings.ToLower(repo.FullName) {
			continue
		}
		s.formerNames = slices.DeleteFunc(s.formerNames, func(f fakeFormerName) bool { return f.id == repo.ID && f.name == name })
		s.formerNames = append(s.formerNames, fakeFormerName{id: repo.ID, name: name, leftAt: seenAt})
	}
	s.repos[i] = fakeRepo{repo: repo, seenAt: seenAt, inDoubt: held.inDoubt, deleted: held.deleted && strings.EqualFold(held.repo.FullName, repo.FullName)}
	return nil
}

// lockName takes the lock of key, waiting at most wait, as the advisory lock
// of pgstore does, and returns the func that releases it.
func (s *fakeStore) lockName(key string, wait time.Duration) (func(), bool) {
	s.mu.Lock()
	if s.nameLocks == nil {
		s.nameLocks = map[string]chan struct{}{}
	}
	l, ok := s.nameLocks[key]
	if !ok {
		l = make(chan struct{}, 1)
		s.nameLocks[key] = l
	}
	s.mu.Unlock()
	timeout := time.NewTimer(max(wait, time.Millisecond))
	defer timeout.Stop()
	select {
	case l <- struct{}{}:
		return func() { <-l }, true
	case <-timeout.C:
		return nil, false
	}
}

func (s *fakeStore) AddOwner(_ context.Context, owner faucet.Owner) (bool, error) {
	if err := owner.Validate(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repoWrites++
	if s.repoErr != nil {
		return false, s.repoErr
	}
	if _, held := s.owners[owner.ID]; held {
		return false, nil
	}
	for _, o := range s.owners {
		if strings.EqualFold(o.login, owner.Login) {
			return false, nil
		}
	}
	s.recordOwnerLocked(owner)
	return true, nil
}

func (s *fakeStore) RecordOwner(_ context.Context, owner faucet.Owner) error {
	if err := owner.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repoWrites++
	if s.repoErr != nil {
		return s.repoErr
	}
	s.recordOwnerLocked(owner)
	return nil
}

func (s *fakeStore) ConfirmOwner(_ context.Context, owner faucet.Owner, lookup faucet.Lookup[faucet.Owner]) error {
	if err := owner.Validate(); err != nil {
		return err
	}
	unlock, ok := s.lockName(fmt.Sprintf("owner:%d", owner.ID), lookup.Wait)
	if !ok {
		return faucet.ErrNameBusy
	}
	defer unlock()
	s.mu.Lock()
	held, found := s.owners[owner.ID]
	s.mu.Unlock()
	if found && !held.quarantined && held.login == owner.Login {
		return nil
	}
	current, err := lookup.Ask()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repoWrites++
	if s.repoErr != nil {
		return s.repoErr
	}
	if err == nil && current.ID == owner.ID && current.Validate() == nil {
		s.recordOwnerLocked(current)
		return nil
	}
	for id, o := range s.owners {
		if id == owner.ID || !o.quarantined && strings.EqualFold(o.login, owner.Login) {
			o.quarantined = true
			s.owners[id] = o
		}
	}
	return nil
}

func (s *fakeStore) ownerWriteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ownerWrites
}

// recordOwnerLocked gives owner its login, which every other account gives
// up, quarantined.
func (s *fakeStore) recordOwnerLocked(owner faucet.Owner) {
	s.ownerWrites++
	if s.owners == nil {
		s.owners = map[int64]fakeRepoOwner{}
	}
	for id, o := range s.owners {
		if id != owner.ID && strings.EqualFold(o.login, owner.Login) {
			o.quarantined = true
			s.owners[id] = o
		}
	}
	s.owners[owner.ID] = fakeRepoOwner{login: owner.Login}
}

func (s *fakeStore) RepositoryByID(_ context.Context, id int64) (faucet.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return faucet.Repository{}, s.repoErr
	}
	for _, r := range s.repos {
		if r.repo.ID == id {
			if r.inDoubt {
				r.repo.OwnerID = 0
			}
			return r.repo, nil
		}
	}
	return faucet.Repository{}, faucet.ErrUnknownRepository
}

func (s *fakeStore) RepositoryByName(_ context.Context, fullName string) (faucet.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return faucet.Repository{}, s.repoErr
	}
	return s.repositoryByNameLocked(strings.ToLower(fullName))
}

func (s *fakeStore) repositoryByNameLocked(fullName string) (faucet.Repository, error) {
	type candidate struct {
		repo    faucet.Repository
		past    bool
		deleted bool
		at      time.Time
	}
	var found *candidate
	consider := func(c candidate) {
		switch {
		case found == nil:
		case c.past != found.past:
			if c.past {
				return
			}
		case !c.past && c.deleted != found.deleted:
			if c.deleted {
				return
			}
		case c.at.Before(found.at), c.at.Equal(found.at) && c.repo.ID <= found.repo.ID:
			return
		}
		found = &c
	}
	for _, r := range s.repos {
		owner := s.owners[r.repo.OwnerID]
		if !owner.quarantined && strings.EqualFold(s.currentNameLocked(r.repo), fullName) {
			consider(candidate{repo: r.repo, deleted: r.deleted, at: r.seenAt})
		}
		if strings.EqualFold(r.repo.FullName, fullName) {
			consider(candidate{repo: r.repo, past: true, deleted: r.deleted, at: r.seenAt})
		}
		for _, f := range s.formerNames {
			if f.id == r.repo.ID && f.name == fullName {
				consider(candidate{repo: r.repo, past: true, deleted: r.deleted, at: f.leftAt})
			}
		}
	}
	if found == nil || s.owners[found.repo.OwnerID].quarantined || s.currentNameLocked(found.repo) == "" {
		return faucet.Repository{}, faucet.ErrUnknownRepository
	}
	repo := found.repo
	repo.FullName, repo.OwnerLogin = s.currentNameLocked(repo), s.owners[repo.OwnerID].login
	if slices.ContainsFunc(s.repos, func(r fakeRepo) bool { return r.repo.ID == repo.ID && r.inDoubt }) {
		repo.OwnerID = 0
	}
	return repo, nil
}

func (s *fakeStore) RepositoryIDs(_ context.Context, names []string) (map[string]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return nil, s.repoErr
	}
	ids := map[string]int64{}
	for _, name := range names {
		if repo, err := s.repositoryByNameLocked(name); err == nil {
			ids[name] = repo.ID
		}
	}
	return ids, nil
}

func (s *fakeStore) RecordRepositoryDeleted(_ context.Context, id int64, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return s.repoErr
	}
	for i := range s.repos {
		s.repos[i].deleted = s.repos[i].deleted || s.repos[i].repo.ID == id
	}
	return nil
}

func (s *fakeStore) DeletedRepositories(_ context.Context, ids []int64) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return nil, s.repoErr
	}
	var deleted []int64
	for _, r := range s.repos {
		if r.deleted && slices.Contains(ids, r.repo.ID) {
			deleted = append(deleted, r.repo.ID)
		}
	}
	return deleted, nil
}

func (s *fakeStore) SubscriptionRepos(_ context.Context, key faucet.SubscriptionKeyHash) (faucet.NamedRepos, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	return maps.Clone(s.subRepos[key].repos), nil
}

func (s *fakeStore) DeleteUnusedSubscriptionRepos(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	var deleted int64
	for key, r := range s.subRepos {
		if r.usedAt.Before(before) {
			deleted += int64(len(r.repos))
			delete(s.subRepos, key)
		}
	}
	return deleted, nil
}

// recordSubReposLocked records the repositories of sub that have an ID.
func (s *fakeStore) recordSubReposLocked(sub faucet.Subscription, now time.Time) {
	held := maps.Clone(s.subRepos[sub.KeyHash].repos)
	if held == nil {
		held = faucet.NamedRepos{}
	}
	for name, id := range sub.Repos {
		if id > 0 {
			held[name] = id
		}
	}
	if len(held) == 0 {
		return
	}
	if s.subRepos == nil {
		s.subRepos = map[faucet.SubscriptionKeyHash]fakeSubRepos{}
	}
	s.subRepos[sub.KeyHash] = fakeSubRepos{principal: sub.Principal, repos: held, usedAt: now}
}

// forgetSubReposLocked forgets the repositories of principal's key.
func (s *fakeStore) forgetSubReposLocked(principal string, key faucet.SubscriptionKeyHash) {
	if s.subRepos[key].principal == principal {
		delete(s.subRepos, key)
	}
}

func (s *fakeStore) OwnerByLogin(_ context.Context, login string) (faucet.Owner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return faucet.Owner{}, s.repoErr
	}
	id, owner, ok := s.ownerLocked(login)
	if !ok {
		return faucet.Owner{}, faucet.ErrUnknownOwner
	}
	return faucet.Owner{ID: id, Login: owner.login}, nil
}

func (s *fakeStore) OwnerByID(_ context.Context, id int64) (faucet.Owner, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoErr != nil {
		return faucet.Owner{}, s.repoErr
	}
	o, ok := s.owners[id]
	switch {
	case !ok:
		return faucet.Owner{}, faucet.ErrUnknownOwner
	case o.quarantined:
		return faucet.Owner{ID: id, Login: o.login}, faucet.ErrQuarantinedOwner
	}
	return faucet.Owner{ID: id, Login: o.login}, nil
}

// currentNameLocked is the full name of repo under the login that its owner
// holds now, and "" when the owner holds none.
func (s *fakeStore) currentNameLocked(repo faucet.Repository) string {
	o, ok := s.owners[repo.OwnerID]
	if !ok {
		return ""
	}
	_, name, _ := strings.Cut(repo.FullName, "/")
	return o.login + "/" + name
}

// ownerLocked returns the account that holds login, which is at most one.
func (s *fakeStore) ownerLocked(login string) (int64, fakeRepoOwner, bool) {
	for id, o := range s.owners {
		if !o.quarantined && strings.EqualFold(o.login, login) {
			return id, o, true
		}
	}
	return 0, fakeRepoOwner{}, false
}

func (s *fakeStore) PollEvents(_ context.Context, q faucet.PollQuery) (faucet.PollPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return faucet.PollPage{}, s.err
	}
	if err := q.Validate(); err != nil {
		return faucet.PollPage{}, err
	}
	s.polls = append(s.polls, q)

	through := q.Through
	if through == 0 {
		through = math.MaxInt64
	}
	page := faucet.PollPage{Next: min(s.headLocked(q.Target), through), PurgedThrough: s.purgedThroughLocked(q.Target)}
	for _, e := range s.events {
		at := q.Target.PositionOf(e)
		if at > q.After && at <= through && matches(e, q.EventFilter) && len(page.Events) < int(q.Limit) {
			page.Events = append(page.Events, e)
		}
	}
	if len(page.Events) == int(q.Limit) {
		page.Next = q.Target.PositionOf(page.Events[len(page.Events)-1])
	}
	return page, nil
}

func (s *fakeStore) ScanEvents(_ context.Context, q faucet.ScanQuery) (faucet.ScanPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return faucet.ScanPage{}, s.err
	}
	if err := q.Validate(); err != nil {
		return faucet.ScanPage{}, err
	}
	s.scans = append(s.scans, q)

	through := q.Through
	if through == 0 {
		through = math.MaxInt64
	}
	var page faucet.ScanPage
	for _, e := range s.events {
		if e.ID > q.After && e.ID <= through && matches(e, q.EventFilter) && len(page.EventIDs) < int(q.Limit) {
			page.EventIDs = append(page.EventIDs, e.ID)
		}
	}
	page.Next = max(min(s.headIDLocked(), through), q.After)
	page.PurgedThrough = s.purgeMark
	if len(page.EventIDs) == int(q.Limit) {
		page.Next = page.EventIDs[len(page.EventIDs)-1]
	}
	return page, nil
}

func matches(e faucet.Event, f faucet.EventFilter) bool {
	switch {
	case f.Membership != (faucet.MembershipFilter{}):
		// The fake has no private observations. Payload fields cannot substitute.
		return false
	case !f.Target.CoversEvent(e):
		return false
	case !f.Repos.Match(e.RepoID, e.RepoName):
		return false
	case len(f.Types) > 0 && !slices.Contains(f.Types, e.Type):
		return false
	case f.HeadSHA != "" && e.HeadSHA != f.HeadSHA:
		return false
	case f.PR != 0 && !slices.Contains(e.PRs, f.PR):
		return false
	}
	return !slices.ContainsFunc(f.Fields, func(field faucet.FieldFilter) bool { return !passes(e, field) })
}

// fakeLine names the line of a target.
type fakeLine struct {
	kind faucet.TargetKind
	id   int64
}

func lineOf(t faucet.Target) fakeLine {
	return fakeLine{kind: t.Kind(), id: t.RepoID() + t.OwnerID() + t.SourceID()}
}

// linesOf returns the targets whose lines ev lies on.
func linesOf(ev faucet.Event) []faucet.Target {
	if ev.SourceID > 0 {
		return []faucet.Target{faucet.SourceTarget(ev.SourceID)}
	}
	lines := []faucet.Target{faucet.RepoTarget(ev.RepoID), faucet.AllTarget()}
	if ev.OwnerID > 0 {
		lines = append(lines, faucet.OwnerTarget(ev.OwnerID))
	}
	return lines
}

// purgedThroughLocked is the purge mark of t's line.
func (s *fakeStore) purgedThroughLocked(t faucet.Target) faucet.Position {
	return s.linePurges[lineOf(t)]
}

// positionThroughLocked is the position of t's line at event ID through, as
// faucet_line_position reads it: the newest position still stored at or below
// through, raised to the line's purge mark unless through is below the purge
// mark of the all target.
func (s *fakeStore) positionThroughLocked(t faucet.Target, through int64) faucet.Position {
	var p faucet.Position
	if through >= s.purgeMark {
		p = s.purgedThroughLocked(t)
	}
	for _, e := range s.events {
		if e.ID <= through && t.CoversEvent(e) {
			p = max(p, t.PositionOf(e))
		}
	}
	return p
}

// headLocked is the newest position of t's line, which a purge may have
// deleted.
func (s *fakeStore) headLocked(t faucet.Target) faucet.Position {
	return s.lineHeads[lineOf(t)]
}

// headIDLocked is the highest event ID, which a purge may have deleted.
func (s *fakeStore) headIDLocked() int64 {
	head := s.purgeMark
	for _, e := range s.events {
		head = max(head, e.ID)
	}
	return head
}

func passes(e faucet.Event, f faucet.FieldFilter) bool {
	if !slices.Contains(f.Types, e.Type) {
		return true
	}
	var data map[string]any
	decoder := json.NewDecoder(bytes.NewReader(e.Data))
	decoder.UseNumber()
	if decoder.Decode(&data) != nil {
		return false
	}
	switch v := data[f.Field].(type) {
	case string:
		if f.IgnoreCase {
			v = strings.ToLower(v)
		}
		return slices.Contains(f.Values, v)
	case json.Number:
		return slices.Contains(f.Values, v.String())
	case bool:
		return slices.Contains(f.Values, strconv.FormatBool(v))
	}
	return false
}

func (s *fakeStore) PositionAt(_ context.Context, target faucet.Target, t time.Time) (faucet.Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	s.cursorLookups = append(s.cursorLookups, t)
	p := s.purgedThroughLocked(target)
	for _, e := range s.events {
		if target.CoversEvent(e) && e.ReceivedAt.Before(t) {
			p = max(p, target.PositionOf(e))
		}
	}
	return p, nil
}

func (s *fakeStore) StartSubscription(_ context.Context, q faucet.StartQuery) (faucet.Start, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return faucet.Start{}, s.err
	}
	if err := q.Validate(); err != nil {
		return faucet.Start{}, err
	}
	target := q.Target
	floor := s.purgedThroughLocked(target)
	if !q.Since.IsZero() {
		for _, e := range s.events {
			if target.CoversEvent(e) && e.ReceivedAt.Before(q.Since) {
				floor = max(floor, target.PositionOf(e))
			}
		}
	}
	var start faucet.Start
	start.Position = floor
	if q.Cursor != nil {
		start.Position = max(*q.Cursor, floor)
		start.Truncated = *q.Cursor < floor
	}
	head := s.headLocked(target)
	start.Position = min(start.Position, head)
	start.After = s.headIDLocked()
	if start.Position < head {
		for _, e := range s.events {
			if target.CoversEvent(e) && target.PositionOf(e) > start.Position {
				start.After = max(e.ID-1, s.purgeMark)
				break
			}
		}
	}
	return start, nil
}

func (s *fakeStore) Purge(_ context.Context, before time.Time) (faucet.PurgeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return faucet.PurgeResult{}, s.err
	}
	var doomed int64
	for _, e := range s.events {
		if e.ReceivedAt.Before(before) {
			doomed = max(doomed, e.ID)
		}
	}
	s.advanceSubscriptionsThatLoseNothingLocked(doomed)
	var res faucet.PurgeResult
	kept := s.events[:0:0]
	for _, e := range s.events {
		if !e.ReceivedAt.Before(before) {
			kept = append(kept, e)
			continue
		}
		res.Deleted++
		s.purgeMark = max(s.purgeMark, e.ID)
		for _, t := range linesOf(e) {
			s.raiseLinePurgeLocked(t, e)
		}
	}
	s.events = kept
	res.PurgedThrough = s.purgeMark
	return res, nil
}

func (s *fakeStore) raiseLinePurgeLocked(t faucet.Target, e faucet.Event) {
	if s.linePurges == nil {
		s.linePurges = map[fakeLine]faucet.Position{}
	}
	s.linePurges[lineOf(t)] = max(s.linePurges[lineOf(t)], t.PositionOf(e))
}

// advanceSubscriptionsThatLoseNothingLocked moves a subscription that is not
// below the purge mark yet to the mark that the purge will set (doomed), unless
// an event that its target covers, of one of its types, above its position and
// still in the log, lies at or below that mark.
func (s *fakeStore) advanceSubscriptionsThatLoseNothingLocked(doomed int64) {
	for key, sub := range s.subs {
		pos := s.scanned[key]
		if pos < s.purgeMark || pos >= doomed {
			continue
		}
		if !slices.ContainsFunc(s.events, func(e faucet.Event) bool {
			return sub.Target.CoversEvent(e) && slices.Contains(sub.EventTypes, e.Type) && e.ID > pos && e.ID <= doomed
		}) {
			s.scanned[key] = doomed
		}
	}
}

func (s *fakeStore) UpsertSubscription(_ context.Context, sub faucet.Subscription, now time.Time, maxLive int) (faucet.Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upsertSubscriptionLocked(sub, now, maxLive, nil)
}

// upsertSubscriptionLocked runs check, when it is not nil, after the
// principal's limit passed and before the write.
func (s *fakeStore) upsertSubscriptionLocked(sub faucet.Subscription, now time.Time, maxLive int, check func() error) (faucet.Subscription, error) {
	if s.err != nil {
		return faucet.Subscription{}, s.err
	}
	if maxLive <= 0 {
		return faucet.Subscription{}, xerrors.Errorf("max live subscriptions must be positive, got %d", maxLive)
	}
	if err := sub.Validate(now); err != nil {
		return faucet.Subscription{}, err
	}
	if id := sub.Target.SourceID(); id > 0 && !s.mayReadSourceLocked(id, sub) {
		return faucet.Subscription{}, faucet.ErrNoSourceAccess
	}
	s.initSubscriptionsLocked()
	others := 0
	for key, row := range s.subs {
		switch {
		case row.Principal != sub.Principal:
		case !row.ExpiresAt.After(now):
			s.dropSubscriptionLocked(key)
		case key != sub.KeyHash:
			others++
		}
	}
	if others >= maxLive {
		return faucet.Subscription{}, faucet.ErrSubscriptionLimit
	}
	if check != nil {
		if err := check(); err != nil {
			return faucet.Subscription{}, err
		}
	}
	sub.CreatedAt, sub.UpdatedAt = now, now
	sub.Status = faucet.DeliveryStatus{}
	sub.PreviousSecretEnc, sub.PreviousSecretUntil = nil, time.Time{}
	grace := sub.RotationGrace
	sub.RotationGrace = 0
	if row, ok := s.subs[sub.KeyHash]; ok {
		sub.CreatedAt, sub.Cursor, sub.Position, sub.Status = row.CreatedAt, row.Cursor, row.Position, row.Status
		if sub.Target != row.Target {
			sub.Position = s.positionThroughLocked(sub.Target, row.Cursor)
		}
		switch {
		case bytes.Equal(row.SecretEnc, sub.SecretEnc):
			sub.PreviousSecretEnc, sub.PreviousSecretUntil = row.PreviousSecretEnc, row.PreviousSecretUntil
		case grace > 0:
			sub.PreviousSecretEnc, sub.PreviousSecretUntil = row.SecretEnc, now.Add(grace)
		}
	} else {
		s.scanned[sub.KeyHash] = sub.Cursor
	}
	s.recordSubReposLocked(sub, now)
	sub.Repos = nil
	s.subs[sub.KeyHash] = sub
	return sub, nil
}

func (s *fakeStore) DeleteSubscription(_ context.Context, principal string, key faucet.SubscriptionKeyHash) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return false, s.err
	}
	s.forgetSubReposLocked(principal, key)
	row, ok := s.subs[key]
	if !ok || row.Principal != principal {
		return false, nil
	}
	s.dropSubscriptionLocked(key)
	return true, nil
}

func (s *fakeStore) DeleteSubscriptionsOf(_ context.Context, principal string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	maps.DeleteFunc(s.subRepos, func(_ faucet.SubscriptionKeyHash, r fakeSubRepos) bool { return r.principal == principal })
	var n int64
	for key, row := range s.subs {
		if row.Principal == principal {
			s.dropSubscriptionLocked(key)
			n++
		}
	}
	return n, nil
}

func (s *fakeStore) DeleteLiveSubscription(_ context.Context, principal string, key faucet.SubscriptionKeyHash, now time.Time) (faucet.Subscription, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return faucet.Subscription{}, false, s.err
	}
	s.forgetSubReposLocked(principal, key)
	row, ok := s.subs[key]
	if !ok || row.Principal != principal || !row.ExpiresAt.After(now) {
		return faucet.Subscription{}, false, nil
	}
	s.dropSubscriptionLocked(key)
	return row, true, nil
}

func (s *fakeStore) DeleteExpiredSubscriptions(_ context.Context, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	var deleted int64
	for key, row := range s.subs {
		if !row.ExpiresAt.After(now) {
			s.dropSubscriptionLocked(key)
			deleted++
		}
	}
	return deleted, nil
}

func (s *fakeStore) ClearExpiredPreviousSecrets(_ context.Context, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	var cleared int64
	for key, row := range s.subs {
		if row.PreviousSecretEnc != nil && !row.PreviousSecretUntil.After(now) {
			row.PreviousSecretEnc, row.PreviousSecretUntil = nil, time.Time{}
			s.subs[key] = row
			cleared++
		}
	}
	return cleared, nil
}

func (s *fakeStore) subscriptions() []faucet.Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := slices.Collect(maps.Values(s.subs))
	slices.SortFunc(rows, func(a, b faucet.Subscription) int {
		return strings.Compare(a.CallbackURL+a.EventType+string(a.Arguments), b.CallbackURL+b.EventType+string(b.Arguments))
	})
	return rows
}

func (s *fakeStore) lookups() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.cursorLookups)
}

func (s *fakeStore) scanQueries() []faucet.ScanQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.scans)
}

func (s *fakeStore) pollQueries() []faucet.PollQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.polls)
}

func TestFakeStoreMatchesStoreContract(t *testing.T) {
	t.Parallel()

	storetest.Run(t, func(*testing.T) faucet.Store { return &fakeStore{} })
}
