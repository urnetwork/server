//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-4 runs a reproducible hosted outage against independent storage services
// and reconciles the real team, signed records, EVS writes and usage ledger.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	day4People       = 20
	day4DefaultSeed  = uint64(410540207)
	day4ClockDriftAt = 45 * time.Minute
)

// The draws select known fixture actors and decide which service comes back
// first. The intervals are on the world's injected schedule clock.
type userDay4Schedule struct {
	seed                                                uint64
	faultAt, firstRestoreAt, secondRestoreAt, removalAt time.Duration
	firstBlock, secondBlock                             string
	evsReader, keyReader, departing, restarting         int
	extraAt                                             time.Duration
	extraBlock                                          string
	extraReader                                         int
	parted, lost, agent                                 int
}

// Draws only safe phase orders and distinct actors. Index zero is the owner.
func planUserDay4(seed uint64) userDay4Schedule {
	random := rand.New(rand.NewPCG(seed, 4))
	people := random.Perm(day4People - 1)
	blocks := []string{WorldBlockEvs, WorldBlockGkm}
	random.Shuffle(len(blocks), func(i, j int) { blocks[i], blocks[j] = blocks[j], blocks[i] })
	schedule := userDay4Schedule{
		seed:            seed,
		faultAt:         time.Duration(10+random.IntN(8)) * time.Minute,
		firstRestoreAt:  time.Duration(23+random.IntN(8)) * time.Minute,
		secondRestoreAt: time.Duration(35+random.IntN(10)) * time.Minute,
		removalAt:       time.Duration(49+random.IntN(8)) * time.Minute,
		firstBlock:      blocks[0], secondBlock: blocks[1],
		evsReader: people[0] + 1, keyReader: people[1] + 1, departing: people[2] + 1, restarting: people[3] + 1,
	}
	// Keep the original replay draws. The added fault has its own reader and
	// occurs after both services are back and before the member removal.
	schedule.extraAt = time.Duration(46+random.IntN(3)) * time.Minute
	schedule.extraBlock = blocks[random.IntN(len(blocks))]
	schedule.extraReader = people[4] + 1
	schedule.parted, schedule.lost, schedule.agent = people[5]+1, people[6]+1, people[7]+1
	return schedule
}

type userDay4Qualification struct {
	Case    string `json:"case"`
	Leg     string `json:"leg"`
	Variant string `json:"variant"`
	Seed    string `json:"seed"`
	Chaos   bool   `json:"chaos"`
	Faults  int    `json:"faults"`
}

// A seed alone also selects a standalone replay. The scheduler supplies the
// leg, variant and chaos mode together with its canonical decimal seed.
func userDay4QualificationFor(t testing.TB, seed uint64) *userDay4Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := strconv.FormatUint(seed, 10)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || os.Getenv(worldBurstSeedEnv) != seedText {
		t.Fatal("the DAY-4 schedule requires the default stack variant, an explicit chaos mode and the effective decimal seed")
	}
	return &userDay4Qualification{Case: "DAY-4", Leg: leg, Variant: variant, Seed: seedText, Chaos: chaos == "1"}
}

// The twenty participants each write actual EVS content. Different participants
// observe the overlapping refusals, and the owner records a note during the cut.
func TestE2eUserDay4(t *testing.T) {
	requireUserSdkFixture(t)
	bursts := DefaultWorldBurstSettings()
	if _, replay := os.LookupEnv(worldBurstSeedEnv); !replay {
		bursts.Seed = day4DefaultSeed
	}
	if bursts.seedError != nil {
		t.Fatal(bursts.seedError)
	}
	schedule := planUserDay4(bursts.Seed)
	closing := newTierWholeClose(t, "DAY-4", false)
	qualification := userDay4QualificationFor(t, bursts.Seed)
	if schedule != planUserDay4(bursts.Seed) {
		t.Fatal("the seed did not reproduce the same fault schedule")
	}
	t.Logf("DAY-4 replay seed %d via %s, outage %s, %s restored %s, %s restored %s, removal %s; EVS reader %d, key reader %d, departing %d with their enclave, restarting %d, parted link %d, lost device %d, second agent %d",
		schedule.seed, worldBurstSeedEnv, schedule.faultAt,
		schedule.firstBlock, schedule.firstRestoreAt, schedule.secondBlock, schedule.secondRestoreAt, schedule.removalAt,
		schedule.evsReader, schedule.keyReader, schedule.departing, schedule.restarting, schedule.parted, schedule.lost, schedule.agent)

	var verifiedExtraFaults int
	e2eTestEnv().Run(t, func(t testing.TB) {
		verifiedExtraFaults = 0
		settings := defaultChurnLoadSettings()
		settings.Seed = schedule.seed
		settings.Bursts = bursts
		settings.EvsDirectory = "bad-day"
		settings.KeyResyncInterval = 15 * time.Second
		settings.Evs.VerifyConcurrency = 4
		settings.RetryTimeout = 90 * time.Second

		worldSettings := DefaultWorldSettings()
		worldSettings.Hosts = defaultE2eHostsSettings()
		worldSettings.Hosts.CaseTimeout = 16 * time.Minute
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		worldSettings.GkmReconciler = settings.Gkm
		// evs stops before the last look, which holds the stored count to the objects in the stores
		worldSettings.EvsPurgeDrainTimeout = 0
		configureComputeLedgerWorld(worldSettings, "")
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 15*time.Minute)
		defer cancel()
		clock := world.T3().Net().Clock()
		computeWorld := attachComputeLedgerWorld(t, world)
		providerWorld := newDirectComputeWorldWithClock(t, ctx, computeWorld, &directFixtureClock{
			schedule: clock, scheduleStart: clock.Now(),
		})
		churnLoadSetKeyResyncInterval(world, settings.KeyResyncInterval)
		origin, err := installGkmConcurrencyOrigin(world)
		if err != nil {
			t.Fatal(err)
		}

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "rehearsal-day"
		teamSettings.OwnerDeviceCount = 2
		teamSettings.OwnerDeviceSettings = providerWorld.configureDirectDevice
		// the two agents claim files in the Team's directory, which holds every agent's runs until the Team shows them
		// (owner decision 1487)
		teamSettings.MemberDeviceSettings = turnOnUserTeamDirectory
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = settings.ConfigBasesPerMinute
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "create the bad-day team", err, nil)
		}
		churn := &churnLoadCase{
			t: t, settings: settings, world: world, origin: origin,
			kindCounts: map[string]int{}, retryCounts: map[string]int{},
		}
		defer churn.release()
		churn.team = churn.addNetwork(team.WorldNetwork, team, true)
		people := enrollUserDay4People(ctx, t, world, team, churn.team, schedule.parted)
		owner, observer := team.Owner.Devices()[0], team.Owner.Devices()[1]
		repo, err := team.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatalf("create the team's shared files repo: %v", err)
		}
		repoId := repo.RepoId()
		for _, person := range people {
			if _, err := team.Grant(ctx, owner, repoId, person.member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatalf("grant the shared writer role to %s: %v", person.member.Name, err)
			}
		}
		// what the Team wrote is its own: no server's store or log may hold it
		private := closing.currentCapture()
		note := "Both storage services were unavailable. " + private.CanaryText("note of the outage")
		churn.team.evs = newEvsConcurrencyRepo(private.CanaryText("shared files"), repoId)
		churn.team.evsCase = &evsConcurrencyCase{t: t, settings: settings.Evs, world: world, repos: []*evsConcurrencyRepo{churn.team.evs}}
		churn.team.configRepoId, err = gkmConcurrencyConfigRepoId(owner)
		if err != nil {
			t.Fatal(err)
		}
		churn.team.directoryRepoId = team.DirectoryId()
		for _, device := range churn.team.everyDevice() {
			device.watch()
		}
		churn.checkKeyConvergence(ctx, "before the outage", false)
		if t.Failed() {
			t.FailNow()
		}
		provider := prepareUserDay4Provider(ctx, providerWorld, team, sidecar.Id(people[schedule.evsReader].member.PersonalNetworkId))
		writer := userDay4Record(ctx, t, owner, true)
		reader := userDay4Record(ctx, t, observer, false)

		start := clock.Now()
		writers := make([]*churnLoadDevice, 0, len(people))
		for _, person := range people {
			writers = append(writers, person.device)
		}
		writeUserDay4Files(ctx, t, churn, "baseline participant writes", writers)
		baseline := churn.team.evs.commitList()
		if len(baseline) != day4People {
			t.Fatalf("%d participants acknowledged baseline writes, want %d", len(baseline), day4People)
		}
		closing.Screens().Showed("the first writer", "the shared file", string(baseline[0].content))

		clock.AdvanceTo(start.Add(userDay4PartedAt))
		partUserDay4Link(ctx, t, churn, people[schedule.parted], people[schedule.evsReader], baseline, func() { clock.AdvanceTo(start.Add(userDay4JoinedAt)) })
		room := openUserDay4Room(ctx, t, churn, team, people[schedule.departing])
		room.read(ctx, t, "before the outage", baseline)
		agents := startUserDay4Agents(ctx, t, repoId, people[schedule.departing], people[schedule.agent])

		evsProbe := people[schedule.evsReader].device
		keyProbe := people[schedule.keyReader].device.device
		checkEvs := openUserDay4EvsProbe(t, churn, evsProbe, baseline)
		checkGkm := openUserDay4GkmProbe(t, keyProbe, churn.team.configRepoId)
		if err := errors.Join(checkEvs(ctx, true), checkGkm(ctx, true)); err != nil {
			t.Fatalf("verify the two healthy flows before the cut: %v", err)
		}
		teamQuota := newUserDay4TeamQuota(ctx, churn, people[schedule.keyReader].device, evsProbe)
		defer teamQuota.close()
		teamQuota.fill(ctx)
		evsRun := world.Block(WorldBlockEvs).RunCount()
		gkmRun := world.Block(WorldBlockGkm).RunCount()
		clock.AdvanceTo(start.Add(schedule.faultAt))
		failProvider, stopProvider := provider.begin(ctx)
		defer stopProvider()
		for _, block := range []string{schedule.firstBlock, schedule.secondBlock} {
			if err := world.Stop(block); err != nil {
				t.Fatalf("stop %s at the shared fault boundary: %v", block, err)
			}
			if _, available := world.Block(block).Status(); available {
				t.Fatalf("%s was still reachable at the shared fault boundary", block)
			}
		}
		failProvider()

		var probed [2]error
		var group sync.WaitGroup
		group.Go(func() { probed[0] = checkEvs(ctx, false) })
		group.Go(func() { probed[1] = checkGkm(ctx, false) })
		// This goes through the same signed outbox that later flushes to EVS.
		refs, appendErr := writer.Writer().Append(&sidecar.RecordDraft{
			Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceObserved, NoSession: true,
			Body: &protocol.CoordinationBody{Text: note},
		})
		group.Wait()
		if err := errors.Join(probed[:]...); err != nil {
			t.Fatalf("the overlapping service cuts did not produce the expected typed refusals: %v", err)
		}
		if appendErr != nil || len(refs) != 1 || refs[0] == nil || refs[0].Spooled || refs[0].LogId != team.DirectoryId() ||
			refs[0].Seq == 0 || refs[0].EntryId == (sidecar.Id{}) {
			t.Fatalf("the owner did not keep one local signed team note during both outages: %v", appendErr)
		}
		agents.claimWhileDown(ctx, t, private.CanaryText("claim of an agent"))
		if _, available := world.Block(WorldBlockGkm).Status(); available {
			t.Fatal("GKM returned before both concurrent observations finished")
		}
		if _, available := world.Block(WorldBlockEvs).Status(); available {
			t.Fatal("EVS returned before both concurrent observations finished")
		}

		clock.AdvanceTo(start.Add(schedule.firstRestoreAt))
		if err := world.Start(schedule.firstBlock); err != nil {
			t.Fatalf("restore only %s: %v", schedule.firstBlock, err)
		}
		if _, available := world.Block(schedule.secondBlock).Status(); available {
			t.Fatalf("%s returned before the scheduled second restoration", schedule.secondBlock)
		}
		if schedule.firstBlock == WorldBlockEvs {
			err = checkEvs(ctx, true)
		} else {
			err = checkGkm(ctx, true)
		}
		if err != nil {
			t.Fatalf("the first restored service did not resume its established work: %v", err)
		}
		clock.AdvanceTo(start.Add(schedule.secondRestoreAt))
		if err := world.Start(schedule.secondBlock); err != nil {
			t.Fatalf("restore %s: %v", schedule.secondBlock, err)
		}
		if world.Block(WorldBlockEvs).RunCount() != evsRun+1 || world.Block(WorldBlockGkm).RunCount() != gkmRun+1 {
			t.Fatal("EVS and GKM did not each start exactly one fresh run on the same stores")
		}
		if err := errors.Join(checkEvs(ctx, true), checkGkm(ctx, true)); err != nil {
			t.Fatalf("the refused operations did not work again after recovery: %v", err)
		}
		room.read(ctx, t, "after the outage", baseline)
		quotaCommits := teamQuota.recover(ctx)
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatalf("flush the note recorded during the outage: %v", err)
		}
		provider.recover(ctx)
		verifyUserDay4Note(ctx, t, reader.Reader(), refs[0], owner.Sidecar().Identity().SidecarId, note)
		agents.handOver(ctx, t, closing)
		// Every seed restores both services by minute 44. The seeded extra cut begins no earlier than minute 46.
		clock.AdvanceTo(start.Add(day4ClockDriftAt))
		if clock.Now().Sub(start) != day4ClockDriftAt {
			t.Fatal("the clock witness fell outside its scheduled minute")
		}
		clockCommit := writeUserDay4ClockRecovery(ctx, t, churn, evsProbe, keyProbe)
		t.Logf("DAY-4 seed %d verified participant %d's clock correction with participant %d at %s through signed ref version %d",
			schedule.seed, schedule.evsReader, schedule.keyReader, day4ClockDriftAt, clockCommit.version)
		if qualification != nil && qualification.Chaos {
			clock.AdvanceTo(start.Add(schedule.extraAt))
			participant := people[schedule.extraReader].device
			checkUserDay4ExtraFault(ctx, t, world, schedule.extraBlock,
				openUserDay4EvsProbe(t, churn, participant, baseline), openUserDay4GkmProbe(t, participant.device, churn.team.configRepoId))
			verifiedExtraFaults++
			t.Logf("DAY-4 seed %d independently verified the %s cut and recovery at %s from participant %d",
				schedule.seed, schedule.extraBlock, schedule.extraAt, schedule.extraReader)
		}

		clock.AdvanceTo(start.Add(48*time.Minute + 30*time.Second))
		// The participant due to restart still holds their original signed baseline.
		checkStoreRead := openUserDay4EvsProbe(t, churn, people[schedule.restarting].device, baseline)
		checkUserDay4StoreLoss(ctx, t, world, team, owner, observer, checkStoreRead)

		clock.AdvanceTo(start.Add(userDay4LostAt))
		replacement := loseUserDay4Device(ctx, t, churn, team, owner, people[schedule.lost], baseline)

		clock.AdvanceTo(start.Add(schedule.removalAt))
		departing := people[schedule.departing]
		departingClient := server.Id(departing.device.device.Sidecar().Identity().ClientId)
		departing.device.stateLock.Lock()
		departing.device.departed = true
		departing.device.stateLock.Unlock()
		team.Retire(room.machine)
		if _, err := team.RemoveMember(ctx, team.Owner, owner, departing.member); err != nil {
			t.Fatalf("file the selected participant's ordinary device and membership removal: %v", err)
		}
		churn.team.removed = append(churn.team.removed, departing.member)
		churn.team.revoked = append(churn.team.revoked, departing.device)
		active, err := churnLoadActiveClientIds(ctx, team.NetworkId)
		if err != nil || active[departingClient] {
			t.Fatalf("the removed member's client remained active in the hosted state: %v", err)
		}
		room.requireGone(ctx, t, team, owner)
		agents.requireOnlyStaying(ctx, t)
		restarted := people[schedule.restarting].device
		restartId := restarted.device.Sidecar().Identity().SidecarId
		if err := restarted.device.Restart(ctx); err != nil {
			t.Fatalf("restart the selected survivor from their local store: %v", err)
		}
		if restarted.device.Sidecar().Identity().SidecarId != restartId {
			t.Fatal("the survivor's restart changed their persisted device identity")
		}
		restarted.watch()
		churn.checkConfigConvergence(ctx, "after member removal and client restart", true)
		churn.checkKeyConvergence(ctx, "after member removal and client restart", true)
		if t.Failed() {
			t.FailNow()
		}

		clock.AdvanceTo(start.Add(time.Hour))
		if clock.Now().Sub(start) != time.Hour {
			t.Fatal("the replay did not end after exactly one fixture hour")
		}
		survivors := slices.DeleteFunc(append(slices.Clone(writers), replacement), func(device *churnLoadDevice) bool {
			return device == departing.device || device == people[schedule.lost].device
		})
		writeUserDay4Files(ctx, t, churn, "survivor writes after recovery", survivors)
		expectedFileCommits := day4People + (day4People - 1) + 1 + quotaCommits // baseline, survivors, clock and quota
		if count := len(churn.team.evs.commitList()); count != expectedFileCommits {
			t.Fatalf("the churn ledger has %d acknowledged commits, want %d", count, expectedFileCommits)
		}
		churn.checkMembership(ctx, "end of the bad day")
		churn.checkEvs(ctx, "end of the bad day", true)
		churn.checkAlarms("end of the bad day")
		verifyUserDay4Note(ctx, t, reader.Reader(), refs[0], owner.Sidecar().Identity().SidecarId, note)
		closing.Screens().Showed("the owner's other device", "the note", note)
		checkUserDay4Ledger(ctx, t, world, team)
		provider.reconcile(ctx)
		closing.leaveOut("the churn ledger counts every acknowledged write, the usage journal every byte and the provider's ledger every charge, each once, in the steps above",
			sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney)
		closing.leaveOut("every live device's verified log is compared with each join, removal and revocation above, and the outage's note with its signer",
			sidecartest.CaseCheckRecord)
		closing.leaveOut("the day's people work through their devices' cores, and the case opens no app", sidecartest.CaseCheckScreen)
		closing.finish(ctx, t)
		t.Logf("DAY-4 replay %d reached its fixture hour with %d original participants and %d verified file commits",
			schedule.seed, len(people), len(churn.team.evs.commitList()))
	})
	if qualification == nil || t.Failed() || t.Skipped() {
		return
	}
	if verifiedExtraFaults > 1 || qualification.Chaos != (verifiedExtraFaults == 1) {
		t.Fatalf("the DAY-4 schedule verified %d extra faults for chaos=%t", verifiedExtraFaults, qualification.Chaos)
	}
	qualification.Faults = verifiedExtraFaults
	payload, err := json.Marshal(qualification)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SIDECAR_E2E_QUALIFICATION %s", payload)
}

// Applies one extra isolated availability fault after the overlapping cut has
// recovered. The untouched service stays readable and keeps its run number.
func checkUserDay4ExtraFault(ctx context.Context, t testing.TB, world *World, block string,
	checkEvs, checkGkm func(context.Context, bool) error) {
	t.Helper()
	peer := WorldBlockEvs
	if block == peer {
		peer = WorldBlockGkm
	}
	probes := map[string]func(context.Context, bool) error{WorldBlockEvs: checkEvs, WorldBlockGkm: checkGkm}
	if err := errors.Join(checkEvs(ctx, true), checkGkm(ctx, true)); err != nil {
		t.Fatalf("both fresh probes must read their signed state before the extra cut: %v", err)
	}
	blocked, unchanged := world.Block(block), world.Block(peer)
	blockedRun, peerRun := blocked.RunCount(), unchanged.RunCount()
	if err := world.Stop(block); err != nil {
		t.Fatalf("stop %s for the independent availability fault: %v", block, err)
	}
	if _, available := blocked.Status(); available {
		t.Fatalf("%s remained available during the independent fault", block)
	}
	if err := errors.Join(probes[block](ctx, false), probes[peer](ctx, true)); err != nil {
		t.Fatalf("the independent %s fault did not refuse its read while %s still served its signed state: %v", block, peer, err)
	}
	if _, available := blocked.Status(); available || unchanged.RunCount() != peerRun {
		t.Fatal("the isolated availability boundary changed before both probes finished")
	}
	if err := world.Start(block); err != nil {
		t.Fatalf("restore %s after the independent fault: %v", block, err)
	}
	if blocked.RunCount() != blockedRun+1 || unchanged.RunCount() != peerRun {
		t.Fatal("the independent recovery did not restart exactly the stopped service")
	}
	if err := errors.Join(checkEvs(ctx, true), checkGkm(ctx, true)); err != nil {
		t.Fatalf("fresh reads did not recover the established signed state after the isolated %s fault: %v", block, err)
	}
}

// A distinct person and the device on which they write their fixture file.
type userDay4Person struct {
	member *WorldTeamMember
	device *churnLoadDevice
	// the device's own link, of the one participant whose link parts
	link *sidecart3.T3DeviceLink
}

// Uses the real invite, app acceptance and signed device admission for each
// member. The second owner device independently reads the owner's record. The
// participant at parted has a link of their own, which the case cuts.
func enrollUserDay4People(ctx context.Context, t testing.TB, world *World, team *WorldTeam, network *churnLoadNetwork, parted int) []*userDay4Person {
	t.Helper()
	people := []*userDay4Person{{member: team.Owner, device: network.owner()}}
	network.enrolled = slices.Clone(network.devices)
	owner := team.Owner.Devices()[0]
	for index := 1; index < day4People; index++ {
		name := fmt.Sprintf("rehearsal-%02d", index+1)
		person, err := world.NewPerson(ctx, name)
		if err != nil {
			t.Fatalf("create the fixture participant %s: %v", name, err)
		}
		invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatalf("invite %s to the team: %v", name, err)
		}
		defer invite.invite.Erase()
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatalf("%s accepts their invitation: %v", name, err)
		}
		if _, err := team.AdmitMember(ctx, owner, member); err != nil {
			t.Fatalf("admit %s in the signed config: %v", name, err)
		}
		var devices []*sidecart3.T3Device
		var link *sidecart3.T3DeviceLink
		if index == parted {
			devices, link, err = enrollUserDay4Linked(ctx, team, member, invite)
		} else {
			devices, err = team.AddMemberDevices(ctx, member, invite, 1)
		}
		if err != nil || len(devices) != 1 {
			t.Fatalf("enroll the fixture device for %s: %v", name, err)
		}
		device := &churnLoadDevice{device: devices[0], member: member, network: network, restartable: true}
		network.devices = append(network.devices, device)
		network.enrolled = append(network.enrolled, device)
		network.joined = append(network.joined, member)
		people = append(people, &userDay4Person{member: member, device: device, link: link})
	}
	if len(team.Members()) != day4People {
		t.Fatalf("the world enrolled %d people, want %d", len(team.Members()), day4People)
	}
	return people
}

// Reuses the churn case's acknowledged-write recovery and exact oracle. The
// four writer lanes each hold one device at a time to bound store contention.
func writeUserDay4Files(ctx context.Context, t testing.TB, churn *churnLoadCase, phase string, writers []*churnLoadDevice) {
	t.Helper()
	const laneCount = 4
	workers := make([]*WorldBurst, 0, laneCount)
	for lane := range laneCount {
		devices := []*churnLoadDevice{}
		for index := lane; index < len(writers); index += laneCount {
			devices = append(devices, writers[index])
		}
		workers = append(workers, &WorldBurst{
			Name: fmt.Sprintf("%s lane %d", phase, lane+1), StepCount: len(devices),
			Step: func(ctx context.Context, index int, _ *rand.Rand) error {
				device := devices[index]
				used, err := device.use(func() error { return churn.evsWrite(ctx, churn.team, device) })
				if !used {
					return fmt.Errorf("the planned writer %s was retired", device.device.Name)
				}
				return err
			},
		})
	}
	phaseSettings := *churn.settings.Bursts
	phaseSettings.PhaseTimeout = 2 * time.Minute
	if err := RunBursts(ctx, t, phase, workers, &phaseSettings); err != nil {
		churn.world.FailProgress(t, phase, err, workers)
	}
	FailBurstErrors(t, workers)
}

// Edits one existing team file and records the recovered commit in the normal churn reconciliation.
func writeUserDay4ClockRecovery(ctx context.Context, t testing.TB, churn *churnLoadCase, writer *churnLoadDevice, reader *sidecart3.T3Device) *evsConcurrencyCommit {
	t.Helper()
	repo := churn.team.evs
	path := churn.evsPath(writer)
	commits := repo.pathCommits()[path]
	if len(commits) != 1 || commits[0].writer != writer.device {
		t.Fatal("the clock witness needs the participant's one acknowledged baseline file")
	}
	baseline := commits[0]
	writer.stateLock.Lock()
	sequence := writer.evsSequence
	writer.evsSequence++
	writer.stateLock.Unlock()
	if sequence != baseline.sequence+1 {
		t.Fatalf("the clock witness reserved file sequence %d after baseline sequence %d", sequence, baseline.sequence)
	}

	clock := &userDay4EvsClock{}
	writerEvs := userDay4ClockWriter(t, writer.device, clock)
	defer writerEvs.Close()
	evs := churn.world.Block(WorldBlockEvs)
	gkm := churn.world.Block(WorldBlockGkm)
	evsRun, gkmRun := evs.RunCount(), gkm.RunCount()
	commit := checkUserDay4ClockDrift(ctx, t, clock, writerEvs.Repo(repo.repoId), reader, baseline, repo.headVersion(),
		evsConcurrencyContent(repo.name, path, sequence))
	if evs.RunCount() != evsRun || gkm.RunCount() != gkmRun {
		t.Fatal("the clock witness changed the running EVS or GKM instance")
	}
	commit.sequence, commit.run = sequence, evsRun
	repo.add(commit)
	return commit
}

// A scope-bound fresh read of this participant's already acknowledged file.
func openUserDay4EvsProbe(t testing.TB, churn *churnLoadCase, participant *churnLoadDevice,
	commits []*evsConcurrencyCommit) func(context.Context, bool) error {
	t.Helper()
	path := churn.evsPath(participant)
	index := slices.IndexFunc(commits, func(commit *evsConcurrencyCommit) bool { return commit.path == path })
	if index < 0 {
		t.Fatalf("no baseline commit for %s", participant.device.Name)
	}
	commit := commits[index]
	evs, err := participant.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repo := evs.Repo(churn.team.evs.repoId)
	return func(ctx context.Context, healthy bool) error {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
		if !healthy {
			refusal, ok := sidecar.EvsErrorOf(err)
			if file != nil || content.Len() != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
				return fmt.Errorf("EVS read while stopped: expected a typed availability refusal, got %v", err)
			}
			t.Logf("the fresh EVS read reported availability failure during the cut: %v", refusal)
			return nil
		}
		if err != nil || file == nil || file.PushId != commit.pushId || file.Version != commit.pathVersion || !bytes.Equal(content.Bytes(), commit.content) {
			return fmt.Errorf("EVS read after the fault boundary: acknowledged signed file differs: %v", err)
		}
		return nil
	}
}

// Uses the participant's real GKM client and verifies their own signed reader
// key against their authorization state before and after the outage.
func openUserDay4GkmProbe(t testing.TB, device *sidecart3.T3Device, configId sidecar.Id) func(context.Context, bool) error {
	t.Helper()
	core := device.Sidecar()
	args, err := core.GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	client, err := sidecar.NewGkmApi(args)
	if err != nil {
		t.Fatal(err)
	}
	client.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configId, Role: sidecar.GkmScopeRoleRead}})
	id := core.Identity().SidecarId
	return func(ctx context.Context, healthy bool) error {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		signed, err := client.ReaderKey(ctx, id)
		if !healthy {
			if signed != nil || !sidecar.IsGkmStatus(err, http.StatusServiceUnavailable) {
				return fmt.Errorf("GKM reader key while stopped: expected a typed availability refusal, got %v", err)
			}
			t.Logf("the signed GKM key read reported availability failure during the cut: %v", err)
			return nil
		}
		if err != nil || signed == nil {
			return fmt.Errorf("GKM reader key after the fault boundary: %v", err)
		}
		_, err = sidecar.GkmAdmittedReaderKey(device.Follower().Client().State(), signed, id, time.Now().UnixMilli())
		return err
	}
}

// Starts the ordinary record over the device's verified member replica.
func userDay4Record(ctx context.Context, t testing.TB, device *sidecart3.T3Device, writing bool) *sidecar.SidecarRecord {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	config := device.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	record, err := device.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(config, evs); err != nil {
		t.Fatal(err)
	}
	if writing {
		if err := record.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the owner's signed outage record: %v", err)
		}
	}
	return record
}

// Verifies exactly one copy of the signed outage note on the independent reader.
func verifyUserDay4Note(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, ref *sidecar.RecordEntryRef, signer sidecar.Id, note string) {
	t.Helper()
	if err := reader.Sync(ctx, ref.LogId); err != nil {
		t.Fatalf("open the recovered signed note on the independent reader: %v", err)
	}
	count := 0
	entries, _ := reader.EntriesOfKinds(ref.LogId, 0, sidecar.RecordKindNote)
	for _, entry := range entries {
		var body protocol.CoordinationBody
		if proto.Unmarshal(entry.Body, &body) != nil || body.GetText() != note {
			continue
		}
		if entry.EntryId != ref.EntryId || entry.Leaf != ref.Leaf || entry.State != sidecar.RecordEntryLive ||
			len(entry.SignedBytes) == 0 || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), signer.Bytes()) {
			t.Fatal("the recovered note's signature, identity or original leaf differed")
		}
		count++
	}
	if count != 1 {
		t.Fatalf("the independent record contains %d copies of the outage note, want one", count)
	}
}

// Drains the EVS meter, then compares the real stored quota and debit journal
// with the nightly object's count and the applied meter total.
func checkUserDay4Ledger(ctx context.Context, t testing.TB, world *World, team *WorldTeam) {
	t.Helper()
	if err := world.Restart(WorldBlockEvs); err != nil {
		t.Fatalf("drain the finished EVS usage window: %v", err)
	}
	worker, err := newEvsConcurrencyWorker(world)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.close()
	counts, err := worker.storedByteCounts(ctx)
	if err != nil {
		t.Fatalf("scan the actual retained objects for the team's stored quota: %v", err)
	}
	ledgers, err := world.ReadLedgers(ctx, time.Time{})
	if err != nil {
		t.Fatalf("flush and read the world's real usage journal: %v", err)
	}
	networkId := team.NetworkId
	ledger := ledgers.Networks[networkId]
	if ledger == nil || ledger.Spent || ledger.BalanceByteCount < 0 {
		t.Fatalf("the team's active balance did not reconcile: %+v", ledger)
	}
	counted := counts[sidecar.Id(networkId)]
	if counted <= 0 || ledger.StoredByteCount != counted {
		t.Fatalf("the team's retained objects and stored quota disagree: nightly=%d, quota=%d", counted, ledger.StoredByteCount)
	}
	// Applied rows come from network_service_usage, independently of the
	// starting and ending transfer balances used to calculate the debit.
	evsMetered := ledgers.Meters.Applied[networkId][sidecar.QuotaMeterEvs]
	if evsMetered <= 0 {
		t.Fatalf("the deployed EVS meter recorded no applied bytes: %s", ledgers.Meters.Describe(networkId))
	}
	if metered := ledgers.Meters.TotalByteCount(networkId); metered != ledger.DebitedByteCount() {
		t.Fatalf("the team was debited %d bytes for %d metered bytes: %s",
			ledger.DebitedByteCount(), metered, ledgers.Meters.Describe(networkId))
	}
	meters := ledgers.Meters.Unapplied[networkId]
	pending := []string{}
	for meter, count := range meters {
		if count != 0 {
			pending = append(pending, fmt.Sprintf("%s=%d", meter, count))
		}
	}
	slices.Sort(pending)
	if len(pending) != 0 {
		t.Fatalf("the team's usage retained unapplied journal entries: %v", pending)
	}
	t.Logf("the team reconciled %d stored bytes and %d metered debit bytes, with %d applied EVS bytes", counted, ledger.DebitedByteCount(), evsMetered)
}
