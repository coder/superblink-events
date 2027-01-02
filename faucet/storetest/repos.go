package storetest

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/superblink-events/faucet"
)

var repositorySubtests = []subtest{
	{"RecordRepositoryTakesTheNamesOfTheLatestDelivery", recordRepositoryTakesTheNamesOfTheLatestDelivery},
	{"AFormerNameFindsItsRepositoryUntilAnotherTakesIt", aFormerNameFindsItsRepositoryUntilAnotherTakesIt},
	{"TheLatestDeliveryDecidesWhoHoldsAName", theLatestDeliveryDecidesWhoHoldsAName},
	{"DeliveriesThatDisagreeAboutTheOwnerLeaveItInDoubt", deliveriesThatDisagreeAboutTheOwnerLeaveItInDoubt},
	{"ConcurrentDeliveriesOfARenameKeepBothNames", concurrentDeliveriesOfARenameKeepBothNames},
	{"RepositoryByIDReturnsTheLatestNames", repositoryByIDReturnsTheLatestNames},
	{"RepositoryIDsFindsWhatRepositoryByNameFinds", repositoryIDsFindsWhatRepositoryByNameFinds},
	{"ADeletedRepositoryKeepsItsNamesUntilAnotherTakesThem", aDeletedRepositoryKeepsItsNamesUntilAnotherTakesThem},
	{"ADeletedRepositoryKeepsAFormerNameThatItHadLast", aDeletedRepositoryKeepsAFormerNameThatItHadLast},
	{"ConfirmOwnerTakesGitHubsLoginOrQuarantines", confirmOwnerTakesGitHubsLoginOrQuarantines},
	{"LookupsOfOneAccountAskGitHubInTurn", lookupsOfOneAccountAskGitHubInTurn},
	{"ConfirmOwnerAsksNothingOfAnAccountThatHoldsTheLogin", confirmOwnerAsksNothingOfAnAccountThatHoldsTheLogin},
	{"ALookupThatWaitsTooLongForTheLockChangesNothing", aLookupThatWaitsTooLongForTheLockChangesNothing},
	{"RepositoryByNameIgnoresCaseAndTakesTheLatestHolderOfAName", repositoryByNameIgnoresCaseAndTakesTheLatestHolderOfAName},
	{"RepositoryByNameOfAnUnseenNameIsUnknown", repositoryByNameOfAnUnseenNameIsUnknown},
	{"RecordRepositoryValidatesItsInput", recordRepositoryValidatesItsInput},
	{"OwnerByLoginIgnoresCaseAndTakesTheOwnerSeenLatest", ownerByLoginIgnoresCaseAndTakesTheOwnerSeenLatest},
	{"OwnerByLoginOfAnUnseenLoginIsUnknown", ownerByLoginOfAnUnseenLoginIsUnknown},
	{"AnOwnerKeepsOnlyTheLoginOfItsLatestDelivery", anOwnerKeepsOnlyTheLoginOfItsLatestDelivery},
	{"RecordOwnerNamesAnAccountWithoutARepository", recordOwnerNamesAnAccountWithoutARepository},
	{"AddOwnerAddsAnAccountAndMovesNoLogin", addOwnerAddsAnAccountAndMovesNoLogin},
	{"ARepositoryOfARenamedAccountIsFoundUnderItsNewLogin", aRepositoryOfARenamedAccountIsFoundUnderItsNewLogin},
}

var repositoryTime = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

func repositoryNamed(id int64, fullName string) faucet.Repository {
	return faucet.Repository{ID: id, OwnerID: 7, OwnerLogin: "coder", FullName: fullName}
}

// recordDelivered records repo and the login of its owner, as a delivery
// that names repo does.
func recordDelivered(t *testing.T, s faucet.Store, repo faucet.Repository, at time.Time) {
	t.Helper()
	require.NoError(t, s.RecordOwner(context.Background(), faucet.Owner{ID: repo.OwnerID, Login: repo.OwnerLogin}))
	require.NoError(t, s.RecordRepository(context.Background(), repo, at))
}

// noAnswer is GitHub giving no answer.
func noAnswer[T any]() (T, error) {
	var zero T
	return zero, errNoAnswer
}

// lockWait is how long a lookup of the tests waits for the lock of a name.
const lockWait = 10 * time.Second

func noLookup[T any]() faucet.Lookup[T] { return faucet.Lookup[T]{Wait: lockWait, Ask: noAnswer[T]} }

func answering[T any](answer T) faucet.Lookup[T] {
	return faucet.Lookup[T]{Wait: lockWait, Ask: func() (T, error) { return answer, nil }}
}

func lookupBy[T any](ask func() (T, error)) faucet.Lookup[T] {
	return faucet.Lookup[T]{Wait: lockWait, Ask: ask}
}

var errNoAnswer = xerrors.New("GitHub gave no answer")

func requireRepositoryNamed(t *testing.T, s faucet.Store, fullName string, want faucet.Repository) {
	t.Helper()
	got, err := s.RepositoryByName(context.Background(), fullName)
	require.NoError(t, err, fullName)
	require.Equal(t, want, got, fullName)
}

func requireUnknownName(t *testing.T, s faucet.Store, fullName string) {
	t.Helper()
	_, err := s.RepositoryByName(context.Background(), fullName)
	require.ErrorIs(t, err, faucet.ErrUnknownRepository, fullName)
}

// unseenRepos are repositories of which a caller knows the names alone.
func unseenRepos(names ...string) faucet.NamedRepos {
	repos := make(faucet.NamedRepos, len(names))
	for _, name := range names {
		repos[name] = 0
	}
	return repos
}

// One delivery after a rename or a transfer is enough to learn it, whatever its
// event, and the name from before still finds the repository.
func recordRepositoryTakesTheNamesOfTheLatestDelivery(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, repositoryNamed(1, "coder/coord"), repositoryTime)
	requireRepositoryNamed(t, s, "coder/coord", repositoryNamed(1, "coder/coord"))

	board := repositoryNamed(1, "coder/Board")
	recordDelivered(t, s, board, repositoryTime.Add(time.Second))
	requireRepositoryNamed(t, s, "coder/board", board)
	requireRepositoryNamed(t, s, "Coder/Coord", board)

	moved := faucet.Repository{ID: 1, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/board"}
	recordDelivered(t, s, moved, repositoryTime.Add(time.Hour))
	for _, name := range []string{"acme/board", "coder/board", "coder/coord"} {
		requireRepositoryNamed(t, s, name, moved)
	}
	requireUnknownName(t, s, "acme/coord")
}

func aFormerNameFindsItsRepositoryUntilAnotherTakesIt(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, repositoryNamed(1, "coder/ci"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(1, "coder/ci-old"), repositoryTime.Add(time.Minute))
	requireRepositoryNamed(t, s, "coder/ci", repositoryNamed(1, "coder/ci-old"))

	recordDelivered(t, s, repositoryNamed(2, "coder/ci"), repositoryTime.Add(2*time.Minute))
	requireRepositoryNamed(t, s, "coder/ci", repositoryNamed(2, "coder/ci"))
	requireRepositoryNamed(t, s, "coder/ci-old", repositoryNamed(1, "coder/ci-old"))

	// Once the second gives the name up too, it held it last.
	recordDelivered(t, s, repositoryNamed(2, "coder/ci-older"), repositoryTime.Add(3*time.Minute))
	requireRepositoryNamed(t, s, "coder/ci", repositoryNamed(2, "coder/ci-older"))

	// A repository that returns to a name holds it again.
	recordDelivered(t, s, repositoryNamed(1, "coder/ci"), repositoryTime.Add(4*time.Minute))
	requireRepositoryNamed(t, s, "coder/ci", repositoryNamed(1, "coder/ci"))
	requireRepositoryNamed(t, s, "coder/ci-old", repositoryNamed(1, "coder/ci"))
}

// A late delivery can give a repository a name back that another holds by now.
// The next delivery of the other, whose names did not change, settles it.
func theLatestDeliveryDecidesWhoHoldsAName(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, repositoryNamed(1, "coder/ci"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(1, "coder/ci-old"), repositoryTime.Add(time.Minute))
	recordDelivered(t, s, repositoryNamed(2, "coder/ci"), repositoryTime.Add(2*time.Minute))

	late := repositoryTime.Add(3 * time.Minute)
	recordDelivered(t, s, repositoryNamed(1, "coder/ci"), late)
	requireRepositoryNamed(t, s, "coder/ci", repositoryNamed(1, "coder/ci"))
	recordDelivered(t, s, repositoryNamed(2, "coder/ci"), late.Add(faucet.RepositorySeenInterval))
	requireRepositoryNamed(t, s, "coder/ci", repositoryNamed(2, "coder/ci"))

	// Of two deliveries, the one that came first does not undo the other.
	recordDelivered(t, s, repositoryNamed(1, "coder/ci-old"), late.Add(time.Hour))
	recordDelivered(t, s, repositoryNamed(1, "coder/ci"), late.Add(time.Minute))
	requireRepositoryNamed(t, s, "coder/ci-old", repositoryNamed(1, "coder/ci-old"))
}

// An org grant covers a repository by its owner. After a transfer, a delivery
// that names the owner from before is an old one that came again, or the
// repository came back. Nothing tells them apart, so neither owner has it.
func deliveriesThatDisagreeAboutTheOwnerLeaveItInDoubt(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	atCoder := repositoryNamed(1, "coder/secret")
	atAcme := faucet.Repository{ID: 1, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/secret"}
	atBeta := faucet.Repository{ID: 1, OwnerID: 9, OwnerLogin: "beta", FullName: "beta/secret"}
	requireInDoubt := func(id int64, fullName string) {
		t.Helper()
		byID, err := s.RepositoryByID(ctx, id)
		require.NoError(t, err)
		require.Zero(t, byID.OwnerID)
		require.Equal(t, fullName, byID.FullName, "the names stay")
		byName, err := s.RepositoryByName(ctx, fullName)
		require.NoError(t, err)
		require.Equal(t, byID, byName)
	}
	recordDelivered(t, s, atCoder, repositoryTime)
	recordDelivered(t, s, atAcme, repositoryTime.Add(time.Hour))
	requireRepositoryNamed(t, s, "acme/secret", atAcme)
	require.ErrorIs(t, s.RecordRepository(ctx, atCoder, repositoryTime.Add(2*time.Hour)), faucet.ErrOwnerInDoubt)
	requireInDoubt(1, "acme/secret")

	// No later delivery settles it, of whichever owner.
	recordDelivered(t, s, atAcme, repositoryTime.Add(3*time.Hour))
	requireInDoubt(1, "acme/secret")
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 9, Login: "beta"}))
	for _, repo := range []faucet.Repository{atCoder, atBeta} {
		require.ErrorIs(t, s.RecordRepository(ctx, repo, repositoryTime.Add(4*time.Hour)), faucet.ErrOwnerInDoubt)
		requireInDoubt(1, "acme/secret")
	}

	// An old delivery can name an owner that the store never recorded. The next
	// delivery of the owner that it displaced takes it away from both.
	now := faucet.Repository{ID: 2, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/tool"}
	recordDelivered(t, s, now, repositoryTime)
	recordDelivered(t, s, repositoryNamed(2, "coder/tool"), repositoryTime.Add(time.Hour))
	require.ErrorIs(t, s.RecordRepository(ctx, now, repositoryTime.Add(2*time.Hour)), faucet.ErrOwnerInDoubt)
	requireInDoubt(2, "coder/tool")

	// A delivery that is known to be older than the row raises none either.
	recordDelivered(t, s, repositoryNamed(4, "coder/late"), repositoryTime)
	recordDelivered(t, s, faucet.Repository{ID: 4, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/late"}, repositoryTime.Add(time.Hour))
	require.NoError(t, s.RecordRepository(ctx, repositoryNamed(4, "coder/late"), faucet.RepositorySeenLate))
	requireRepositoryNamed(t, s, "acme/late", faucet.Repository{ID: 4, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/late"})

	// Of two late ones the first adds the repository, and the second, which can
	// be the older one, changes nothing. A delivery with a time changes it.
	first := faucet.Repository{ID: 5, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/found"}
	require.NoError(t, s.RecordRepository(ctx, first, faucet.RepositorySeenLate))
	require.NoError(t, s.RecordRepository(ctx, repositoryNamed(5, "coder/found"), faucet.RepositorySeenLate))
	requireRepositoryNamed(t, s, "acme/found", first)
	recordDelivered(t, s, repositoryNamed(5, "coder/found"), repositoryTime)
	requireRepositoryNamed(t, s, "coder/found", repositoryNamed(5, "coder/found"))

	// A rename under one owner raises no doubt.
	recordDelivered(t, s, repositoryNamed(3, "coder/a"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(3, "coder/b"), repositoryTime.Add(time.Hour))
	recordDelivered(t, s, repositoryNamed(3, "coder/a"), repositoryTime.Add(2*time.Hour))
	requireRepositoryNamed(t, s, "coder/a", repositoryNamed(3, "coder/a"))
}

func concurrentDeliveriesOfARenameKeepBothNames(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, repositoryNamed(1, "coder/old"), repositoryTime)
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() {
			errs <- s.RecordRepository(context.Background(), repositoryNamed(1, "coder/new"), repositoryTime.Add(time.Minute))
		}()
	}
	for range cap(errs) {
		require.NoError(t, <-errs)
	}
	requireRepositoryNamed(t, s, "coder/new", repositoryNamed(1, "coder/new"))
	requireRepositoryNamed(t, s, "coder/old", repositoryNamed(1, "coder/new"))
}

func repositoryByIDReturnsTheLatestNames(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, repositoryNamed(1, "coder/r"), repositoryTime)
	moved := faucet.Repository{ID: 1, OwnerID: 8, OwnerLogin: "acme", FullName: "acme/s"}
	recordDelivered(t, s, moved, repositoryTime.Add(time.Minute))
	got, err := s.RepositoryByID(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, moved, got)
	_, err = s.RepositoryByID(ctx, 2)
	require.ErrorIs(t, err, faucet.ErrUnknownRepository)
}

func repositoryIDsFindsWhatRepositoryByNameFinds(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, repositoryNamed(1, "coder/CI"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(1, "coder/ci-old"), repositoryTime.Add(time.Minute))
	recordDelivered(t, s, repositoryNamed(2, "coder/ci"), repositoryTime.Add(2*time.Minute))
	recordDelivered(t, s, repositoryNamed(3, "coder/before"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(3, "coder/after"), repositoryTime.Add(time.Minute))

	got, err := s.RepositoryIDs(ctx, []string{"coder/ci", "coder/ci-old", "coder/before", "coder/none"})
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"coder/ci": 2, "coder/ci-old": 1, "coder/before": 3}, got)
	got, err = s.RepositoryIDs(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, got)
}

func aDeletedRepositoryKeepsItsNamesUntilAnotherTakesThem(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	requireDeleted := func(want ...int64) {
		t.Helper()
		got, err := s.DeletedRepositories(ctx, []int64{1, 2, 3, 99})
		require.NoError(t, err)
		require.ElementsMatch(t, want, got)
	}
	recordDelivered(t, s, repositoryNamed(1, "coder/app"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(2, "coder/other"), repositoryTime)
	requireDeleted()
	for range 2 {
		require.NoError(t, s.RecordRepositoryDeleted(ctx, 1, repositoryTime.Add(time.Minute)))
	}
	require.NoError(t, s.RecordRepositoryDeleted(ctx, 99, repositoryTime), "one that the store lacks")
	requireDeleted(1)
	requireRepositoryNamed(t, s, "coder/app", repositoryNamed(1, "coder/app"))
	got, err := s.DeletedRepositories(ctx, nil)
	require.NoError(t, err)
	require.Empty(t, got)

	// GitHub can send what happened before the deletion after it.
	recordDelivered(t, s, repositoryNamed(1, "coder/App"), repositoryTime.Add(2*time.Minute))
	requireDeleted(1)
	recordDelivered(t, s, repositoryNamed(3, "coder/app"), repositoryTime.Add(3*time.Minute))
	requireRepositoryNamed(t, s, "coder/app", repositoryNamed(3, "coder/app"))
	requireDeleted(1)
	recordDelivered(t, s, repositoryNamed(1, "coder/app"), repositoryTime.Add(3*time.Minute+30*time.Second))
	requireRepositoryNamed(t, s, "coder/app", repositoryNamed(3, "coder/app"))

	// A deleted repository takes no new name, so this one was restored.
	recordDelivered(t, s, repositoryNamed(1, "coder/app-restored"), repositoryTime.Add(4*time.Minute))
	requireDeleted()
}

// A deletion puts a repository behind the others that hold its name now, and
// not behind one that had the name before it.
func aDeletedRepositoryKeepsAFormerNameThatItHadLast(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, repositoryNamed(1, "coder/old"), repositoryTime)
	recordDelivered(t, s, repositoryNamed(1, "coder/legacy"), repositoryTime.Add(time.Minute))
	recordDelivered(t, s, repositoryNamed(2, "coder/old"), repositoryTime.Add(2*time.Minute))
	recordDelivered(t, s, repositoryNamed(2, "coder/new"), repositoryTime.Add(3*time.Minute))
	require.NoError(t, s.RecordRepositoryDeleted(ctx, 2, repositoryTime.Add(4*time.Minute)))
	requireRepositoryNamed(t, s, "coder/old", repositoryNamed(2, "coder/new"))
}

// A delivery's login for an account that GitHub does not confirm may be a
// rename or an old body sent again, so neither the account nor the account
// that holds that login keeps one. Their rows stay, so their logins are not
// free for an account added without asking. GitHub's answer gives the
// account its login back.
func confirmOwnerTakesGitHubsLoginOrQuarantines(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, faucet.Repository{ID: 1, OwnerID: 7, OwnerLogin: "acme", FullName: "acme/tap"}, repositoryTime)
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 9, Login: "octo"}))

	require.NoError(t, s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "octo"}, noLookup[faucet.Owner]()))
	for _, login := range []string{"acme", "octo"} {
		_, err := s.OwnerByLogin(ctx, login)
		require.ErrorIs(t, err, faucet.ErrUnknownOwner, login)
	}
	requireUnknownName(t, s, "acme/tap")
	got, err := s.OwnerByID(ctx, 7)
	require.ErrorIs(t, err, faucet.ErrQuarantinedOwner)
	require.Equal(t, faucet.Owner{ID: 7, Login: "acme"}, got)
	_, err = s.OwnerByID(ctx, 9)
	require.ErrorIs(t, err, faucet.ErrQuarantinedOwner)

	for _, taken := range []faucet.Owner{{ID: 11, Login: "ACME"}, {ID: 12, Login: "octo"}, {ID: 7, Login: "fresh"}} {
		added, err := s.AddOwner(ctx, taken)
		require.NoError(t, err)
		require.False(t, added, "%+v", taken)
	}
	added, err := s.AddOwner(ctx, faucet.Owner{ID: 13, Login: "fresh"})
	require.NoError(t, err)
	require.True(t, added)

	require.NoError(t, s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "octo"}, answering(faucet.Owner{ID: 8, Login: "acme"})))
	_, err = s.OwnerByID(ctx, 7)
	require.ErrorIs(t, err, faucet.ErrQuarantinedOwner, "an answer of another account is no answer")
	require.NoError(t, s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "octo"}, answering(faucet.Owner{ID: 7, Login: "Acme"})))
	got, err = s.OwnerByLogin(ctx, "acme")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "Acme"}, got)
	requireRepositoryNamed(t, s, "acme/tap", faucet.Repository{ID: 1, OwnerID: 7, OwnerLogin: "Acme", FullName: "Acme/tap"})
	_, err = s.OwnerByID(ctx, 9)
	require.ErrorIs(t, err, faucet.ErrQuarantinedOwner, "the account that held octo stays quarantined until GitHub names it")
}

// Two lookups of one account write GitHub's answers in the order in which
// they asked.
func lookupsOfOneAccountAskGitHubInTurn(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 7, Login: "acme"}))
	asking, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "acme-new"}, lookupBy(func() (faucet.Owner, error) {
			close(asking)
			<-release
			return faucet.Owner{ID: 7, Login: "acme"}, nil
		}))
	}()
	<-asking
	var firstDone atomic.Bool
	second := make(chan error, 1)
	go func() {
		second <- s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "acme-new"}, lookupBy(func() (faucet.Owner, error) {
			if !firstDone.Load() {
				t.Error("the store asked about the account again before it wrote the first answer")
			}
			return faucet.Owner{ID: 7, Login: "acme-new"}, nil
		}))
	}()
	time.Sleep(100 * time.Millisecond)
	firstDone.Store(true)
	close(release)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	got, err := s.OwnerByLogin(ctx, "acme-new")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "acme-new"}, got)
}

// Deliveries that come at once after a rename all name the new login. The
// first one's answer gives it, and the others, which waited for the lock,
// find it and ask nothing.
func confirmOwnerAsksNothingOfAnAccountThatHoldsTheLogin(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 7, Login: "new"}))
	require.NoError(t, s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "new"}, lookupBy(func() (faucet.Owner, error) {
		t.Error("the store asked about an account that holds the login")
		return faucet.Owner{}, errNoAnswer
	})))
	got, err := s.OwnerByID(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "new"}, got)

	require.NoError(t, s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "new"}, noLookup[faucet.Owner]()))
	_, err = s.OwnerByID(ctx, 7)
	require.NoError(t, err, "a call that asks nothing quarantines nothing")
}

// A lookup that waits for another one's lock longer than its Wait gives up
// with ErrNameBusy and changes nothing, so that it stays within its budget.
func aLookupThatWaitsTooLongForTheLockChangesNothing(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 7, Login: "coder"}))
	asking, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "coder-new"}, lookupBy(func() (faucet.Owner, error) {
			close(asking)
			<-release
			return faucet.Owner{}, errNoAnswer
		}))
	}()
	<-asking

	err := s.ConfirmOwner(ctx, faucet.Owner{ID: 7, Login: "coder-other"}, faucet.Lookup[faucet.Owner]{Wait: 50 * time.Millisecond, Ask: func() (faucet.Owner, error) {
		t.Error("the store asked without the lock")
		return faucet.Owner{}, errNoAnswer
	}})
	require.ErrorIs(t, err, faucet.ErrNameBusy)
	got, err := s.OwnerByLogin(ctx, "coder")
	require.NoError(t, err, "the call that gave up quarantines nothing")
	require.Equal(t, faucet.Owner{ID: 7, Login: "coder"}, got)
	close(release)
	require.NoError(t, <-held)
	_, err = s.OwnerByLogin(ctx, "coder")
	require.ErrorIs(t, err, faucet.ErrUnknownOwner, "the lookup that held the lock got no answer")
}

func repositoryByNameIgnoresCaseAndTakesTheLatestHolderOfAName(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, repositoryNamed(1, "coder/faucet"), repositoryTime)
	requireRepositoryNamed(t, s, "Coder/Faucet", repositoryNamed(1, "coder/faucet"))

	// The first repository was deleted with no event that says so, and a new
	// one took its name.
	recordDelivered(t, s, repositoryNamed(2, "coder/Faucet"), repositoryTime.Add(time.Hour))
	requireRepositoryNamed(t, s, "coder/faucet", repositoryNamed(2, "coder/Faucet"))
}

func repositoryByNameOfAnUnseenNameIsUnknown(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, repositoryNamed(1, "coder/faucet"), repositoryTime)
	for _, name := range []string{"coder/fauce", "coder/faucet2", "other/faucet", "coder/%", "coder/_aucet"} {
		requireUnknownName(t, s, name)
	}
}

func recordRepositoryValidatesItsInput(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	for _, bad := range []faucet.Repository{
		{},
		{ID: 1, OwnerID: 7, OwnerLogin: "coder", FullName: "faucet"},
		{ID: 1, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/"},
		{ID: 1, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/a/b"},
		{ID: 1, OwnerID: 7, OwnerLogin: "", FullName: "coder/faucet"},
		{ID: 1, OwnerID: 0, OwnerLogin: "coder", FullName: "coder/faucet"},
		{ID: -1, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/faucet"},
		{ID: 1, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/fau\x00cet"},
	} {
		require.Error(t, s.RecordRepository(ctx, bad, repositoryTime), "%+v", bad)
	}
	requireUnknownName(t, s, "coder/faucet")
}

// A login can move to another account, as when an organization is renamed
// and another takes its old name. The account seen latest under a login
// holds it, and the one that held it before gets it back only from a
// delivery that names it so again.
func ownerByLoginIgnoresCaseAndTakesTheOwnerSeenLatest(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, faucet.Repository{ID: 1, OwnerID: 7, OwnerLogin: "Coder", FullName: "Coder/faucet"}, repositoryTime)
	recordDelivered(t, s, faucet.Repository{ID: 2, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/tap"}, repositoryTime.Add(time.Minute))

	got, err := s.OwnerByLogin(ctx, "CODER")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "coder"}, got, "the login matches in any case, and the latest delivery gives the written login")

	recordDelivered(t, s, faucet.Repository{ID: 3, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/new"}, repositoryTime.Add(time.Hour))
	got, err = s.OwnerByLogin(ctx, "coder")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 9, Login: "coder"}, got, "the account seen latest under the login holds it")
	requireRepositoryNamed(t, s, "coder/new", faucet.Repository{ID: 3, OwnerID: 9, OwnerLogin: "coder", FullName: "coder/new"})
	requireUnknownName(t, s, "coder/faucet")

	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 9, Login: "acme"}))
	_, err = s.OwnerByLogin(ctx, "coder")
	require.ErrorIs(t, err, faucet.ErrUnknownOwner, "the account that gave the login up does not get it back")
	_, err = s.OwnerByID(ctx, 7)
	require.ErrorIs(t, err, faucet.ErrQuarantinedOwner, "the account that gave its login up holds none")
	requireUnknownName(t, s, "coder/tap")

	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 7, Login: "coder"}))
	requireRepositoryNamed(t, s, "coder/tap", faucet.Repository{ID: 2, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/tap"})
}

// An organization's own events name it with no repository.
func recordOwnerNamesAnAccountWithoutARepository(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 5, Login: "Acme"}))
	got, err := s.OwnerByLogin(ctx, "acme")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 5, Login: "Acme"}, got)
	requireUnknownName(t, s, "acme/tap")

	for _, bad := range []faucet.Owner{{}, {ID: 5}, {Login: "acme"}, {ID: -1, Login: "acme"}, {ID: 5, Login: "ac/me"}, {ID: 5, Login: "ac\x00me"}} {
		require.Error(t, s.RecordOwner(ctx, bad), "%+v", bad)
	}
	got, err = s.OwnerByLogin(ctx, "acme")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 5, Login: "Acme"}, got, "a refused owner changes nothing")
}

func ownerByLoginOfAnUnseenLoginIsUnknown(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, repositoryNamed(1, "coder/faucet"), repositoryTime)
	for _, login := range []string{"code", "coder2", "faucet", "c%", "_oder", ""} {
		_, err := s.OwnerByLogin(ctx, login)
		require.ErrorIs(t, err, faucet.ErrUnknownOwner, login)
	}
}

// An account that GitHub renamed sends no event for each of its
// repositories, so only its next delivery tells faucet the new login. From
// then on the old login names no account, while a name of a repository under
// it still finds the repository.
func anOwnerKeepsOnlyTheLoginOfItsLatestDelivery(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	recordDelivered(t, s, faucet.Repository{ID: 100, OwnerID: 7, OwnerLogin: "acme", FullName: "acme/private"}, repositoryTime)
	renamed := faucet.Repository{ID: 100, OwnerID: 7, OwnerLogin: "acme-legacy", FullName: "acme-legacy/private"}
	recordDelivered(t, s, renamed, repositoryTime.Add(time.Hour))

	_, err := s.OwnerByLogin(ctx, "acme")
	require.ErrorIs(t, err, faucet.ErrUnknownOwner, "the old login names no account")
	got, err := s.OwnerByLogin(ctx, "acme-legacy")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "acme-legacy"}, got)
	requireRepositoryNamed(t, s, "acme/private", renamed)
	requireRepositoryNamed(t, s, "ACME-legacy/private", renamed)
	got, err = s.OwnerByID(ctx, 7)
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "acme-legacy"}, got)
	_, err = s.OwnerByID(ctx, 8)
	require.ErrorIs(t, err, faucet.ErrUnknownOwner)
}

// A delivery names an account as it was when GitHub signed it: it may add an
// account that the store lacks, but it moves no login.
func addOwnerAddsAnAccountAndMovesNoLogin(t *testing.T, s faucet.Store) {
	ctx := context.Background()
	require.NoError(t, s.RecordOwner(ctx, faucet.Owner{ID: 7, Login: "acme"}))
	for _, owner := range []faucet.Owner{{ID: 7, Login: "acme-old"}, {ID: 9, Login: "ACME"}} {
		added, err := s.AddOwner(ctx, owner)
		require.NoError(t, err)
		require.False(t, added, "%+v", owner)
	}
	got, err := s.OwnerByLogin(ctx, "acme")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 7, Login: "acme"}, got, "an account with a row keeps its login, and a login that one holds stays with it")
	_, err = s.OwnerByLogin(ctx, "acme-old")
	require.ErrorIs(t, err, faucet.ErrUnknownOwner)

	added, err := s.AddOwner(ctx, faucet.Owner{ID: 9, Login: "octo"})
	require.NoError(t, err)
	require.True(t, added)
	got, err = s.OwnerByLogin(ctx, "octo")
	require.NoError(t, err)
	require.Equal(t, faucet.Owner{ID: 9, Login: "octo"}, got, "an account that the store lacks is added")
	_, err = s.AddOwner(ctx, faucet.Owner{ID: 5, Login: "ac/me"})
	require.Error(t, err)
}

// GitHub sends no repository event when it renames an account, so the row of
// a repository can keep the old login for long. The account's next delivery,
// of any of its repositories, gives it the new login, and a lookup finds each
// of them under the new login and the old one.
func aRepositoryOfARenamedAccountIsFoundUnderItsNewLogin(t *testing.T, s faucet.Store) {
	recordDelivered(t, s, faucet.Repository{ID: 5, OwnerID: 7, OwnerLogin: "old-coder", FullName: "old-coder/quiet"}, repositoryTime)
	recordDelivered(t, s, faucet.Repository{ID: 6, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/busy"}, repositoryTime.Add(time.Hour))
	quiet := faucet.Repository{ID: 5, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/quiet"}
	requireRepositoryNamed(t, s, "coder/quiet", quiet)
	requireRepositoryNamed(t, s, "old-coder/quiet", quiet)

	tap := faucet.Repository{ID: 5, OwnerID: 7, OwnerLogin: "coder", FullName: "coder/tap"}
	recordDelivered(t, s, tap, repositoryTime.Add(2*time.Hour))
	for _, name := range []string{"coder/tap", "coder/quiet", "old-coder/quiet"} {
		requireRepositoryNamed(t, s, name, tap)
	}
}
