package oauth

import (
	"context"
	"slices"

	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
)

// SourceReaders finds the webhook sources and the users who may read them.
// faucet.SourceStore does.
type SourceReaders interface {
	Sources
	ReadsSource(ctx context.Context, sourceID, userID int64) (bool, error)
}

// SourceAccess is the faucet.SourceAccess of services and of users who logged
// in through a browser. A service reads the sources that its grants name, and
// a user those whose readers hold their GitHub user ID. It reads the grants
// and the readers from the stores at every call. No other access gives a
// source: neither the grant all, nor what a user can read on GitHub.
type SourceAccess struct {
	clients Store
	sources SourceReaders
}

var _ faucet.SourceAccess = SourceAccess{}

// NewSourceAccess returns the SourceAccess over the clients of clients and the
// sources of sources.
func NewSourceAccess(clients Store, sources SourceReaders) (SourceAccess, error) {
	if clients == nil || sources == nil {
		return SourceAccess{}, xerrors.New("the client store and the sources are required")
	}
	return SourceAccess{clients: clients, sources: sources}, nil
}

// SourceID implements faucet.SourceAccess. A service whose client is gone or
// disabled is faucet.ErrInvalidToken.
func (a SourceAccess) SourceID(ctx context.Context, p faucet.Principal, name string) (int64, error) {
	reads, err := a.readerOf(ctx, p)
	if err != nil {
		return 0, err
	}
	src, err := a.sources.SourceByName(ctx, name)
	switch {
	case xerrors.Is(err, faucet.ErrUnknownSource):
		return 0, faucet.ErrNoSourceAccess
	case err != nil:
		return 0, xerrors.Errorf("look up the source: %w", err)
	}
	ok, err := reads(src.ID)
	switch {
	case err != nil:
		return 0, err
	case !ok:
		return 0, faucet.ErrNoSourceAccess
	}
	return src.ID, nil
}

// readerOf returns the check of whether p reads the source with an ID.
func (a SourceAccess) readerOf(ctx context.Context, p faucet.Principal) (func(int64) (bool, error), error) {
	if client, ok := p.ServiceClient(); ok {
		c, err := liveClient(ctx, a.clients, client.ClientID)
		if err != nil {
			return nil, err
		}
		grants := parseGrants(c.Grants)
		return func(id int64) (bool, error) {
			return slices.ContainsFunc(grants, func(g clientGrant) bool { return g.sourceID > 0 && g.sourceID == id }), nil
		}, nil
	}
	if session, ok := p.OAuthSession(); ok {
		if userID, ok := gitHubUserID(session.ConnectionID); ok {
			return func(id int64) (bool, error) {
				reads, err := a.sources.ReadsSource(ctx, id, userID)
				if err != nil {
					return false, xerrors.Errorf("read the readers of the source: %w", err)
				}
				return reads, nil
			}, nil
		}
	}
	return nil, faucet.ErrNoSourceAccess
}
