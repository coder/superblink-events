package pgstore

import (
	"context"
	"database/sql"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore/database"
)

var _ faucet.SourceStore = (*Store)(nil)

// shareSource keeps the source and its readers as they are until the
// transaction of q ends, or returns faucet.ErrUnknownSource.
func shareSource(ctx context.Context, q *database.Queries, id int64) error {
	_, err := q.ShareSource(ctx, id)
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
		return faucet.ErrUnknownSource
	case err != nil:
		return xerrors.Errorf("lock the source for sharing: %w", err)
	}
	return nil
}

// checkSourceAccess checks again, in the transaction that writes a
// subscription, that the source exists and that a principal that is no
// service reads it. The subscribe checked both before it verified the
// callback, and an operator can have removed the source or denied the user
// since. A service's grants are checked at each renewal only, as those of the
// other targets are.
func checkSourceAccess(ctx context.Context, q *database.Queries, sub faucet.Subscription) error {
	sourceID := sub.Target.SourceID()
	err := shareSource(ctx, q, sourceID)
	switch {
	case xerrors.Is(err, faucet.ErrUnknownSource):
		return faucet.ErrNoSourceAccess
	case err != nil:
		return err
	case faucet.IsServiceLogin(sub.Principal):
		return nil
	}
	reads, err := q.SubscriberReadsSource(ctx, database.SubscriberReadsSourceParams{SourceID: sourceID, Arguments: string(sub.Arguments)})
	switch {
	case err != nil:
		return xerrors.Errorf("check the reader of the source: %w", err)
	case !reads:
		return faucet.ErrNoSourceAccess
	}
	return nil
}

func (s *Store) AddSource(ctx context.Context, name string, now time.Time) (_ faucet.Source, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := faucet.ValidateSourceName(name); err != nil {
		return faucet.Source{}, err
	}
	row, err := s.q.AddSource(ctx, database.AddSourceParams{Name: name, CreatedAt: now})
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
		return faucet.Source{}, faucet.ErrSourceExists
	case err != nil:
		return faucet.Source{}, xerrors.Errorf("add source: %w", err)
	}
	return faucet.Source(row), nil
}

func (s *Store) SourceByName(ctx context.Context, name string) (_ faucet.Source, err error) {
	defer func() { err = endedBy(ctx, err) }()
	// Postgres text holds no NUL byte, so such a name would be a store failure.
	if faucet.ValidateSourceName(name) != nil {
		return faucet.Source{}, faucet.ErrUnknownSource
	}
	row, err := s.q.SourceByName(ctx, name)
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
		return faucet.Source{}, faucet.ErrUnknownSource
	case err != nil:
		return faucet.Source{}, xerrors.Errorf("read source: %w", err)
	}
	return faucet.Source(row), nil
}

func (s *Store) Sources(ctx context.Context) (_ []faucet.Source, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.ListSources(ctx)
	if err != nil {
		return nil, xerrors.Errorf("list sources: %w", err)
	}
	sources := make([]faucet.Source, len(rows))
	for i, row := range rows {
		sources[i] = faucet.Source(row)
	}
	return sources, nil
}

// changeSource runs change in a transaction that holds the lock of the
// source, which every insert of its events and subscriptions shares. An insert
// waits for it with a connection of the pool, so change must be short.
func (s *Store) changeSource(ctx context.Context, id int64, change func(*database.Queries) error) error {
	return s.inTx(ctx, func(q *database.Queries) error {
		_, err := q.LockSource(ctx, id)
		switch {
		case xerrors.Is(err, sql.ErrNoRows):
			return faucet.ErrUnknownSource
		case err != nil:
			return xerrors.Errorf("lock source: %w", err)
		}
		return change(q)
	})
}

func (s *Store) inTx(ctx context.Context, run func(*database.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return xerrors.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(s.q.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return xerrors.Errorf("commit: %w", err)
	}
	return nil
}

// RemoveSource deletes the source in a short transaction of its own, and then
// its events, which can take long: an event or a subscribe that comes
// meanwhile finds no source and waits for nothing. When the source is gone,
// the call finishes a removal that failed between the two.
func (s *Store) RemoveSource(ctx context.Context, id int64) (removed faucet.RemovedSource, err error) {
	defer func() { err = endedBy(ctx, err) }()
	err = s.changeSource(ctx, id, func(q *database.Queries) (err error) {
		if removed.Subscriptions, err = q.DeleteSourceSubscriptions(ctx, id); err != nil {
			return xerrors.Errorf("delete the subscriptions of the source: %w", err)
		}
		if err := q.DeleteSource(ctx, id); err != nil {
			return xerrors.Errorf("delete source: %w", err)
		}
		return nil
	})
	gone := xerrors.Is(err, faucet.ErrUnknownSource)
	if err != nil && !gone {
		return faucet.RemovedSource{}, err
	}
	removed.Events, err = s.deleteSourceEvents(ctx, id)
	switch {
	case err != nil:
		removed.EventsLeft = true
		return removed, xerrors.Errorf("the source is gone, but events of it can be left; remove source %d again to delete them: %w", id, err)
	case gone && removed.Events == 0:
		return faucet.RemovedSource{}, faucet.ErrUnknownSource
	}
	return removed, nil
}

// deleteSourceEvents takes the lock of the purge mark first, as Purge does,
// because both delete events and mark the lines that lost them. It leaves the
// purge mark of the event IDs alone: only subscriptions of the source, which
// are gone, could have read what it deletes.
func (s *Store) deleteSourceEvents(ctx context.Context, id int64) (deleted int64, err error) {
	err = s.inTx(ctx, func(q *database.Queries) (err error) {
		if err := q.LockPurgeMark(ctx); err != nil {
			return xerrors.Errorf("lock purge mark: %w", err)
		}
		if deleted, err = q.DeleteSourceEvents(ctx, id); err != nil {
			return xerrors.Errorf("delete the events of the source: %w", err)
		}
		if err := q.DeleteSourceLine(ctx, id); err != nil {
			return xerrors.Errorf("delete the line of the source: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) AllowSourceReader(ctx context.Context, sourceID int64, r faucet.SourceReader) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := r.Validate(); err != nil {
		return xerrors.Errorf("validate reader: %w", err)
	}
	return s.changeSource(ctx, sourceID, func(q *database.Queries) error {
		if err := q.UpsertSourceReader(ctx, database.UpsertSourceReaderParams{SourceID: sourceID, UserID: r.UserID, Login: r.Login, AddedAt: r.AddedAt}); err != nil {
			return xerrors.Errorf("add reader: %w", err)
		}
		return nil
	})
}

func (s *Store) DenySourceReader(ctx context.Context, sourceID, userID int64) (denied bool, subscriptions int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	err = s.changeSource(ctx, sourceID, func(q *database.Queries) error {
		rows, err := q.DeleteSourceReader(ctx, database.DeleteSourceReaderParams{SourceID: sourceID, UserID: userID})
		if err != nil {
			return xerrors.Errorf("delete reader: %w", err)
		}
		denied = rows > 0
		subscriptions, err = q.DeleteSubscriptionsWithoutReader(ctx, database.DeleteSubscriptionsWithoutReaderParams{SourceID: sourceID, ServicePrefix: faucet.ServiceLogin("")})
		if err != nil {
			return xerrors.Errorf("delete the subscriptions of the reader: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, 0, err
	}
	return denied, subscriptions, nil
}

func (s *Store) SourceReaders(ctx context.Context, sourceID int64) (_ []faucet.SourceReader, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.ListSourceReaders(ctx, sourceID)
	if err != nil {
		return nil, xerrors.Errorf("list readers: %w", err)
	}
	readers := make([]faucet.SourceReader, len(rows))
	for i, row := range rows {
		readers[i] = faucet.SourceReader{UserID: row.UserID, Login: row.Login, AddedAt: row.AddedAt}
	}
	return readers, nil
}

func (s *Store) ReadsSource(ctx context.Context, sourceID, userID int64) (_ bool, err error) {
	defer func() { err = endedBy(ctx, err) }()
	reads, err := s.q.ReadsSource(ctx, database.ReadsSourceParams{SourceID: sourceID, UserID: userID})
	if err != nil {
		return false, xerrors.Errorf("read reader: %w", err)
	}
	return reads, nil
}

func (s *Store) SourcesOfReader(ctx context.Context, userID int64) (_ []faucet.Source, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.ListSourcesOfReader(ctx, userID)
	if err != nil {
		return nil, xerrors.Errorf("list the sources of a reader: %w", err)
	}
	sources := make([]faucet.Source, len(rows))
	for i, row := range rows {
		sources[i] = faucet.Source(row)
	}
	return sources, nil
}

func (s *Store) PublishSourceKey(ctx context.Context, publicKey []byte, now time.Time) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if len(publicKey) == 0 {
		return xerrors.New("the public key is empty")
	}
	if err := s.q.PublishSourceKey(ctx, database.PublishSourceKeyParams{PublicKey: publicKey, PublishedAt: now}); err != nil {
		return xerrors.Errorf("publish the key of source secrets: %w", err)
	}
	return nil
}

func (s *Store) SourceKeys(ctx context.Context) (_ []faucet.SourceKey, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.ListSourceKeys(ctx)
	if err != nil {
		return nil, xerrors.Errorf("list the keys of source secrets: %w", err)
	}
	keys := make([]faucet.SourceKey, len(rows))
	for i, row := range rows {
		keys[i] = faucet.SourceKey(row)
	}
	return keys, nil
}

func (s *Store) UseSourceKey(ctx context.Context, publicKey []byte) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.UseSourceKey(ctx, publicKey)
	switch {
	case err != nil:
		return xerrors.Errorf("use the key of source secrets: %w", err)
	case rows == 0:
		return faucet.ErrUnknownSourceKey
	}
	return nil
}

func (s *Store) SetSourceSecret(ctx context.Context, sourceID int64, sealed faucet.SealedSourceSecret, now time.Time, keep time.Duration) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := sealed.Validate(); err != nil {
		return err
	}
	return s.changeSource(ctx, sourceID, func(q *database.Queries) error {
		if keep <= 0 {
			if err := q.DeleteSourceSecrets(ctx, sourceID); err != nil {
				return xerrors.Errorf("delete the other secrets: %w", err)
			}
		} else {
			if err := q.DeleteEndedSourceSecrets(ctx, database.DeleteEndedSourceSecretsParams{SourceID: sourceID, Now: now}); err != nil {
				return xerrors.Errorf("delete the secrets that ended: %w", err)
			}
			if err := q.EndSourceSecret(ctx, database.EndSourceSecretParams{SourceID: sourceID, ExpiresAt: now.Add(keep)}); err != nil {
				return xerrors.Errorf("give the replaced secret its end: %w", err)
			}
		}
		if err := q.InsertSourceSecret(ctx, database.InsertSourceSecretParams{SourceID: sourceID, PublicKey: sealed.PublicKey, Sealed: sealed.Sealed, AddedAt: now}); err != nil {
			return xerrors.Errorf("insert secret: %w", err)
		}
		return nil
	})
}

func (s *Store) SourceSecrets(ctx context.Context, sourceID int64, now time.Time) (_ []faucet.SourceSecret, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.ListSourceSecrets(ctx, database.ListSourceSecretsParams{SourceID: sourceID, Now: now})
	if err != nil {
		return nil, xerrors.Errorf("list secrets: %w", err)
	}
	secrets := make([]faucet.SourceSecret, len(rows))
	for i, row := range rows {
		secrets[i] = faucet.SourceSecret{
			SealedSourceSecret: faucet.SealedSourceSecret{PublicKey: row.PublicKey, Sealed: row.Sealed},
			AddedAt:            row.AddedAt, ExpiresAt: row.ExpiresAt.Time,
		}
	}
	return secrets, nil
}

func (s *Store) PurgeSourceSecrets(ctx context.Context, now time.Time) (_ int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	deleted, err := s.q.PurgeSourceSecrets(ctx, now)
	if err != nil {
		return 0, xerrors.Errorf("purge the secrets of sources: %w", err)
	}
	return deleted, nil
}
