package pgstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/pgstore"
	"github.com/coder/superblink-events/internal/pgtest"
)

// The repo names migration runs on a database whose rows still hold names from
// before a rename that the build before it missed. The names of the events
// find the repository, a live subscription keeps the repository that it
// matches, and the next delivery corrects the row.
func TestTheRepoNamesMigrationKeepsWhatSubscriptionsMean(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, pgtest.URL(t))
	store := pgstore.New(db)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	runMigrationFile(t, db, "000029_repo_names.down.sql")

	_, err := db.ExecContext(ctx, `INSERT INTO faucet_owners (owner_id, login) VALUES (7, 'coder');
INSERT INTO faucet_repos (repo_id, owner_id, owner_login, full_name, seen_at, quarantined_at) VALUES
  (1, 7, 'coder', 'coder/coord', '2026-12-01', NULL), (2, 7, 'coder', 'coder/held', '2026-12-01', '2026-12-02'),
  (3, 7, 'coder', 'coder/gone', '2026-12-01', NULL);
INSERT INTO faucet_events (source, delivery_id, type, repo_id, owner_id, repo_name, data) VALUES
  ('github', 'a', 'ci.run_completed', 1, 7, 'coder/coord', '{}'),
  ('github', 'b', 'ci.run_completed', 1, 7, 'coder/Board', '{}'),
  ('github', 'c', 'ci.run_completed', 1, 7, 'coder/Board', '{}'),
  ('github', 'd', 'ci.run_completed', 3, 6, 'first/gone', '{}'),
  ('github', 'e', 'ci.run_completed', 3, 7, 'coder/gone', '{}'),
  ('github', 'f', 'ci.run_completed', 3, 8, 'acme/gone', '{}')`)
	require.NoError(t, err)
	arguments := json.RawMessage(`{"repo":"Coder/Coord"}`)
	const callbackURL = "https://hooks.example.test/hook"
	key := faucet.NewSubscriptionKeyHash("svc:board", callbackURL, "ci.run_completed", arguments)
	_, err = db.ExecContext(ctx, `INSERT INTO faucet_subscriptions
  (key_hash, principal, callback_url, event_type, event_types, arguments, target_kind, repo_id, owner_id, secret_enc, cursor, scanned_through, expires_at, created_at, updated_at)
VALUES ($1, 'svc:board', $2, 'ci.run_completed', '{ci.run_completed}', $3, 'repo', 1, 0, 'sealed', 0, 0, $4, $5, $5)`,
		key[:], callbackURL, []byte(arguments), now.Add(time.Hour), now)
	require.NoError(t, err)

	runMigrationFile(t, db, "000029_repo_names.up.sql")
	bound, err := store.SubscriptionRepos(ctx, key)
	require.NoError(t, err)
	require.Equal(t, faucet.NamedRepos{"coder/coord": 1}, bound)
	ids, err := store.RepositoryIDs(ctx, []string{"coder/board", "coder/coord", "coder/held"})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"coder/board": 1, "coder/coord": 1, "coder/held": 2}, ids, "a quarantine of the build before holds no name back")

	// The row of repository 3 lags its transfer to account 8, which its next
	// delivery gives it. The owners from before raise a doubt, which an operator
	// settles with the statement of docs/security.md.
	atAcme := faucet.Repository{ID: 3, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/gone"}
	require.NoError(t, store.RecordRepository(ctx, atAcme, now))
	got, err := store.RepositoryByID(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, atAcme, got)
	require.ErrorIs(t, store.RecordRepository(ctx, faucet.Repository{ID: 3, OwnerID: 6, OwnerLogin: "first", FullName: "first/gone"}, now), faucet.ErrOwnerInDoubt)
	_, err = db.ExecContext(ctx, `UPDATE faucet_repos SET owner_id = 6, quarantined_at = NULL WHERE repo_id = 3`)
	require.NoError(t, err)
	back := faucet.Repository{ID: 3, OwnerID: 6, OwnerLogin: "first", FullName: "first/gone"}
	require.NoError(t, store.RecordRepository(ctx, back, now))
	got, err = store.RepositoryByID(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, back, got)
	require.ErrorIs(t, store.RecordRepository(ctx, atAcme, now), faucet.ErrOwnerInDoubt, "the other owner raises it again")

	// Repository 2 was quarantined by the build before, and stays so.
	held, err := store.RepositoryByID(ctx, 2)
	require.NoError(t, err)
	require.Zero(t, held.OwnerID)

	require.NoError(t, store.RecordRepository(ctx, faucet.Repository{ID: 1, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/Board"}, now))
	repo, err := store.RepositoryByName(ctx, "coder/coord")
	require.NoError(t, err)
	require.Equal(t, "coder/Board", repo.FullName)
}

// The down of the repo grant IDs migration gives the build before the names
// that it reads.
func TestTheRepoGrantIDsMigrationGoesDownToNames(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, pgtest.URL(t))
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `INSERT INTO faucet_service_clients (client_id, resource, grants, scopes, created_at)
VALUES ('ci', 'https://faucet.example.com/github/mcp', '{repo:coder/board#42,org:coder#7,repo:coder/later,all}', '{events:read}', now())`)
	require.NoError(t, err)
	identities := func(grants ...string) (got []string) {
		t.Helper()
		require.NoError(t, db.QueryRowContext(ctx, `SELECT faucet_grant_identities($1)`, pq.Array(grants)).Scan(pq.Array(&got)))
		return got
	}
	require.Equal(t, identities("repo:coder/coord#42"), identities("repo:coder/board#42"), "a new name of the repository takes no access away")
	require.NotEqual(t, identities("repo:coder/board#43"), identities("repo:coder/board#42"))

	runMigrationFile(t, db, "000031_repo_grant_ids.down.sql")
	var grants []string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT grants FROM faucet_service_clients`).Scan(pq.Array(&grants)))
	require.Equal(t, []string{"repo:coder/board", "org:coder#7", "repo:coder/later", "all"}, grants)
	runMigrationFile(t, db, "000031_repo_grant_ids.up.sql")
}
