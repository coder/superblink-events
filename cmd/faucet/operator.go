package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/url"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/cmd/faucet/internal/dbconn"
	"github.com/coder/superblink-events/faucet/pgstore"
)

// operator is what the operator's commands work on.
type operator struct {
	db    *sql.DB
	store *pgstore.Store
	// publicURL is nil when the environment names none, and pinned is
	// publicURL when FAUCET_PUBLIC_URL set it.
	publicURL, pinned *url.URL
}

func (o operator) close() { _ = o.db.Close() }

func openOperator(ctx context.Context, getenv func(string) string, stderr io.Writer) (operator, error) {
	databaseURL := getenv(envDatabaseURL)
	if databaseURL == "" {
		return operator{}, xerrors.Errorf("missing required environment variable %s", envDatabaseURL)
	}
	publicURL, derived, err := loadPublicURL(getenv, deploymentOf(getenv))
	if err != nil {
		return operator{}, err
	}
	pinned := publicURL
	if derived {
		// Production may set FAUCET_PUBLIC_URL to another domain, and an
		// environment pulled from Vercel lacks it when it is sensitive, so
		// the derived URL is only the default.
		pinned = nil
		if _, err := fmt.Fprintf(stderr, "public URL taken from %s: %s\n", envVercelProductionURL, publicURL); err != nil {
			return operator{}, err
		}
	}
	// DATABASE_URL can be a transaction-mode pooler, as on Vercel with Neon.
	db, err := dbconn.OpenPooled(databaseURL)
	if err != nil {
		return operator{}, xerrors.Errorf("%s: %w", envDatabaseURL, err)
	}
	if err := pgstore.CheckSchema(ctx, db); err != nil {
		_ = db.Close()
		return operator{}, xerrors.Errorf("check the schema: %w", err)
	}
	return operator{db: db, store: pgstore.New(db), publicURL: publicURL, pinned: pinned}, nil
}
