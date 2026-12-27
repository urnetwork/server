//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-5 sends stock Git through separately enrolled writers and the live
// hosted services. The test controls only the private workers' fault schedule.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userStore5WorkerCount     = 20
	userStore5DiskWorkerIndex = 2
	userStore5MainRef         = "refs/heads/main"
	userStore5ProvenanceRef   = "refs/notes/ur"
	userStore5HintBound       = 2 * time.Second
)

// Twenty sidecars each publish and merge two owned changes. Dana's app follows
// three branches and verifies every acknowledged push. A separate device
// rebuilds the same Git object graph after ordinary disagreements and outages.
func TestE2eUserStore5(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore {
		runUserStore5Swarm(t, newUserVariantRun(t, "STORE-5", userVariantStore))
		return
	}
	qualification := readUserStore5Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	closing := newCaseClose(t, "STORE-5", nil)
	requireUserSdkFixture(t)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the paired ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	laptopGit := userStoreLaptopGit(t, gitBinary)
	binDir := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(binary, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	digest, _ := userStoreImportDigest(t, binary)
	t.Logf("ur binary SHA-256 %s", digest)

	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
		defer cancel()
		world, phoneSpace, exporter, disk := userStore5World(ctx, t, binary, closing.join)
		defer world.Close()
		defer exporter.close()
		defer phoneSpace.Close()
		network := userStoreNetwork(ctx, t, world, 1)
		devices, err := network.AddSidecars(ctx, userStore5WorkerCount+2, func(_ string, settings *sidecar.SidecarSettings) {
			settings.UserRoot = userStoreLabelRoot
		})
		if err != nil {
			t.Fatalf("enroll twenty agents, the independent Git reader and the NAS: %v", err)
		}
		if err := network.Admit(ctx, devices); err != nil {
			t.Fatalf("admit the Git devices: %v", err)
		}
		network.Clients = append(network.Clients, devices...)
		phone := openUserSdkPhone(ctx, t, phoneSpace, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		evs := phone.app.GetEvs()
		sdkRepoId := userStoreCreateRepo(ctx, t, network, evs, "Dana's twenty branches")
		userStoreCatchUp(ctx, t, phone)
		repoId, err := sidecar.ParseId(sdkRepoId.String())
		if err != nil {
			t.Fatal(err)
		}

		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s cannot open Dana's repo: %v", device.Name, err)
			}
		}
		origin := newUserStore5Origin(t, world, repoId)
		laptop := newUserStoreGitDevice(ctx, t, network.Owner(), laptopGit, binDir)
		readerDevice, nas := devices[userStore5WorkerCount], devices[userStore5WorkerCount+1]
		reader := newUserStoreGitDevice(ctx, t, readerDevice, gitBinary, binDir)
		remote := "ur://" + laptop.label + "/id:" + repoId.String()
		t.Logf("the laptop runs %s, and the agents and the reader %s", laptop.run("--version"), reader.run("--version"))
		laptop.run("clone", "--quiet", remote, laptop.cloneDir)
		laptop.mount(repoId, "Dana")
		mainId, err := laptop.evs.Repo(repoId).RefIdOf(ctx, sidecar.EvsMainRefName)
		if err != nil {
			t.Fatal(err)
		}
		changes := make(userStoreRepoChanges, 256)
		subscription := evs.AddRepoChangeListener(sdkRepoId, changes)
		defer subscription.Close()
		origin.next.awaitLease(ctx, t, userStoreLease{repoId: sdkRepoId.String(), sidecarId: phone.app.GetSidecarId().String()})
		check := &userStore5Scenario{
			t: t, ctx: ctx, world: world, network: network, origin: origin, changes: changes,
			repoId: repoId, mainId: mainId, laptop: laptop, reader: reader,
			readerDevice: readerDevice, nasDevice: nas, refNames: [][]byte{sidecar.EvsMainRefName},
			versions: map[sidecar.Id]uint64{}, acknowledgments: map[userStore5RefVersion]userStore5Acknowledgment{},
		}
		const seedName, seedBody = "start.txt", "Dana's shared repository\n"
		seed := laptop.commit(seedName, seedBody, "Start Dana's repository")
		seedSigner := network.Owner().Sidecar().Identity().SidecarId
		seedCursor := origin.cursor()
		laptop.git("push", "origin", "HEAD:"+userStore5MainRef)
		check.observe("seed main", seedCursor, userStore5Commit{key: userStore5PushKey{refId: mainId, signerId: seedSigner}, gitId: seed})
		check.mainTip = seed
		phoneRepo := phone.app.Core().EvsClient().Repo(repoId)
		var seedRead bytes.Buffer
		info, err := phoneRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: seedName, Fresh: true}, &seedRead)
		seedAck := check.acknowledgments[userStore5RefVersion{refId: mainId, version: 1}]
		if err != nil || info == nil || seedRead.String() != seedBody || info.RefId != mainId ||
			info.SignerSidecarId != seedSigner || info.PushId != seedAck.push.pushId ||
			info.CommitVersion != seedAck.push.version || info.HeadVersion != seedAck.push.version {
			t.Fatalf("the phone did not verify the seed's signed EVS receipt and exact bytes: %v", err)
		}
		t.Logf("the phone verified the live seed notice and the signed fresh snapshot for main version %d", seedAck.push.version)
		qualification.readBack(check, userStore5AfterMainSeed, sidecar.EvsMainRefName, mainId, seedName, seedBody)
		for index, device := range devices[:userStore5WorkerCount] {
			id := device.Sidecar().Identity().SidecarId
			refName := sidecar.EvsOwnedRefName(id, "work")
			git := newUserStoreGitDevice(ctx, t, device, gitBinary, binDir)
			git.run("clone", "--quiet", remote, git.cloneDir)
			git.mount(repoId, fmt.Sprintf("Agent %02d", index+1))
			userStore5StartQueue(ctx, t, git, false)
			if got := git.git("rev-parse", "HEAD"); got != seed {
				t.Fatalf("agent %d cloned %s, want seed %s", index+1, got, seed)
			}
			refId, err := git.evs.Repo(repoId).RefIdOf(ctx, refName)
			if err != nil || slices.ContainsFunc(check.workers, func(other *userStore5Worker) bool {
				return refId == other.ref || id == other.id
			}) {
				t.Fatalf("agent %d needs a distinct identity and owned ref: %v", index+1, err)
			}
			git.git("switch", "--quiet", "-c", string(refName))
			worker := &userStore5Worker{index: index, device: device, git: git, id: id, ref: refId, name: refName}
			worker.commit(1)
			check.workers = append(check.workers, worker)
			check.refNames = append(check.refNames, refName)
		}
		check.firstBranches()
		followed := []*userStore5Worker{check.workers[0], check.workers[7], check.workers[14]}
		for _, worker := range followed {
			sub, err := phoneRepo.Subscribe(ctx, &sidecar.EvsSubscribeArgs{RefName: worker.name})
			if err != nil {
				t.Fatalf("follow the owned branch on Dana's phone: %v", err)
			}
			defer sub.Close()
		}
		firstMergeRound := time.Now()
		check.raceMain()
		for _, worker := range check.workers[2:] {
			check.mergeMain("first merge round", worker)
		}

		for _, worker := range check.workers {
			worker.commit(2)
		}
		// Begin the next scheduled merge round one minute after the first.
		cadence := time.NewTimer(time.Until(firstMergeRound.Add(time.Minute)))
		defer cadence.Stop()
		select {
		case <-cadence.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		check.disrupt(gitBinary, binDir)
		recovered := followed[1]
		recoveredPath, recoveredBody := recovered.file(2)
		qualification.readBack(check, userStore5AfterBranchRecovery, recovered.name, recovered.ref, recoveredPath, recoveredBody)
		for _, worker := range check.workers {
			check.mergeMain("second merge round", worker)
		}
		for _, worker := range followed {
			path, body := worker.file(2)
			var got bytes.Buffer
			info, err := phoneRepo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: worker.name, Path: path, Fresh: true}, &got)
			if err != nil || info == nil || info.SignerSidecarId != worker.id || got.String() != body {
				t.Fatalf("Dana's phone did not verify the followed branch's last file: %v", err)
			}
		}
		check.refuseOtherBranch()
		check.fullDisk(disk)
		diskWorker := check.workers[userStore5DiskWorkerIndex]
		diskPath, diskBody := diskWorker.file(3)
		qualification.readBack(check, userStore5AfterDiskRecovery, diskWorker.name, diskWorker.ref, diskPath, diskBody)
		check.revokeWriter()
		check.export(ctx, exporter, seedName, seedAck.push)

		capture := world.T3().Net().Capture()
		ownerCore := network.Owner().Sidecar()
		names := map[sidecar.Id]string{
			ownerCore.Identity().SidecarId: "laptop", readerDevice.Sidecar().Identity().SidecarId: "reader",
			nas.Sidecar().Identity().SidecarId: "nas", phone.app.Core().Identity().SidecarId: "phone", check.exporterId: "exporter",
		}
		laptop.git("fetch", "--quiet", "origin", userStore5MainRef)
		refs := closing.Effects()
		refs.Did("ref", userStore5MainRef+" at "+check.mainTip)
		written := len(seedBody)
		for _, worker := range check.workers {
			names[worker.id] = fmt.Sprintf("agent %02d", worker.index+1)
			refs.Did("ref", worker.ownedRef()+" at "+worker.tip)
			for round := range 2 {
				path, body := worker.file(round + 1)
				closing.Plant(capture, "agent's notes", strings.TrimSpace(body))
				closing.Screens().Showed("laptop", path, laptop.git("show", check.mainTip+":"+path))
				closing.Screens().Says("laptop", path, strings.TrimSpace(body))
				written += len(body)
			}
		}
		refs.Read("ref", func(ctx context.Context) ([]string, error) {
			return caseGitRefs(laptop.command("-C", laptop.cloneDir, "ls-remote", "--refs", "origin"))
		})
		closing.expect(&caseNetwork{
			network: network.T3Network, client: network.Owner().Follower().Client(), deviceNames: names,
			files: []*caseRepoFile{{repo: phoneRepo, path: seedName, versions: []*caseFileWrite{{"laptop", written}}}},
			// the export goes to the NAS and back over sockets, and the links decide how much of it the relays carry
			draws: map[string]int64{sidecar.QuotaMeterRelay: 1},
			// everyone but the exporter joined before the first write, and the exporter once the lost device was out; the
			// NAS then has a repo of its own, for the laptop and the reader
			statements: slices.Concat(slices.Repeat([]string{"sidecar_admit by laptop"}, len(names)-2), []string{
				"repo_create by phone", "repo_grant by laptop", "sidecar_revoke by laptop", "sidecar_admit by laptop",
				"repo_create by laptop", "repo_grant by laptop", "repo_grant by laptop",
			}),
		})
		closing.finish(ctx, t)
		qualification.finish(check)
	})
}

const (
	userStore5AfterMainSeed       = "after the main seed"
	userStore5AfterBranchRecovery = "after the owned branch recovery"
	userStore5AfterDiskRecovery   = "after the disk recovery"
)

// Holds the additional readback and outage evidence for the selected hosted seed.
type userStore5Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
	completed  bool
}

// Selects a checkpoint for the stock schedule while keeping ordinary private replays available.
func readUserStore5Qualification(t testing.TB) *userStore5Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("STORE-5 scheduled runs require the hosted stack, an explicit chaos mode and a decimal seed")
	}
	checkpoints := [...]string{userStore5AfterMainSeed, userStore5AfterBranchRecovery, userStore5AfterDiskRecovery}
	return &userStore5Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Reads a signed file on the independently admitted Git reader before and, in
// full qualification, during and after an additional stop of the private EVS.
func (self *userStore5Qualification) readBack(scenario *userStore5Scenario, checkpoint string, refName []byte, refId sidecar.Id,
	path, body string) {
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	t, ctx := scenario.t, scenario.ctx
	t.Helper()
	version := scenario.versions[refId]
	ack, found := scenario.acknowledgments[userStore5RefVersion{refId: refId, version: version}]
	reader := scenario.readerDevice.Sidecar()
	identity := reader.Identity()
	if self.verified || !found || version == 0 || ack.gitId == "" || ack.push.pushId == (sidecar.Id{}) ||
		ack.push.statementHash == ([sha256.Size]byte{}) || identity == nil || !reader.Admitted() ||
		identity.SidecarId == ack.push.key.signerId {
		t.Fatal("the STORE-5 checkpoint needs its own admitted reader and an existing signed Git acknowledgment")
	}
	repo := scenario.reader.evs.Repo(scenario.repoId)
	oid, err := sidecar.EvsGitBlobOid(strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadHead(step, &sidecar.EvsReadArgs{RefName: refName, Path: path, Fresh: true, MaxByteCount: int64(len(body))}, &content)
		return info, content.String(), err
	}
	verify := func() {
		t.Helper()
		info, content, err := read()
		if err != nil || info == nil || info.RefId != refId || info.Path != path || info.PushId != ack.push.pushId ||
			info.SignerSidecarId != ack.push.key.signerId || info.ClientId != ack.push.clientId ||
			info.CommitVersion != version || info.HeadVersion != version || info.GitOid != oid ||
			info.Size != uint64(len(body)) || content != body {
			t.Fatalf("STORE-5 independent reader could not verify the acknowledged signed file %s: %v", checkpoint, err)
		}
	}
	verify()
	evs := scenario.world.Block(WorldBlockEvs)
	wantBefore := 2
	if checkpoint == userStore5AfterMainSeed {
		wantBefore = 1
	}
	if evs == nil || evs.RunCount() != wantBefore {
		t.Fatal("the STORE-5 checkpoint did not start on the scheduled private EVS run")
	}
	if self.chaos {
		if err := scenario.world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop owned EVS for the STORE-5 readback: %v", err)
		}
		info, content, err := read()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if info != nil || content != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("STORE-5 independent reader did not see a retryable EVS 503 with zero bytes %s: %v", checkpoint, err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != wantBefore {
			t.Fatal("the owned EVS changed before the admitted reader observed the outage")
		}
		t.Logf("STORE-5 independent reader observed a retryable EVS 503 with zero bytes %s", checkpoint)
		if err := scenario.world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restore owned EVS on the original private stores: %v", err)
		}
		if evs.RunCount() != wantBefore+1 {
			t.Fatal("owned EVS did not start exactly one new run for the added readout outage")
		}
		verify()
		self.faults++
	}
	self.verified = true
	t.Logf("STORE-5 independent reader verified the same signed file %s at ref %s version %d, push %s, signer %s, client %s, Git commit %s, blob %s, statement SHA-256 %x, content SHA-256 %x",
		checkpoint, refId, version, ack.push.pushId, ack.push.key.signerId, ack.push.clientId, ack.gitId, oid,
		ack.push.statementHash, sha256.Sum256([]byte(body)))
}

// Requires the original EVS restart and the selected additional read outage count.
func (self *userStore5Qualification) finish(scenario *userStore5Scenario) {
	if self == nil {
		return
	}
	t := scenario.t
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm, sockets := scenario.world.Block(WorldBlockEvs), scenario.world.Block(WorldBlockGkm), scenario.world.Block(WorldBlockSockets)
	if !self.verified || self.faults != wantFaults || evs == nil || evs.RunCount() != 2+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 || sockets == nil || sockets.RunCount() != 1 {
		t.Fatalf("STORE-5 read verified=%t with %d added EVS outages, expected %d, the baseline EVS restart and the original GKM and sockets",
			self.verified, self.faults, wantFaults)
	}
	self.completed = true
}

// Reports stock evidence after a successful original journey and its cleanup.
func (self *userStore5Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("STORE-5 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"STORE-5","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// Serve one set of pinned TLS origins. Stock ur uses the private CONNECT
// proxy, and the SDK's separately constructed core dials the TLS ingress.
func userStore5World(ctx context.Context, t testing.TB, binary string, configure ...func(*WorldSettings)) (*World, *sdk.NetworkSpace, *s5NativeUr, *homeStorageFullFault) {
	t.Helper()
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultSidecarSettings()
	if err := table.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	apiOrigin, err := url.Parse(client.ApiUrl)
	if err != nil || !strings.HasPrefix(apiOrigin.Host, "api.") {
		t.Fatalf("the private API origin is invalid: %v", err)
	}
	port, err := strconv.Atoi(apiOrigin.Port())
	if err != nil || port <= 1024 {
		t.Fatal("STORE-5 needs a paired synthetic host table with an unprivileged TLS port")
	}
	for _, host := range table.Hosts {
		if !strings.HasSuffix(host.Host, ".example") || host.Tcp != port {
			t.Fatal("STORE-5 needs matching .example service hosts and ports in its paired host table")
		}
		addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host.Host)
		if err != nil || len(addresses) != 1 || !addresses[0].IP.Equal(net.IPv4(127, 0, 0, 1)) {
			t.Fatalf("the private hosted runner must map %s to IPv4 loopback: %v %v", host.Host, addresses, err)
		}
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", apiOrigin.Port()))
	if err != nil {
		t.Fatalf("bind the private TLS ingress for both the CLI and SDK: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
	settings.T3 = sidecart3.DefaultT3WorldSettings()
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	settings.ProSidecarLimits["config_bases_per_min"] = 6000
	settings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
	settings.T3.Sidecar.ApiOrigin = client.ApiUrl
	settings.T3.Sidecar.AuthOrigin = client.AuthUrl
	settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
	settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
	disk, endpoint := newHomeStorageFullFault(t, settings.T3.Net.MinioEndpoint)
	settings.T3.Net.MinioEndpoint = endpoint
	for _, each := range configure {
		each(settings)
	}
	world := NewWorld(t, settings)
	t.Cleanup(world.Close)

	exporter := startS5NativeUrWithIngress(t, ctx, binary, world, client, listener)
	t.Cleanup(exporter.close)
	if err := exporter.waitReady(ctx); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, line := range exporter.env {
		key, value, _ := strings.Cut(line, "=")
		env[key] = value
	}
	proxy, err := url.Parse(env["HTTPS_PROXY"])
	if err != nil || proxy.Scheme != "http" || proxy.Hostname() != "127.0.0.1" {
		t.Fatalf("the stock daemon has no private CONNECT proxy: %v", err)
	}
	t.Setenv(connect.ExtraRootCAFileEnv, env[connect.ExtraRootCAFileEnv])
	previous := sdk.SetExtenderNetworkClientEnabled(false)
	t.Cleanup(func() { sdk.SetExtenderNetworkClientEnabled(previous) })
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(ctx, client.ApiUrl, client.PlatformUrl, strategy)
	t.Cleanup(space.Close)
	return world, space, exporter, disk
}

// The actors have independent identities, clones and owned refs.
type userStore5Worker struct {
	index     int
	device    *sidecart3.T3Device
	git       *userStoreGitDevice
	id        sidecar.Id
	ref       sidecar.Id
	name      []byte
	tip       string
	mergedTip string
}

func (self *userStore5Worker) file(round int) (string, string) {
	return fmt.Sprintf("agent-%02d-round-%d.txt", self.index+1, round),
		fmt.Sprintf("Agent %02d's notes in round %d\n", self.index+1, round)
}

func (self *userStore5Worker) commit(round int) {
	self.git.git("switch", "--quiet", string(self.name))
	path, body := self.file(round)
	self.tip = self.git.commit(path, body, fmt.Sprintf("Agent %02d round %d", self.index+1, round))
}

func (self *userStore5Worker) ownedRef() string {
	return sidecar.EvsGitRefOfName(self.name)
}

// Starts the real local publication worker, including journal recovery after a kill.
func userStore5StartQueue(ctx context.Context, t testing.TB, git *userStoreGitDevice, reopen bool) {
	t.Helper()
	mounts, err := git.evs.Mounts()
	if err != nil {
		t.Fatal(err)
	}
	if reopen {
		if err := mounts.Load(ctx); err != nil {
			t.Fatalf("reopen the worker's saved mounts and journals: %v", err)
		}
	}
	mounts.StartWorkers()
}

// Observation keys distinguish the two writers that meet at main's head.
type userStore5PushKey struct{ refId, signerId sidecar.Id }

type userStore5RefVersion struct {
	refId   sidecar.Id
	version uint64
}

type userStore5Push struct {
	key           userStore5PushKey
	pushId        sidecar.Id
	clientId      sidecar.Id
	statementHash [sha256.Size]byte
	baseVersion   uint64
	version       uint64
	at            time.Time
	status        int
	refusal       protocol.EvsRefusalCode
	refusalPushId sidecar.Id
}

func (self userStore5Push) refVersion() userStore5RefVersion {
	return userStore5RefVersion{refId: self.key.refId, version: self.version}
}

type userStore5Commit struct {
	key   userStore5PushKey
	gitId string
}

type userStore5Acknowledgment struct {
	push  userStore5Push
	gitId string
}

// The private ingress holds selected requests before real admission. Separate
// releases allow the test to prove other refs progress while one stays parked.
type userStore5Gate struct {
	origin  *userStore5Origin
	entries map[userStore5PushKey]*userStore5GateEntry
	arrived chan userStore5Push
}

type userStore5GateEntry struct {
	// A single attempt can proceed to the real CAS while retries still wait.
	one     chan struct{}
	ready   chan struct{}
	forward bool
	seen    bool
}

type userStore5Origin struct {
	next      *userStoreEvsOrigin
	pushPath  string
	maxBody   int64
	stateLock sync.Mutex
	gate      *userStore5Gate
	offline   map[string]int
	results   []userStore5Push
	changed   chan struct{}
}

func newUserStore5Origin(t testing.TB, world *World, repoId sidecar.Id) *userStore5Origin {
	t.Helper()
	origin := &userStore5Origin{
		next: newUserStoreEvsOrigin(t, world), pushPath: userStorePushPath(repoId),
		maxBody: evsservice.DefaultEvsSettings().PushBodyMaxByteCount, changed: make(chan struct{}),
	}
	api, service := world.T3().Api(), world.Block(WorldBlockEvs).service
	if err := api.ServeService(service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(service, origin); err != nil {
		t.Fatal(err)
	}
	return origin
}

func (self *userStore5Origin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if claims := evsConcurrencyBearerClaims(r); claims != nil {
		offline := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if _, found := self.offline[claims.SidecarId]; !found {
				return false
			}
			self.offline[claims.SidecarId]++
			return true
		}()
		if offline {
			http.Error(w, "the fixture's storage link is down", http.StatusServiceUnavailable)
			return
		}
	}
	if r.Method != http.MethodPost || r.URL.Path != self.pushPath {
		self.next.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, self.maxBody))
	r.Body.Close()
	if err != nil {
		http.Error(w, "the fixture could not read the Git push", http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	request := &protocol.EvsPushRequest{}
	if proto.Unmarshal(body, request) != nil {
		self.next.ServeHTTP(w, r)
		return
	}
	statement, err := sidecar.ParseEvsStatementFormat2(request.GetStatement())
	if err != nil {
		statement, err = sidecar.ParseEvsStatement(request.GetStatement())
	}
	if err != nil {
		self.next.ServeHTTP(w, r)
		return
	}
	refId, refErr := sidecar.IdFromBytes(statement.Push.GetRefId())
	signerId, signerErr := sidecar.IdFromBytes(statement.Push.GetSignerSidecarId())
	pushId, pushErr := sidecar.IdFromBytes(statement.Push.GetPushId())
	clientId, clientErr := sidecar.IdFromBytes(statement.Push.GetClientId())
	if err := errors.Join(refErr, signerErr, pushErr, clientErr); err != nil {
		self.next.ServeHTTP(w, r)
		return
	}
	push := userStore5Push{
		key: userStore5PushKey{refId: refId, signerId: signerId}, pushId: pushId, clientId: clientId,
		statementHash: statement.Sha256, baseVersion: statement.Push.GetBaseVersion(),
	}
	if entry := self.gated(push); entry != nil && !entry.allow(r.Context()) {
		if r.Context().Err() == nil {
			http.Error(w, "the fixture's Git process ended", http.StatusServiceUnavailable)
		}
		return
	}
	recorder := httptest.NewRecorder()
	self.next.ServeHTTP(recorder, r)
	push.status, push.at = recorder.Code, time.Now()
	if push.status == http.StatusOK {
		reply := &protocol.EvsPushReply{}
		if proto.Unmarshal(recorder.Body.Bytes(), reply) == nil {
			push.version = reply.GetVersion()
		}
	} else {
		refusal := &protocol.EvsRefusalReply{}
		if proto.Unmarshal(recorder.Body.Bytes(), refusal) == nil {
			push.refusal = refusal.GetCode()
			push.refusalPushId, _ = sidecar.IdFromBytes(refusal.GetPushId())
		}
	}
	self.stateLock.Lock()
	self.results = append(self.results, push)
	close(self.changed)
	self.changed = make(chan struct{})
	self.stateLock.Unlock()
	for name, values := range recorder.Header() {
		w.Header()[name] = values
	}
	w.WriteHeader(recorder.Code)
	w.Write(recorder.Body.Bytes())
}

func (self *userStore5Origin) arm(keys []userStore5PushKey) *userStore5Gate {
	entries := make(map[userStore5PushKey]*userStore5GateEntry, len(keys))
	for _, key := range keys {
		entries[key] = &userStore5GateEntry{one: make(chan struct{}, 1), ready: make(chan struct{})}
	}
	gate := &userStore5Gate{origin: self, entries: entries, arrived: make(chan userStore5Push, len(entries))}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.gate = gate
	return gate
}

func (self *userStore5Origin) gated(push userStore5Push) *userStore5GateEntry {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.gate == nil {
		return nil
	}
	entry := self.gate.entries[push.key]
	if entry != nil && !entry.seen {
		entry.seen = true
		self.gate.arrived <- push
	}
	return entry
}

func (self *userStore5GateEntry) allow(ctx context.Context) bool {
	select {
	case <-self.ready:
		return self.forward && ctx.Err() == nil
	case <-self.one:
		if ctx.Err() != nil {
			self.one <- struct{}{}
			return false
		}
		return true
	case <-ctx.Done():
		return false
	}
}

func (self *userStore5Gate) forwardOne(key userStore5PushKey) {
	self.entries[key].one <- struct{}{}
}

func (self *userStore5Gate) release(key userStore5PushKey, forward bool) {
	entry := self.entries[key]
	select {
	case <-entry.ready:
		return
	default:
		entry.forward = forward
		close(entry.ready)
	}
}

func (self *userStore5Gate) close() {
	for key := range self.entries {
		self.release(key, false)
	}
	self.origin.stateLock.Lock()
	defer self.origin.stateLock.Unlock()
	if self.origin.gate == self {
		self.origin.gate = nil
	}
}

func (self *userStore5Origin) cursor() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.results)
}

func (self *userStore5Origin) since(cursor int) []userStore5Push {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.results[cursor:])
}

func (self *userStore5Origin) resultChanged() <-chan struct{} {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.changed
}

func (self *userStore5Origin) partition(workers []*userStore5Worker) time.Time {
	offline := map[string]int{}
	for _, worker := range workers {
		offline[worker.id.String()] = 0
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.offline = offline
	return time.Now()
}

type userStore5HealedPartition struct {
	at       time.Time
	requests map[string]int
}

func (self *userStore5Origin) heal() userStore5HealedPartition {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	before := self.offline
	self.offline = nil
	return userStore5HealedPartition{at: time.Now(), requests: before}
}

// One stock Git command in an isolated process group so the fault can stop
// its remote helper as well as Git. The output is read after Wait returns.
type userStore5GitRun struct {
	command *exec.Cmd
	output  bytes.Buffer
	done    chan struct{}
	err     error
}

func userStore5StartGit(ctx context.Context, t testing.TB, git *userStoreGitDevice, ref string) *userStore5GitRun {
	t.Helper()
	device := *git
	device.ctx = ctx
	command := device.command("-C", device.cloneDir, "push", "origin", "HEAD:"+ref)
	active := &userStore5GitRun{command: command, done: make(chan struct{})}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Stdout, command.Stderr = &active.output, &active.output
	command.Cancel = active.kill
	if err := command.Start(); err != nil {
		t.Fatalf("start the stock Git push of %s: %v", ref, err)
	}
	go func() {
		defer close(active.done)
		active.err = command.Wait()
	}()
	return active
}

func (self *userStore5GitRun) kill() error {
	return syscall.Kill(-self.command.Process.Pid, syscall.SIGKILL)
}

func (self *userStore5GitRun) wait(ctx context.Context, t testing.TB) (string, error) {
	t.Helper()
	select {
	case <-self.done:
		return self.output.String(), self.err
	case <-ctx.Done():
		t.Fatalf("wait for stock Git %v: %v", self.command.Args, ctx.Err())
		return "", ctx.Err()
	}
}

// The ledger links notified statements to the actual service replies and
// keeps the stock Git IDs the independent readers must find afterward.
type userStore5Scenario struct {
	t                       testing.TB
	ctx                     context.Context
	world                   *World
	network                 *WorldNetwork
	origin                  *userStore5Origin
	changes                 userStoreRepoChanges
	notices                 map[string]userStoreRepoNotice
	repoId, mainId          sidecar.Id
	laptop, reader          *userStoreGitDevice
	readerDevice, nasDevice *sidecart3.T3Device
	workers                 []*userStore5Worker
	mainTip                 string
	versions                map[sidecar.Id]uint64
	acknowledgments         map[userStore5RefVersion]userStore5Acknowledgment
	refNames                [][]byte
	// the native exporter's, once enrolled
	exporterId sidecar.Id
}

func (self *userStore5Worker) ownedKey() userStore5PushKey {
	return userStore5PushKey{refId: self.ref, signerId: self.id}
}

func userStore5OwnedKeys(workers []*userStore5Worker) []userStore5PushKey {
	keys := make([]userStore5PushKey, 0, len(workers))
	for _, worker := range workers {
		keys = append(keys, worker.ownedKey())
	}
	return keys
}

func userStore5OwnedCommits(workers []*userStore5Worker) []userStore5Commit {
	commits := make([]userStore5Commit, 0, len(workers))
	for _, worker := range workers {
		commits = append(commits, userStore5Commit{key: worker.ownedKey(), gitId: worker.tip})
	}
	return commits
}

func (self *userStore5Gate) await(ctx context.Context, t testing.TB, runs ...*userStore5GitRun) map[userStore5PushKey]userStore5Push {
	t.Helper()
	pushes := make(map[userStore5PushKey]userStore5Push, len(self.entries))
	for len(pushes) < len(self.entries) {
		select {
		case push := <-self.arrived:
			pushes[push.key] = push
		case <-ctx.Done():
			for _, run := range runs {
				select {
				case <-run.done:
					if run.err != nil {
						t.Logf("stock Git %v exited: %v\n%s", run.command.Args, run.err, run.output.String())
					}
				default:
				}
			}
			var missing []userStore5PushKey
			for key := range self.entries {
				if _, arrived := pushes[key]; !arrived {
					missing = append(missing, key)
				}
			}
			t.Fatalf("signed Git pushes did not reach the storage barrier for %+v: %v", missing, ctx.Err())
		}
	}
	return pushes
}

// A reply alone is insufficient. The phone checks the matching signed
// PushId, owner, opaque ref and version, and timestamps app delivery.
func (self *userStore5Scenario) observe(phase string, cursor int, commits ...userStore5Commit) {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, 30*time.Second)
	defer cancel()
	replies := make(map[userStore5PushKey]userStore5Push, len(commits))
	for _, commit := range commits {
		replies[commit.key] = userStore5Push{}
	}
	last := map[userStore5PushKey]userStore5Push{}
	for remaining := len(replies); remaining > 0; {
		changed := self.origin.resultChanged()
		results := self.origin.since(cursor)
		cursor += len(results)
		for _, push := range results {
			old, ok := replies[push.key]
			if !ok {
				continue
			}
			last[push.key] = push
			if push.version == 0 {
				continue
			}
			if push.version != push.baseVersion+1 || (old.version != 0 && old.pushId != push.pushId) {
				self.t.Fatalf("%s advanced a ref unexpectedly: %+v after %+v", phase, push, old)
			}
			if old.version == 0 {
				replies[push.key] = push
				remaining--
			}
		}
		if remaining == 0 {
			break
		}
		select {
		case <-changed:
		case <-ctx.Done():
			var missing []userStore5PushKey
			for key, reply := range replies {
				if reply.version == 0 {
					missing = append(missing, key)
				}
			}
			self.t.Fatalf("%s has no EVS acknowledgment for %+v (last replies %+v): %v", phase, missing, last, ctx.Err())
		}
	}
	if self.notices == nil {
		self.notices = map[string]userStoreRepoNotice{}
	}
	for _, commit := range commits {
		key, push := commit.key, replies[commit.key]
		if previous := self.versions[key.refId]; push.version != previous+1 {
			self.t.Fatalf("%s advanced ref %s from version %d to %d", phase, key.refId, previous, push.version)
		}
		self.versions[key.refId] = push.version
		id := push.pushId.String()
		for self.notices[id].change == nil {
			select {
			case notice := <-self.changes:
				change := notice.change
				if change != nil && change.RepoId != nil && change.RepoId.String() == self.repoId.String() && change.PushId != nil {
					id := change.PushId.String()
					if previous := self.notices[id]; previous.change == nil || notice.at.Before(previous.at) {
						self.notices[id] = notice
					}
				}
			case <-ctx.Done():
				self.t.Fatalf("%s app notice missing for EVS push %s, ref %s, version %d, signer %s (ack at %s, %d other notices buffered): %v",
					phase, id, key.refId, push.version, key.signerId, push.at.Format(time.RFC3339Nano), len(self.notices), ctx.Err())
			}
		}
		notice := self.notices[id]
		delete(self.notices, id)
		change, latency := notice.change, notice.at.Sub(push.at)
		ref, signer := "<missing>", "<missing>"
		if change.RefId != nil {
			ref = change.RefId.String()
		}
		if change.SignerSidecarId != nil {
			signer = change.SignerSidecarId.String()
		}
		refMatches, signerMatches := ref == key.refId.String(), signer == key.signerId.String()
		versionMatches, withinBound := change.Version == int64(push.version), latency <= userStore5HintBound
		if change.Gap || !refMatches || !signerMatches || !versionMatches || !withinBound {
			self.t.Fatalf("%s phone notice for push %s: gap=%t, ref=%s want=%s match=%t, signer=%s want=%s match=%t, version=%d want=%d match=%t, EVS reply=%s SDK callback=%s elapsed=%v bound=%v within=%t",
				phase, id, change.Gap, ref, key.refId, refMatches, signer, key.signerId, signerMatches,
				change.Version, push.version, versionMatches, push.at.Format(time.RFC3339Nano), notice.at.Format(time.RFC3339Nano),
				latency, userStore5HintBound, withinBound)
		}
		self.acknowledgments[push.refVersion()] = userStore5Acknowledgment{push: push, gitId: commit.gitId}
	}
}

func (self *userStore5Scenario) firstBranches() {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, 75*time.Second)
	defer cancel()
	keys := userStore5OwnedKeys(self.workers)
	cursor := self.origin.cursor()
	gate := self.origin.arm(keys)
	defer gate.close()
	driver := self.world.T3().Net().Barriers()
	site := sidecartest.BarrierSite(evsservice.BarrierHeadCasBefore, sidecar.EvsKeyId(self.repoId)+":"+sidecar.EvsKeyId(keys[0].refId))
	if err := driver.Arm(site, "", 0); err != nil {
		self.t.Fatal(err)
	}
	defer func() { _ = driver.Release(site) }()
	runs := make([]*userStore5GitRun, len(self.workers))
	for index, worker := range self.workers {
		runs[index] = userStore5StartGit(ctx, self.t, worker.git, worker.ownedRef())
	}
	for _, push := range gate.await(ctx, self.t, runs...) {
		if push.baseVersion != 0 {
			self.t.Fatal("the first stock Git pushes did not target new owned refs")
		}
	}
	for index, active := range runs {
		if output, err := active.wait(ctx, self.t); err != nil {
			self.t.Fatalf("agent %d could not queue its owned branch: %v\n%s", index+1, err, output)
		}
	}
	gate.forwardOne(keys[0])
	if err := driver.AwaitHeld(ctx, site, ""); err != nil {
		self.t.Fatalf("hold the first branch at the real head CAS: %v", err)
	}
	for _, key := range keys[1:] {
		gate.release(key, true)
	}
	self.observe("first owned wave while the first ref is held", cursor, userStore5OwnedCommits(self.workers[1:])...)
	if !slices.Contains(driver.HeldSites(), site) || slices.ContainsFunc(self.origin.since(cursor), func(push userStore5Push) bool {
		return push.key == keys[0] && push.status == http.StatusOK
	}) {
		self.t.Fatal("the held ref advanced before the nineteen independent refs completed")
	}
	if err := driver.Release(site); err != nil {
		self.t.Fatal(err)
	}
	gate.release(keys[0], true)
	self.observe("first owned wave after release", cursor, userStore5OwnedCommits(self.workers[:1])...)
	self.t.Log("nineteen owned refs advanced while the twentieth waited at its real EVS head CAS")
}

func (self *userStore5Scenario) prepareMerge(worker *userStore5Worker) string {
	self.t.Helper()
	worker.git.git("fetch", "--quiet", "origin", userStore5MainRef+":refs/remotes/origin/main")
	if got := worker.git.git("rev-parse", "refs/remotes/origin/main"); got != self.mainTip {
		self.t.Fatalf("agent %d fetched main %s, want %s", worker.index+1, got, self.mainTip)
	}
	worker.git.git("switch", "--quiet", "--detach", "refs/remotes/origin/main")
	worker.git.git("merge", "--no-ff", "--no-edit", string(worker.name))
	return worker.git.git("rev-parse", "HEAD")
}

func (self *userStore5Scenario) mainKey(worker *userStore5Worker) userStore5PushKey {
	return userStore5PushKey{refId: self.mainId, signerId: worker.id}
}

func (self *userStore5Scenario) raceMain() {
	self.t.Helper()
	ctx, cancel := context.WithTimeout(self.ctx, 45*time.Second)
	defer cancel()
	winner, loser := self.workers[0], self.workers[1]
	winningTip := self.prepareMerge(winner)
	self.prepareMerge(loser)
	winnerKey, loserKey := self.mainKey(winner), self.mainKey(loser)
	cursor := self.origin.cursor()
	gate := self.origin.arm([]userStore5PushKey{winnerKey, loserKey})
	defer gate.close()
	a := userStore5StartGit(ctx, self.t, winner.git, userStore5MainRef)
	b := userStore5StartGit(ctx, self.t, loser.git, userStore5MainRef)
	arrived := gate.await(ctx, self.t, a, b)
	if arrived[winnerKey].baseVersion != self.versions[self.mainId] || arrived[winnerKey].baseVersion != arrived[loserKey].baseVersion {
		self.t.Fatal("the competing merges were not signed on the same main head")
	}
	// Both live pushes carry the same base. Settle one at EVS while the other
	// is paused so the stale request deterministically reaches its CAS check.
	gate.release(winnerKey, true)
	if output, err := a.wait(ctx, self.t); err != nil {
		self.t.Fatalf("the first stock merge did not advance main: %v\n%s", err, output)
	}
	gate.release(loserKey, true)
	refusal, err := b.wait(ctx, self.t)
	if err == nil || (!strings.Contains(refusal, "non-fast-forward") && !strings.Contains(refusal, "fetch first")) {
		self.t.Fatalf("the losing merge did not get stock Git's non-fast-forward: %v\n%s", err, refusal)
	}
	losingPush := arrived[loserKey].pushId
	if !slices.ContainsFunc(self.origin.since(cursor), func(push userStore5Push) bool {
		return push.key == loserKey && push.pushId == losingPush && push.refusalPushId == losingPush &&
			push.status == http.StatusConflict && push.refusal == protocol.EvsRefusalCode_EVS_REFUSAL_NON_FAST_FORWARD
	}) {
		self.t.Fatalf("EVS did not return its typed CAS refusal for the parked merge %s", losingPush)
	}
	self.observe("winning same-base merge", cursor, userStore5Commit{key: winnerKey, gitId: winningTip})
	winner.mergedTip = winner.tip
	self.mainTip = winningTip

	loser.git.git("fetch", "--quiet", "origin", userStore5MainRef+":refs/remotes/origin/main")
	if got := loser.git.git("rev-parse", "refs/remotes/origin/main"); got != self.mainTip {
		self.t.Fatalf("the losing agent fetched %s, want the winning merge %s", got, self.mainTip)
	}
	loser.git.git("merge", "--no-ff", "--no-edit", "refs/remotes/origin/main")
	reconciledTip := loser.git.git("rev-parse", "HEAD")
	cursor = self.origin.cursor()
	loser.git.git("push", "origin", "HEAD:"+userStore5MainRef)
	self.observe("reconciled merge retry", cursor, userStore5Commit{key: loserKey, gitId: reconciledTip})
	loser.mergedTip = loser.tip
	self.mainTip = reconciledTip
}

func (self *userStore5Scenario) mergeMain(phase string, worker *userStore5Worker) {
	self.t.Helper()
	if worker.mergedTip == worker.tip {
		return
	}
	tip := self.prepareMerge(worker)
	cursor := self.origin.cursor()
	worker.git.git("push", "origin", "HEAD:"+userStore5MainRef)
	self.observe(phase, cursor, userStore5Commit{key: self.mainKey(worker), gitId: tip})
	worker.mergedTip = worker.tip
	self.mainTip = tip
}

func (self *userStore5Scenario) publishBranches(ctx context.Context, phase string, cursor int, workers []*userStore5Worker) {
	self.t.Helper()
	runs := make([]*userStore5GitRun, len(workers))
	for index, worker := range workers {
		runs[index] = userStore5StartGit(ctx, self.t, worker.git, worker.ownedRef())
	}
	for index, run := range runs {
		if out, err := run.wait(ctx, self.t); err != nil {
			self.t.Fatalf("agent %d failed to publish its branch: %v\n%s", workers[index].index+1, err, out)
		}
	}
	self.observe(phase, cursor, userStore5OwnedCommits(workers)...)
}

// Three cohorts share just the private fixture. The first loses its real EVS
// route for a minute. The second loses Git and its daemon, then reopens its
// enrolled sidecars on their stores. The third keeps landing Git changes.
func (self *userStore5Scenario) disrupt(gitBinary, binDir string) {
	self.t.Helper()
	var cohorts [3][]*userStore5Worker
	for index, worker := range self.workers {
		cohorts[index%len(cohorts)] = append(cohorts[index%len(cohorts)], worker)
	}
	offline, killed, steady := cohorts[0], cohorts[1], cohorts[2]
	// A shared push waits for EVS, so these real Git processes are still
	// alive when their signed requests are parked. Their owned drafts are local.
	keys := make([]userStore5PushKey, 0, len(killed))
	for _, worker := range killed {
		self.prepareMerge(worker)
		keys = append(keys, self.mainKey(worker))
	}
	ctx, cancel := context.WithTimeout(self.ctx, 2*time.Minute)
	defer cancel()
	cursor := self.origin.cursor()
	cut := self.origin.partition(offline)
	defer self.origin.heal()
	healed := make(chan userStore5HealedPartition, 1)
	timer := time.AfterFunc(time.Until(cut.Add(time.Minute)), func() { healed <- self.origin.heal() })
	defer timer.Stop()
	offlineCtx, cancelOffline := context.WithTimeout(ctx, 15*time.Second)
	defer cancelOffline()
	offlineRuns := make([]*userStore5GitRun, len(offline))
	for index, worker := range offline {
		offlineRuns[index] = userStore5StartGit(offlineCtx, self.t, worker.git, worker.ownedRef())
	}
	gate := self.origin.arm(keys)
	defer gate.close()
	killedRuns := make([]*userStore5GitRun, len(killed))
	for index, worker := range killed {
		killedRuns[index] = userStore5StartGit(ctx, self.t, worker.git, userStore5MainRef)
	}
	gate.await(ctx, self.t, killedRuns...)
	for _, run := range killedRuns {
		if err := run.kill(); err != nil {
			self.t.Fatalf("kill the paused stock Git process group: %v", err)
		}
	}
	for index, run := range killedRuns {
		_, err := run.wait(ctx, self.t)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			self.t.Fatalf("agent %d's Git command did not end by its scheduled kill: %v", killed[index].index+1, err)
		}
		gate.release(keys[index], false)
		killed[index].git.daemon.Close()
	}
	for _, run := range offlineRuns {
		// An owned push can return local success. Only the live EVS replies
		// below establish whether it reached the hosted store.
		run.wait(ctx, self.t)
	}

	self.publishBranches(ctx, "connected cohort during the partition", cursor, steady)
	self.mergeMain("connected cohort main during the partition", steady[0])
	before := self.world.Block(WorldBlockEvs).RunCount()
	if err := self.world.Restart(WorldBlockEvs); err != nil || self.world.Block(WorldBlockEvs).RunCount() != before+1 {
		self.t.Fatalf("restart EVS on its existing store: %v", err)
	}
	for _, worker := range killed {
		select {
		case <-worker.git.daemonDone:
		case <-ctx.Done():
			self.t.Fatalf("agent %d retained its old Git daemon at restart: %v", worker.index+1, ctx.Err())
		}
		clone := worker.git.cloneDir
		if err := worker.device.Restart(ctx); err != nil {
			self.t.Fatalf("reopen agent %d's enrolled sidecar: %v", worker.index+1, err)
		}
		if worker.device.Sidecar().Identity().SidecarId != worker.id {
			self.t.Fatal("reopening a worker changed the owner of its branch")
		}
		worker.git = openUserStoreGitDevice(self.ctx, self.t, worker.device, gitBinary, binDir, filepath.Dir(clone))
		userStore5StartQueue(ctx, self.t, worker.git, true)
		worker.git.git("switch", "--quiet", string(worker.name))
	}
	var recovery userStore5HealedPartition
	select {
	case recovery = <-healed:
	case <-ctx.Done():
		self.t.Fatal(ctx.Err())
	}
	if recovery.at.Sub(cut) < time.Minute {
		self.t.Fatal("the private storage link recovered before its one-minute cut ended")
	}
	for _, worker := range offline {
		if recovery.requests[worker.id.String()] == 0 {
			self.t.Fatalf("the private storage link did not block agent %d", worker.index+1)
		}
	}
	self.requirePartitionReceipts(cursor, cut, recovery.at, offline, steady, keys)
	for _, worker := range slices.Concat(offline, killed) {
		if got := worker.git.git("rev-parse", "HEAD"); got != worker.tip {
			self.t.Fatalf("agent %d lost its draft across the interruption: %s != %s", worker.index+1, got, worker.tip)
		}
	}
	self.publishBranches(ctx, "recovered cohorts after the partition", cursor, slices.Concat(offline, killed))
}

// Use the ingress timestamps after the entire partition has elapsed. The
// connected agents must advance while the cut is active, even if their app
// notifications arrive near the end of the interval.
func (self *userStore5Scenario) requirePartitionReceipts(cursor int, cut, heal time.Time, offline, steady []*userStore5Worker, killed []userStore5PushKey) {
	self.t.Helper()
	blocked := userStore5OwnedKeys(offline)
	progress := append(userStore5OwnedKeys(steady), self.mainKey(steady[0]))
	landed := make(map[userStore5PushKey]bool, len(progress))
	for _, reply := range self.origin.since(cursor) {
		if reply.status != http.StatusOK {
			continue
		}
		if slices.Contains(killed, reply.key) && reply.version > self.versions[self.mainId]-1 {
			self.t.Fatalf("a killed stock Git command advanced its shared ref: %+v", reply)
		}
		if reply.at.Before(cut) || !reply.at.Before(heal) {
			continue
		}
		if slices.Contains(blocked, reply.key) && reply.version == 2 {
			self.t.Fatalf("EVS acknowledged an isolated owned branch before its link healed: %+v", reply)
		}
		if slices.Contains(progress, reply.key) && reply.version == self.versions[reply.key.refId] {
			landed[reply.key] = true
		}
	}
	for _, key := range progress {
		if !landed[key] {
			self.t.Fatalf("connected agent %s did not advance ref %s during the actual partition", key.signerId, key.refId)
		}
	}
}

// Try a real fast-forward of someone else's ref so Git reaches the shipped
// ownership check. The surviving laptop confirms the remote tip stayed put.
func (self *userStore5Scenario) refuseOtherBranch() {
	self.t.Helper()
	writer, other := self.workers[0], self.workers[1]
	tracking := "refs/remotes/origin/" + string(other.name)
	writer.git.git("fetch", "--quiet", "origin", other.ownedRef()+":"+tracking)
	if got := writer.git.git("rev-parse", tracking); got != other.tip {
		self.t.Fatalf("the ownership check fetched %s, want the acknowledged tip %s", got, other.tip)
	}
	writer.git.git("switch", "--quiet", "--detach", tracking)
	writer.git.commit("wrong-branch.txt", "This file belongs in the writer's own branch\n", "Attempt to update a different branch")
	out, err := writer.git.command("-C", writer.git.cloneDir, "push", "origin", "HEAD:"+other.ownedRef()).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "another sidecar's ref") {
		self.t.Fatalf("the stock Git receiver did not enforce branch ownership: %v\n%s", err, out)
	}
	self.requireRemoteTip(other.ownedRef(), other.tip)
	writer.git.git("switch", "--quiet", string(writer.name))
}

func (self *userStore5Scenario) requireRemoteTip(ref, tip string) {
	self.t.Helper()
	if output := self.laptop.git("ls-remote", "origin", ref); output != tip+"\t"+ref {
		self.t.Fatalf("the independent laptop sees %s for %s, want %s", output, ref, tip)
	}
}

// A single private S3 head CAS returns the store's disk-full response. The
// unchanged durable head is checked while the fault is still in effect.
func (self *userStore5Scenario) fullDisk(fault *homeStorageFullFault) {
	self.t.Helper()
	worker := self.workers[userStore5DiskWorkerIndex]
	worker.commit(3)
	self.publishBranches(self.ctx, "disk-full scenario's owned commit", self.origin.cursor(), []*userStore5Worker{worker})
	tip := self.prepareMerge(worker)
	headKey := evsservice.HeadKey(self.repoId, self.mainId)
	cluster, err := self.world.T3().Host().Blobs.FirstCluster()
	if err != nil {
		self.t.Fatal(err)
	}
	headVersion := func() uint64 {
		object, err := cluster.Get(self.ctx, headKey)
		if err != nil {
			self.t.Fatal(err)
		}
		defer object.Body.Close()
		body, err := io.ReadAll(io.LimitReader(object.Body, evsservice.EvsHeadMaxByteCount+1))
		if err != nil {
			self.t.Fatal(err)
		}
		head, err := evsservice.ParseEvsHead(body)
		if err != nil {
			self.t.Fatal(err)
		}
		return head.GetVersion()
	}
	before := headVersion()
	if before != self.versions[self.mainId] {
		self.t.Fatalf("the durable main is at version %d, want %d", before, self.versions[self.mainId])
	}
	cursor := self.origin.cursor()
	refusals := fault.refusals.Load()
	fault.target.Store(&homeStorageHeadFault{key: headKey, version: before + 1})
	defer fault.target.Store(nil)
	ctx, cancel := context.WithTimeout(self.ctx, 20*time.Second)
	defer cancel()
	attempt := userStore5StartGit(ctx, self.t, worker.git, userStore5MainRef)
	if output, err := attempt.wait(self.ctx, self.t); err == nil || fault.refusals.Load() <= refusals {
		self.t.Fatalf("the armed disk-full path acknowledged a write or missed the private store: %v\n%s", err, output)
	}
	if got := headVersion(); got != before {
		self.t.Fatalf("disk exhaustion advanced the durable head to %d", got)
	}
	self.requireRemoteTip(userStore5MainRef, self.mainTip)
	fault.target.Store(nil)
	worker.git.git("push", "origin", "HEAD:"+userStore5MainRef)
	self.observe("disk-full recovery merge", cursor, userStore5Commit{key: self.mainKey(worker), gitId: tip})
	if got := headVersion(); got != before+1 {
		self.t.Fatalf("the ordinary retry advanced the ref to %d, want %d", got, before+1)
	}
	worker.mergedTip = worker.tip
	self.mainTip = tip
}

// The ordinary removal is filed while the selected stock Git push is held
// before service admission. The real gate sees the new signed projection.
func (self *userStore5Scenario) revokeWriter() {
	self.t.Helper()
	worker := self.workers[len(self.workers)-1]
	previousTip := worker.tip
	worker.commit(3)
	self.prepareMerge(worker)
	key := self.mainKey(worker)
	ctx, cancel := context.WithTimeout(self.ctx, time.Minute)
	defer cancel()
	cursor := self.origin.cursor()
	gate := self.origin.arm([]userStore5PushKey{key})
	defer gate.close()
	active := userStore5StartGit(ctx, self.t, worker.git, userStore5MainRef)
	held := gate.await(ctx, self.t, active)[key]
	self.network.Retire(worker.device)
	pin, err := self.network.FileStatement(ctx, self.network.Owner(), bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
		SidecarId: worker.id.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
	})
	if err != nil {
		self.t.Fatalf("remove the enrolled worker through the normal authority: %v", err)
	}
	if err := self.world.T3().SyncGates(ctx, self.network.NetworkId, pin.GetVersion()); err != nil {
		self.t.Fatalf("observe removal through the service's real gate: %v", err)
	}
	gate.release(key, true)
	out, err := active.wait(ctx, self.t)
	if err == nil {
		self.t.Fatalf("Git reported success for a removed agent: %s", out)
	}
	denied := false
	for _, reply := range self.origin.since(cursor) {
		if reply.key != key {
			continue
		}
		if reply.version != 0 {
			self.t.Fatal("a removed agent advanced the shared ref")
		}
		if reply.pushId == held.pushId &&
			(reply.status == http.StatusForbidden && reply.refusal == protocol.EvsRefusalCode_EVS_REFUSAL_SCOPE ||
				reply.status == http.StatusUnauthorized && reply.refusal == protocol.EvsRefusalCode_EVS_REFUSAL_UNAUTHENTICATED) {
			denied = true
		}
	}
	if !denied {
		self.t.Fatalf("the parked push did not return an authorization refusal from EVS: %s", out)
	}
	worker.tip = previousTip
	self.requireRemoteTip(userStore5MainRef, self.mainTip)
	self.requireRemoteTip(worker.ownedRef(), previousTip)
}

// Use the shipped CLI's export RPC. A fresh hosted device and a stock mirror
// independently recover every named ref and its reachable Git objects.
func (self *userStore5Scenario) export(ctx context.Context, exporter *s5NativeUr, seedPath string, seedPush userStore5Push) {
	self.t.Helper()
	binding := enrollS5NativeUr(self.t, ctx, exporter, self.world, self.network)
	self.exporterId = binding.SidecarId
	owner := self.network.Owner()
	approval, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: binding.SidecarId, MemberId: self.network.MemberId(), IdentityPublicKey: binding.IdentityPublicKey,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if err := owner.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		self.t.Fatal(err)
	}
	pin := owner.Follower().Client().Pin().GetVersion()
	if err := s5Wait(ctx, func() error { return exporter.status(ctx, pin) }); err != nil {
		self.t.Fatalf("the real exporter did not follow the signed repo permissions: %v", err)
	}
	// A standing signed config pin does not prove that the exporter can
	// resolve the repo's named refs. Use the already verified seed to make
	// that readiness observable through the same native daemon.
	started := time.Now()
	pendingCount, err := waitUserStore5NativeSeed(ctx, s5Wait, exporter.run, self.repoId.String(),
		string(sidecar.EvsMainRefName), seedPath, seedPush.key.signerId.String(), seedPush.version)
	if err != nil {
		self.t.Fatalf("the real exporter did not verify the signed seed history: %v", err)
	}
	self.t.Logf("the native exporter verified the kept signed seed for repo %s ref %s path %q version 1 at ref version %d by sidecar %s after %d pending key responses in %s",
		self.repoId, sidecar.EvsMainRefName, seedPath, seedPush.version, seedPush.key.signerId, pendingCount, time.Since(started))
	native := filepath.Join(self.t.TempDir(), "dana.git")
	args := []string{"evs", "export", self.repoId.String(), native}
	for _, name := range self.refNames {
		args = append(args, "--ref="+string(name))
	}
	if report, err := exporter.run(ctx, args...); err != nil || strings.Contains(report, " refused:") {
		self.t.Fatalf("stock ur evs export did not recover the whole repo: %v\n%s", err, report)
	}

	witness := filepath.Join(self.t.TempDir(), "verified.git")
	export, err := self.reader.evs.Repo(self.repoId).Export(ctx, &sidecar.EvsExportArgs{Dir: witness, RefNames: self.refNames})
	if err != nil || export == nil || len(export.Refs) != len(self.refNames) {
		self.t.Fatalf("the independent reader could not export every ref: %+v, %v", export, err)
	}
	for _, ref := range export.Refs {
		if ref.Rewritten != 0 || len(ref.Refused) != 0 {
			self.t.Fatalf("the independent reader rewrote or refused history: %+v", ref)
		}
	}
	self.reconcileAcknowledgments()
	branchTips := map[string]string{userStore5MainRef: self.mainTip}
	for _, worker := range self.workers {
		branchTips[worker.ownedRef()] = worker.tip
	}
	branchRefs := slices.Sorted(maps.Keys(branchTips))
	branchObjects := userStore5GitObjectIds(self.laptop, native, branchRefs...)
	noteTip, noteObjects := self.checkExportProvenance(native)
	exportTips := maps.Clone(branchTips)
	exportTips[userStore5ProvenanceRef] = noteTip
	exportObjects := slices.Concat(branchObjects, noteObjects)
	slices.Sort(exportObjects)
	for _, directory := range []string{native, witness} {
		self.checkGit(directory, exportTips, exportObjects)
	}
	self.t.Logf("both hosted exports have the same %d branch object IDs and %d provenance object IDs for %d signed pushes",
		len(branchObjects), len(noteObjects), len(self.acknowledgments))
	// The live Git remote advertises the repo's own refs. The plain-Git
	// export also creates the signed provenance ref described in §11.12.
	mirror := filepath.Join(self.t.TempDir(), "mirror.git")
	remote := "ur://" + self.reader.label + "/id:" + self.repoId.String()
	self.reader.run("clone", "--quiet", "--mirror", remote, mirror)
	self.checkGit(mirror, branchTips, branchObjects)
	self.t.Logf("the live Git mirror has the same %d branch object IDs across %d refs", len(branchObjects), len(branchTips))
	self.nas(ctx, native, exportTips, exportObjects)
	self.t.Logf("the independent reader recovered all %d export object IDs from the NAS fixture after its cap refused a write and it reopened", len(exportObjects))
}

// Reconcile every successful ingress reply against the covered ref versions
// and Git tips. A retransmission may repeat exactly the same signed receipt.
func (self *userStore5Scenario) reconcileAcknowledgments() {
	self.t.Helper()
	wantedVersions := map[sidecar.Id]uint64{self.mainId: 1 + 2*userStore5WorkerCount + 1}
	for _, worker := range self.workers {
		wantedVersions[worker.ref] = 2
	}
	wantedVersions[self.workers[userStore5DiskWorkerIndex].ref]++
	if !maps.Equal(self.versions, wantedVersions) {
		self.t.Fatalf("the verified ref versions are %v, want %v", self.versions, wantedVersions)
	}
	// The seed, both rounds of owned changes and main merges, then the disk
	// recovery's owned change and merge. A merge can have other local parents.
	wantedCount := 1 + 4*userStore5WorkerCount + 2
	seen := make(map[userStore5RefVersion]bool, wantedCount)
	pushIds := make(map[sidecar.Id]userStore5RefVersion, wantedCount)
	for _, reply := range self.origin.since(0) {
		if reply.status != http.StatusOK {
			continue
		}
		slot := reply.refVersion()
		ack, found := self.acknowledgments[slot]
		if !found || reply.version == 0 || reply.version != reply.baseVersion+1 || reply.pushId == (sidecar.Id{}) ||
			ack.push.pushId != reply.pushId || ack.push.key != reply.key || ack.push.baseVersion != reply.baseVersion ||
			ack.push.clientId != reply.clientId || ack.push.statementHash != reply.statementHash {
			self.t.Fatalf("unexpected or competing EVS acknowledgment %+v for verified receipt %+v", reply, ack)
		}
		if previous, found := pushIds[reply.pushId]; found && previous != slot {
			self.t.Fatalf("EVS acknowledged push %s at both %+v and %+v", reply.pushId, previous, slot)
		}
		pushIds[reply.pushId] = slot
		seen[slot] = true
	}
	if len(seen) != wantedCount || len(self.acknowledgments) != wantedCount {
		self.t.Fatalf("got %d unique signed replies and %d verified app notices, want %d of each",
			len(seen), len(self.acknowledgments), wantedCount)
	}
	gitIds := make(map[string]userStore5RefVersion, wantedCount)
	for slot, ack := range self.acknowledgments {
		if previous, found := gitIds[ack.gitId]; found || ack.gitId == "" {
			self.t.Fatalf("acknowledged versions %+v and %+v need distinct stock Git commits, got %q", slot, previous, ack.gitId)
		}
		gitIds[ack.gitId] = slot
	}
}

func userStore5GitObjectIds(git *userStoreGitDevice, directory string, refs ...string) []string {
	args := []string{"-C", directory, "rev-list", "--objects", "--no-object-names"}
	objects := strings.Fields(git.run(append(args, refs...)...))
	slices.Sort(objects)
	return objects
}

// A clean export has one note per acknowledged tip, held under a single
// notes tree and commit. Bind its Signed EvsPush to the receipt ledger.
func (self *userStore5Scenario) checkExportProvenance(directory string) (string, []string) {
	self.t.Helper()
	git := self.laptop
	acknowledgments := make(map[string]userStore5Push, len(self.acknowledgments))
	for _, ack := range self.acknowledgments {
		acknowledgments[ack.gitId] = ack.push
	}
	noteTip := git.run("-C", directory, "rev-parse", "--verify", userStore5ProvenanceRef+"^{commit}")
	noteTree := git.run("-C", directory, "rev-parse", "--verify", userStore5ProvenanceRef+"^{tree}")
	noteObjects := []string{noteTip, noteTree}
	listing := git.run("-C", directory, "notes", "--ref="+userStore5ProvenanceRef, "list")
	for _, row := range strings.Split(listing, "\n") {
		blobId, gitId, separated := strings.Cut(row, " ")
		push, found := acknowledgments[gitId]
		if !separated || !found {
			self.t.Fatalf("%s has an unexpected provenance note %q", directory, row)
		}
		body := git.run("-C", directory, "cat-file", "blob", blobId)
		prefix := fmt.Sprintf("ur push %x\nsigner %x\nclient %x\nversion %d\nstatement ",
			push.pushId[:], push.key.signerId[:], push.clientId[:], push.version)
		encoded, matches := strings.CutPrefix(body, prefix)
		statement, err := base64.StdEncoding.DecodeString(encoded)
		if !matches || err != nil || sha256.Sum256(statement) != push.statementHash {
			self.t.Fatalf("%s provenance for Git commit %s differs from signed push %s at version %d", directory, gitId, push.pushId, push.version)
		}
		delete(acknowledgments, gitId)
		noteObjects = append(noteObjects, blobId)
	}
	if len(acknowledgments) != 0 {
		self.t.Fatalf("%s is missing provenance for Git commits %v", directory, slices.Sorted(maps.Keys(acknowledgments)))
	}
	slices.Sort(noteObjects)
	if got := userStore5GitObjectIds(git, directory, userStore5ProvenanceRef); !slices.Equal(got, noteObjects) {
		self.t.Fatalf("%s provenance ref reaches %v, want exactly %v", directory, got, noteObjects)
	}
	return noteTip, noteObjects
}

func (self *userStore5Scenario) checkGit(directory string, refTips map[string]string, objects []string) {
	self.t.Helper()
	self.laptop.run("-C", directory, "fsck", "--strict")
	wantedRefs := make([]string, 0, len(refTips))
	for ref, tip := range refTips {
		wantedRefs = append(wantedRefs, ref+" "+tip)
	}
	slices.Sort(wantedRefs)
	listing := self.laptop.run("-C", directory, "for-each-ref", "--sort=refname", "--format=%(refname) %(objectname)")
	if actualRefs := strings.Split(listing, "\n"); !slices.Equal(actualRefs, wantedRefs) {
		self.t.Fatalf("%s has Git refs %v, want %v", directory, actualRefs, wantedRefs)
	}
	for _, ack := range self.acknowledgments {
		self.laptop.run("-C", directory, "merge-base", "--is-ancestor", ack.gitId, self.mainTip)
	}
	if got := userStoreImportObjects(self.laptop, directory, "--all"); !slices.Equal(got, objects) {
		var missing, extra []string
		for _, id := range objects {
			if _, found := slices.BinarySearch(got, id); !found {
				missing = append(missing, id)
			}
		}
		for _, id := range got {
			if _, found := slices.BinarySearch(objects, id); !found {
				extra = append(extra, id)
			}
		}
		self.t.Fatalf("%s has %d reachable object IDs and expected %d. Missing %v, extra %v", directory, len(got), len(objects), missing, extra)
	}
}

// The test-scoped holder accepts immutable EVS segments over authenticated
// sockets. The shipped filesystem cap and independent Git read are real. The
// authoritative NAS sync protocol remains outside this holder fixture.
func (self *userStore5Scenario) nas(ctx context.Context, source string, refTips map[string]string, objects []string) {
	self.t.Helper()
	root := self.t.TempDir()
	bundle := filepath.Join(self.t.TempDir(), "dana.bundle")
	self.laptop.run("-C", source, "bundle", "create", bundle, "--all")
	body, err := os.ReadFile(bundle)
	if err != nil || len(body) == 0 {
		self.t.Fatalf("read the exported stock Git bundle: %v", err)
	}
	laptop := self.network.Owner()
	reader, nas := self.readerDevice, self.nasDevice
	material := configureUserHomeStore(ctx, self.t, self.world, self.network, laptop, reader, nas)
	tickets := userHomeStoreTicketKeys(ctx, self.t, self.world)
	uploader := newUserHomeStoreClient(laptop.Sidecar(), nas.Sidecar().Identity())
	observer := newUserHomeStoreClient(reader.Sidecar(), nas.Sidecar().Identity())
	defer uploader.CloseIdleConnections()
	defer observer.CloseIdleConnections()
	acknowledged := sealUserHomeStoreObject(self.t, material.laptopKey, string(body))
	reserve := sealUserHomeStoreObject(self.t, material.laptopKey, string(body))
	pending := sealUserHomeStoreObject(self.t, material.laptopKey, string(body))
	acknowledgedBytes := int64(len(acknowledged.sealed))
	reserveBytes, pendingBytes := int64(len(reserve.sealed)), int64(len(pending.sealed))
	if acknowledged.id == reserve.id || acknowledged.id == pending.id || reserve.id == pending.id || pendingBytes > reserveBytes {
		self.t.Fatalf("the cap requires three distinct sealed bundles and a reserve that can fit the retry (%d reserve bytes, %d pending)", reserveBytes, pendingBytes)
	}
	capacity := acknowledgedBytes + reserveBytes
	start := func() *userHomeStoreHolder {
		return startUserHomeStoreCappedHolder(ctx, self.t, self.world, nas, laptop, reader, tickets, material.repoId, root, capacity)
	}
	verifyUsage := func(phase string, store server.BlobStore, usedBytes int64) {
		self.t.Helper()
		usage, err := server.MeasureBlobUsage(ctx, store, capacity)
		if err != nil || usage.UsedBytes != usedBytes || usage.FreeBytes != capacity-usedBytes {
			self.t.Fatalf("%s has disk usage %+v, want %d used and %d free: %v", phase, usage, usedBytes, capacity-usedBytes, err)
		}
	}
	verify := func(phase string, object *userHomeStoreObject) {
		self.t.Helper()
		sealed := requireUserHomeStoreGet(ctx, self.t, observer, object)
		payload, err := openUserHomeUpgradePayload(material.phoneKey, object, sealed)
		if err != nil || !bytes.Equal(payload, body) {
			self.t.Fatalf("%s did not return the exact Git bundle to the independent reader: %v", phase, err)
		}
		directory := self.t.TempDir()
		path := filepath.Join(directory, "read.bundle")
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			self.t.Fatal(err)
		}
		mirror := filepath.Join(directory, "mirror.git")
		self.reader.run("clone", "--quiet", "--mirror", path, mirror)
		self.checkGit(mirror, refTips, objects)
	}
	pendingUrl := "http://nas.invalid" + userHomeMoveObjectPath(pending.id)
	verifyPendingAbsent := func(phase string) {
		self.t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, pendingUrl, nil)
		if err != nil {
			self.t.Fatal(err)
		}
		response, err := observer.Do(request)
		if err != nil {
			self.t.Fatalf("%s could not check the unacknowledged NAS object: %v", phase, err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			self.t.Fatalf("%s read the unacknowledged NAS object with unexpected status %s", phase, response.Status)
		}
	}
	holder := start()
	defer holder.close(self.t)
	verifyUsage("before any NAS uploads", holder.store, 0)
	self.t.Log("upload the sealed export to the empty capped NAS fixture")
	requireUserHomeStorePut(ctx, self.t, uploader, acknowledged, http.StatusCreated)
	self.t.Log("upload the distinct sealed reserve to fill the remaining NAS capacity")
	requireUserHomeStorePut(ctx, self.t, uploader, reserve, http.StatusCreated)
	verifyUsage("before the refused NAS write", holder.store, capacity)
	requireUserHomeStoreDisk(ctx, self.t, holder.store, acknowledged, reserve)
	verify("before the refused NAS write", acknowledged)
	verifyPendingAbsent("before the refused NAS write")
	self.t.Logf("the independent reader recovered the export before attempting a fresh %d-byte write with zero bytes free", pendingBytes)

	func() {
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, pendingUrl, bytes.NewReader(pending.sealed))
		if err != nil {
			self.t.Fatal(err)
		}
		response, err := uploader.Do(request)
		if err != nil {
			self.t.Fatalf("send a fresh sealed write to the full NAS: %v", err)
		}
		defer response.Body.Close()
		refusal, err := io.ReadAll(io.LimitReader(response.Body, 1024))
		if err != nil || response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("ETag") != "" ||
			string(bytes.TrimSpace(refusal)) != "persist the sealed segment" {
			self.t.Fatalf("a full socket PUT must fail persistence without an ETag, got %s, ETag %q, body %q and error %v",
				response.Status, response.Header.Get("ETag"), bytes.TrimSpace(refusal), err)
		}
	}()
	// Check the production store's typed refusal on the same key and bytes at
	// zero capacity. The fixture's socket handler reports all store errors as 503.
	staged := filepath.Join(self.t.TempDir(), "pending.segment")
	if err := os.WriteFile(staged, pending.sealed, 0o600); err != nil {
		self.t.Fatal(err)
	}
	created, err := holder.store.PutIfAbsent(ctx, userHomeUpgradeKey(pending), staged, "application/octet-stream")
	if created || !server.IsBlobCapacityError(err) || !errors.Is(err, server.ErrBlobCapacityExceeded) {
		self.t.Fatalf("the same fresh write at zero free bytes did not return the configured disk cap: created %t, %v", created, err)
	}
	verifyUsage("after the refused NAS write", holder.store, capacity)
	requireUserHomeStoreDisk(ctx, self.t, holder.store, acknowledged, reserve)
	verifyPendingAbsent("after the refused NAS write")
	verify("after the refused NAS write", acknowledged)
	self.t.Log("the full NAS refused the socket PUT without an acknowledgment, the store returned its typed cap error, and the prior export verified again")

	holder.close(self.t)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(userHomeUpgradeKey(reserve)))); err != nil {
		self.t.Fatalf("free only the private holder's reserved file: %v", err)
	}
	reopened := start()
	defer reopened.close(self.t)
	verifyUsage("after freeing the reserve and reopening", reopened.store, acknowledgedBytes)
	requireUserHomeStoreDisk(ctx, self.t, reopened.store, acknowledged)
	verifyPendingAbsent("after freeing the reserve and reopening")
	verify("after freeing the reserve and reopening", acknowledged)
	self.t.Log("retry the exact refused segment after freeing the reserve and reopening the same NAS filesystem")
	requireUserHomeStorePut(ctx, self.t, uploader, pending, http.StatusCreated)
	verifyUsage("after acknowledging the retried NAS write", reopened.store, acknowledgedBytes+pendingBytes)
	requireUserHomeStoreDisk(ctx, self.t, reopened.store, acknowledged, pending)
	verify("after acknowledging the retried NAS write", acknowledged)
	verify("reading the acknowledged retry from the reopened NAS", pending)
}
