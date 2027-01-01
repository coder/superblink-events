package faucet

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/xerrors"
)

// Source is a webhook source: a sender that signs its webhooks as Standard
// Webhooks says, which an operator added by name.
type Source struct {
	// ID is assigned by the store and never given to a second source, so what
	// was granted on a source that is gone reads nothing of a later one of
	// the same name.
	ID        int64
	Name      string
	CreatedAt time.Time
}

// SourceReader is a GitHub user whom an operator let read a source through a
// browser login.
type SourceReader struct {
	// UserID is the user's numeric GitHub ID, which decides: a rename keeps
	// it, and no later holder of the login has it.
	UserID int64
	// Login is the one that the operator named, which only says whom they
	// meant.
	Login   string
	AddedAt time.Time
}

// Validate reports whether a store may keep r.
func (r SourceReader) Validate() error {
	switch {
	case r.UserID <= 0:
		return xerrors.New("a reader needs a positive GitHub user ID")
	case githubLogin(r.Login) != nil:
		return githubLogin(r.Login)
	case r.AddedAt.IsZero():
		return xerrors.New("a reader needs the time it was added")
	}
	return nil
}

var (
	// ErrUnknownSource means that the store holds no source of this name or ID.
	ErrUnknownSource = xerrors.New("there is no such webhook source")
	// ErrSourceExists means that a source of the name exists.
	ErrSourceExists = xerrors.New("a webhook source of this name exists")
	// ErrNoSourceAccess means that the caller cannot read the source, or that
	// there is none of the name: the two read the same, so that nobody can
	// find out which sources a server has. It is an ErrNoAccess.
	ErrNoSourceAccess error = noSourceAccessError{}

	errReservedDeliveryID = xerrors.New("a GitHub delivery ID does not start with " + sourceKeyPrefix)
)

type noSourceAccessError struct{}

func (noSourceAccessError) Error() string        { return "webhook source not found or not accessible" }
func (noSourceAccessError) Is(target error) bool { return target == ErrNoAccess }

const maxSourceNameBytes = 64

// reservedSourceNames would give a source the path of another endpoint, or
// one that reads like it.
var reservedSourceNames = []string{"all", "cron", "github", "mcp", "oauth", "webhook", "webhooks"}

// ValidateSourceName accepts 1 to 64 lower-case letters, digits and hyphens,
// with a letter or digit at each end, that no other endpoint uses. The name
// is a part of the paths of the source's endpoints.
func ValidateSourceName(name string) error {
	ok := name != "" && len(name) <= maxSourceNameBytes && name[0] != '-' && name[len(name)-1] != '-'
	for _, c := range name {
		ok = ok && ('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-')
	}
	switch {
	case !ok:
		return xerrors.Errorf("a source name is 1 to %d lower-case letters, digits and hyphens, with no hyphen at either end", maxSourceNameBytes)
	case slices.Contains(reservedSourceNames, name):
		return xerrors.Errorf("the source name %s is reserved", name)
	}
	return nil
}

// SourcesMCPPath is the path of the MCP endpoint that serves every source that
// the caller may read.
const SourcesMCPPath = "/webhooks/mcp"

// SourceMCPPath is the path of the MCP endpoint of the source that holds
// name.
func SourceMCPPath(name string) string { return "/" + name + "/mcp" }

// SourceOfMCPPath returns the name that SourceMCPPath made path of, and "" for
// any other path. A source can have that name, and need not exist.
func SourceOfMCPPath(path string) string {
	name := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/mcp")
	if ValidateSourceName(name) != nil || SourceMCPPath(name) != path {
		return ""
	}
	return name
}

// sourceKeyPrefix starts the DeliveryKey of every source's event and of no
// GitHub event's.
const sourceKeyPrefix = "source:"

// SourceKeyPrefix is what DeliveryKey puts before the delivery IDs of a
// source.
func SourceKeyPrefix(sourceID int64) string {
	return sourceKeyPrefix + strconv.FormatInt(sourceID, 10) + ":"
}

// DeliveryKey is e's delivery ID in a form that is unique among the events of
// GitHub and every source, which a store can keep in one column.
func (e Event) DeliveryKey() string {
	if e.SourceID == 0 {
		return e.DeliveryID
	}
	return SourceKeyPrefix(e.SourceID) + e.DeliveryID
}

// IsServiceLogin reports whether login is the ServiceLogin of a client, which
// no GitHub login is.
func IsServiceLogin(login string) bool { return strings.HasPrefix(login, serviceLoginPrefix) }

// RemovedSource is what SourceStore.RemoveSource deleted with a source.
type RemovedSource struct {
	Events        int64
	Subscriptions int64
	// EventsLeft is true with an error that came after the source was gone
	// and before its events were.
	EventsLeft bool
}

// SourceStore keeps the webhook sources and who may read them.
type SourceStore interface {
	// AddSource adds a source created at now, which nobody may read yet. It
	// calls ValidateSourceName, and returns ErrSourceExists when a source
	// holds the name.
	AddSource(ctx context.Context, name string, now time.Time) (Source, error)
	// SourceByName returns the source that holds name now, or
	// ErrUnknownSource.
	SourceByName(ctx context.Context, name string) (Source, error)
	// Sources returns every source in the order of their names.
	Sources(ctx context.Context) ([]Source, error)
	// RemoveSource deletes the source with its readers and the subscriptions
	// of it in one transaction, or returns ErrUnknownSource. From then on no
	// event and no subscription of it is stored. Then it deletes the events of
	// the source, which no insert waits for. An error from that step leaves
	// the source removed, and nobody can read the events that are left. A
	// call with the same ID then deletes those, and returns ErrUnknownSource
	// only when there are none. Until then Purge deletes them with the others
	// of their time.
	RemoveSource(ctx context.Context, id int64) (RemovedSource, error)
	// AllowSourceReader lets a GitHub user read the source, and gives a
	// reader that it has already the new Login. It calls r.Validate, and
	// returns ErrUnknownSource when the source is gone.
	AllowSourceReader(ctx context.Context, sourceID int64, r SourceReader) error
	// DenySourceReader takes the user off the source's readers and reports
	// whether the user was one. In the same transaction it deletes every
	// subscription of the source whose principal is neither a service nor the
	// login of a reader that is left, and returns how many. That ends the
	// user's subscriptions under any login that they had. It returns
	// ErrUnknownSource when the source is gone.
	DenySourceReader(ctx context.Context, sourceID, userID int64) (denied bool, subscriptions int64, err error)
	// SourceReaders returns the readers of the source in the order of their
	// user IDs.
	SourceReaders(ctx context.Context, sourceID int64) ([]SourceReader, error)
	// ReadsSource reports whether the user is a reader of the source now.
	ReadsSource(ctx context.Context, sourceID, userID int64) (bool, error)
	// SourcesOfReader returns the sources that the user is a reader of now, in
	// the order of their names.
	SourcesOfReader(ctx context.Context, userID int64) ([]Source, error)
	// PublishSourceKey makes publicKey, the SourcePublicKey of a server, the
	// current key, unless it was published before. So an old deployment that
	// starts again does not bring back the key that a newer one replaced.
	PublishSourceKey(ctx context.Context, publicKey []byte, now time.Time) error
	// SourceKeys returns the published keys. The first is the current one,
	// which secrets are sealed to.
	SourceKeys(ctx context.Context) ([]SourceKey, error)
	// UseSourceKey makes a published key the current one again, or returns
	// ErrUnknownSourceKey.
	UseSourceKey(ctx context.Context, publicKey []byte) error
	// SetSourceSecret makes sealed the current secret of the source. The one
	// that it replaces counts until now plus keep, and those that an earlier
	// rotation replaced until the time that it gave them. With keep zero, no
	// other secret counts from then on. It calls sealed.Validate, and returns
	// ErrUnknownSource when the source is gone.
	SetSourceSecret(ctx context.Context, sourceID int64, sealed SealedSourceSecret, now time.Time, keep time.Duration) error
	// SourceSecrets returns the secrets of the source that count at now, the
	// newest first.
	SourceSecrets(ctx context.Context, sourceID int64, now time.Time) ([]SourceSecret, error)
	// PurgeSourceSecrets deletes the secrets of every source that count no
	// more at now, and returns how many.
	PurgeSourceSecrets(ctx context.Context, now time.Time) (int64, error)
}

// SourceAccess decides which webhook sources a caller may read. It answers
// for services and for users who logged in through a browser.
type SourceAccess interface {
	// SourceID returns the ID of the source that holds name when p may read
	// it now. It never answers from what it remembers, so an access that an
	// operator took away ends with the caller's next request. It returns
	// ErrNoSourceAccess for a source that p may not read and for a name that
	// no source holds.
	SourceID(ctx context.Context, p Principal, name string) (int64, error)
	// SourceNames returns the names of the sources that p may read now, in
	// order, and none for a caller that may read no source. It remembers as
	// little as SourceID does.
	SourceNames(ctx context.Context, p Principal) ([]string, error)
}
