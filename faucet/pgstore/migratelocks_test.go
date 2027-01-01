package pgstore_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/internal/pgtest"
)

// lastUncheckedMigration is the newest migration from before the rule of
// TestAMigrationLocksOneExistingTableAtMost. Production has run it.
const lastUncheckedMigration = "000024"

// TestAMigrationLocksOneExistingTableAtMost: each file runs as one
// transaction next to instances that serve, whose statements lock the tables in
// more than one order: ClaimDelivery takes faucet_subscriptions before
// faucet_events, and ScanTargets the other way around. So a migration that
// waits for one table while it holds another can deadlock in either order.
// Postgres may abort the migration then, which leaves the schema dirty, and no
// instance starts until an operator repairs it. A migration that needs two
// tables is two migrations.
func TestAMigrationLocksOneExistingTableAtMost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newDatabase(t, pgtest.URL(t))
	entries, err := os.ReadDir("migrations")
	require.NoError(t, err)
	var ups []string
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".up.sql"); ok && name[:len(lastUncheckedMigration)] > lastUncheckedMigration {
			ups = append(ups, name)
		}
	}
	require.NotEmpty(t, ups)
	slices.Sort(ups)
	for _, name := range slices.Backward(ups) {
		runMigrationFile(t, db, name+".down.sql")
	}

	for _, name := range ups {
		var before []string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT array_agg(relname::text) FROM pg_class WHERE relkind = 'r' AND relnamespace = 'public'::regnamespace`).Scan(pq.Array(&before)))
		file, err := os.ReadFile("migrations/" + name + ".up.sql")
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, string(file))
		require.NoError(t, err)
		// These modes conflict with the reads or the writes of an instance.
		var locked []string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT COALESCE(array_agg(DISTINCT c.relname::text), '{}')
FROM pg_locks l JOIN pg_class c ON c.oid = l.relation
WHERE l.pid = pg_backend_pid() AND l.granted AND c.relname = ANY($1)
  AND l.mode IN ('ShareLock', 'ShareRowExclusiveLock', 'ExclusiveLock', 'AccessExclusiveLock')`, pq.Array(before)).Scan(pq.Array(&locked)))
		require.NoError(t, tx.Commit())
		require.LessOrEqual(t, len(locked), 1, "migration %s locks %s: split it, so that each part locks one of them", name, strings.Join(locked, ", "))
	}
}
