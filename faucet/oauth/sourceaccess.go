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
	SourcesOfReader(ctx context.Context, userID int64) ([]faucet.Source, error)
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
	r, err := a.readerOf(ctx, p)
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
	if r.userID == 0 {
		if !r.granted(src) {
			return 0, faucet.ErrNoSourceAccess
		}
		return src.ID, nil
	}
	ok, err := a.sources.ReadsSource(ctx, src.ID, r.userID)
	switch {
	case err != nil:
		return 0, xerrors.Errorf("read the readers of the source: %w", err)
	case !ok:
		return 0, faucet.ErrNoSourceAccess
	}
	return src.ID, nil
}

// SourceNames implements faucet.SourceAccess. A service whose client is gone
// or disabled is faucet.ErrInvalidToken.
func (a SourceAccess) SourceNames(ctx context.Context, p faucet.Principal) ([]string, error) {
	r, err := a.readerOf(ctx, p)
	switch {
	case xerrors.Is(err, faucet.ErrNoSourceAccess):
		return nil, nil
	case err != nil:
		return nil, err
	}
	var names []string
	if r.userID != 0 {
		sources, err := a.sources.SourcesOfReader(ctx, r.userID)
		if err != nil {
			return nil, xerrors.Errorf("look up the sources of the reader: %w", err)
		}
		for _, src := range sources {
			names = append(names, src.Name)
		}
		return names, nil
	}
	for _, g := range r.grants {
		if g.sourceID == 0 {
			continue
		}
		src, err := a.sources.SourceByName(ctx, g.sourceName)
		switch {
		case xerrors.Is(err, faucet.ErrUnknownSource):
		case err != nil:
			return nil, xerrors.Errorf("look up the source: %w", err)
		case r.granted(src):
			names = append(names, src.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// sourceReader is who reads sources: the GitHub user with an ID, or with
// userID zero a service with its grants.
type sourceReader struct {
	userID int64
	grants []clientGrant
}

// granted reports whether a grant of the service names src.
func (r sourceReader) granted(src faucet.Source) bool {
	return slices.ContainsFunc(r.grants, func(g clientGrant) bool { return g.sourceID > 0 && g.sourceID == src.ID })
}

func (a SourceAccess) readerOf(ctx context.Context, p faucet.Principal) (sourceReader, error) {
	if client, ok := p.ServiceClient(); ok {
		c, err := liveClient(ctx, a.clients, client.ClientID)
		if err != nil {
			return sourceReader{}, err
		}
		return sourceReader{grants: parseGrants(c.Grants)}, nil
	}
	if session, ok := p.OAuthSession(); ok {
		if userID, ok := gitHubUserID(session.ConnectionID); ok {
			return sourceReader{userID: userID}, nil
		}
	}
	return sourceReader{}, faucet.ErrNoSourceAccess
}
