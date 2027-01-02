package pgstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore/database"
)

// RecordRepository implements faucet.Store. Nearly every delivery gives a
// repository the names that it has, so the first read, without a lock, ends
// the call for those.
func (s *Store) RecordRepository(ctx context.Context, repo faucet.Repository, seenAt time.Time) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := repo.Validate(); err != nil {
		return xerrors.Errorf("validate repository: %w", err)
	}
	held, err := s.q.GetRepository(ctx, repo.ID)
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
	case err != nil:
		return xerrors.Errorf("read repository: %w", err)
	case held.SeenAt.After(seenAt), repo == deliveredNames(held) && seenAt.Sub(held.SeenAt) < faucet.RepositorySeenInterval:
		return nil
	}
	late := !seenAt.After(faucet.RepositorySeenLate)
	if late && err == nil {
		return nil
	}
	inDoubt := false
	err = s.inTx(ctx, func(q *database.Queries) error {
		before, err := q.LockRepository(ctx, repo.ID)
		if err != nil && !xerrors.Is(err, sql.ErrNoRows) {
			return xerrors.Errorf("lock repository: %w", err)
		}
		if err == nil {
			if late || before.SeenAt.After(seenAt) {
				return nil
			}
			if inDoubt, err = changeOwner(ctx, q, before, repo, seenAt); err != nil || inDoubt {
				return err
			}
			if err := q.RecordFormerNames(ctx, database.RecordFormerNamesParams{
				RepoID: repo.ID, Names: []string{before.FullName, before.CurrentName}, Taken: repo.FullName, LeftAt: seenAt,
			}); err != nil {
				return xerrors.Errorf("record the former names of the repository: %w", err)
			}
		}
		if err := q.RecordRepository(ctx, database.RecordRepositoryParams{
			RepoID: repo.ID, OwnerID: repo.OwnerID, OwnerLogin: repo.OwnerLogin, FullName: repo.FullName, SeenAt: seenAt,
		}); err != nil {
			return xerrors.Errorf("record repository: %w", err)
		}
		return nil
	})
	if err == nil && inDoubt {
		return faucet.ErrOwnerInDoubt
	}
	return err
}

// changeOwner records that held loses its owner to the one that repo names. It
// reports whether that leaves the owner in doubt, which it then records: repo
// names an owner that the repository left before, or the owner was in doubt
// already.
func changeOwner(ctx context.Context, q *database.Queries, held database.LockRepositoryRow, repo faucet.Repository, seenAt time.Time) (inDoubt bool, err error) {
	if held.OwnerID == repo.OwnerID {
		return false, nil
	}
	former, err := q.IsFormerOwner(ctx, database.IsFormerOwnerParams{RepoID: repo.ID, OwnerID: repo.OwnerID})
	if err != nil {
		return false, xerrors.Errorf("read the former owners of the repository: %w", err)
	}
	if err := q.RecordFormerOwner(ctx, database.RecordFormerOwnerParams{RepoID: repo.ID, OwnerID: held.OwnerID, LeftAt: seenAt}); err != nil {
		return false, xerrors.Errorf("record the former owner of the repository: %w", err)
	}
	if !former && !held.OwnerInDoubt {
		return false, nil
	}
	if err := q.DoubtOwner(ctx, database.DoubtOwnerParams{RepoID: repo.ID, At: seenAt}); err != nil {
		return false, xerrors.Errorf("record that the owner of the repository is in doubt: %w", err)
	}
	return true, nil
}

// deliveredNames returns what a delivery gave the repository of row.
func deliveredNames(row database.GetRepositoryRow) faucet.Repository {
	return faucet.Repository{ID: row.RepoID, OwnerID: row.OwnerID, OwnerLogin: row.OwnerLogin, FullName: row.FullName}
}

// lockName takes the lock of key for the transaction, waiting at most wait
// when wait is positive, and returns faucet.ErrNameBusy when another
// transaction holds it for longer.
func lockName(ctx context.Context, tx *sql.Tx, q *database.Queries, key string, wait time.Duration) error {
	if wait <= 0 {
		return q.LockName(ctx, key)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", max(wait.Milliseconds(), 1))); err != nil {
		return xerrors.Errorf("set the lock timeout: %w", err)
	}
	var pqErr *pq.Error
	switch err := q.LockName(ctx, key); {
	case xerrors.As(err, &pqErr) && pqErr.Code == lockNotAvailable:
		return faucet.ErrNameBusy
	case err != nil:
		return err
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout TO DEFAULT"); err != nil {
		return xerrors.Errorf("reset the lock timeout: %w", err)
	}
	return nil
}

// lockNotAvailable is Postgres's lock_not_available, which a lock wait past
// lock_timeout ends with.
const lockNotAvailable = "55P03"

func ownerLock(id int64) string { return fmt.Sprintf("faucet_owners:%d", id) }

// RecordOwner implements faucet.Store. Another account that held the login
// gives it up first, in the same transaction, so the unique login of
// faucet_owners never refuses the write.
func (s *Store) RecordOwner(ctx context.Context, owner faucet.Owner) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := owner.Validate(); err != nil {
		return xerrors.Errorf("validate owner: %w", err)
	}
	return s.inOwnerLock(ctx, owner.ID, 0, func(q *database.Queries) error { return recordOwner(ctx, q, owner) })
}

// ConfirmOwner implements faucet.Store. The lock of the account holds one
// connection while lookup.Ask runs.
func (s *Store) ConfirmOwner(ctx context.Context, owner faucet.Owner, lookup faucet.Lookup[faucet.Owner]) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := owner.Validate(); err != nil {
		return xerrors.Errorf("validate owner: %w", err)
	}
	return s.inOwnerLock(ctx, owner.ID, max(lookup.Wait, time.Millisecond), func(q *database.Queries) error {
		if held, err := q.GetOwnerByID(ctx, owner.ID); err == nil && !held.Quarantined && held.Login == owner.Login {
			return nil
		}
		if current, err := lookup.Ask(); err == nil && current.ID == owner.ID && current.Validate() == nil {
			return recordOwner(ctx, q, current)
		}
		if err := q.QuarantineOwner(ctx, database.QuarantineOwnerParams{OwnerID: owner.ID, Login: owner.Login}); err != nil {
			return xerrors.Errorf("quarantine owner: %w", err)
		}
		return nil
	})
}

// inOwnerLock runs fn in a transaction that holds the lock of the account,
// waiting for the lock as lockName does.
func (s *Store) inOwnerLock(ctx context.Context, id int64, wait time.Duration, fn func(*database.Queries) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return xerrors.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	if err := lockName(ctx, tx, q, ownerLock(id), wait); err != nil {
		return xerrors.Errorf("lock owner: %w", err)
	}
	if err := fn(q); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return xerrors.Errorf("commit: %w", err)
	}
	return nil
}

// recordOwner takes the lock of the account, which the caller may hold
// already, since the lock is the transaction's.
func recordOwner(ctx context.Context, q *database.Queries, owner faucet.Owner) error {
	if err := q.LockName(ctx, ownerLock(owner.ID)); err != nil {
		return xerrors.Errorf("lock owner: %w", err)
	}
	if err := q.ReleaseOwnerLogin(ctx, database.ReleaseOwnerLoginParams{Login: owner.Login, OwnerID: owner.ID}); err != nil {
		return xerrors.Errorf("release the login of other owners: %w", err)
	}
	if err := q.RecordOwner(ctx, database.RecordOwnerParams{OwnerID: owner.ID, Login: owner.Login}); err != nil {
		return xerrors.Errorf("record owner: %w", err)
	}
	return nil
}

// AddOwner implements faucet.Store.
func (s *Store) AddOwner(ctx context.Context, owner faucet.Owner) (_ bool, err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := owner.Validate(); err != nil {
		return false, xerrors.Errorf("validate owner: %w", err)
	}
	added, err := s.q.AddOwner(ctx, database.AddOwnerParams{OwnerID: owner.ID, Login: owner.Login})
	if err != nil {
		return false, xerrors.Errorf("add owner: %w", err)
	}
	return added == 1, nil
}

// RepositoryByID implements faucet.Store.
func (s *Store) RepositoryByID(ctx context.Context, id int64) (_ faucet.Repository, err error) {
	defer func() { err = endedBy(ctx, err) }()
	row, err := s.q.GetRepository(ctx, id)
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
		return faucet.Repository{}, faucet.ErrUnknownRepository
	case err != nil:
		return faucet.Repository{}, xerrors.Errorf("read repository: %w", err)
	}
	repo := deliveredNames(row)
	if row.OwnerInDoubt {
		repo.OwnerID = 0
	}
	return repo, nil
}

// RepositoryByName implements faucet.Store.
func (s *Store) RepositoryByName(ctx context.Context, fullName string) (_ faucet.Repository, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.GetRepositoriesByName(ctx, []string{strings.ToLower(fullName)})
	switch {
	case err != nil:
		return faucet.Repository{}, xerrors.Errorf("read repository: %w", err)
	case len(rows) == 0:
		return faucet.Repository{}, faucet.ErrUnknownRepository
	}
	repo := faucet.Repository{ID: rows[0].RepoID, OwnerID: rows[0].OwnerID, OwnerLogin: rows[0].OwnerLogin, FullName: rows[0].FullName}
	if rows[0].OwnerInDoubt {
		repo.OwnerID = 0
	}
	return repo, nil
}

// RepositoryIDs implements faucet.Store.
func (s *Store) RepositoryIDs(ctx context.Context, names []string) (_ map[string]int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.GetRepositoriesByName(ctx, nonNil(names))
	if err != nil {
		return nil, xerrors.Errorf("read repositories: %w", err)
	}
	ids := make(map[string]int64, len(rows))
	for _, row := range rows {
		ids[row.Name] = row.RepoID
	}
	return ids, nil
}

// RecordRepositoryDeleted implements faucet.Store.
func (s *Store) RecordRepositoryDeleted(ctx context.Context, id int64, at time.Time) (err error) {
	defer func() { err = endedBy(ctx, err) }()
	if err := s.q.RecordRepositoryDeleted(ctx, database.RecordRepositoryDeletedParams{RepoID: id, At: at}); err != nil {
		return xerrors.Errorf("record the deletion of the repository: %w", err)
	}
	return nil
}

// DeletedRepositories implements faucet.Store.
func (s *Store) DeletedRepositories(ctx context.Context, ids []int64) (_ []int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	deleted, err := s.q.DeletedRepositories(ctx, ids)
	if err != nil {
		return nil, xerrors.Errorf("read the deleted repositories: %w", err)
	}
	return deleted, nil
}

// SubscriptionRepos implements faucet.Store.
func (s *Store) SubscriptionRepos(ctx context.Context, key faucet.SubscriptionKeyHash) (_ faucet.NamedRepos, err error) {
	defer func() { err = endedBy(ctx, err) }()
	rows, err := s.q.SubscriptionRepos(ctx, key[:])
	if err != nil {
		return nil, xerrors.Errorf("read the repositories of the subscription: %w", err)
	}
	repos := make(faucet.NamedRepos, len(rows))
	for _, row := range rows {
		repos[row.Name] = row.RepoID
	}
	return repos, nil
}

// DeleteUnusedSubscriptionRepos implements faucet.Store.
func (s *Store) DeleteUnusedSubscriptionRepos(ctx context.Context, before time.Time) (_ int64, err error) {
	defer func() { err = endedBy(ctx, err) }()
	deleted, err := s.q.DeleteUnusedSubscriptionRepos(ctx, before)
	if err != nil {
		return 0, xerrors.Errorf("delete the repositories of old subscriptions: %w", err)
	}
	return deleted, nil
}

// repoLists returns the names of repos in order, and at the same places their
// IDs, 0 for a name without one.
func repoLists(repos faucet.NamedRepos) (names []string, ids []int64) {
	names = nonNil(repos.Names())
	ids = make([]int64, len(names))
	for i, name := range names {
		ids[i] = repos[name]
	}
	return names, ids
}

// OwnerByLogin implements faucet.Store.
func (s *Store) OwnerByLogin(ctx context.Context, login string) (_ faucet.Owner, err error) {
	defer func() { err = endedBy(ctx, err) }()
	row, err := s.q.GetOwnerByLogin(ctx, login)
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
		return faucet.Owner{}, faucet.ErrUnknownOwner
	case err != nil:
		return faucet.Owner{}, xerrors.Errorf("read owner: %w", err)
	}
	return faucet.Owner{ID: row.OwnerID, Login: row.Login}, nil
}

// OwnerByID implements faucet.Store.
func (s *Store) OwnerByID(ctx context.Context, id int64) (_ faucet.Owner, err error) {
	defer func() { err = endedBy(ctx, err) }()
	row, err := s.q.GetOwnerByID(ctx, id)
	switch {
	case xerrors.Is(err, sql.ErrNoRows):
		return faucet.Owner{}, faucet.ErrUnknownOwner
	case err != nil:
		return faucet.Owner{}, xerrors.Errorf("read owner: %w", err)
	case row.Quarantined:
		return faucet.Owner{ID: row.OwnerID, Login: row.Login}, faucet.ErrQuarantinedOwner
	}
	return faucet.Owner{ID: row.OwnerID, Login: row.Login}, nil
}
