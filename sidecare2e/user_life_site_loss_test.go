//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-5 for a whole site: every bucket is gone, Redis is empty and Postgres is yesterday's. The operator follows
// §19.10's order on the real frame, and the people's devices bring back the log and the repos. TestE2eUserLife5 loses
// one repo's objects; here a Team at work and a network in its grace lose everything the servers held.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
)

// What the site's loss runs with.
type life5SiteSettings struct {
	// Bounds the whole story.
	Timeout time.Duration
	// The most keys one LIST returns while a bucket is emptied.
	ListPageCount int
	// How long the close waits past the hardware and api steps, §19.10's 30 days and a day.
	ReseedWindow time.Duration
}

func defaultLife5SiteSettings() *life5SiteSettings {
	return &life5SiteSettings{
		Timeout:       9 * time.Minute,
		ListPageCount: 1000,
		ReseedWindow:  31 * 24 * time.Hour,
	}
}

// The test's own Postgres database, dumped and restored with Postgres's tools.
type life5Database struct {
	resource map[string]any
	env      []string
	dumpPath string
	// When the dump was taken, by the database's clock.
	dumpTime time.Time
	restored string
	closes   []func()
}

func newLife5Database(t testing.TB) *life5Database {
	t.Helper()
	resource := server.Vault.RequireSimpleResource(server.DefaultPgVaultResourceName)
	self := &life5Database{resource: map[string]any{}, dumpPath: filepath.Join(t.TempDir(), "yesterday.dump")}
	for key, value := range resource.Parse() {
		self.resource[key] = value
	}
	for _, key := range []string{"authority", "user", "password", "db"} {
		self.resource[key] = resource.RequireString(key)
	}
	host, port, err := net.SplitHostPort(self.resource["authority"].(string))
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.Atoi(port)
	if err != nil || number == 5432 || number == 6432 || (6379 <= number && number <= 6427) {
		t.Fatalf("Postgres at port %q is not the private test server: %v", port, err)
	}
	self.env = append(os.Environ(), "PGHOST="+host, "PGPORT="+port,
		"PGUSER="+self.resource["user"].(string), "PGPASSWORD="+self.resource["password"].(string))
	return self
}

func (self *life5Database) run(ctx context.Context, t testing.TB, name string, args ...string) {
	t.Helper()
	command := exec.CommandContext(ctx, name, args...)
	command.Env = self.env
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", name, err, output)
	}
}

// Yesterday's dump.
func (self *life5Database) dump(ctx context.Context, t testing.TB) {
	t.Helper()
	self.dumpTime = server.NowUtc()
	self.run(ctx, t, "pg_dump", "--format=custom", "--no-owner", "--file="+self.dumpPath, self.resource["db"].(string))
}

// Loads yesterday's dump as the incident's database and points every pool at it. The lost one stays, unread, until the
// test environment drops it.
func (self *life5Database) restore(ctx context.Context, t testing.TB, incidentId server.Id) {
	t.Helper()
	lost := self.resource["db"].(string)
	self.restored = "life5_" + strings.ReplaceAll(incidentId.String(), "-", "")
	self.run(ctx, t, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-d", lost, "-c", "CREATE DATABASE "+self.restored)
	self.closes = append(self.closes, func() {
		command := exec.Command("psql", "-X", "-d", lost, "-c", "DROP DATABASE IF EXISTS "+self.restored+" WITH (FORCE)")
		command.Env = self.env
		if output, err := command.CombinedOutput(); err != nil {
			t.Logf("drop the restored database: %v: %s", err, output)
		}
	})
	self.run(ctx, t, "pg_restore", "--exit-on-error", "--no-owner", "--dbname="+self.restored, self.dumpPath)
	self.run(ctx, t, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-d", lost, "-c",
		fmt.Sprintf("COMMENT ON DATABASE %s IS '%s'", self.restored, sidecarrestore.RestoreMarker(incidentId)))
	resource := map[string]any{}
	for key, value := range self.resource {
		resource[key] = value
	}
	resource["db"] = self.restored
	data, err := yaml.Marshal(resource)
	if err != nil {
		t.Fatal(err)
	}
	popPg := server.Vault.PushSimpleResource(server.DefaultPgVaultResourceName, data)
	popMaintenance := server.Vault.PushSimpleResource(server.MaintenancePgVaultResourceName, data)
	server.PgReset()
	self.closes = append(self.closes, func() {
		popMaintenance()
		popPg()
		server.PgReset()
	})
}

func (self *life5Database) close() {
	for index := len(self.closes) - 1; 0 <= index; index -= 1 {
		self.closes[index]()
	}
	self.closes = nil
}

// The site under its operator: its gates, its stores and the incident.
type life5Site struct {
	world      *World
	settings   *life5SiteSettings
	database   *life5Database
	incidentId server.Id
	incident   *sidecarrestore.Incident
	frame      *sidecarrestore.Frame
	popGates   func()
	out        bytes.Buffer
	// The close step's clock.
	now func() time.Time
}

// Puts restore_hold and reseed in sidecar.yml, as the operator does.
func (self *life5Site) setGates(hold bool, reseed bool) {
	worldSettings := self.world.Settings()
	networkIds := []string{}
	for _, network := range self.world.Networks() {
		networkIds = append(networkIds, strconv.Quote(network.NetworkId.String()))
	}
	lines := append([]string{}, worldSettings.SidecarYamlLines...)
	lines = append(lines, fmt.Sprintf("  restore_hold: %t", hold), fmt.Sprintf("  reseed: %t", reseed))
	yaml := worldSidecarYaml(self.world.urnetworkEdge, worldSettings.Push, worldSettings.AclContractGate, lines)
	pop := server.Testing_PushSidecarConfig(yaml(networkIds))
	if self.popGates != nil {
		self.popGates()
	}
	self.popGates = pop
}

// Every cluster the site had: the metadata clusters and the segment cluster.
func (self *life5Site) clusters(t testing.TB) []sidecar.BlobCluster {
	t.Helper()
	blobs := self.world.T3().Host().Blobs
	clusters := []sidecar.BlobCluster{}
	for _, clusterId := range blobs.MetadataClusterIds() {
		cluster, err := blobs.Cluster(clusterId)
		if err != nil {
			t.Fatal(err)
		}
		clusters = append(clusters, cluster)
	}
	segments, err := blobs.SegmentCluster()
	if err != nil {
		t.Fatal(err)
	}
	return append(clusters, segments)
}

// Empties every bucket of this world's stores and answers how many objects went.
func (self *life5Site) loseStores(ctx context.Context, t testing.TB) int {
	t.Helper()
	lost := 0
	for _, cluster := range self.clusters(t) {
		for {
			objects, more, err := cluster.List(ctx, "", "", self.settings.ListPageCount)
			if err != nil {
				t.Fatal(err)
			}
			for _, object := range objects {
				if err := cluster.Delete(ctx, object.Key); err != nil {
					t.Fatal(err)
				}
				lost += 1
			}
			if !more && len(objects) < self.settings.ListPageCount {
				break
			}
		}
	}
	return lost
}

// Loses the site: the blocks stop, the buckets and Redis are empty and the database is yesterday's.
func (self *life5Site) lose(ctx context.Context, t testing.TB, blocks []string) {
	t.Helper()
	for _, name := range blocks {
		if err := self.world.Stop(name); err != nil {
			t.Fatal(err)
		}
	}
	self.setGates(true, false)
	lost := self.loseStores(ctx, t)
	if lost == 0 {
		t.Fatal("the site held no object to lose")
	}
	if err := sidecart3.NewRedisRestart().Disrupt(ctx); err != nil {
		t.Fatal(err)
	}
	self.database.restore(ctx, t, self.incidentId)
	if err := self.world.T3().RestartApi(); err != nil {
		t.Fatal(err)
	}
	listPath := filepath.Join(t.TempDir(), "incident.tsv")
	when := self.database.dumpTime.Format(time.RFC3339Nano)
	head := ""
	for _, table := range []string{"sidecar dump", "main dump"} {
		head += strings.Join([]string{sidecarrestore.ListKindSnapshotTime, table, self.incidentId.String(), when}, "\t") + "\n"
	}
	if err := os.WriteFile(listPath, []byte(head), 0o600); err != nil {
		t.Fatal(err)
	}
	incident, err := sidecarrestore.OpenIncident(self.incidentId, listPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := incident.SetKind(sidecarrestore.IncidentKindSite); err != nil {
		t.Fatal(err)
	}
	self.incident = incident
	t.Logf("the site lost %d objects, Redis and every row since the dump", lost)
}

// The operator's frame over the site's own stores: the steps the servers run, the rest ended by hand.
func (self *life5Site) newFrame(t testing.TB) {
	t.Helper()
	host := self.world.T3().Host()
	first, err := host.Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	self.frame = sidecarrestore.NewFrame()
	self.frame.Register(sidecarrestore.StepHardware, func(ctx context.Context, run *sidecarrestore.StepRun) error {
		for _, cluster := range self.clusters(t) {
			objects, _, err := cluster.List(ctx, "", "", 1)
			if err != nil {
				return err
			}
			if 0 < len(objects) {
				return errors.New("a replacement bucket is not empty")
			}
		}
		self.setGates(true, true)
		return nil
	})
	self.frame.Register(sidecarrestore.StepOps, func(ctx context.Context, run *sidecarrestore.StepRun) error {
		return sidecarrestore.RunOpsStep(ctx, &sidecarrestore.OrphanLogDeps{
			Blobs: host.Blobs, Sequencer: model.NewConfigLogSequencer(first, nil, nil), Tasks: host.Tasks, Now: server.NowUtc,
		}, run)
	})
	self.frame.Register(sidecarrestore.StepApi, func(ctx context.Context, run *sidecarrestore.StepRun) error {
		return sidecarrestore.RunApiStep(ctx, &sidecarrestore.ApiStepDeps{
			Sequencer:    model.NewConfigLogSequencer(first, nil, model.AdvanceNetworkAclHead),
			FirstCluster: first,
			RestoreHeld:  func() bool { return server.CurrentSidecarConfig().RestoreHold() },
			Now:          server.NowUtc,
		}, run)
	})
	self.frame.Register(sidecarrestore.StepClose, func(ctx context.Context, run *sidecarrestore.StepRun) error {
		return sidecarrestore.RunCloseStep(ctx, &sidecarrestore.CloseStepDeps{
			RepoRows: model.NewConfigLogSequencer(first, nil, nil).RestoreRepoRows,
			Blobs:    host.Blobs,
			ReseedOn: func() bool { return server.CurrentSidecarConfig().Reseed() },
			Now:      func() time.Time { return self.now() },
		}, run)
	})
}

func (self *life5Site) step(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	if err := self.frame.RunStep(ctx, self.incident, name, &self.out, ""); err != nil {
		t.Fatalf("the %s step: %v\n%s", name, err, self.out.String())
	}
}

func (self *life5Site) byHand(t testing.TB, name string, statement string) {
	t.Helper()
	if err := self.frame.EndStepByHand(self.incident, name, statement); err != nil {
		t.Fatalf("end the %s step by hand: %v", name, err)
	}
}

// One of a person's devices with what it keeps: its clients and the mirrors it syncs.
type life5Device struct {
	*sidecart3.T3Device
	evs     *sidecar.EvsClient
	mirrors map[sidecar.Id]*sidecar.EvsMirror
}

func openLife5Device(t testing.TB, device *sidecart3.T3Device) *life5Device {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return &life5Device{T3Device: device, evs: evs, mirrors: map[sidecar.Id]*sidecar.EvsMirror{}}
}

// Syncs the device's mirrors of repoIds.
func (self *life5Device) mirror(ctx context.Context, t testing.TB, repoIds ...sidecar.Id) {
	t.Helper()
	for _, repoId := range repoIds {
		mirror := self.mirrors[repoId]
		if mirror == nil {
			var err error
			if mirror, err = sidecar.NewEvsMirror(self.evs, repoId, nil); err != nil {
				t.Fatal(err)
			}
			self.mirrors[repoId] = mirror
		}
		if result, err := mirror.Sync(ctx); err != nil || result.MissingCount != 0 {
			t.Fatalf("%s mirrors repo %s: %+v, %v", self.Name, repoId, result, err)
		}
	}
}

// The config repo's pushes from version 1 to its mirrored head, which the log's resume walks.
func (self *life5Device) configPushes(t testing.TB, configRepoId sidecar.Id) [][]byte {
	t.Helper()
	store := self.mirrors[configRepoId].Store()
	refs, err := store.Refs()
	if err != nil || len(refs) != 1 {
		t.Fatalf("%s's mirror of the config repo: %+v, %v", self.Name, refs, err)
	}
	pushes := [][]byte{}
	for version := uint64(1); version <= refs[0].Version; version += 1 {
		reader, err := store.Open(sidecar.EvsMirrorStatementKey(refs[0].RefId, version))
		if err != nil {
			t.Fatal(err)
		}
		push, err := io.ReadAll(reader)
		if closeErr := reader.Close(); err != nil || closeErr != nil {
			t.Fatalf("read the config repo's push %d: %v, %v", version, err, closeErr)
		}
		pushes = append(pushes, push)
	}
	return pushes
}

// The device's part of the recovery (sidecar.RecoverStorageDevice) at the site's api, evs and gkm.
func (self *life5Device) recover(ctx context.Context, t testing.TB, site *life5Site, pushes [][]byte, configRepoId sidecar.Id, repoIds ...sidecar.Id) (*sidecar.StorageRecoverDeviceResult, error) {
	t.Helper()
	api, err := controlPlaneDeviceApi(ctx, self.T3Device)
	if err != nil {
		t.Fatal(err)
	}
	reformer, ok := self.Gkm.(gkmConcurrencyReformer)
	if !ok {
		t.Fatalf("%s's key client re-forms no group", self.Name)
	}
	return sidecar.RecoverStorageDevice(ctx, &sidecar.StorageRecoverDeviceArgs{
		RecoveryId:   sidecar.Id(site.incidentId),
		SidecarId:    self.Sidecar().Identity().SidecarId,
		Origin:       sidecar.SidecarActConfirmed,
		Log:          self.Follower().Client(),
		Holder:       api,
		ConfigPushes: pushes,
		Repos:        sidecar.NewStorageRecoverDeviceRepos(self.evs, reformer.ReformGroup),
		RepoIds:      repoIds,
		ConfigRepoId: &configRepoId,
		SignReseed:   true,
	})
}

// One acknowledged write, which must still read back after the loss.
type life5Write struct {
	repoId  sidecar.Id
	path    string
	content []byte
	ack     *sidecar.EvsWriteResult
	signer  sidecar.Id
}

func (self *life5Device) write(ctx context.Context, t testing.TB, repoId sidecar.Id, path string, content string) *life5Write {
	t.Helper()
	return &life5Write{
		repoId: repoId, path: path, content: []byte(content), signer: self.Sidecar().Identity().SidecarId,
		ack: writeLifeRecoveryFile(t, ctx, self.evs.Repo(repoId), path, []byte(content)),
	}
}

func (self *life5Device) reads(ctx context.Context, t testing.TB, writes ...*life5Write) {
	t.Helper()
	for _, write := range writes {
		readLifeRecoveryFile(t, ctx, self.evs.Repo(write.repoId), write.path, write.content, write.ack, write.signer)
	}
}

// A Team and a network in its grace live through the loss of the data center.
func TestE2eUserLife5SiteLoss(t *testing.T) {
	reportUserCase(t, "LIFE-5", "hosted")
	siteSettings := defaultLife5SiteSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		database := newLife5Database(t)
		defer database.close()
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), siteSettings.Timeout)
		defer cancel()
		site := &life5Site{world: world, settings: siteSettings, database: database, incidentId: server.NewId()}
		defer func() {
			if site.popGates != nil {
				site.popGates()
			}
		}()

		// Sam's Team, with Ben, and Sam's older network, whose plan ended.
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "studio"
		teamSettings.OwnerDeviceCount = 3
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		_, benDevice := joinUserTeam6Member(ctx, t, world, team, "ben")
		attic, err := world.AddNetworkBeforeMove(ctx, "attic", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, desktop, stolen := openLife5Device(t, team.Clients[0]), openLife5Device(t, team.Clients[1]), openLife5Device(t, team.Clients[2])
		ben := openLife5Device(t, benDevice)
		atticDevice := openLife5Device(t, attic.Clients[0])
		configRepoId, err := gkmConcurrencyConfigRepoId(laptop.T3Device)
		if err != nil {
			t.Fatal(err)
		}
		planRepoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		// No device mirrors this one, so the site holds its only copy.
		loneRepoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		if err := team.Sync(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		writes := []*life5Write{
			laptop.write(ctx, t, planRepoId, "plan/roof.txt", "The roof is ordered for Tuesday.\n"),
			desktop.write(ctx, t, planRepoId, "plan/budget.txt", "The roof costs 4,200.\n"),
		}
		laptop.write(ctx, t, loneRepoId, "scratch.txt", "Nobody keeps a copy of this.\n")
		desktop.mirror(ctx, t, planRepoId)
		stolen.reads(ctx, t, writes...)
		graceArgs := &work.DowngradeGracePassArgs{}
		if _, err := work.DowngradeGracePassAt(ctx, server.NowUtc(), graceArgs); err != nil {
			t.Fatal(err)
		}
		grace, err := model.GetNetworkDowngradeGrace(ctx, attic.NetworkId)
		if err != nil || grace == nil {
			t.Fatalf("the attic's plan ended and it has no grace: %+v, %v", grace, err)
		}

		database.dump(ctx, t)

		// Today: work goes on, and Sam's stolen laptop is revoked.
		writes = append(writes,
			laptop.write(ctx, t, planRepoId, "plan/roof.txt", "The roof comes on Wednesday.\n"),
			desktop.write(ctx, t, planRepoId, "plan/crew.txt", "Ben brings the ladder.\n"),
		)
		writes = writes[1:]
		revoked, err := team.RevokeDevice(ctx, laptop.T3Device, stolen.T3Device, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE)
		if err != nil {
			t.Fatal(err)
		}
		if err := team.Sync(ctx, revoked.GetVersion()); err != nil {
			t.Fatal(err)
		}
		laptop.mirror(ctx, t, planRepoId, configRepoId)
		before := laptop.Follower().Client().Pin()
		nightly, err := newWorldNightlyCount(world)
		if err != nil {
			t.Fatal(err)
		}
		defer nightly.close()

		blocks := settings.Blocks
		site.lose(ctx, t, blocks)
		site.newFrame(t)
		site.step(ctx, t, sidecarrestore.StepHardware)
		site.step(ctx, t, sidecarrestore.StepOps)
		site.byHand(t, sidecarrestore.StepAbuse, "no abuse mail since the dump")
		site.byHand(t, sidecarrestore.StepDns, "no zone in this story")
		site.step(ctx, t, sidecarrestore.StepApi)
		site.setGates(false, true)
		for _, name := range blocks {
			if err := world.Start(name); err != nil {
				t.Fatal(err)
			}
		}
		site.byHand(t, sidecarrestore.StepLabels, "no name in this story")

		// Sam's laptop has everything, and still waits for a second member's device.
		pushes := laptop.configPushes(t, configRepoId)
		if result, err := laptop.recover(ctx, t, site, pushes, configRepoId, configRepoId, planRepoId); err == nil && !result.LogWaiting {
			t.Fatalf("one member's device alone resumed the Team's log: %+v", result)
		} else {
			t.Logf("the laptop alone: %+v, %v", result, err)
		}
		first, err := world.T3().Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sidecar.ReadEvsRepoPlace(ctx, first, planRepoId); !errors.Is(err, sidecar.ErrEvsRepoNotPlaced) {
			t.Fatalf("a repo came back before two members' devices agreed on the log: %v", err)
		}
		if result, err := ben.recover(ctx, t, site, nil, configRepoId); err != nil || !result.LogWaiting {
			t.Fatalf("Ben's device uploads its log: %+v, %v", result, err)
		}
		result, err := laptop.recover(ctx, t, site, pushes, configRepoId, configRepoId, planRepoId)
		if err != nil || !result.Whole() {
			for _, repo := range resultRepos(result) {
				t.Logf("repo %s: placed %+v, re-seeded %+v, %v", repo.RepoId, repo.Placed, repo.Reseeded, repo.Err)
			}
			t.Fatalf("the two devices agree and the laptop re-seeds: %+v, %v", result, err)
		}
		if tip := result.Log.Tip; tip.GetVersion() != before.GetVersion() || !bytes.Equal(tip.GetChain(), before.GetChain()) {
			t.Fatalf("the log resumed at %d, want the same position and digest as before the loss, %d", tip.GetVersion(), before.GetVersion())
		}
		resumed, err := laptop.Follower().Client().ConfirmedWriter().PublishBase(ctx, false)
		if err != nil {
			t.Fatalf("publish the base that resumes the log: %v", err)
		}
		if resumed.GetVersion() != before.GetVersion()+1 {
			t.Fatalf("the log resumed at %d, want %d", resumed.GetVersion(), before.GetVersion()+1)
		}
		for _, name := range []string{
			sidecarrestore.StepAuthority, sidecarrestore.StepRows, sidecarrestore.StepBilling, sidecarrestore.StepGroups,
			sidecarrestore.StepRepos, sidecarrestore.StepDrops,
		} {
			site.byHand(t, name, "the devices did this part")
		}
		if err := team.Sync(ctx, resumed.GetVersion()); err != nil {
			t.Fatal(err)
		}

		// Every write a device kept is back, signed by who wrote it, and work goes on.
		for _, device := range []*life5Device{laptop, desktop, ben} {
			device.reads(ctx, t, writes...)
		}
		after := ben.write(ctx, t, planRepoId, "plan/ladder.txt", "The ladder is in the van.\n")
		laptop.reads(ctx, t, after)

		// The desktop comes back late with yesterday's mirror: evs has all of it and more.
		late, err := desktop.evs.Repo(planRepoId).Reseed(ctx, &sidecar.EvsReseedArgs{IncidentId: site.incidentId.Bytes()})
		if err != nil || !late.Whole() {
			t.Fatalf("the late desktop re-seeds an older history: %+v, %v", late, err)
		}
		for _, device := range []*life5Device{laptop, desktop, ben} {
			device.reads(ctx, t, append(writes, after)...)
		}

		// The restored rows still list the stolen laptop, but its revocation came back with the log.
		var content bytes.Buffer
		if _, err := stolen.evs.Repo(planRepoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan/ladder.txt", Fresh: true}, &content); err == nil || content.Len() != 0 {
			t.Fatalf("the revoked laptop read %d bytes after the restore: %v", content.Len(), err)
		}
		active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		if active[server.Id(stolen.Sidecar().Identity().ClientId)] {
			t.Error("the restored rows revive the revoked laptop's client")
		}

		// The attic's grace went on, and its own device brings its files back.
		graceAfter, err := model.GetNetworkDowngradeGrace(ctx, attic.NetworkId)
		if err != nil || graceAfter == nil || !graceAfter.EndTime.Equal(grace.EndTime) || graceAfter.EffectiveKind() != grace.EffectiveKind() {
			t.Fatalf("the attic's grace is %+v after the loss, want %+v: %v", graceAfter, grace, err)
		}
		_ = atticDevice

		// The operator closes: the lone repo is named as lost, to the admins and in the incident.
		site.setGates(false, false)
		for _, name := range blocks {
			if err := world.Restart(name); err != nil {
				t.Fatal(err)
			}
		}
		site.now = func() time.Time { return server.NowUtc().Add(siteSettings.ReseedWindow) }
		site.step(ctx, t, sidecarrestore.StepClose)
		named := map[string]bool{}
		for _, row := range site.incident.RowsOfKind(sidecarrestore.ListKindCloseNotReseeded) {
			named[row.RowId] = true
		}
		if !named[loneRepoId.String()] || named[planRepoId.String()] {
			t.Fatalf("the close names %v as lost, want the lone repo %s and never the plan's %s", named, loneRepoId, planRepoId)
		}
		stored, err := nightly.storedByteCount(ctx, team.NetworkId)
		if err != nil || stored == 0 {
			t.Fatalf("the Team's stored bytes after the re-seed: %d, %v", stored, err)
		}
		t.Logf("%s", site.out.String())
	})
}

// A device's repos, none where its part answered no result.
func resultRepos(result *sidecar.StorageRecoverDeviceResult) []*sidecar.StorageRecoverDeviceRepo {
	if result == nil {
		return nil
	}
	return result.Repos
}
