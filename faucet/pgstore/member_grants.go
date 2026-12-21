package pgstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
	"github.com/coder/superblink-events/faucet/oauth"
	"github.com/coder/superblink-events/faucet/pgstore/database"
)

// Callback verification can outlast a grant change. Check the target again
// with the locked grants, using the same name resolution as the HTTP server.
func (s *Store) checkMembershipGrants(ctx context.Context, q *database.Queries, sub faucet.Subscription) error {
	var args struct {
		Membership *faucet.MembershipFilter `json:"membership"`
		Repo       string                   `json:"repo"`
		Owner      string                   `json:"owner"`
	}
	if err := json.Unmarshal(sub.Arguments, &args); err != nil {
		return xerrors.Errorf("decode subscription arguments: %w", err)
	}
	if args.Membership == nil {
		return nil
	}
	id, ok := strings.CutPrefix(sub.Principal, "svc:")
	if !ok || args.Membership.Validate() != nil {
		return faucet.ErrMembershipAccess
	}
	grants, err := q.LockSubscriptionGrants(ctx, id)
	if xerrors.Is(err, sql.ErrNoRows) {
		return faucet.ErrMembershipAccess
	}
	if err != nil {
		return xerrors.Errorf("lock subscription grants: %w", err)
	}
	client := faucet.ServiceClient{ClientID: id, Grants: grants}
	if !client.CanFilterMembers(args.Membership.OrgID) {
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
	switch sub.Target.Kind() {
	case faucet.TargetAll:
		err = access.CoversAll(ctx, principal)
		target = faucet.AllTarget()
	case faucet.TargetOwner:
		var ownerID int64
		ownerID, err = access.OwnerID(ctx, principal, args.Owner)
		target = faucet.OwnerTarget(ownerID)
	case faucet.TargetRepo:
		var repoID int64
		repoID, err = access.RepoID(ctx, principal, args.Repo)
		target = faucet.RepoTarget(repoID)
	}
	if err != nil && !xerrors.Is(err, faucet.ErrNoAccess) {
		return err
	}
	if err != nil || target != sub.Target {
		return faucet.ErrMembershipAccess
	}
	return nil
}
