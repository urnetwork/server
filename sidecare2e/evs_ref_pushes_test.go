//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// What every version of a ref is, read from its log in the store: each push's signed statement, whose window entry names
// it and whose hashes chain from the ref's start to its head.
//
// A ref's versions are not all writes of a file. After a device left, one of the others turns the repo's names to a new
// epoch with a PATH_EPOCH push (DESIGN 11.6), whenever the fold it waits for is paid for, so a check that counts main's
// versions against the writes its devices were answered asks here which versions those are.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// One push of a ref.
type evsRefPush struct {
	version  uint64
	pushId   sidecar.Id
	signerId sidecar.Id
	// C at its version
	chain [sha256.Size]byte
	// a PATH_EPOCH push, which turns the names and writes, moves and removes no file
	turnsNames bool
}

// A ref's pushes as read so far, oldest first from version 1. Safe for concurrent use.
type evsRefPushLog struct {
	// guards the pushes, and is held while the store is read, so devices that ask at once read it once. Nothing that
	// reading the store waits for asks the log
	readLock sync.Mutex
	pushes   []*evsRefPush
}

// The ref's pushes from version 1 through at least version through, read again where the last read ended before it.
func (self *evsRefPushLog) through(ctx context.Context, world *World, repoId sidecar.Id, refId sidecar.Id, through uint64) ([]*evsRefPush, error) {
	self.readLock.Lock()
	defer self.readLock.Unlock()
	if uint64(len(self.pushes)) < through {
		pushes, err := readEvsRefPushes(ctx, world, repoId, refId)
		if err != nil {
			return nil, err
		}
		if uint64(len(pushes)) < through {
			return nil, fmt.Errorf("the store holds %d versions of a ref read at %d", len(pushes), through)
		}
		self.pushes = pushes
	}
	return self.pushes, nil
}

// Every push of refId from version 1 to its head in the store: the head's window's, and before them the log pages'.
func readEvsRefPushes(ctx context.Context, world *World, repoId sidecar.Id, refId sidecar.Id) ([]*evsRefPush, error) {
	host := world.T3().Host()
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		return nil, err
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
	if err != nil {
		return nil, err
	}
	cluster, err := host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		return nil, err
	}
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	head, err := evsservice.NewHeadStore(host.ClockOrReal(), nil, nil, settings, sidecar.NewNoopLogger()).ReadCluster(ctx, cluster, repoId, refId)
	if err != nil {
		return nil, err
	}
	window, err := evsservice.EvsHeadWindow(head.Head)
	if err != nil {
		return nil, err
	}
	windowStart := evsservice.EvsHeadWindowFirstVersion(head.Head)
	pages, records := evsservice.NewLogPageCache(settings), evsservice.NewRecordCache(settings)
	locator := evsservice.NewRecordLocator(host.Blobs, nil)
	pushes := []*evsRefPush{}
	chain := sidecar.EvsChainStart(repoId, refId)
	for version := uint64(1); version <= head.Version(); version += 1 {
		var entry *sidecar.EvsWindowEntry
		var statement *sidecar.EvsStatement
		if version < windowStart {
			page, err := evsservice.ReadLogPage(ctx, pages, cluster, repoId, refId, evsservice.EvsLogPageOf(version))
			if err != nil {
				return nil, fmt.Errorf("version %d's log page: %w", version, err)
			}
			held, statementBytes, ok := page.At(version)
			if !ok {
				return nil, fmt.Errorf("version %d is not in its log page", version)
			}
			if statement, err = sidecar.ParseEvsStatementFormat2(statementBytes); err != nil {
				return nil, fmt.Errorf("version %d's statement: %w", version, err)
			}
			entry = held
		} else {
			if uint64(len(window)) <= version-windowStart {
				return nil, fmt.Errorf("version %d is not in the head's window of %d from %d", version, len(window), windowStart)
			}
			entry = window[version-windowStart]
			record, err := evsservice.ReadRecordLocated(ctx, records, locator, cluster, repoId, refId, entry.Place)
			if err != nil {
				return nil, fmt.Errorf("version %d's record: %w", version, err)
			}
			if statement, err = evsservice.EvsBatchRecordStatement(record); err != nil {
				return nil, fmt.Errorf("version %d's statement: %w", version, err)
			}
		}
		pushId, err := sidecar.IdFromBytes(statement.Push.GetPushId())
		if err != nil {
			return nil, err
		}
		signerId, err := sidecar.IdFromBytes(statement.Push.GetSignerSidecarId())
		if err != nil {
			return nil, err
		}
		if !entry.Names(pushId, statement.Sha256) {
			return nil, fmt.Errorf("version %d's entry names push %s, its statement is push %s's", version, entry.PushId, pushId)
		}
		chain = sidecar.EvsChainNext(chain, pushId, statement.Sha256)
		pushes = append(pushes, &evsRefPush{version: version, pushId: pushId, signerId: signerId, chain: chain, turnsNames: evsPushTurnsNames(statement)})
	}
	headChain, err := sidecar.EvsChainFromBytes(head.Head.GetChain())
	if err != nil {
		return nil, err
	}
	if chain != headChain {
		return nil, fmt.Errorf("the statements of versions 1 to %d do not chain to the head", head.Version())
	}
	return pushes, nil
}

// Holds the acknowledged write to be the newest write of a ref whose head was read at version head: the head stands at
// it, or one version past it by the push that turns the repo's names. The device that turned the repo's key after a
// removal commits that push beside its first write, as soon as evs has folded what stands before it, so a head read
// after the write may name either (DESIGN 11.6, the map and commit rows). One removal turns the names once.
func checkEvsNewestWrite(pushes []*evsRefPush, ack *sidecar.EvsWriteResult, head uint64) error {
	if ack.Version == 0 || head < ack.Version || uint64(len(pushes)) < head || pushes[ack.Version-1].pushId != ack.PushId {
		return fmt.Errorf("head %d does not descend from acknowledgement %d (%s): the ref holds %s", head, ack.Version, ack.PushId, evsRefPushList(pushes))
	}
	if past := pushes[ack.Version:head]; 1 < len(past) || 0 < len(past) && !past[0].turnsNames {
		return fmt.Errorf("head %d is past acknowledgement %d (%s) by %s, want at most one push that turns the names", head, ack.Version, ack.PushId, evsRefPushList(past))
	}
	return nil
}

// The pushes for a failure's words: each one's version, push id and signer, and whether it turns the names.
func evsRefPushList(pushes []*evsRefPush) string {
	words := make([]string, 0, len(pushes))
	for _, push := range pushes {
		word := fmt.Sprintf("version %d (push %s of %s)", push.version, push.pushId, push.signerId)
		if push.turnsNames {
			word += " turning the names"
		}
		words = append(words, word)
	}
	return "[" + strings.Join(words, ", ") + "]"
}

// Whether the push turns the names and nothing else: PATH_EPOCH its one flag, and no path it writes, moves or removes.
func evsPushTurnsNames(statement *sidecar.EvsStatement) bool {
	return statement.Push.GetFlags() == uint32(protocol.EvsPushFlag_EVS_PUSH_PATH_EPOCH) && len(statement.Changes) == 0 &&
		len(statement.ChangedPrefixes) == 0 && len(statement.Push.GetChangesRoot()) == 0
}

// How long the parts of TestE2eTurnedNamesAreNoFilesVersion may be.
type turnedNamesCase struct {
	// the writes of each path before the device leaves
	WriteCount int
	// from the removal until the names turned
	TurnTimeout time.Duration
	Timeout     time.Duration
}

func defaultTurnedNamesCase() *turnedNamesCase {
	return &turnedNamesCase{WriteCount: 2, TurnTimeout: 2 * time.Minute, Timeout: 5 * time.Minute}
}

// After a device left, one of the others turns the names of main with a push of its own, which stands among main's
// versions as no write of anybody's. The check of every acknowledged write (evsConcurrencyCase.verifyDevice) knows it
// for what it is wherever it stands, last or between two writes, and still reports a write committed twice, one that main
// lost, and one that was acknowledged at the very version the names turned at.
func TestE2eTurnedNamesAreNoFilesVersion(t *testing.T) {
	settings := defaultTurnedNamesCase()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := NewWorld(t, DefaultWorldSettings())
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		network, err := world.AddNetwork(ctx, "turned", 3, nil)
		if err != nil {
			world.FailProgress(t, "the network", err, nil)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			world.FailProgress(t, "the shared repo", err, nil)
		}
		awaitWorldRepoKeys(t, ctx, world, network, repoId)
		repo := newEvsConcurrencyRepo("the shared repo", repoId)
		check := &evsConcurrencyCase{t: t, settings: defaultEvsConcurrencySettings(), world: world, repos: []*evsConcurrencyRepo{repo}}
		devices := []*evsConcurrencyDevice{}
		for _, client := range network.Clients[:2] {
			evs, err := client.EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			devices = append(devices, &evsConcurrencyDevice{device: client, client: evs})
		}
		const path = "shared/plan.txt"
		sequence := 0
		write := func(device *evsConcurrencyDevice) {
			t.Helper()
			if err := check.write(ctx, device, repo, path, sequence); err != nil {
				world.FailProgress(t, "a write", err, nil)
			}
			sequence += 1
		}
		verified := func(when string) {
			t.Helper()
			for _, device := range devices {
				for _, err := range check.verifyDevice(ctx, device) {
					t.Errorf("%s: %v", when, err)
				}
			}
			if t.Failed() {
				t.FailNow()
			}
		}
		for range settings.WriteCount {
			for _, device := range devices {
				write(device)
			}
		}
		verified("before anybody left")

		if _, err := network.FileStatement(ctx, network.Clients[0], bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: network.Clients[2].Sidecar().Identity().SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		}); err != nil {
			world.FailProgress(t, "the third device's removal", err, nil)
		}
		// the next write after a removal turns the repo's key, and its writer then turns the names with a push of its own
		write(devices[0])
		written := repo.headVersion()
		awaitWorldPathEpoch(ctx, t, settings.TurnTimeout, network.Clients[0], repoId, path, 2)
		verified("once the names turned")
		refId, err := devices[0].client.Repo(repoId).RefIdOf(ctx, sidecar.EvsMainRefName)
		if err != nil {
			t.Fatal(err)
		}
		turns := func() []uint64 {
			t.Helper()
			pushes, err := readEvsRefPushes(ctx, world, repoId, refId)
			if err != nil {
				t.Fatal(err)
			}
			versions := []uint64{}
			for _, push := range pushes {
				if push.turnsNames {
					versions = append(versions, push.version)
				}
			}
			return versions
		}
		turned := turns()
		if !slices.Equal(turned, []uint64{written + 1}) {
			t.Fatalf("the names turned at main's versions %v, want once, right after the %d writes", turned, written)
		}
		write(devices[1])
		verified("with a write after the turn")

		// what the check has to report, each by a ledger of its own over the same main
		reports := func(what string, change func(ledger *evsConcurrencyRepo), want string) {
			t.Helper()
			ledger := newEvsConcurrencyRepo(repo.name, repoId)
			for _, commit := range repo.commitList() {
				ledger.add(commit)
			}
			change(ledger)
			wrong := &evsConcurrencyCase{t: t, settings: check.settings, world: world, repos: []*evsConcurrencyRepo{ledger}}
			err := errors.Join(wrong.verifyDevice(ctx, devices[0])...)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the check answered %v, want %q in it", what, err, want)
			}
		}
		newest := repo.commitList()[len(repo.commitList())-1]
		reports("a write main lost", func(ledger *evsConcurrencyRepo) {
			lost := *newest
			lost.sequence, lost.version, lost.pathVersion, lost.pushId = newest.sequence+1, newest.version+1, newest.pathVersion+1, sidecar.NewId()
			ledger.add(&lost)
		}, fmt.Sprintf("at main's version %d, its acknowledged commits reaching %d", newest.version, newest.version+1))
		reports("a write acknowledged at the version the names turned at", func(ledger *evsConcurrencyRepo) {
			lost := *newest
			lost.version, lost.pushId = turned[0], sidecar.NewId()
			ledger.add(&lost)
		}, fmt.Sprintf("main version %d turned its names, and ", turned[0]))
		// the same write once more, its writer answered for one of the two
		content := newest.content
		again, err := devices[1].client.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(content), Size: int64(len(content))})
		if err != nil {
			world.FailProgress(t, "the second commit of one write", err, nil)
		}
		reports("a write committed twice", func(*evsConcurrencyRepo) {}, fmt.Sprintf("main version %d is push %s of ", again.Version, again.PushId))
	})
}
