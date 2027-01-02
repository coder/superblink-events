package pgstore

import (
	"context"
	"database/sql"
	"time"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/oauth"
	"github.com/coder/superblink-events/faucet/pgstore/database"
)

// Callback verification can outlast a grant change. Check the target again
// with the locked grants, as the HTTP server does: a repository by its ID, and
// an owner by its login.
func (s *Store) checkMembershipGrants(ctx context.Context, q *database.Queries, sub faucet.Subscription) error {
	needed, err := sub.MembershipRequirements()
	if err != nil || needed == (faucet.MembershipRequirements{}) {
		return err
	}
	grants, err := q.LockSubscriptionGrants(ctx, needed.ClientID)
	if xerrors.Is(err, sql.ErrNoRows) {
		return faucet.ErrMembershipAccess
	}
	if err != nil {
		return xerrors.Errorf("lock subscription grants: %w", err)
	}
	client := faucet.ServiceClient{ClientID: needed.ClientID, Grants: grants}
	if !client.CanFilterMembers(needed.OrgID) {
		return faucet.ErrMembershipAccess
	}
	principal, err := faucet.NewService(client, []faucet.Scope{faucet.ScopeEventsSubscribe})
	if err != nil {
		return faucet.ErrMembershipAccess
	}
	repos := &Store{db: s.db, q: q}
	access, err := oauth.NewServiceAccess(s, repos)
	if err != nil {
		return err
	}
	var target faucet.Target
	switch {
	case needed.Repo != "":
		err = access.RepoByID(ctx, principal, sub.Target.RepoID(), needed.Repo)
		target = faucet.RepoTarget(sub.Target.RepoID())
	case needed.Owner != "":
		var ownerID int64
		ownerID, err = access.OwnerID(ctx, principal, needed.Owner)
		target = faucet.OwnerTarget(ownerID)
	default:
		err = access.CoversAll(ctx, principal)
		target = faucet.AllTarget()
	}
	if err != nil {
		return err
	}
	if target != sub.Target {
		return faucet.ErrNoAccess
	}
	return nil
}

// A transfer of the repository or a rename of the owner can revoke the target
// without changing any client grant.
// Only the transaction that removes the row may report it for notice.
func endRevokedMembership(ctx context.Context, tx *sql.Tx, q *database.Queries, sub faucet.Subscription, now time.Time) (faucet.Subscription, error) {
	row, err := q.DeleteRevokedSubscription(ctx, database.DeleteRevokedSubscriptionParams{
		KeyHash: sub.KeyHash[:], Principal: sub.Principal, Now: now,
		TargetKind: string(sub.Target.Kind()), RepoID: sub.Target.RepoID(), OwnerID: sub.Target.OwnerID(), SourceID: sub.Target.SourceID(),
	})
	if xerrors.Is(err, sql.ErrNoRows) {
		return faucet.Subscription{}, faucet.ErrMembershipAccess
	}
	if err != nil {
		return faucet.Subscription{}, xerrors.Errorf("delete revoked subscription: %w", err)
	}
	if err := forgetRepos(ctx, q, sub.Principal, sub.KeyHash); err != nil {
		return faucet.Subscription{}, err
	}
	if err := tx.Commit(); err != nil {
		return faucet.Subscription{}, xerrors.Errorf("commit revocation: %w", err)
	}
	deleted, err := toSubscription(row)
	if err != nil {
		return faucet.Subscription{}, err
	}
	return deleted, faucet.ErrMembershipAccess
}
