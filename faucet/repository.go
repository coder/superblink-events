package faucet

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
)

// ErrUnknownRepository means the store has seen no delivery that names the
// repository.
var ErrUnknownRepository = xerrors.New("no delivery has named the repository")

// ErrOwnerInDoubt means that a delivery gave a repository an owner that it had
// left before, or another owner while it was in doubt. GitHub signs no time, so
// the store cannot tell a repository that came back from an old delivery that
// was sent again, and takes neither owner for the current one.
var ErrOwnerInDoubt = xerrors.New("deliveries disagree about who owns the repository")

// ErrUnknownOwner means the store has seen no delivery that names a
// repository of the owner.
var ErrUnknownOwner = xerrors.New("no delivery has named a repository of the owner")

// ErrNameBusy means that a store did not get the lock of an account or a
// repository within Lookup.Wait, because another delivery was asking GitHub
// about it.
var ErrNameBusy = xerrors.New("another delivery is asking GitHub about the account or the repository")

// Lookup is a question to GitHub about the names of an account or a
// repository now. A store calls Ask while it holds the lock of the account or
// the repository, and waits at most Wait for the lock, so that the step stays
// within the budget of the delivery's lookups.
type Lookup[T any] struct {
	Wait time.Duration
	Ask  func() (T, error)
}

// ErrQuarantinedOwner means that a delivery named the account under a login
// that GitHub did not confirm, so the account holds no login until GitHub
// gives one.
var ErrQuarantinedOwner = xerrors.New("GitHub has not confirmed the login of the owner")

// Owner is the user or organization that owns a repository, with the login
// that GitHub gave it latest as far as the store knows. GitHub keeps ID when
// the account is renamed, and Login can later name another account.
type Owner struct {
	ID    int64
	Login string
}

// Validate reports whether a store may keep o.
func (o Owner) Validate() error {
	switch {
	case o.ID <= 0:
		return xerrors.New("an owner needs a positive ID")
	case o.Login == "":
		return xerrors.New("an owner needs a login")
	case strings.ContainsAny(o.Login, "/\x00"):
		return xerrors.New("an owner's login holds no slash and no NUL byte")
	}
	return nil
}

// Repository is a GitHub repository as a signed delivery names it. GitHub
// keeps ID when the repository is renamed or moves to another owner, and
// FullName, written owner/name, can later name another repository.
type Repository struct {
	ID         int64
	OwnerID    int64
	OwnerLogin string
	FullName   string
}

// Validate reports whether a store may keep r.
func (r Repository) Validate() error {
	owner, name, ok := strings.Cut(r.FullName, "/")
	switch {
	case r.ID <= 0 || r.OwnerID <= 0:
		return xerrors.New("a repository needs a positive ID and owner ID")
	case r.OwnerLogin == "":
		return xerrors.New("a repository needs its owner's login")
	case !ok || owner == "" || name == "" || strings.Contains(name, "/"):
		return xerrors.New("a repository's full name is written owner/name")
	case strings.ContainsRune(r.FullName+r.OwnerLogin, 0):
		return xerrors.New("a repository's names hold no NUL byte")
	}
	return nil
}

// RepositorySeenInterval is how far behind a store may leave the time at which
// a delivery last gave a repository the names that it holds, so that a busy
// repository does not write its row at every delivery.
const RepositorySeenInterval = time.Minute

// RepositorySeenLate is the time to record for a delivery that is known to be
// late. It gives names only to a repository that the store lacks, and changes
// none that it holds, not even one that another late delivery gave it.
var RepositorySeenLate = time.Unix(0, 0)

// recordRepository records the repository and the organization that a signed
// delivery names, so that a name finds the repository's ID. A repository takes
// the names of its latest delivery, whatever the event, so one delivery after a
// rename is enough to learn it. A late or repeated delivery can give an older
// name back until a newer one corrects it. That moves nothing that holds the
// repository's ID. An org grant covers a repository by its owner, so an owner
// that the repository left does not come back that way: the owner is in doubt
// then, and no org grant covers the repository (ErrOwnerInDoubt). A delivery
// that faucet's own redelivery asked for is known to be late, so it only adds a
// repository that the store lacks. The login of an account
// decides what an owner target and the owner part of a name mean, so it
// changes only to the one that GitHub, asked for the ID, gives now
// (recordOwner). A failed write is logged, and the delivery goes on: the next
// one that names the repository writes it.
func (s *Service) recordRepository(ctx context.Context, logger slog.Logger, deliveryID string, payload []byte) {
	// The lookups below can wait for seconds, in which a newer delivery can be
	// recorded, so the time is the one at which this one arrived.
	seenAt := s.clock.Now()
	repo, hasRepo := repositoryOf(payload)
	var owners []Owner
	if org, ok := organizationOf(payload); ok {
		owners = append(owners, org)
	}
	if hasRepo && !slices.ContainsFunc(owners, func(o Owner) bool { return o.ID == repo.OwnerID }) {
		owners = append(owners, Owner{ID: repo.OwnerID, Login: repo.OwnerLogin})
	}
	asks := s.names.asks(ctx)
	defer asks.done()
	for _, owner := range owners {
		s.recordOwner(ctx, logger, owner, asks)
	}
	if !hasRepo {
		return
	}
	if s.replayed(ctx, logger, deliveryID) {
		seenAt = RepositorySeenLate
	}
	switch err := s.store.RecordRepository(ctx, repo, seenAt); {
	case xerrors.Is(err, ErrOwnerInDoubt):
		logger.Warn(ctx, "the owner of the repository is in doubt, so no org grant covers it until an operator settles the owner",
			slog.F("repo_id", repo.ID), slog.F("owner_id", repo.OwnerID), slog.F("full_name", repo.FullName))
	case err != nil:
		logger.Warn(ctx, "could not record the repository", slog.Error(err))
	}
}

// deletionMembers are the members of the body of GitHub's repository event for
// a deletion.
var deletionMembers = []string{"action", "repository", "organization", "enterprise", "installation", "sender"}

// recordDeletion records that GitHub deleted the repository that a delivery
// of its repository event names. A deleted repository sends no later delivery
// that could repair a failed write, so the caller must not answer that the
// delivery arrived. GitHub signs the body and not the event's name, and other
// events have an action deleted too, so the body must be one of this event.
func (s *Service) recordDeletion(ctx context.Context, logger slog.Logger, eventName string, payload []byte) error {
	if eventName != "repository" {
		return nil
	}
	var body map[string]json.RawMessage
	var action string
	if json.Unmarshal(payload, &body) != nil || json.Unmarshal(body["action"], &action) != nil || action != "deleted" {
		return nil
	}
	for name := range body {
		if !slices.Contains(deletionMembers, name) {
			logger.Warn(ctx, "the deletion of a repository has a member that its event does not have, so it is not recorded", slog.F("member", name))
			return nil
		}
	}
	repo, ok := repositoryOf(payload)
	if !ok {
		return nil
	}
	return s.store.RecordRepositoryDeleted(ctx, repo.ID, s.clock.Now())
}

// replayed reports whether redelivery asked GitHub to send the delivery of
// deliveryID again. When it cannot tell, it says yes, and the next delivery
// gives the repository its names.
func (s *Service) replayed(ctx context.Context, logger slog.Logger, deliveryID string) bool {
	replay, err := s.redelivered(ctx, deliveryID)
	if err != nil {
		logger.Warn(ctx, "could not tell whether the delivery is a redelivery, so it is taken as one", slog.Error(err))
		return true
	}
	return replay
}

// heldRepos returns the repositories of bound that a renewal keeps. One that
// GitHub deleted gives its place to the repository that has its name by now,
// so its name is left out. Without the deletion, another repository under the
// name says only that the one of bound has left it, which a rename does too, so
// the renewal keeps that one. No event may come from it again, and the log says
// so, because nothing else does.
func (s *Service) heldRepos(ctx context.Context, logger slog.Logger, bound NamedRepos) (NamedRepos, error) {
	if len(bound) == 0 {
		return bound, nil
	}
	found, err := s.store.RepositoryIDs(ctx, bound.Names())
	if err != nil {
		return nil, err
	}
	deleted, err := s.store.DeletedRepositories(ctx, slices.Collect(maps.Values(bound)))
	if err != nil {
		return nil, err
	}
	held := maps.Clone(bound)
	for name, id := range bound {
		logger := logger.With(slog.F("name", name), slog.F("repo_id", id), slog.F("named_repo_id", found[name]))
		replaced, gone := found[name] > 0 && found[name] != id, slices.Contains(deleted, id)
		switch {
		case replaced && gone:
			delete(held, name)
			logger.Info(ctx, "the repository of the subscription was deleted, so the subscription takes the one that has its name now")
		case replaced:
			logger.Warn(ctx, "another repository has the name that the subscription was made with, and the subscription keeps the one that it had; if that one was deleted, unsubscribe and subscribe again")
		case gone:
			logger.Warn(ctx, "the repository of the subscription was deleted, and no other one has the name that the subscription was made with")
		}
	}
	return held, nil
}

// nameRepos returns the repositories that names, in lower case, mean: the ID
// that bound holds for a name, and else the repository that the name finds
// now.
func (s *Service) nameRepos(ctx context.Context, names []string, bound NamedRepos) (NamedRepos, error) {
	repos := make(NamedRepos, len(names))
	var unbound []string
	for _, name := range names {
		repos[name] = bound[name]
		if bound[name] == 0 {
			unbound = append(unbound, name)
		}
	}
	if len(unbound) == 0 {
		return repos, nil
	}
	found, err := s.store.RepositoryIDs(ctx, unbound)
	if err != nil {
		return nil, err
	}
	maps.Copy(repos, found)
	return repos, nil
}

// recordOwner adds an account that the store lacks under a login that no
// account holds or held, and writes nothing for an account under the login
// that the store holds for it, as nearly every delivery names it. Any other
// delivery would change what a name resolves to: GitHub renamed the account,
// or gave its login to another account, or the body is an old one sent
// again, or the account is quarantined. Then the store asks GitHub for the
// account and writes the login that GitHub gives it (Store.ConfirmOwner).
// When GitHub does not answer, neither login resolves until a later delivery
// of the account gets an answer. Faucet asks about one account at most once a
// minute, and a delivery within that minute gets no answer. A delivery that
// waited for another one's lookup of the account finds the login that GitHub
// gave, and asks nothing.
func (s *Service) recordOwner(ctx context.Context, logger slog.Logger, owner Owner, asks *deliveryAsks) {
	held, err := s.store.OwnerByID(ctx, owner.ID)
	switch {
	case err == nil && held.Login == owner.Login:
		return
	case xerrors.Is(err, ErrUnknownOwner):
		added, err := s.store.AddOwner(ctx, owner)
		if err != nil {
			logger.Warn(ctx, "could not record the owner", slog.Error(err))
		}
		if added || err != nil {
			return
		}
	case err != nil && !xerrors.Is(err, ErrQuarantinedOwner):
		logger.Warn(ctx, "could not read the owner", slog.Error(err))
		return
	}
	lookup, release := lookupOf(asks, func() (Owner, error) { return asks.account(owner.ID) })
	defer release()
	err = s.store.ConfirmOwner(ctx, owner, Lookup[Owner]{Wait: lookup.Wait, Ask: func() (Owner, error) {
		current, err := lookup.Ask()
		if err != nil {
			logger.Warn(ctx, "GitHub did not give the account a login, so it and the account that holds the delivered login hold none until GitHub gives one",
				slog.F("owner_id", owner.ID), slog.Error(err))
		}
		return current, err
	}})
	switch {
	case xerrors.Is(err, ErrNameBusy):
		logger.Info(ctx, "another delivery is asking GitHub about the account, so this one changes nothing", slog.F("owner_id", owner.ID))
	case err != nil:
		logger.Warn(ctx, "could not record the owner", slog.Error(err))
	}
}

// organizationOf returns the organization that a delivery's payload names,
// as an organization's own events and the events of its repositories do,
// and false when it names none or names it in a form that Validate refuses.
func organizationOf(payload []byte) (Owner, bool) {
	var body struct {
		Organization *struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
		} `json:"organization"`
	}
	if err := json.Unmarshal(payload, &body); err != nil || body.Organization == nil {
		return Owner{}, false
	}
	org := Owner{ID: body.Organization.ID, Login: body.Organization.Login}
	return org, org.Validate() == nil
}

// repositoryOf returns the repository that a delivery's payload names, and
// false when it names none or names it in a form that Validate refuses.
func repositoryOf(payload []byte) (Repository, bool) {
	var body struct {
		Repository *struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
			Owner    struct {
				ID    int64  `json:"id"`
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(payload, &body); err != nil || body.Repository == nil {
		return Repository{}, false
	}
	r := Repository{ID: body.Repository.ID, OwnerID: body.Repository.Owner.ID, OwnerLogin: body.Repository.Owner.Login, FullName: body.Repository.FullName}
	return r, r.Validate() == nil
}
