//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-5 for a whole site: every bucket is gone, Redis is empty and Postgres is yesterday's. The operator follows
// §19.10's order on the real frame, and the people's devices bring back the log and the repos. TestE2eUserLife5 loses
// one repo's objects; here a Team at work and a network whose plan ended lose everything the servers held, a Community
// network loses nothing, and an account closed since the dump stays closed.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarrestore"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What the site's loss runs with.
type life5SiteSettings struct {
	// Bounds the whole story.
	Timeout time.Duration
	// The most keys one LIST returns while a bucket is emptied.
	ListPageCount int
	// How long the close waits past the hardware and api steps, §19.10's 30 days and a day.
	ReseedWindow time.Duration
	// What the devices' keys of a re-seeded group may take over a lost ask's minute and a holder's jitter: the asks'
	// own time on a busy computer.
	KeyMargin time.Duration
}

// The values the case runs with.
func defaultLife5SiteSettings() *life5SiteSettings {
	return &life5SiteSettings{
		Timeout:       9 * time.Minute,
		ListPageCount: 1000,
		ReseedWindow:  31 * 24 * time.Hour,
		KeyMargin:     30 * time.Second,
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

// The test's own Postgres server and where its dump goes. A server on a port others share is refused.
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

// Runs one of Postgres's commands.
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

// Undoes what was opened, the last first.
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
	// What sidecar.yml says since when the database lacks what was written, zero until the operator sets it.
	restoredSince time.Time
	// The operator's record of the clusters' builds, as it stood before the loss (sidecar.yml's file_clusters).
	fileClustersYaml string
	out              bytes.Buffer
	// The close step's clock.
	now func() time.Time
}

// Puts restore_hold and reseed in sidecar.yml, as the operator does, beside restored_since once that is set: it stays
// after the hold is cleared (§19.10). The rest of the world's file stays, with the builds its file clusters are recorded
// at, without which none of them deletes a byte.
func (self *life5Site) setGates(hold bool, reseed bool) {
	worldSettings := self.world.Settings()
	networkIds := []string{}
	for _, network := range self.world.T3().Networks() {
		networkIds = append(networkIds, strconv.Quote(network.NetworkId.String()))
	}
	lines := append([]string{}, worldSettings.SidecarYamlLines...)
	lines = append(lines, fmt.Sprintf("  restore_hold: %t", hold), fmt.Sprintf("  reseed: %t", reseed))
	if !self.restoredSince.IsZero() {
		lines = append(lines, "  restored_since: "+self.restoredSince.Format(time.RFC3339))
	}
	yaml := worldSidecarYaml(self.world.urnetworkEdge, worldSettings.Push, worldSettings.AclContractGate, lines)
	// read once: a cluster's last answer goes stale while the site is down
	if self.fileClustersYaml == "" {
		self.fileClustersYaml = sidecart3.T3WorldFileClustersYaml(self.world.T3().Net())
	}
	pop := server.Testing_PushSidecarConfig(yaml(networkIds) + self.fileClustersYaml)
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

// Waits until the network's phone has made its listeners repo, and device's log names it. The app of a config writer
// files that repo by itself where the network has none (DESIGN-COMPUTE 26.6), at the latest ten seconds after it has read
// the configuration, so no step of the story says when; a site lost meanwhile would lose it half made.
func (self *life5Site) awaitListenersRepo(ctx context.Context, t testing.TB, device *life5Device) {
	t.Helper()
	filing := DefaultWorldTeamSettings()
	waitCtx, cancel := context.WithTimeout(ctx, filing.RepoFilingTimeout)
	defer cancel()
	if _, err := worldAwaitTeamRepo(waitCtx, self.world, device.Follower().Client(), protocol.RepoKind_REPO_KIND_LISTENERS, filing.RepoPollInterval); err != nil {
		t.Fatalf("the listeners repo that the phone makes, as %s reads the log: %v", device.Name, err)
	}
}

// Loses the site: the blocks and api stop, the buckets and Redis are empty and the database is yesterday's. Answers where
// networkId's log ended, as the site's own store held it once api was down: until then api takes entries, such as those
// that people's devices write by themselves, so a position read any earlier need not be the last.
func (self *life5Site) lose(ctx context.Context, t testing.TB, blocks []string, networkId server.Id) *bridge.AuthPin {
	t.Helper()
	for _, name := range blocks {
		if err := self.world.Stop(name); err != nil {
			t.Fatal(err)
		}
	}
	// api is down with the site, and its worker, which would write a revocation it still owes into the empty bucket
	self.world.T3().StopApi()
	first, err := self.world.T3().Host().Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	end, err := model.NewConfigLogSequencer(first, nil, nil).Tip(ctx, networkId)
	if err != nil || end == nil {
		t.Fatalf("the network's log in the site's store as api stopped: %v, %v", end, err)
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
	t.Logf("the site lost %d objects, Redis and every row since the dump; the network's log had ended at %d", lost, end.GetVersion())
	return end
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
				return fmt.Errorf("a replacement bucket on %s holds %s", cluster.ClusterId(), objects[0].Key)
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
			RestoredSince: func() time.Time {
				return server.CurrentSidecarConfig().RestoredSince()
			},
			Now: server.NowUtc,
		}, run)
	})
	self.frame.Register(sidecarrestore.StepBilling, func(ctx context.Context, run *sidecarrestore.StepRun) error {
		return sidecarrestore.RunBillingStep(ctx, nil, run)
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

// Runs a step of the incident.
func (self *life5Site) step(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	if err := self.frame.RunStep(ctx, self.incident, name, &self.out, ""); err != nil {
		t.Fatalf("the %s step: %v\n%s", name, err, self.out.String())
	}
}

// Runs the api step as the operator meets it: it doesn't end before sidecar.yml says since when the database lacks what
// was written, and names the line. They set it beside the hold and run the step again.
func (self *life5Site) apiStep(ctx context.Context, t testing.TB) {
	t.Helper()
	since := self.database.dumpTime.UTC().Truncate(time.Second)
	err := self.frame.RunStep(ctx, self.incident, sidecarrestore.StepApi, &self.out, "")
	if line := "restored_since: " + since.Format(time.RFC3339); !errors.Is(err, sidecarrestore.ErrRestoredSinceUnset) || !strings.Contains(err.Error(), line) {
		t.Fatalf("the api step with no restored_since in sidecar.yml does not ask for %q: %v\n%s", line, err, self.out.String())
	}
	self.restoredSince = since
	self.setGates(true, true)
	self.step(ctx, t, sidecarrestore.StepApi)
}

// Ends a step that a person did, by their statement.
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
	// where the case keeps what the device read, nil for nowhere
	screens *sidecartest.CaseScreens
}

// The device with its client of evs, and no mirror yet.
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

// The device's part in bringing its network back, as its person confirms it with `ur evs reseed --network`: its log,
// then every repo it administers and mirrors.
func (self *life5Device) reseed(ctx context.Context, t testing.TB, site *life5Site) (*sidecar.SidecarNetworkReseedResult, error) {
	t.Helper()
	reformer, ok := self.Gkm.(gkmConcurrencyReformer)
	if !ok {
		t.Fatalf("%s's key client re-forms no group", self.Name)
	}
	return self.Sidecar().ReseedNetwork(ctx, &sidecar.SidecarNetworkReseedArgs{
		IncidentId: sidecar.Id(site.incidentId), Origin: sidecar.SidecarActConfirmed, Evs: self.evs,
		ReformGroup: reformer.ReformGroup, SignReseed: true,
	})
}

// The reseed that brings the network whole.
func (self *life5Device) reseedWhole(ctx context.Context, t testing.TB, site *life5Site) *sidecar.SidecarNetworkReseedResult {
	t.Helper()
	result, err := self.reseed(ctx, t, site)
	if err != nil || !result.Whole() {
		if result != nil {
			for _, repo := range result.Repos {
				t.Logf("repo %s: placed %+v, re-seeded %+v, %v", repo.RepoId, repo.Placed, repo.Reseeded, repo.Err)
				if repo.Reseeded == nil {
					continue
				}
				for _, ref := range repo.Reseeded.Refs {
					t.Logf("ref %s at %d of %d: stopped %v, its statement %v", ref.RefId, ref.Version, ref.MirrorVersion, ref.Stopped, ref.FileError)
				}
			}
		}
		t.Fatalf("%s re-seeds its network: %+v, %v", self.Name, result, err)
	}
	return result
}

// Holds that the device had read its network's log to its end as the site went: what no device read comes back from none.
func (self *life5Device) readTo(t testing.TB, end *bridge.AuthPin) {
	t.Helper()
	if pin := self.Follower().Client().Pin(); pin.GetVersion() != end.GetVersion() || !bytes.Equal(pin.GetChain(), end.GetChain()) {
		t.Fatalf("%s had read the log to %d as the site went, not to its end, %d", self.Name, pin.GetVersion(), end.GetVersion())
	}
}

// Asks the exchange for a new token of audience, whatever the device kept.
func (self *life5Device) newToken(ctx context.Context, site *life5Site, audience string, scopes ...string) error {
	return life5NewToken(ctx, self.Sidecar(), site, audience, scopes...)
}

// The exchange answers a token with fewer scopes than it was asked for, so one it left out is an error here.
func life5NewToken(ctx context.Context, core *sidecar.Sidecar, site *life5Site, audience string, scopes ...string) error {
	resource := site.world.T3().Api().ServiceOrigin(audience)
	core.ForgetServiceToken(resource, scopes)
	_, granted, err := core.GrantedServiceToken(ctx, resource, scopes)
	if err != nil {
		return err
	}
	for _, scope := range scopes {
		if !slices.Contains(granted, scope) {
			return fmt.Errorf("the exchange left out %s", scope)
		}
	}
	return nil
}

// Whether err is the exchange's own word that the network waits for its restore.
func life5RestoreRequired(err error) bool {
	var refused *sidecar.SidecarApiError
	return errors.As(err, &refused) && refused.Code == "restore_required"
}

// One acknowledged write, which must still read back after the loss.
type life5Write struct {
	repoId  sidecar.Id
	path    string
	content []byte
	ack     *sidecar.EvsWriteResult
	signer  sidecar.Id
}

// Writes a file, and keeps how evs acknowledged it.
func (self *life5Device) write(ctx context.Context, t testing.TB, repoId sidecar.Id, path string, content string) *life5Write {
	t.Helper()
	return &life5Write{
		repoId: repoId, path: path, content: []byte(content), signer: self.Sidecar().Identity().SidecarId,
		ack: writeLifeRecoveryFile(t, ctx, self.evs.Repo(repoId), path, []byte(content)),
	}
}

// Holds that the device reads each write as it was acknowledged.
func (self *life5Device) reads(ctx context.Context, t testing.TB, writes ...*life5Write) {
	t.Helper()
	for _, write := range writes {
		readLifeRecoveryFile(t, ctx, self.evs.Repo(write.repoId), write.path, write.content, write.ack, write.signer)
		if self.screens != nil {
			self.screens.Showed(self.Name, write.path, string(write.content))
		}
	}
}

// A network that keeps its store on its own phone.
type life5Garden struct {
	network *sidecart3.T3Network
	phone   *userSdkPhone
	repo    *sdk.Id
	notes   map[string]string
	// where the case keeps what the phone read, nil for nowhere
	screens *sidecartest.CaseScreens
}

// A network on Community whose phone keeps its own store.
func openLife5Garden(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, closing *caseClose) *life5Garden {
	t.Helper()
	network, err := world.T3().AddNetwork(ctx, "garden")
	if err != nil {
		t.Fatal(err)
	}
	if tier := model.NetworkTierOfFresh(ctx, network.NetworkId); tier != model.NetworkTierFree {
		t.Fatalf("the garden is on %s, not on Community", tier)
	}
	phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs, sdk.SidecarComponentSockets)
	// the store on the phone is looked through once the phone has closed
	t.Cleanup(func() { closing.readHeldStores("the garden's phone", phone.settings.StateDir) })
	t.Cleanup(func() { phone.close(t) })
	// no app starts a network unasked (owner decision 1148): its person presses "Set up"
	starts := &userVariantWorld{World: world, Space: space, Network: network, Credential: userSdkOwnerRoot(network.NetworkId, network.OwnerUserId)}
	starts.startIsland(ctx, t, phone)
	core := phone.app.Core()
	if mode := core.StorageMode(); mode != sidecar.StorageModeIsland {
		t.Fatalf("the garden's phone stores on %s, not on itself", mode)
	}
	repo, err := sdk.ParseId(life5SdkValue(ctx, t, "make the garden's repo", func(callback sdk.SidecarResultCallback) {
		phone.app.GetEvs().CreateRepo("general", "garden", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return &life5Garden{network: network, phone: phone, repo: repo, notes: map[string]string{}}
}

// Writes a file in the garden, and reads all of it again.
func (self *life5Garden) write(ctx context.Context, t testing.TB, path string, content string) {
	t.Helper()
	life5SdkValue(ctx, t, "write "+path+" in the garden", func(callback sdk.SidecarResultCallback) {
		self.phone.app.GetEvs().Write(self.repo, path, []byte(content), "", callback)
	})
	self.notes[path] = content
	self.reads(ctx, t)
}

// Holds that the phone reads each note as it was written.
func (self *life5Garden) reads(ctx context.Context, t testing.TB) {
	t.Helper()
	for path, content := range self.notes {
		if file := userFindRead(ctx, t, self.phone.app.GetEvs(), self.repo, path, 0); string(file.Data) != content {
			t.Errorf("the garden's %s reads %q", path, file.Data)
		} else if self.screens != nil {
			self.screens.Showed("the garden's phone", path, content)
		}
	}
}

// The app's one answer to call, which must be yes, with its value.
func life5SdkValue(ctx context.Context, t testing.TB, what string, call func(callback sdk.SidecarResultCallback)) string {
	t.Helper()
	values := make(chan string, 1)
	s12SdkResult(ctx, t, what, func(callback sdk.SidecarResultCallback) {
		call(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			if result != nil {
				values <- result.Value
			}
			callback.Result(result, err)
		}))
	})
	return <-values
}

// A network of one device whose store is URnetwork's, on a plan until the story ends it.
func addLife5PaidNetwork(ctx context.Context, t testing.TB, world *World, name string) (*WorldNetwork, *life5Device) {
	t.Helper()
	account, err := world.T3().AddNetwork(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldNameHostedStore(ctx, account.NetworkId, true); err != nil {
		t.Fatal(err)
	}
	network, err := world.addNetworkDevices(ctx, account, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	return network, openLife5Device(t, network.Owner())
}

// The time after the plan of a network whose files stay with our servers.
type life5PlanEnd struct {
	*userPlanEnd
	network *WorldNetwork
	device  *life5Device
	fell    time.Time
}

// Ends the network's plan a day and an hour ago, so that no store says why any more, and answers the time that the hourly
// pass counts from its first look.
func endLife5Plan(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, device *life5Device) *life5PlanEnd {
	t.Helper()
	first, err := world.T3().Host().Blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	serveUserStorageReads(t, world.T3().Host(), model.NewConfigLogSequencer(first, nil, nil))
	graceSettings := model.DefaultNetworkDowngradeGraceSettings()
	graceSettings.SnapshotTtl = 0
	t.Cleanup(model.Testing_SetNetworkDowngradeGraceSettings(graceSettings))
	if err := worldNameHostedStore(ctx, network.NetworkId, false); err != nil {
		t.Fatal(err)
	}
	self := &life5PlanEnd{network: network, device: device, fell: server.NowUtc().Add(-25 * time.Hour).Truncate(time.Millisecond)}
	model.AddTransferBalance(ctx, &model.TransferBalance{
		NetworkId: network.NetworkId, StartTime: self.fell.AddDate(0, -1, 0), EndTime: self.fell,
		StartBalanceByteCount: 1024 * 1024, BalanceByteCount: 1024 * 1024, NetRevenue: 100_000_000, Pro: true,
	})
	model.Testing_ExpireNetworkTierCache(ctx, network.NetworkId)
	if err := model.SetNetworkStoredByteCount(ctx, network.NetworkId, life5StoredBytes(ctx, t, network.NetworkId)); err != nil {
		t.Fatal(err)
	}
	began := server.NowUtc()
	passUserPlanEnds(ctx, t, began)
	standing := userPlanEndStanding(ctx, t, server.NowUtc(), network.NetworkId)
	if standing == nil || time.Millisecond < standing.UnpaidTime.Sub(began).Abs() {
		t.Fatalf("%s's plan ended and the pass at %s left it as %+v", network.Name, began, standing)
	}
	self.userPlanEnd = newUserPlanEnd(false, standing.UnpaidTime)
	self.requireDay(ctx, t, "as the plan's end was found")
	self.requireLimits(ctx, t, world, device.T3Device, self.fell)
	return self
}

// The hourly pass looks again, and the day stands as it was fixed, with nothing that holds it back.
func (self *life5PlanEnd) requireDay(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	passUserPlanEnds(ctx, t, server.NowUtc())
	if standing := userPlanEndStanding(ctx, t, server.NowUtc(), self.network.NetworkId); !self.stands(standing, self.fell) || standing.ContentByteCount <= 0 {
		t.Errorf("%s %s stands as %+v, want its files kept until %s", when, self.network.Name, standing, self.day)
	}
}

// evs takes no new file of the network, says that a plan would take it, and keeps nothing of it.
func (self *life5PlanEnd) requireRefused(ctx context.Context, t testing.TB, repoId sidecar.Id, path string, content string) {
	t.Helper()
	repo := self.device.evs.Repo(repoId)
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))})
	refused, ok := sidecar.EvsErrorOf(err)
	if ack != nil || !ok || refused.Status != http.StatusPaymentRequired || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refused.Quota.GetLimitKey() != "storage" || !refused.Quota.GetUpgrade() {
		t.Errorf("evs did not refuse %s a new file: %+v, %v", self.network.Name, ack, err)
	}
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &bytes.Buffer{}); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Errorf("%s has something of the file that evs refused: %v", self.network.Name, err)
	}
}

// The bytes api's row holds for the network, one at least: a store its nightly count has not reached yet is still one.
func life5StoredBytes(ctx context.Context, t testing.TB, networkId server.Id) int64 {
	t.Helper()
	stored, err := worldNetworkStoredByteCount(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	return max(stored, 1)
}

// What evs's nightly count finds stored for the network now.
func (self *life5Site) countedBytes(ctx context.Context, t testing.TB, networkId server.Id) int64 {
	t.Helper()
	nightly, err := newWorldNightlyCount(self.world)
	if err != nil {
		t.Fatal(err)
	}
	defer nightly.close()
	stored, err := nightly.storedByteCount(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// Three networks at work live through the loss of the data center: Sam's Team, an old network of Sam's whose plan ended,
// and a Community garden. A fourth was closed after the dump, which still names it. With chaos api refuses a request of the
// re-seed that brings the Team back, or its answer is lost.
func TestE2eUserLife5SiteLoss(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-5", userVariantHosted)
	closing := newCaseClose(t, "LIFE-5", nil)
	closing.leaveOut("the case reads each write back at its acknowledged version, and counts the stored bytes around a second re-seed", sidecartest.CaseCheckOnce)
	closing.leaveOut("debits lost with the dump go unbilled (D-OPS-14), so no ledger of the case equals what its devices did", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case compares the Team's log before and after the loss, by position and digest", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads every file on each device and on the phone, with its signer", sidecartest.CaseCheckScreen)
	closing.leaveOut("the case takes every store away under live services and devices, and each says so in its log", sidecartest.CaseCheckSurprises)
	requireUserSdkFixture(t)
	siteSettings := defaultLife5SiteSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		database := newLife5Database(t)
		defer database.close()
		// Community's rules at api
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		blocks := []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.Blocks = blocks
			settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  downgrade_grace: {mode: warn}")
			// the site is lost with evs stopped, and the case then counts the objects in its stores
			settings.EvsPurgeDrainTimeout = 0
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), siteSettings.Timeout)
		defer cancel()
		site := &life5Site{world: world, settings: siteSettings, database: database, incidentId: server.NewId()}
		defer func() {
			if site.popGates != nil {
				site.popGates()
			}
		}()

		// Sam's Team, with Ben, who has a laptop, and Sam, who has three computers and a phone
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "studio"
		teamSettings.OwnerDeviceCount = 3
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		benMember, benDevice := joinUserTeam6Member(ctx, t, world, team, "ben")
		laptop, desktop, stolen := openLife5Device(t, team.Clients[0]), openLife5Device(t, team.Clients[1]), openLife5Device(t, team.Clients[2])
		ben := openLife5Device(t, benDevice)
		configRepoId, err := gkmConcurrencyConfigRepoId(laptop.T3Device)
		if err != nil {
			t.Fatal(err)
		}
		planRepoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, laptop.T3Device, planRepoId, benMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		if _, err := team.FileStatement(ctx, laptop.T3Device, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: planRepoId.Bytes(), SidecarId: desktop.Sidecar().Identity().SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("let the desktop administer the plan: %v", err)
		}
		// no device keeps a full copy of this one, nor of the Team's directory
		loneRepoId, err := team.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop.T3Device, phone.app)
		site.awaitListenersRepo(ctx, t, laptop)
		if err := team.Sync(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		for _, device := range []*life5Device{laptop, desktop, stolen, ben} {
			if _, err := worldKeysAwaitGeneration(ctx, device.T3Device, planRepoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s's key for the plan: %v", device.Name, err)
			}
		}
		writes := []*life5Write{
			laptop.write(ctx, t, planRepoId, "plan/roof.txt", "The roof is ordered for Tuesday.\n"),
			desktop.write(ctx, t, planRepoId, "plan/budget.txt", "The roof costs 4,200.\n"),
		}
		laptop.write(ctx, t, loneRepoId, "scratch.txt", "Nobody keeps a copy of this.\n")
		desktop.mirror(ctx, t, planRepoId)
		stolen.reads(ctx, t, writes...)
		phonePlan, err := sdk.ParseId(planRepoId.String())
		if err != nil {
			t.Fatal(err)
		}
		phoneReads := func(write *life5Write) {
			t.Helper()
			file := userStoreAwaitPathVersion(ctx, t, phone.app.GetEvs(), phonePlan, write.path, int64(write.ack.PathVersion))
			if string(file.Data) != string(write.content) || file.SignerSidecarId == nil || file.SignerSidecarId.String() != write.signer.String() {
				t.Errorf("the phone reads %s as %q, not as it was signed", write.path, file.Data)
			}
		}
		phoneReads(writes[1])

		// `ur status` says beforehand what nobody could bring back
		status, err := sidecar.EvsMirrorStatusLines(ctx, &sidecar.EvsMirrorStatusArgs{
			State: laptop.Follower().VerifiedState(), SidecarId: laptop.Sidecar().Identity().SidecarId,
			Services: func(sidecar.ConfigIndexer) ([]protocol.IndexerService, bool) { return nil, false },
		})
		if err != nil || !strings.Contains(strings.Join(status, "\n"), "unmirrored: repo "+team.DirectoryId().String()) {
			t.Fatalf("the Team's directory is on no device and the status says %q, %v", status, err)
		}

		// Sam's old network, whose plan ended, the garden, and an account that is about to be closed
		attic, atticDevice := addLife5PaidNetwork(ctx, t, world, "attic")
		atticRepoId, err := attic.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		atticConfigRepoId, err := gkmConcurrencyConfigRepoId(atticDevice.T3Device)
		if err != nil {
			t.Fatal(err)
		}
		photos := atticDevice.write(ctx, t, atticRepoId, "photos/index.txt", "1998: the house by the lake.\n")
		atticDevice.mirror(ctx, t, atticRepoId, atticConfigRepoId)
		atticEnd := endLife5Plan(ctx, t, world, attic, atticDevice)
		garden := openLife5Garden(ctx, t, world, space, closing)
		for _, device := range []*life5Device{laptop, desktop, stolen, ben, atticDevice} {
			device.screens = closing.Screens()
		}
		garden.screens = closing.Screens()
		garden.write(ctx, t, "beds.txt", "Beans in the north bed.\n")
		closet, closetDevice := addLife5PaidNetwork(ctx, t, world, "closet")
		closetRepoId, err := closet.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		closetScope := "repo:" + closetRepoId.String() + ":rw"

		database.dump(ctx, t)

		// Today: work goes on, Sam's stolen laptop is revoked, and the closet's account is closed.
		writes = append(writes,
			laptop.write(ctx, t, planRepoId, "plan/roof.txt", "The roof comes on Wednesday.\n"),
			desktop.write(ctx, t, planRepoId, "plan/crew.txt", "Ben brings the ladder.\n"),
		)
		writes = writes[1:]
		revoked, err := team.RevokeDevice(ctx, laptop.T3Device, stolen.T3Device, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST)
		if err != nil {
			t.Fatal(err)
		}
		if err := team.Sync(ctx, revoked.GetVersion()); err != nil {
			t.Fatal(err)
		}
		// The keys the revocation turned have long reached everybody by the time the site is lost. A group re-formed from
		// an older key than another device holds is refused there.
		for _, device := range []*life5Device{laptop, desktop, ben} {
			for _, repoId := range []sidecar.Id{configRepoId, planRepoId} {
				if _, err := worldKeysAwaitGeneration(ctx, device.T3Device, repoId, 2, defaultWorldKeysSettings()); err != nil {
					t.Fatalf("%s's key after the revocation: %v", device.Name, err)
				}
			}
		}
		if err := worldNameHostedStore(ctx, closet.NetworkId, false); err != nil {
			t.Fatal(err)
		}
		staff := session.NewLocalClientSession(ctx, "", nil)
		defer staff.Cancel()
		if removed := controller.RemoveNetworkAndContacts(staff, closet.NetworkId, &closet.OwnerUserId, nil); removed.Outcome != model.RemoveNetworkRemoved || !model.IsNetworkDeleted(ctx, closet.NetworkId) {
			t.Fatalf("close the closet's account: %s", removed.Outcome)
		}
		laptop.mirror(ctx, t, planRepoId, configRepoId)

		before := site.lose(ctx, t, blocks, team.NetworkId)
		for _, device := range []*life5Device{laptop, ben} {
			device.readTo(t, before)
		}
		if model.IsNetworkDeleted(ctx, closet.NetworkId) {
			t.Fatal("yesterday's dump already knows of today's deletion")
		}
		// what is on the garden's own phone needs no data center
		garden.write(ctx, t, "rain.txt", "It rained while the site was down.\n")

		site.newFrame(t)
		site.step(ctx, t, sidecarrestore.StepHardware)
		site.step(ctx, t, sidecarrestore.StepOps)
		site.byHand(t, sidecarrestore.StepAbuse, "no abuse mail since the dump")
		site.byHand(t, sidecarrestore.StepDns, "no zone in this story")
		site.apiStep(ctx, t)
		site.setGates(false, true)
		for _, name := range blocks {
			if err := world.Start(name); err != nil {
				t.Fatal(err)
			}
		}
		site.byHand(t, sidecarrestore.StepLabels, "no name in this story")

		// While the others wait for their devices, the garden's phone is served as ever. Nobody else gets a token but to
		// re-seed, the closed account's laptop included, and the attic's days run on.
		if err := life5NewToken(ctx, garden.phone.app.Core(), site, "sockets"); err != nil {
			t.Errorf("the garden's phone waits for the restore of others' stores: %v", err)
		}
		garden.write(ctx, t, "seeds.txt", "Order seeds.\n")
		if err := laptop.newToken(ctx, site, "sockets"); !life5RestoreRequired(err) {
			t.Errorf("the Team's laptop was given a token before its log is back: %v", err)
		}
		if err := closetDevice.newToken(ctx, site, "evs", closetScope); err == nil {
			t.Error("the restored rows gave the closed account's laptop its store again")
		}
		// The restored rows still list it as its network's admin, and no step learns of a closed account.
		t.Logf("the closed account's laptop asks to re-seed: %v", closetDevice.newToken(ctx, site, "evs", "repo:"+closetRepoId.String()+":admin"))
		atticEnd.requireDay(ctx, t, "during the restore")

		// Sam's laptop has everything, and still waits for a second member's device.
		alone, err := laptop.reseed(ctx, t, site)
		if err != nil || !alone.LogWaiting || len(alone.Repos) != 0 {
			t.Fatalf("one member's device alone brought the Team back: %+v, %v", alone, err)
		}
		first, err := world.T3().Host().Blobs.FirstCluster()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sidecar.ReadEvsRepoPlace(ctx, first, planRepoId); !errors.Is(err, sidecar.ErrEvsRepoNotPlaced) {
			t.Fatalf("a repo came back before two members' devices agreed on the log: %v", err)
		}
		if result, err := ben.reseed(ctx, t, site); err != nil || !result.LogWaiting {
			t.Fatalf("Ben's device sends its log: %+v, %v", result, err)
		}
		unlisten := laptop.Follower().Client().AddEntryCallback(func(entry *sidecar.SidecarAuthorityEntry) {
			t.Logf("the log goes on at %d with an entry of kind %d, type %#x", entry.Pin.GetVersion(), entry.Kind, entry.Signed.GetType())
		})
		defer unlisten()
		over := run.Disturb(t, world, 0, 1, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/config/reseed", Status: run.faultStatus(1),
			Count: 1, Match: userAskedBy(laptop.Sidecar().Identity().ClientId)})
		if run.Chaos {
			// the command says that it failed, and he gives it again
			if result, err := laptop.reseed(ctx, t, site); err == nil {
				t.Fatalf("studio-0's re-seed was done without api's answer: %+v", result)
			}
		}
		over()
		result := laptop.reseedWhole(ctx, t, site)
		if tip := result.Log.Tip; tip.GetVersion() != before.GetVersion() || !bytes.Equal(tip.GetChain(), before.GetChain()) {
			t.Fatalf("the log came back at %d, not at the position and digest before the loss, %d", tip.GetVersion(), before.GetVersion())
		}
		if result.Resumed.GetVersion() != before.GetVersion()+1 {
			t.Fatalf("the log goes on at %d, want %d", result.Resumed.GetVersion(), before.GetVersion()+1)
		}
		reseeded := time.Now()
		// The others need the new groups' keys from Sam's laptop first. An ask that reaches gkm before it has read the
		// log that just came back is lost, and goes again a minute later (LateAskInterval).
		func() {
			followCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			for _, device := range []*life5Device{laptop, desktop, ben} {
				client := device.Follower().Client()
				if _, err := client.WaitFor(followCtx, result.Resumed.GetVersion()); err != nil {
					t.Fatalf("%s follows the log that came back at %d: %v, %v", device.Name, client.Pin().GetVersion(), err, client.FollowError())
				}
			}
			keySettings := defaultWorldKeysSettings()
			keySettings.GenerationTimeout = 3 * time.Minute
			for _, device := range []*life5Device{laptop, desktop, ben} {
				if _, err := worldKeysAwaitGeneration(followCtx, device.T3Device, planRepoId, 3, keySettings); err != nil {
					t.Fatalf("%s's key of the plan's new group: %v", device.Name, err)
				}
			}
			awaitPassiveVaultWithinT3(t, followCtx, keySettings.GenerationTimeout, "the phone's key of the plan's new group", func(context.Context) (bool, error) {
				return phone.app.Core().GkmHeldKey(planRepoId, 3) != nil, nil
			})
			// one ask of a device's may be lost, never two: the next is on time and a holder answers it within its jitter
			gkm := sidecar.DefaultGkmSettings()
			took, most := time.Since(reseeded).Round(time.Second), gkm.LateAskInterval+gkm.LateDeliverJitter+siteSettings.KeyMargin
			t.Logf("every device held the plan's new key %s after the re-seed", took)
			if most < took {
				t.Errorf("the last device held the plan's new key %s after the re-seed, not within %s", took, most)
			}
		}()
		if err := team.Sync(ctx, result.Resumed.GetVersion()); err != nil {
			t.Fatal(err)
		}
		if err := laptop.newToken(ctx, site, "sockets"); err != nil {
			t.Errorf("the Team's log is back and its laptop gets no token: %v", err)
		}

		// The attic's own device brings its copies back, which are nothing new, and its log goes on as any that our servers
		// hold until somebody brings it home. The day its files go stands.
		atticBefore := atticDevice.Follower().Client().Pin().GetVersion()
		atticResumed := atticDevice.reseedWhole(ctx, t, site).Resumed.GetVersion()
		if atticResumed != atticBefore+1 {
			t.Fatalf("the attic's log goes on at %d, want %d", atticResumed, atticBefore+1)
		}
		func() {
			followCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			if _, err := atticDevice.Follower().Client().WaitFor(followCtx, atticResumed); err != nil {
				t.Fatalf("the attic's device follows the log that came back at %d: %v", atticResumed, err)
			}
		}()
		atticDevice.reads(ctx, t, photos)
		atticEnd.requireDay(ctx, t, "after its store came back")
		atticEnd.requireLimits(ctx, t, world, atticDevice.T3Device, atticEnd.fell)

		for _, name := range []string{sidecarrestore.StepAuthority, sidecarrestore.StepRows} {
			site.byHand(t, name, "the devices brought the logs back")
		}
		site.step(ctx, t, sidecarrestore.StepBilling)
		for _, name := range []string{sidecarrestore.StepGroups, sidecarrestore.StepRepos, sidecarrestore.StepDrops} {
			site.byHand(t, name, "the devices did this part")
		}

		// Every write a device kept is back, signed by who wrote it, and work goes on. The phone hears of it and reads again.
		for _, device := range []*life5Device{laptop, desktop, ben} {
			device.reads(ctx, t, writes...)
		}
		for _, write := range writes {
			phoneReads(write)
		}
		changes := make(userStoreRepoChanges, 32)
		listen := phone.app.GetEvs().AddRepoChangeListener(phonePlan, changes)
		defer listen.Close()
		after := ben.write(ctx, t, planRepoId, "plan/ladder.txt", "The ladder is in the van.\n")
		laptop.reads(ctx, t, after)
		phoneReads(after)

		// The desktop comes back late with yesterday's copy: evs has all of it and more, and counts nothing twice.
		stored := site.countedBytes(ctx, t, team.NetworkId)
		late, err := desktop.evs.Repo(planRepoId).Reseed(ctx, &sidecar.EvsReseedArgs{IncidentId: site.incidentId.Bytes()})
		if err != nil || !late.Whole() {
			t.Fatalf("the late desktop re-seeds an older history: %+v, %v", late, err)
		}
		for _, device := range []*life5Device{laptop, desktop, ben} {
			device.reads(ctx, t, append(writes, after)...)
		}
		if again := site.countedBytes(ctx, t, team.NetworkId); stored == 0 || again != stored {
			t.Errorf("the Team stores %d bytes, and %d after its desktop sent the same history", stored, again)
		}

		// The restored rows still listed the stolen laptop, but its revocation came back with the log.
		var content bytes.Buffer
		if _, err := stolen.evs.Repo(planRepoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plan/ladder.txt", Fresh: true}, &content); err == nil || content.Len() != 0 {
			t.Fatalf("the revoked laptop read %d bytes after the restore: %v", content.Len(), err)
		}
		if err := stolen.newToken(ctx, site, "evs", "repo:"+planRepoId.String()+":r"); err == nil {
			t.Error("the restored rows gave the revoked laptop a token")
		}
		awaitPassiveVaultT3(t, ctx, "api to deactivate the stolen laptop's client again", func(ctx context.Context) (bool, error) {
			active, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
			return err == nil && !active[server.Id(stolen.Sidecar().Identity().ClientId)], err
		})

		// The operator closes: what nobody could bring back is named, as the status had it, and nothing else is.
		site.setGates(false, false)
		for _, name := range blocks {
			if err := world.Restart(name); err != nil {
				t.Fatal(err)
			}
		}
		if err := closetDevice.newToken(ctx, site, "evs", closetScope); err == nil {
			t.Error("the end of the restore gave the closed account's laptop its store again")
		}
		site.now = func() time.Time { return server.NowUtc().Add(siteSettings.ReseedWindow) }
		site.step(ctx, t, sidecarrestore.StepClose)
		named := map[string]bool{}
		for _, row := range site.incident.RowsOfKind(sidecarrestore.ListKindCloseNotReseeded) {
			named[row.RowId] = true
		}
		for _, lost := range []sidecar.Id{loneRepoId, team.DirectoryId()} {
			if !named[lost.String()] {
				t.Errorf("the close does not name %s, which no device kept: %v", lost, named)
			}
		}
		for _, back := range []sidecar.Id{planRepoId, configRepoId, atticRepoId, atticConfigRepoId} {
			if named[back.String()] {
				t.Errorf("the close names %s as lost, and it is back", back)
			}
		}
		for _, device := range []*life5Device{laptop, ben} {
			device.reads(ctx, t, append(writes, after)...)
		}
		garden.reads(ctx, t)
		// nothing pays for the attic still: what came back is read until its day, and nothing new is taken
		atticEnd.requireRefused(ctx, t, atticRepoId, "photos/new.txt", "1999: the lake again.\n")
		atticDevice.reads(ctx, t, photos)
		atticEnd.requireDay(ctx, t, "once the restore is closed")
		t.Logf("%s", site.out.String())

		capture := closing.currentCapture()
		for _, write := range append(writes, after, photos) {
			closing.Plant(capture, "a file", strings.TrimSpace(string(write.content)))
		}
		for _, note := range garden.notes {
			closing.Plant(capture, "a garden note", strings.TrimSpace(note))
		}
		closing.keepsItsOwnStore(garden.network, []sidecar.Id{garden.phone.app.Core().Identity().SidecarId}, sidecar.Id(garden.repo.Bytes()))
		closing.finish(ctx, t)
		run.Complete()
	})
}
