package faucet_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/storetest"
)

type fakeSource struct {
	source  faucet.Source
	readers map[int64]faucet.SourceReader
}

// Login records the login that a user's browser login gave.
func (s *fakeStore) Login(_ context.Context, userID int64, login string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logins == nil {
		s.logins = map[int64]string{}
	}
	s.logins[userID] = login
	return nil
}

// mayReadSourceLocked reports whether the source exists and principal is a
// service or the login of one of its readers.
func (s *fakeStore) mayReadSourceLocked(id int64, principal string) bool {
	src := s.sources[id]
	if src == nil {
		return false
	}
	if faucet.IsServiceLogin(principal) {
		return true
	}
	for userID := range src.readers {
		if s.logins[userID] == principal {
			return true
		}
	}
	return false
}

func (s *fakeStore) AddSource(_ context.Context, name string, now time.Time) (faucet.Source, error) {
	if err := faucet.ValidateSourceName(name); err != nil {
		return faucet.Source{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, src := range s.sources {
		if src.source.Name == name {
			return faucet.Source{}, faucet.ErrSourceExists
		}
	}
	if s.sources == nil {
		s.sources = map[int64]*fakeSource{}
	}
	s.lastSourceID++
	src := faucet.Source{ID: s.lastSourceID, Name: name, CreatedAt: now}
	s.sources[src.ID] = &fakeSource{source: src, readers: map[int64]faucet.SourceReader{}}
	return src, nil
}

func (s *fakeStore) SourceByName(_ context.Context, name string) (faucet.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, src := range s.sources {
		if src.source.Name == name {
			return src.source, nil
		}
	}
	return faucet.Source{}, faucet.ErrUnknownSource
}

func (s *fakeStore) Sources(context.Context) ([]faucet.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sources := []faucet.Source{}
	for _, src := range s.sources {
		sources = append(sources, src.source)
	}
	slices.SortFunc(sources, func(a, b faucet.Source) int { return strings.Compare(a.Name, b.Name) })
	return sources, nil
}

func (s *fakeStore) RemoveSource(_ context.Context, id int64) (faucet.RemovedSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sources[id] == nil {
		return faucet.RemovedSource{}, faucet.ErrUnknownSource
	}
	delete(s.sources, id)
	var removed faucet.RemovedSource
	s.events = slices.DeleteFunc(s.events, func(e faucet.Event) bool {
		if e.SourceID != id {
			return false
		}
		removed.Events++
		return true
	})
	removed.Subscriptions = s.dropSourceSubscriptionsLocked(id)
	return removed, nil
}

// dropSourceSubscriptionsLocked deletes the subscriptions of the source whose
// principal may not read it.
func (s *fakeStore) dropSourceSubscriptionsLocked(id int64) int64 {
	var dropped int64
	for key, sub := range s.subs {
		if sub.Target.SourceID() == id && !s.mayReadSourceLocked(id, sub.Principal) {
			s.dropSubscriptionLocked(key)
			dropped++
		}
	}
	return dropped
}

func (s *fakeStore) AllowSourceReader(_ context.Context, sourceID int64, r faucet.SourceReader) error {
	if err := r.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[sourceID]
	if src == nil {
		return faucet.ErrUnknownSource
	}
	if held, ok := src.readers[r.UserID]; ok {
		r.AddedAt = held.AddedAt
	}
	src.readers[r.UserID] = r
	return nil
}

func (s *fakeStore) DenySourceReader(_ context.Context, sourceID, userID int64) (bool, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[sourceID]
	if src == nil {
		return false, 0, faucet.ErrUnknownSource
	}
	_, denied := src.readers[userID]
	delete(src.readers, userID)
	return denied, s.dropSourceSubscriptionsLocked(sourceID), nil
}

func (s *fakeStore) SourceReaders(_ context.Context, sourceID int64) ([]faucet.SourceReader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	readers := []faucet.SourceReader{}
	if src := s.sources[sourceID]; src != nil {
		for _, r := range src.readers {
			readers = append(readers, r)
		}
	}
	slices.SortFunc(readers, func(a, b faucet.SourceReader) int { return int(a.UserID - b.UserID) })
	return readers, nil
}

func (s *fakeStore) ReadsSource(_ context.Context, sourceID, userID int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[sourceID]
	if src == nil {
		return false, nil
	}
	_, reads := src.readers[userID]
	return reads, nil
}

func TestFakeStoreMeetsTheSourceContract(t *testing.T) {
	t.Parallel()
	storetest.RunSources(t, func(*testing.T) storetest.SourceStore { return &fakeStore{} })
}
