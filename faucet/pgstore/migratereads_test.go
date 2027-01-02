package pgstore_test

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/internal/pgtest"
)

// lastUnmeasuredMigration is the newest migration from before the rule of
// TestAMigrationReadsTheEventsAFixedNumberOfTimes. Production has run it.
const lastUnmeasuredMigration = "000028"

// eventsOfMovedRepositories fills the log of a schema at migration 28.
// Repository 1 has most events. Repository 2 had two names before, repository 3
// had owner 200 before, and the row of repository 4 lags its transfer to owner
// 300. The events of 2 to 4 are the oldest, so a search for the newest event of
// one of them from the end of the log passes all of repository 1.
const eventsOfMovedRepositories = `
INSERT INTO faucet_repos (repo_id, owner_id, owner_login, full_name, seen_at)
SELECT g, 100, 'acme', 'acme/Repo-' || g, now() FROM generate_series(1, 4) g;

INSERT INTO faucet_events (id, delivery_id, type, repo_id, prs, head_sha, data, received_at, owner_id, repo_name, repo_seq, owner_seq)
SELECT i, 'd' || i, 'ci.runs', repo, '{}', '', '{}', '2027-01-01T00:00:00Z'::timestamptz + i * interval '1 second', owner,
  CASE WHEN repo = 2 AND i <= 300 THEN 'acme/Old' WHEN repo = 2 AND i <= 600 THEN 'acme/Mid' ELSE 'acme/Repo-' || repo END,
  row_number() OVER (PARTITION BY repo ORDER BY i), row_number() OVER (PARTITION BY owner ORDER BY i)
FROM (
  SELECT i, repo, CASE WHEN repo = 3 AND i <= 600 THEN 200 WHEN repo = 4 AND i > 600 THEN 300 ELSE 100 END AS owner
  FROM (SELECT i, CASE WHEN i <= 900 THEN 2 + i % 3 ELSE 1 END AS repo FROM generate_series(1, 4000) i) a
) b;

ANALYZE;
`

// TestAMigrationReadsTheEventsAFixedNumberOfTimes: the server migrates while it
// starts, and Vercel stops a server that does not listen within 30 seconds,
// which leaves the schema dirty and every later start refused. The log has
// millions of rows, so a migration that reads it once for each row, or for each
// repository, does not end in time. This counts the rows read and not the time,
// which a small log and a fast machine hide.
func TestAMigrationReadsTheEventsAFixedNumberOfTimes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	entries, err := os.ReadDir("migrations")
	require.NoError(t, err)
	var ups []string
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".up.sql"); ok && name[:len(lastUnmeasuredMigration)] > lastUnmeasuredMigration {
			ups = append(ups, name)
		}
	}
	require.NotEmpty(t, ups)
	slices.Sort(ups)
	for _, name := range slices.Backward(ups) {
		runMigrationFile(t, db, name+".down.sql")
	}
	_, err = db.ExecContext(ctx, eventsOfMovedRepositories)
	require.NoError(t, err)
	var events int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM faucet_events`).Scan(&events))

	for _, name := range ups {
		file, err := os.ReadFile("migrations/" + name + ".up.sql")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		// The counters can still hold what this connection did before.
		before := eventRowsRead(t, tx)
		_, err = tx.ExecContext(ctx, string(file))
		require.NoError(t, err)
		read := eventRowsRead(t, tx) - before
		require.NoError(t, tx.Commit())
		t.Logf("migration %s reads %d rows of a log of %d, after %d", name, read, events, before)
		require.LessOrEqual(t, read, 2*events, "migration %s reads %d rows of a log of %d: gather what it needs in one pass", name, read, events)
	}

	// What migration 29 takes from the log.
	var names, owners []string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(array_agg(repo_id || ' ' || full_name || ' ' || extract(epoch FROM left_at - '2027-01-01T00:00:00Z')::int ORDER BY repo_id, left_at), '{}') FROM faucet_repo_former_names`).Scan(pq.Array(&names)))
	require.Equal(t, []string{"2 acme/old 300", "2 acme/mid 600"}, names, "the names before the stored one, each with the time of its last event")
	require.NoError(t, db.QueryRowContext(ctx, `SELECT COALESCE(array_agg(repo_id || ' ' || owner_id ORDER BY repo_id, owner_id), '{}') FROM faucet_repo_former_owners`).Scan(pq.Array(&owners)))
	require.Equal(t, []string{"3 200"}, owners, "the owner of the newest event is no former owner, and neither is the stored one")
}

// eventRowsRead returns how many rows of faucet_events the connection of tx
// read, in scans of the table and through its indexes.
func eventRowsRead(t *testing.T, tx *sql.Tx) int64 {
	t.Helper()
	var read int64
	require.NoError(t, tx.QueryRowContext(context.Background(), `SELECT COALESCE(seq_tup_read, 0) + COALESCE(idx_tup_fetch, 0)
FROM pg_stat_xact_user_tables WHERE relname = 'faucet_events'`).Scan(&read))
	return read
}
