package faucet_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/storetest"
)

type fakeSource struct {
	source  faucet.Source
	readers map[int64]faucet.SourceReader
	secrets []faucet.SourceSecret
}

// Login does nothing: the fake finds a reader by the connection, whose ID
// names the user.
func (*fakeStore) Login(context.Context, int64, string) error { return nil }

// mayReadSourceLocked reports whether the source exists and sub is a
// service's or of the connection of one of its readers.
func (s *fakeStore) mayReadSourceLocked(id int64, sub faucet.Subscription) bool {
	src := s.sources[id]
	if src == nil {
		return false
	}
	var arguments struct {
		ConnectionID string `json:"connection_id"`
	}
	if err := json.Unmarshal(sub.Arguments, &arguments); err != nil {
		return false
	}
	return faucet.IsServiceLogin(sub.Principal) || src.readBy(arguments.ConnectionID)
}

func (s *fakeSource) readBy(connectionID string) bool {
	for userID := range s.readers {
		if connectionID == fmt.Sprintf("github:%d", userID) {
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
// subscriber may not read it.
func (s *fakeStore) dropSourceSubscriptionsLocked(id int64) int64 {
	var dropped int64
	for key, sub := range s.subs {
		if sub.Target.SourceID() == id && !s.mayReadSourceLocked(id, sub) {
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

func (s *fakeStore) SourcesOfReader(ctx context.Context, userID int64) ([]faucet.Source, error) {
	sources, err := s.Sources(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(sources, func(src faucet.Source) bool {
		_, reads := s.sources[src.ID].readers[userID]
		return !reads
	}), err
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

func (s *fakeStore) PublishSourceKey(_ context.Context, publicKey []byte, now time.Time) error {
	if len(publicKey) == 0 {
		return xerrors.New("the public key is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sourceKeyLocked(publicKey) < 0 {
		s.sourceKeys = slices.Insert(s.sourceKeys, 0, faucet.SourceKey{PublicKey: slices.Clone(publicKey), PublishedAt: now})
	}
	return nil
}

func (s *fakeStore) sourceKeyLocked(publicKey []byte) int {
	return slices.IndexFunc(s.sourceKeys, func(k faucet.SourceKey) bool { return bytes.Equal(k.PublicKey, publicKey) })
}

func (s *fakeStore) SourceKeys(context.Context) ([]faucet.SourceKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sourceKeys), nil
}

func (s *fakeStore) UseSourceKey(_ context.Context, publicKey []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.sourceKeyLocked(publicKey)
	if i < 0 {
		return faucet.ErrUnknownSourceKey
	}
	key := s.sourceKeys[i]
	s.sourceKeys = slices.Insert(slices.Delete(s.sourceKeys, i, i+1), 0, key)
	return nil
}

func (s *fakeStore) SetSourceSecret(_ context.Context, sourceID int64, sealed faucet.SealedSourceSecret, now time.Time, keep time.Duration) error {
	if err := sealed.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.sources[sourceID]
	if src == nil {
		return faucet.ErrUnknownSource
	}
	secrets := []faucet.SourceSecret{{SealedSourceSecret: sealed, AddedAt: now}}
	for _, old := range src.secrets {
		if old.ExpiresAt.IsZero() {
			old.ExpiresAt = now.Add(keep)
		}
		if keep > 0 && old.ExpiresAt.After(now) {
			secrets = append(secrets, old)
		}
	}
	src.secrets = secrets
	return nil
}

func (s *fakeStore) SourceSecrets(_ context.Context, sourceID int64, now time.Time) ([]faucet.SourceSecret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	secrets := []faucet.SourceSecret{}
	if src := s.sources[sourceID]; src != nil {
		for _, secret := range src.secrets {
			if secret.ExpiresAt.IsZero() || secret.ExpiresAt.After(now) {
				secrets = append(secrets, secret)
			}
		}
	}
	return secrets, nil
}

func (s *fakeStore) PurgeSourceSecrets(_ context.Context, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deleted int64
	for _, src := range s.sources {
		src.secrets = slices.DeleteFunc(src.secrets, func(secret faucet.SourceSecret) bool {
			ended := !secret.ExpiresAt.IsZero() && !secret.ExpiresAt.After(now)
			if ended {
				deleted++
			}
			return ended
		})
	}
	return deleted, nil
}

func TestFakeStoreMeetsTheSourceContract(t *testing.T) {
	t.Parallel()
	storetest.RunSources(t, func(*testing.T) storetest.SourceStore { return &fakeStore{} })
}
