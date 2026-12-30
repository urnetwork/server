//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Moving a hosted store home as its charges see it (§48.11, §11.13.1's credits row): what a network kept hosted on its
// credits stays charged and reserved until the person moves it, and nothing of the moved repos is charged after.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How many GB the ledger calls what the network stores, and the part of it a moved store may leave at the hosted one:
// the log, its keys and the repos' tombstones.
const (
	featTierGbCount   = 100
	featTierLeftShare = 20
)

// The most repos one of these worlds' hosted stores holds.
const featMoveRepoMaxCount = 100

// What the session Dana keeps weighs, which no compression makes smaller.
const featTierSessionByteCount = 8 * 1024 * 1024

// Dana's network on a compute plan with its store hosted, its laptop a stock `ur` device with one repo, and the
// ledger that charges for it.
type featTierWorld struct {
	*userVariantWorld
	tier    *userTierStorageWorld
	journey *userStore1Journey
	clone   *userStore1Clone
	text    string
	// The ledger's GB is the case's from its first hour on.
	scaled bool
	// what every hour so far cost
	spent int64
}

// The ledger that charges for what the world's networks keep in the hosted store, by the count evs makes of it.
func attachFeatTierLedger(t testing.TB, world *userVariantWorld, usage *sidecart3.EvsUsageRecorder) *userTierStorageWorld {
	t.Helper()
	nightly, err := newWorldNightlyCount(world.World)
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, nightly.close)
	tier := &userTierStorageWorld{
		computeLedgerWorld: attachComputeLedgerWorld(t, world.World), space: world.Space, storage: defaultUserTierStorageSettings(), nightly: nightly, usage: usage,
	}
	installUserTierStorageJobs(t, tier.settings)
	// as in newUserTierStorageWorld: a plan's own storage comes before the credit (owner decision 1341), and a case stores
	// far less than any plan includes
	userVariantCleanup(t, model.Testing_SetNetworkStorageIncluded(0, 0))
	// evs refuses by the ledger's own price of a gigabyte, the case's
	userVariantCleanup(t, model.Testing_SetNetworkStorageLedger(tier.settings))
	return tier
}

// Opens the world with creditNanoUsd bought and the repo's files pushed.
func newFeatTierWorld(ctx context.Context, t testing.TB, world *userVariantWorld, usage *sidecart3.EvsUsageRecorder, run *userVariantRun, git string, privacy *userVariantPrivacy, creditNanoUsd int64) *featTierWorld {
	t.Helper()
	tier := attachFeatTierLedger(t, world, usage)
	world.SignUp(ctx, t)
	world.OpenDevices(ctx, t)
	tier.credit(ctx, world.Network.NetworkId, computemodel.ComputeLotKindPurchase, creditNanoUsd)
	self := &featTierWorld{userVariantWorld: world, tier: tier}
	self.journey = &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Dana", holder: world.Laptop}
	self.journey.repoId = self.journey.makeRepo(ctx, t, world.Laptop, privacy.Capture.CanaryText("the archive's name"))
	self.clone = self.journey.clone(ctx, t, world.Laptop)
	// text no compression makes smaller, from a fixed seed so that it is the same on every run
	source, content := rand.NewChaCha8([32]byte{76}), make([]byte, featTierSessionByteCount)
	if _, err := source.Read(content); err != nil {
		t.Fatal(err)
	}
	self.clone.commit(ctx, t, "session.txt", base64.StdEncoding.EncodeToString(content), "Keep the session")
	self.write(ctx, t, privacy.Canary("the archive's notes"))
	return self
}

// Runs evs's frees of a repo that moved out of the hosted store, which taskworker's evs.shred does and this world has
// none of, over its own queue and a clock of its own: its first pass once the calls in flight have settled, and the
// last for what came late.
func freeFeatMovedRepo(ctx context.Context, t testing.TB, world *World, repoId sidecar.Id) {
	t.Helper()
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	host := *worker.host
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := host.Blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	object, _, err := sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
	if err != nil || object.GetState() != protocol.EvsRepoState_EVS_REPO_MOVED {
		t.Fatalf("the repo that moved home is %s in the hosted store: %v", object.GetState(), err)
	}
	migrationId, err := sidecar.IdFromBytes(object.GetMigrationId())
	if err != nil {
		t.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(time.UnixMilli(object.GetStateMs()).Add(time.Second))
	tasks := sidecartest.NewFakeTasks(clock, sidecartest.NewFaultQueue(), nil)
	host.Clock, host.Tasks = clock, tasks
	deps := &evsservice.EvsShredDeps{
		ShredGroup: func(ctx context.Context, cluster sidecar.BlobCluster, repoId sidecar.Id, final bool) error {
			return gkmservice.ShredGroup(ctx, &host, cluster, repoId, final, nil)
		},
	}
	args := evsservice.EvsShredArgs(repoId, migrationId, false)
	for _, want := range []evsservice.EvsShredOutcome{evsservice.EvsShredWaiting, evsservice.EvsShredFirstPassDone, evsservice.EvsShredFreed} {
		if outcome, err := evsservice.RunShred(ctx, &host, deps, args); err != nil || outcome != want {
			t.Fatalf("evs's frees of the repo that moved home: outcome %d, not %d: %v", outcome, want, err)
		}
		if want == evsservice.EvsShredFreed {
			return
		}
		requests := tasks.AllRequests()
		if len(requests) == 0 || requests[len(requests)-1].Name != evsservice.EvsShredTaskName {
			t.Fatal("evs's frees did not queue their next pass")
		}
		next := requests[len(requests)-1]
		clock.AdvanceTo(next.RunAt)
		args = next.Args
	}
}

// Every repo the hosted store holds as moved out: the ones a person made, the config repo, and what their devices made
// for them, as their vault.
func featMovedRepoIds(ctx context.Context, t testing.TB, world *World) []sidecar.Id {
	t.Helper()
	moved, _ := featHostedRepoIds(ctx, t, world)
	return moved
}

// Every repo the hosted store has a place of: those it holds as moved out, and the others.
func featHostedRepoIds(ctx context.Context, t testing.TB, world *World) ([]sidecar.Id, []sidecar.Id) {
	t.Helper()
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	first, err := worker.host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	places, more, err := first.List(ctx, sidecar.EvsPlaceKeyPrefix, "", featMoveRepoMaxCount)
	if err != nil || more {
		t.Fatalf("the hosted store's repos: %d, more %t: %v", len(places), more, err)
	}
	moved, others := []sidecar.Id{}, []sidecar.Id{}
	for _, info := range places {
		idBytes, err := hex.DecodeString(strings.TrimPrefix(info.Key, sidecar.EvsPlaceKeyPrefix))
		if err != nil {
			t.Fatal(err)
		}
		repoId, err := sidecar.IdFromBytes(idBytes)
		if err != nil {
			t.Fatal(err)
		}
		place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
		if err != nil {
			t.Fatal(err)
		}
		cluster, err := worker.host.Blobs.Cluster(place.ClusterId)
		if err != nil {
			t.Fatal(err)
		}
		object, _, err := sidecar.ReadEvsRepoObject(ctx, cluster, repoId)
		if err != nil {
			t.Fatal(err)
		}
		if object.GetState() == protocol.EvsRepoState_EVS_REPO_MOVED {
			moved = append(moved, repoId)
		} else {
			others = append(others, repoId)
		}
	}
	return moved, others
}

// Adds a line to the notes and pushes it to the store that holds the repo now.
func (self *featTierWorld) write(ctx context.Context, t testing.TB, line string) {
	t.Helper()
	self.text += line + "\n"
	self.clone.commit(ctx, t, "notes.txt", self.text, "Go on with the notes")
	self.clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
}

// One more hour of what the hosted store holds: the bytes counted and what the hour cost.
func (self *featTierWorld) hour(ctx context.Context, t testing.TB) (bytes int64, amount int64) {
	t.Helper()
	networkId := self.Network.NetworkId
	bytes = self.tier.count(ctx, networkId)
	if !self.scaled {
		self.tier.scale(bytes, featTierGbCount)
		self.scaled = true
	}
	before, _, _ := self.tier.charged(ctx, networkId)
	self.tier.hour(ctx)
	self.tier.bookNetworks(ctx, sidecar.Id(networkId))
	after, _, _ := self.tier.charged(ctx, networkId)
	self.spent += after - before
	return bytes, after - before
}

// The plan ends and Pro with it. The hosted copies stay on the network's credits and in use, and nothing moves by itself.
func (self *featTierWorld) endPlan(ctx context.Context, t testing.TB) {
	t.Helper()
	endFeatPlan(ctx, t, self.Network.NetworkId)
	if plan := model.GetNetworkStoragePlan(ctx, self.Network.NetworkId); !plan.OnCredits {
		t.Fatalf("the hosted copies left the network's credits with its plan: %+v", plan)
	}
	self.Laptop.Stop()
	self.Laptop.Start(ctx, t)
	requireFeatStays(ctx, t, self.Laptop)
	if have, want := self.journey.clone(ctx, t, self.Laptop).head(ctx, t), self.clone.head(ctx, t); have != want {
		t.Fatalf("the hosted store the plan left behind reads at %s, not %s", have, want)
	}
}

// Dana runs `ur storage home` on her laptop and it ends with the store there: the repo opens with every commit, and
// the hosted store counts and charges what a moved store leaves alone.
func (self *featTierWorld) moveHome(ctx context.Context, t testing.TB, stored int64) {
	t.Helper()
	laptop, networkId := self.Laptop, self.Network.NetworkId
	bringsFeatStoreHome(ctx, t, laptop)
	self.write(ctx, t, "at home")
	fresh := self.journey.clone(ctx, t, laptop)
	if have, want := fresh.head(ctx, t), self.clone.head(ctx, t); have != want {
		t.Errorf("a new clone from the laptop's own store is at %s, not %s", have, want)
	}
	if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), self.clone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
		t.Errorf("a new clone from the laptop's own store holds %s commits, not %s", have, want)
	}

	freeFeatMovedRepo(ctx, t, self.World, sidecar.Id(self.journey.repoId.Bytes()))
	left, amount := self.hour(ctx, t)
	if stored < left*featTierLeftShare {
		t.Errorf("the hosted store still counts %d of the %d bytes it held", left, stored)
	}
	if want := self.tier.hourPrice(left); amount != want {
		t.Errorf("the hour after the move cost %d nano-USD, not the %d of the %d bytes left", amount, want, left)
	}
	if again, amount := self.hour(ctx, t); left < again || self.tier.hourPrice(left) < amount {
		t.Errorf("a later hour counts %d bytes and costs %d nano-USD, more than the first after the move", again, amount)
	}
	if reserve, want := self.tier.reserve(ctx, networkId), self.tier.reservePrice(left); reserve != nil && want < reserve.AmountNanoUsd {
		t.Errorf("after the move %d nano-USD stay set aside, more than the %d of what is left", reserve.AmountNanoUsd, want)
	}
}

// The settings of a hosted world with the compute ledger beside it, on Community's rules once its plan ended.
func featTierSettings(usage *sidecart3.EvsUsageRecorder) *userVariantSettings {
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Phone = false
	settings.TerminalTimeout = featMoveWholeTimeout
	settings.Configure = append(settings.Configure, configureFeatTierLedger(usage))
	return settings
}

// What a world needs for attachFeatTierLedger.
func configureFeatTierLedger(usage *sidecart3.EvsUsageRecorder) func(*WorldSettings) {
	return func(worldSettings *WorldSettings) {
		configureComputeLedgerWorld(worldSettings, "")
		worldSettings.EvsUsageWindow, worldSettings.EvsUsage = userTierStorageUsageWindow, usage
		// the hours after a restart of evs charge for the bytes its stop left
		worldSettings.EvsPurgeDrainTimeout = 0
	}
}

// Holds the close to what the wizard leaves: each commit once, in the order Dana made them and none that was refused,
// at the one head the laptop's own store serves, her credits less what the hosted store's hours cost, and her notes.
func (self *featTierWorld) arrangeClose(ctx context.Context, t testing.TB, closing *caseClose, creditNanoUsd int64, commits ...string) {
	t.Helper()
	laptop, network := self.Laptop, self.Network
	fresh := self.journey.clone(ctx, t, laptop)
	effects := closing.Effects()
	for index, subject := range commits {
		effects.Did("commit", fmt.Sprintf("%d %s", index+1, subject))
	}
	effects.Read("commit", func(ctx context.Context) ([]string, error) {
		output, err := fresh.try(ctx, "log", "--reverse", "--format=%s")
		made := []string{}
		for subject := range strings.Lines(output) {
			made = append(made, fmt.Sprintf("%d %s", len(made)+1, strings.TrimSpace(subject)))
		}
		return made, err
	})
	effects.Did("ref", "refs/heads/main at "+self.clone.head(ctx, t))
	effects.Read("ref", func(ctx context.Context) ([]string, error) {
		output, err := fresh.try(ctx, "ls-remote", "--refs", "origin")
		refs := []string{}
		for line := range strings.Lines(output) {
			if commit, ref, found := strings.Cut(strings.TrimSpace(line), "\t"); found {
				refs = append(refs, ref+" at "+commit)
			}
		}
		return refs, err
	})
	ledger := closing.computeLedger(network)
	ledger.Moves("credits "+network.Name, network.Name, creditNanoUsd)
	ledger.Moves(computemodel.ComputeChargeKindStorage.String()+" "+network.Name, network.Name, -self.spent)
	screens := closing.Screens()
	screens.Reads(laptop.Name, "notes", func(ctx context.Context) (string, error) { return fresh.try(ctx, "show", "HEAD:notes.txt") })
	screens.Says(laptop.Name, "notes", self.text)
	screens.Reads(laptop.Name, "ur compute status", func(ctx context.Context) (string, error) { return laptop.run(ctx, "compute", "status") })
	// what stays hosted keeps its month's price set aside, and the balance is what is left beside it
	balance := creditNanoUsd - self.spent
	if reserve := self.tier.reserve(ctx, network.NetworkId); reserve != nil {
		balance -= reserve.AmountNanoUsd
	}
	screens.Says(laptop.Name, "ur compute status", "balance    "+sidecar.ComputeMoneyText(balance),
		// storage alone opens no sale (Q-BAL-13), and this world has no model, search or enclave to spend credit on
		"buy        closed: Credit isn't on sale right now.")
	// while the store was hosted, evs took at least the session that no compression made smaller
	closing.expect(&caseNetwork{
		network: network, gone: "the wizard took her files home, and only the laptop's `ur` reads its store", home: true,
		draws: map[string]int64{sidecar.QuotaMeterEvs: featTierSessionByteCount},
	})
	closing.leaveOut("the store and its log ended on the laptop's `ur` alone, which verified them, and HOME-7's moves home are read from a second device",
		sidecartest.CaseCheckRecord)
}

// Runs scenario over a network with creditNanoUsd bought and its files stored.
func runFeatTierWizard(t *testing.T, name string, creditNanoUsd int64, scenario func(ctx context.Context, t testing.TB, world *featTierWorld)) {
	run := newUserVariantRun(t, name, "default")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, name, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		userVariantCleanup(t, model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true}))
		usage := sidecart3.NewEvsUsageRecorder(nil)
		settings := featTierSettings(usage)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		wizard := newFeatTierWorld(ctx, t, world, usage, run, git, privacy, creditNanoUsd)
		scenario(ctx, t, wizard)
		if run.Chaos {
			world.Laptop.Stop()
			world.Laptop.Start(ctx, t)
			usesHome4Store(ctx, t, world.Laptop, world.Laptop)
			run.AddFaults(1)
		}
		privacy.Check(ctx, t)
		wizard.arrangeClose(ctx, t, closing, creditNanoUsd, "Keep the session", "Go on with the notes", "Go on with the notes")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// TIER-19's "a network brings its hosted storage home once its plan has ended, and the charges stop". Dana's store
// costs its hour while her plan stands and after it ended, when its copies stay on her credits. She moves it to her
// laptop with `ur storage home`, and the hours after cost what the log's own copy weighs and no repo.
func TestE2eUserTier19Wizard(t *testing.T) {
	runFeatTierWizard(t, "TIER-19", 20*computemodel.ComputeCreditNanoUsd, func(ctx context.Context, t testing.TB, world *featTierWorld) {
		for _, when := range []string{"on the plan", "after the plan"} {
			stored, amount := world.hour(ctx, t)
			if want := world.tier.hourPrice(stored); amount != want || amount == 0 {
				t.Fatalf("an hour of %d bytes %s cost %d nano-USD, not %d", stored, when, amount, want)
			}
			if when == "on the plan" {
				world.endPlan(ctx, t)
				continue
			}
			world.moveHome(ctx, t, stored)
		}
	})
}

// TIER-27's "her plan ends with the reserve unfunded, and she brings the storage home all the same". Dana's credits
// cover no more than a part of what her stored files set aside, so the hosted store takes no new bytes. Once her plan
// has ended her laptop takes the store home, writes go on there, and the network leaves the hosted store's list.
func TestE2eUserTier27Wizard(t *testing.T) {
	runFeatTierWizard(t, "TIER-27", computemodel.ComputeCreditNanoUsd, func(ctx context.Context, t testing.TB, world *featTierWorld) {
		stored, _ := world.hour(ctx, t)
		listed := func(want bool) {
			t.Helper()
			refusal, err := worldStorageOverLimit(ctx, world.Network.NetworkId)
			if err != nil || (refusal != nil) != want {
				t.Fatalf("the hosted store's list holds %+v for the network, want a row %t (%v)", refusal, want, err)
			}
		}
		listed(true)
		// evs serves on from the list as it stands now
		if err := world.World.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		refused := world.journey.clone(ctx, t, world.Laptop)
		refused.commit(ctx, t, "more.txt", "more than the credits hold\n", "Add a file")
		// git names the quota that evs refused it for, so no other failure reads as this one
		if printed, err := refused.try(ctx, "push", "origin", "HEAD:refs/heads/main"); err == nil || !strings.Contains(printed, "(QUOTA_") {
			t.Fatalf("an unfunded network's push was not refused for its storage: %v, %s", err, printed)
		}
		world.endPlan(ctx, t)
		world.moveHome(ctx, t, stored)
		listed(false)
	})
}
