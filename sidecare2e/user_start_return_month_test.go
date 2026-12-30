//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-6 on a computer of Cleo's own (INTEGRATION.md 10.10): her laptop runs an older release of the real `ur` from its
// unit, is closed for thirty days with an edit its network never took, and opens on a team that has moved on. Its clock is
// two hours wrong at first, its release lacks a feature the team turned on meanwhile, and it locks itself while it waits
// for the update.
//
// The laptop is closed while all of the month's changes happen. Six of the thirty days pass on the clock of the team's
// log (case_clock_test.go), whose entries carry them: as far as it may run ahead of the devices (userStart6Ahead). Tokens
// and certificates keep the machine's time, as every case's do.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// How far acme's log runs ahead of the machine's time while the laptop is closed. api judges a device's proofs at the
	// machine's time and a statement lives seven days at most, so a log further ahead takes nothing the laptop signs.
	userStart6Ahead = 6 * 24 * time.Hour
	userStart6Skew  = 2 * time.Hour
	// Cleo's pass while the laptop was closed, and the one she takes when it opens again.
	userStart6OldPass = "cleo's pass before her trip"
	userStart6NewPass = "cleo's pass after her trip"
	// The ref the team wrote to while the laptop was closed.
	userStart6AwayRef = "while-away"
)

// A push a device signed, as it left the device.
type userStart6Push struct {
	refId      []byte
	generation uint64
}

// What the laptop asked the services to keep, by kind: statements of the log, pushes and keys. The other devices of the
// case run in the test's own process and come by another way.
type userStart6Sent struct {
	stateLock  sync.Mutex
	statements []string
	keys       []string
	pushes     []*userStart6Push
}

// Keeps the writes of one request of the laptop's.
func (self *userStart6Sent) add(device string, head []byte, body []byte) {
	line, _, _ := strings.Cut(string(head), "\n")
	method, address, _ := strings.Cut(line, " ")
	if device != userVariantLaptop || method == "GET" || method == "HEAD" {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case strings.Contains(address, "/network/config/"):
		self.statements = append(self.statements, line)
	case strings.Contains(address, "/gkm/groups"), strings.Contains(address, "/gkm/repos/"):
		self.keys = append(self.keys, line)
	case strings.Contains(address, "/evs/v1/repos/") && strings.HasSuffix(address, "/push"):
		request, signed, push := &protocol.EvsPushRequest{}, &bridge.Signed{}, &protocol.EvsPush{}
		if proto.Unmarshal(body, request) == nil && proto.Unmarshal(request.GetStatement(), signed) == nil && proto.Unmarshal(signed.GetBody(), push) == nil {
			self.pushes = append(self.pushes, &userStart6Push{refId: push.GetRefId(), generation: push.GetGeneration()})
		}
	}
}

// Forgets what was sent so far.
func (self *userStart6Sent) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.statements, self.keys, self.pushes = nil, nil, nil
}

// Holds that the laptop signed no statement, sealed no edit and gave no key since the last clear.
func (self *userStart6Sent) requireNothing(t testing.TB, when string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < len(self.statements)+len(self.keys)+len(self.pushes) {
		t.Errorf("%s the laptop sent %d pushes, the statements %q and the keys %q", when, len(self.pushes), self.statements, self.keys)
	}
}

// How far each ref of the notes had come, by its id.
type userStart6Refs map[sidecar.Id]uint64

// The refs of the notes as repo's device lists them from their store.
func userStart6RefsOf(ctx context.Context, repo *sidecar.EvsRepo) (userStart6Refs, error) {
	listing, err := repo.ListRefs(ctx, nil)
	if err != nil {
		return nil, err
	}
	refs := userStart6Refs{}
	for _, ref := range listing.Refs {
		refId, err := sidecar.IdFromBytes(ref.GetRefId())
		if err != nil {
			return nil, err
		}
		refs[refId] = ref.GetVersion()
	}
	return refs, nil
}

// The names of the refs a case knows by name, by their ids: git's main, the others' ref of files, the index of what the
// notes hold, and names.
func userStart6RefNames(ctx context.Context, repo *sidecar.EvsRepo, names ...string) (map[sidecar.Id]string, error) {
	refIdNames := map[sidecar.Id]string{}
	for _, name := range append([]string{"main", userStart6AwayRef, string(sidecar.EvsIndexRefName)}, names...) {
		refId, err := repo.RefIdOf(ctx, []byte(name))
		if err != nil {
			return nil, fmt.Errorf("the id of the ref %s: %w", name, err)
		}
		refIdNames[refId] = name
	}
	return refIdNames, nil
}

// The pushes signer made to the notes past the versions of since, each as its ref, its version, what it is and what it
// was sealed at.
func userStart6PushesBy(ctx context.Context, repo *sidecar.EvsRepo, signer sidecar.Id, refs userStart6Refs, since userStart6Refs, names ...string) ([]string, error) {
	refIdNames, err := userStart6RefNames(ctx, repo, names...)
	if err != nil {
		return nil, err
	}
	pushes := []string{}
	for refId, version := range refs {
		if version <= since[refId] {
			continue
		}
		walked, err := repo.Client().Verifier().Walk(ctx, repo.RepoId(), refId, 0, sidecar.EvsChainStart(repo.RepoId(), refId), version)
		if err != nil {
			return nil, fmt.Errorf("the log of ref %s: %w", refId, err)
		}
		for _, each := range walked {
			push := each.Statement.Push
			if each.Version <= since[refId] || !bytes.Equal(push.GetSignerSidecarId(), signer.Bytes()) {
				continue
			}
			name := refIdNames[refId]
			if name == "" {
				name = refId.String()
			}
			pushes = append(pushes, fmt.Sprintf("%s at %d: flags %d, %d changes, sealed with generation %d at the log's entry %d, at %s",
				name, each.Version, push.GetFlags(), len(push.GetChanges()), push.GetGeneration(), push.GetAuth().GetVersion(),
				time.UnixMilli(push.GetTimeMs()).UTC().Format("15:04:05.000")))
		}
	}
	slices.Sort(pushes)
	return pushes, nil
}

// The generations of the keys the laptop's pushes to a ref were sealed with, oldest first.
func (self *userStart6Sent) generations(refId sidecar.Id) []uint64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	generations := []uint64{}
	for _, push := range self.pushes {
		if bytes.Equal(push.refId, refId.Bytes()) {
			generations = append(generations, push.generation)
		}
	}
	return generations
}

// Acme, the team Cleo works in, with her desktop beside the laptop the case is about.
type userStart6Team struct {
	*WorldTeam
	world *userOffWorld
	// The clock of acme's log.
	clock *caseWorldClock
	// Ana's laptop, the Owner's device.
	ana *sidecart3.T3Device
	// Cleo and her desktop at work.
	cleo    *WorldTeamMember
	desktop *sidecart3.T3Device
	repo    *sidecar.EvsRepo
}

// Opens acme with Cleo in it and a repo of notes she may write, and makes it the network the world's computers join, by
// Cleo's sign-in.
func openUserStart6Team(ctx context.Context, t testing.TB, world *userOffWorld) *userStart6Team {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("open acme: %v", err)
	}
	self := &userStart6Team{WorldTeam: team, world: world, clock: installUserRecoveryClock(t, world.World), ana: team.WorldNetwork.Owner()}
	self.cleo, self.desktop = self.join(ctx, t, "cleo")
	self.repo = createUserStartSelectionRepo(ctx, t, team.WorldNetwork, self.cleo.MemberId, "notes")
	world.Network, world.Credential = team.T3Network, strings.TrimPrefix(self.cleo.Root, "Bearer ")
	return self
}

// Moves acme's log on by a time. What the test's devices file counts its life from the machine's time, so that moves too.
func (self *userStart6Team) pass(duration time.Duration) {
	self.clock.advanceTo(self.clock.Now().Add(duration))
	self.world.World.T3().Settings().StatementLife = self.clock.Now().Sub(time.Now()) + time.Hour
}

// Ana invites a person, who joins with a device of their own.
func (self *userStart6Team) join(ctx context.Context, t testing.TB, name string) (*WorldTeamMember, *sidecart3.T3Device) {
	t.Helper()
	person, err := self.world.World.NewPerson(ctx, name)
	if err != nil {
		t.Fatalf("%s's account: %v", name, err)
	}
	invite, err := self.Invite(ctx, self.Owner, self.ana, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	member, err := self.Accept(ctx, person, invite)
	if err != nil {
		t.Fatalf("%s accepts: %v", name, err)
	}
	if _, err := self.AdmitMember(ctx, self.ana, member); err != nil {
		t.Fatalf("admit %s: %v", name, err)
	}
	if err := self.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	devices, err := self.AddMemberDevices(ctx, member, invite, 1)
	if err != nil {
		t.Fatalf("%s's device: %v", name, err)
	}
	return member, devices[0]
}

// Where the team's log stands, as Ana's laptop verified it.
func (self *userStart6Team) position(ctx context.Context, t testing.TB) uint64 {
	t.Helper()
	client := self.ana.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	return client.Pin().GetVersion()
}

// Rotates the notes' key and has Cleo's desktop write a file sealed with the new one. Answers the key's generation.
func (self *userStart6Team) rotateAndWrite(ctx context.Context, t testing.TB, path string, content string) uint64 {
	t.Helper()
	key, err := self.ana.Gkm.RotateRepo(ctx, self.repo.RepoId())
	if err != nil {
		t.Fatalf("rotate the notes' key: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.desktop, self.repo.RepoId(), key.Generation(), defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	client, err := self.desktop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Repo(self.repo.RepoId()).Write(ctx, &sidecar.EvsWriteArgs{
		RefName: []byte(userStart6AwayRef), Path: path, Content: strings.NewReader(content), Size: int64(len(content)),
	}); err != nil {
		t.Fatalf("write %s on Cleo's desktop: %v", path, err)
	}
	return key.Generation()
}

// Ana reads what the implicit tag owners would cover and turns them on: the feature the laptop's release does not know.
func (self *userStart6Team) turnOnFeature(ctx context.Context, t testing.TB) {
	t.Helper()
	turnOnUserStart6Feature(ctx, t, self.ana.Sidecar(), sidecar.Id(self.NetworkId))
}

// Turns the owners of implicit tags on, once the network allows it.
func turnOnUserStart6Feature(ctx context.Context, t testing.TB, core *sidecar.Sidecar, networkId sidecar.Id) {
	t.Helper()
	userRecoveryWait(ctx, t, "turning the new feature on", func() (bool, error) {
		review, err := core.PreviewImplicitTagInventory(ctx, networkId)
		if err != nil {
			return false, err
		}
		_, err = core.ActivateImplicitTagOwners(ctx, &sidecar.ImplicitTagActivationArgs{NetworkId: networkId, ReviewSha256: review.ReviewSha256, Confirmed: true})
		return err == nil, err
	})
}

// Cleo's laptop in acme, with a clone of the notes.
type userStart6Laptop struct {
	*userOffComputer
	// The clone, and the notes' address as git has it.
	notes   string
	address string
}

const (
	userStart6SharedPath = "shared.txt"
	userStart6Shared     = "Acme's notes before Cleo closed her laptop\n"
)

// Installs the promoted release on a new laptop of Cleo's, signs it in, has her desktop admit it, and starts the notes in
// a clone.
func (self *userStart6Team) openLaptop(ctx context.Context, t testing.TB, args *computer.Args) *userStart6Laptop {
	t.Helper()
	on := &userStart6Laptop{userOffComputer: self.world.LayOut(t, userVariantLaptop, computetest.FakeInstallByScript, args)}
	updInstall(ctx, t, on.userOffComputer, computer.SudoFree)
	on.SignIn(ctx, t)
	approveUserStartSelectionDevice(ctx, t, self.desktop, on.Binding, self.cleo.MemberId)
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	on.startNotes(ctx, t, self.repo.RepoId())
	return on
}

// Starts the notes in a clone of their repo.
func (self *userStart6Laptop) startNotes(ctx context.Context, t testing.TB, repoId sidecar.Id) {
	t.Helper()
	self.notes, self.address = self.Home()+"/notes", "ur://"+self.World.NetworkId().String()+"/id:"+repoId.String()
	self.Do(ctx, t, 0, "git", "clone", "--quiet", self.address, self.notes)
	self.Do(ctx, t, 0, "ur", "mount", "add", self.notes, "--repo="+repoId.String())
	self.git(ctx, t, 0, "config", "user.name", "Cleo")
	self.git(ctx, t, 0, "config", "user.email", "cleo@people.example")
	self.git(ctx, t, 0, "switch", "--quiet", "-C", "main")
	self.commit(ctx, t, userStart6SharedPath, userStart6Shared, "Start the notes")
	self.git(ctx, t, 0, "push", "--quiet", "origin", "main")
}

// Runs git in the clone, which ends with exit.
func (self *userStart6Laptop) git(ctx context.Context, t testing.TB, exit int, args ...string) string {
	t.Helper()
	return self.Do(ctx, t, exit, append([]string{"git", "-C", self.notes}, args...)...)
}

// Writes a file of the clone and commits it.
func (self *userStart6Laptop) commit(ctx context.Context, t testing.TB, path string, content string, message string) {
	t.Helper()
	if err := self.WriteFile(self.notes+"/"+path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	self.git(ctx, t, 0, "add", path)
	self.git(ctx, t, 0, "commit", "--quiet", "-m", message)
}

// Holds that a command of Cleo's fails, and answers what it said.
func (self *userOffComputer) requireRefused(ctx context.Context, t testing.TB, what string, argv ...string) string {
	t.Helper()
	result, err := self.Run(ctx, &computer.Command{Argv: argv, Env: self.Env})
	if err != nil || result.Exit == 0 {
		t.Errorf("%s: %v did not fail: %v\n%s", what, argv, err, result.Stdout)
	}
	return result.Stdout + result.Stderr
}

// A file of the notes that is there at the end of a case, on a ref of its own or on main.
type userStart6Note struct {
	kind    string
	path    string
	content string
	ref     string
}

// Has the case's close look for the notes at the services, where none may be readable, and on Ana's screen, where each is.
// Answers how many bytes they are.
func (self *userStart6Team) closeNotes(closing *caseClose, notes ...*userStart6Note) int {
	return closeUserStart6Notes(closing, self.world.World, "Ana's laptop", self.repo, notes...)
}

// Hands the close each note and who reads it, and answers how many bytes they came to.
func closeUserStart6Notes(closing *caseClose, world *World, reader string, repo *sidecar.EvsRepo, notes ...*userStart6Note) int {
	capture, screens, written := world.T3().Net().Capture(), closing.Screens(), 0
	for _, note := range notes {
		closing.Plant(capture, note.kind, strings.TrimSpace(note.content))
		var ref []byte
		if note.ref != "" {
			ref = []byte(note.ref)
		}
		screens.Reads(reader, note.kind, func(ctx context.Context) (string, error) {
			var content bytes.Buffer
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: ref, Path: note.path, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says(reader, note.kind, note.content)
		written += len(note.content)
	}
	return written
}

// Everything the laptop's running daemon told its apps since it started.
func (self *userOffComputer) Events(ctx context.Context, t testing.TB) []*sidecar.DaemonEvent {
	t.Helper()
	start := &sidecar.DaemonEventsReply{}
	if err := self.call(ctx, sidecar.DaemonMethodEvents, &sidecar.DaemonEventsParams{}, start); err != nil {
		t.Fatalf("%s: the daemon's events: %v", self.Name, err)
	}
	// a cursor is the ring's id and a sequence that starts at 1
	after, events := start.Cursor[:strings.LastIndex(start.Cursor, ":")+1]+"0", []*sidecar.DaemonEvent{}
	for {
		reply := &sidecar.DaemonEventsReply{}
		if err := self.call(ctx, sidecar.DaemonMethodEvents, &sidecar.DaemonEventsParams{After: after}, reply); err != nil {
			t.Fatalf("%s: the daemon's events: %v", self.Name, err)
		}
		if reply.Gap {
			t.Fatalf("%s: the daemon no longer holds its first events", self.Name)
		}
		if len(reply.Events) == 0 {
			return events
		}
		events, after = append(events, reply.Events...), reply.Cursor
	}
}

// Holds that the daemon raised no alarm, and answers how many times it said an update is needed.
func (self *userOffComputer) requireNoAlarm(ctx context.Context, t testing.TB) int {
	t.Helper()
	upgrades := 0
	for _, event := range self.Events(ctx, t) {
		if event.HeadAlarm != "" || event.EvsAlarm != "" || event.SearchAlarm != "" || event.RecordAlarm != "" {
			t.Errorf("%s: the daemon raised %s: %q %q %q %q, of device %v and repo %v", self.Name, event.Kind, event.HeadAlarm, event.EvsAlarm, event.SearchAlarm,
				event.RecordAlarm, event.SidecarId, event.RepoId)
		}
		if event.Kind == string(sidecar.SidecarEventUpgradeRequired) {
			upgrades += 1
		}
	}
	return upgrades
}

// Runs `ur status` until its screen passes check, and answers it.
func (self *userOffComputer) awaitStatus(ctx context.Context, t testing.TB, what string, check func(screen string) bool) string {
	t.Helper()
	// the last command ends by itself, so that a wait which is over says what the screen showed
	step, cancel := userOffStep(ctx)
	defer cancel()
	screen := ""
	if err := s5Wait(step, func() error {
		if screen = self.Do(ctx, t, 0, "ur", "status"); !check(screen) {
			return errors.New(screen)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: ur status never says %s: %v\n%s\nthe daemon's log:\n%s", self.Name, what, err, self.World.recentCalls(self.Name), updService(self, "", "log"))
	}
	return screen
}

// Runs `ur status` until it says the laptop follows its network's log to version, and answers the screen.
func (self *userOffComputer) awaitPosition(ctx context.Context, t testing.TB, version uint64) string {
	t.Helper()
	return self.awaitStatus(ctx, t, fmt.Sprintf("that it follows its network to %d", version), func(screen string) bool {
		var position uint64
		_, after, found := strings.Cut(screen, "  config:   followed, at position ")
		_, err := fmt.Sscanf(after, "%d", &position)
		return found && err == nil && version <= position
	})
}

// Starts or stops the unit of the laptop's daemon.
func (self *userOffComputer) unit(ctx context.Context, t testing.TB, act string) {
	t.Helper()
	self.Do(ctx, t, 0, "systemctl", "--user", act, updUnit)
	if act == "stop" {
		return
	}
	stepCtx, cancel := userOffStep(ctx)
	defer cancel()
	if err := s5Wait(stepCtx, func() error {
		client, err := self.dial(stepCtx)
		if err == nil {
			client.Close()
		}
		return err
	}); err != nil {
		t.Fatalf("%s: the daemon does not answer after systemctl %s: %v\n%s", self.Name, act, err, updService(self, "", "log"))
	}
}

// Types pass at `ur unlock`, which ends with exit. ur asks for it only where its key store doesn't open the keychain
// (withoutKeyFile).
func (self *userOffComputer) unlockWith(ctx context.Context, t testing.TB, exit int, pass string) string {
	t.Helper()
	return self.At(ctx, t, exit, []string{"ur", "unlock"}, userOffAnswer{Asked: "pass: ", Typed: pass})
}

// Has ur unable to read its key file while act runs, so that the pass is what opens the keychain.
func (self *userOffComputer) withoutKeyFile(t testing.TB, act func()) {
	t.Helper()
	withoutUserStartReturnKeyFile(t, self.Host(self.State()), act)
}

// Lets the laptop's time pass with nobody at it until its keychain has locked itself: not in nine idle minutes, and soon
// after ten. Any request would be a use of it, so only its daemon's log tells.
func (self *userOffComputer) awaitIdleLock(ctx context.Context, t testing.TB) {
	t.Helper()
	const line = "[keys]auto-lock after 10m0s idle"
	before := strings.Count(updService(self, "", "log"), line)
	// a daemon whose wait is over acts within the moment this gives it
	locks := func(moment time.Duration) bool {
		settled, cancel := context.WithTimeout(ctx, moment)
		defer cancel()
		return s5Wait(settled, func() error {
			if before < strings.Count(updService(self, "", "log"), line) {
				return nil
			}
			return errors.Join(errors.New("the keychain is open"), self.Elapse(0))
		}) == nil
	}
	// a daemon counts from the moment it sees her last command end, which must not fall within the minutes that pass at once
	if locks(2 * time.Second) {
		t.Error("the laptop locked itself while Cleo was at it")
		return
	}
	for range 9 {
		if err := self.Elapse(time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if locks(2 * time.Second) {
		t.Error("the laptop locked itself before its ten idle minutes were over")
		return
	}
	if err := self.Elapse(2 * time.Minute); err != nil {
		t.Fatal(err)
	}
	if !locks(30 * time.Second) {
		t.Errorf("the laptop has not locked itself eleven minutes after its last use:\n%s", updService(self, "", "log"))
	}
}

// A copy of files of the laptop's, taken and put back outside it: what a thief of a backup holds, or the laptop's whole
// state before the case tries that copy on it.
func (self *userOffComputer) copyOut(ctx context.Context, t testing.TB, folder string, names ...string) {
	t.Helper()
	userStart6Copy(ctx, t, self.Host(self.State()), folder, names...)
}

// Copies files of the computer's state from folder.
func (self *userOffComputer) copyIn(ctx context.Context, t testing.TB, folder string, names ...string) {
	t.Helper()
	userStart6Copy(ctx, t, folder, self.Host(self.State()), names...)
}

// Copies the named files of a device's state from one folder to another, in place of what is there.
func userStart6Copy(ctx context.Context, t testing.TB, from string, to string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(from, name)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(to, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(to, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if output, err := exec.CommandContext(ctx, "cp", "-a", filepath.Join(from, name), filepath.Join(to, name)).CombinedOutput(); err != nil {
			t.Fatalf("copy %s: %v\n%s", name, err, output)
		}
	}
}

// The hosted world of a case of START-6, which keeps in sent what the laptop has the services write.
func userStart6Settings(sent *userStart6Sent) *userVariantSettings {
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Pass, settings.Phone = userStart6OldPass, false
	settings.Ingress.CertificateLifetime, settings.Ingress.Tee = 3*24*time.Hour, sent.add
	settings.Configure = append(settings.Configure, func(world *WorldSettings) { world.KeyResyncInterval = time.Second })
	return settings
}

// START-6. Cleo's laptop comes back to acme after thirty days, with an edit nobody has seen, a clock two hours wrong and an
// `ur` older than a feature the team turned on.
func TestE2eUserStart6(t *testing.T) {
	run := newUserVariantRun(t, "START-6", userVariantHosted, userVariantStore)
	closing := newCaseClose(t, "START-6", nil)
	kit := newReleaseKit(t, 141)
	pair := kit.pair(t, 1)
	older, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: updRelease2, Pair: pair, Lacks: []string{sidecar.AuthFeatureImplicitTagOwners.String()}})
	if err != nil {
		t.Fatal(err)
	}
	old := kit.promote(t, updMake(t, kit, pair, updRelease2, older, nil))
	next := updMake(t, kit, pair, updRelease3, nil, nil)
	backups := t.TempDir()
	if run.Variant == userVariantStore {
		runUserStart6Store(t, run, kit, old, next, backups, closing)
		return
	}

	sent := &userStart6Sent{}
	e2eTestEnv().Run(t, func(outer testing.TB) {
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		world := newUserOffWorld(t, tb, kit, old, userStart6Settings(sent))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		team := openUserStart6Team(ctx, tb, world)
		eli, eliLaptop := team.join(ctx, tb, "eli")
		repoId := team.repo.RepoId()

		// the laptop before the trip: one note the team has, and one edit its network never took
		on := team.openLaptop(ctx, tb, &computer.Args{ClockMoves: true})
		const draftPath, draft = "draft.txt", "Cleo's draft from the train\n"
		draftRef := sidecar.EvsOwnedRefName(on.Binding.SidecarId, "draft")
		tunnel := world.Ingress.AddFault(userVariantFault{Device: userVariantLaptop, Service: "evs", Method: "POST",
			PathPrefix: "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/push", Status: 503})
		on.commit(ctx, tb, draftPath, draft, "Keep the draft")
		on.git(ctx, tb, 0, "push", "--quiet", "origin", "HEAD:refs/heads/"+string(draftRef))
		if err := s5Wait(ctx, func() error {
			if tunnel.Acted() == 0 {
				return errors.New("the laptop has not tried to send the draft")
			}
			return nil
		}); err != nil {
			tb.Fatal(err)
		}
		on.unit(ctx, tb, "stop")
		tunnel.Stop()
		// the team has what the laptop sent before: main, and the index of it, which any device that may write makes
		refs, err := userStart6RefsOf(ctx, team.repo)
		if err != nil {
			tb.Fatal(err)
		}
		names, err := userStart6RefNames(ctx, team.repo, string(draftRef))
		if err != nil {
			tb.Fatal(err)
		}
		for refId, version := range refs {
			if name := names[refId]; name != string(sidecar.EvsIndexRefName) && (name != "main" || version != 1) {
				tb.Fatalf("the draft reached the team before the laptop closed: the ref %s %q is at version %d", refId, name, version)
			}
		}

		// 1. the month: Dora joins, Eli leaves, the notes' key turns twice, the policy changes, a new feature is on
		team.pass(userStart6Ahead / 2)
		dora, doraLaptop := team.join(ctx, tb, "dora")
		away := map[string]string{"meeting-1.txt": "Notes of the first meeting Cleo missed\n", "meeting-2.txt": "Notes of the second meeting Cleo missed\n"}
		first := team.rotateAndWrite(ctx, tb, "meeting-1.txt", away["meeting-1.txt"])
		if _, err := team.RemoveMember(ctx, team.Owner, team.ana, eli); err != nil {
			tb.Fatalf("Eli leaves: %v", err)
		}
		team.pass(userStart6Ahead / 2)
		if _, err := team.SaveAclPolicy(ctx, team.ana, `{"grants":[{"src":["autogroup:member"],"dst":["autogroup:self"],"allow":["dial"]}]}`); err != nil {
			tb.Fatalf("change the policy: %v", err)
		}
		last := team.rotateAndWrite(ctx, tb, "meeting-2.txt", away["meeting-2.txt"])
		if last <= first {
			tb.Fatalf("the notes' key went from generation %d to %d", first, last)
		}
		before := team.position(ctx, tb)
		team.turnOnFeature(ctx, tb)
		tablets, err := team.EnrollMemberDevices(ctx, team.cleo, 1, "cleo-tablet")
		if err != nil {
			tb.Fatal(err)
		}
		tabletId := tablets[0].Sidecar().Identity().SidecarId
		kit.promote(t, next)

		back := &userStart6Back{
			world: world, on: on, closing: closing, next: next, backups: backups, mode: sidecar.StorageModeHosted,
			repo: team.repo, draftRef: draftRef, draftPath: draftPath, draft: draft, away: away, before: before, tabletId: tabletId,
			admitted: func() bool {
				team.position(ctx, tb)
				return team.ana.Follower().Client().State().SidecarRow(tabletId) != nil
			},
			quiet: func(when string) { sent.requireNothing(tb, when) },
			cut:   func() { cutUserStart(tb, run, world.World, WorldBlockEvs) },
		}
		sent.clear()
		landed := back.open(ctx, tb)
		if generations := sent.generations(landed.RefId); len(generations) == 0 || generations[len(generations)-1] != last {
			tb.Errorf("the draft was sealed with the keys %d, want generation %d at the last", generations, last)
		}
		releaseKitDiscard(t, on.FakeReleaseComputer)

		written := team.closeNotes(closing,
			&userStart6Note{kind: "shared notes", path: userStart6SharedPath, content: userStart6Shared},
			&userStart6Note{kind: "draft", path: draftPath, content: draft, ref: string(draftRef)},
			&userStart6Note{kind: "first meeting", path: "meeting-1.txt", content: away["meeting-1.txt"], ref: userStart6AwayRef},
			&userStart6Note{kind: "second meeting", path: "meeting-2.txt", content: away["meeting-2.txt"], ref: userStart6AwayRef},
		)
		closing.expect(&caseNetwork{
			// the laptop's streams reach the team's other devices
			network: team.T3Network, client: team.ana.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				team.ana.Sidecar().Identity().SidecarId: "Ana's laptop", team.desktop.Sidecar().Identity().SidecarId: "Cleo's desktop",
				eliLaptop.Sidecar().Identity().SidecarId: "Eli's laptop", doraLaptop.Sidecar().Identity().SidecarId: "Dora's laptop",
				on.Binding.SidecarId: "Cleo's laptop", tabletId: "Cleo's tablet",
			},
			files: []*caseRepoFile{{repo: team.repo, path: userStart6SharedPath, versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: written}}}},
			statements: slices.Concat(
				[]string{"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
					"repo_create by Ana's laptop", "repo_grant by Ana's laptop"},
				[]string{"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop"}, // Eli
				[]string{"sidecar_admit by Cleo's desktop"},
				[]string{"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop"}, // Dora
				[]string{"member_revoke by Ana's laptop", "sidecar_admit by Cleo's laptop"},
			),
		})
		if state := team.ana.Follower().Client().State(); state.SidecarRow(doraLaptop.Sidecar().Identity().SidecarId) == nil || dora.Removed() {
			tb.Error("Dora is not in the team")
		}
		closing.finish(ctx, tb)
	})
	run.Complete()
}

// How ur status names the laptop's clock when it opens.
const userStart6WrongClock = "clock:      This device's clock is 2 hours ahead."

// Cleo's laptop at the end of its thirty days: closed, with the draft on it, before a network that has moved on.
type userStart6Back struct {
	world   *userOffWorld
	on      *userStart6Laptop
	closing *caseClose
	// the release that knows the network's new feature, which is promoted by now
	next *computetest.FakeRelease
	// a folder of the test's own
	backups string
	mode    sidecar.StorageMode
	// the notes as another device reads them, what was written to them meanwhile, and the draft they never got
	repo      *sidecar.EvsRepo
	away      map[string]string
	draftRef  []byte
	draftPath string
	draft     string
	// where the log stood before the feature came
	before uint64
	// a new tablet of Cleo's, which waits for a yes, and whether another device holds it admitted
	tabletId sidecar.Id
	admitted func() bool
	// holds that the laptop has sent nothing since it was closed
	quiet func(when string)
	// a chaos run's fault
	cut func()
}

// Steps 2 and 3 of START-6, the same on every store. Answers the draft as it reached the network.
func (self *userStart6Back) open(ctx context.Context, t testing.TB) *sidecar.EvsFileInfo {
	t.Helper()
	on, networkId, repoId := self.on, self.world.NetworkId().String(), self.repo.RepoId()

	// 2. the laptop opens with its old release and its clock two hours ahead: it names the clock, and signs nothing
	if err := on.SetClockOffset(userStart6Skew); err != nil {
		t.Fatal(err)
	}
	on.unit(ctx, t, "start")
	on.Unlock(ctx, t)
	const heldWords = "  config:   held at position "
	screen := on.awaitStatus(ctx, t, "that its clock is wrong", func(screen string) bool { return strings.Contains(screen, userStart6WrongClock) })
	self.closing.Screens().Showed("Cleo's laptop", "status after the trip", screen)
	approve := func(answer bool) (string, int) {
		t.Helper()
		terminal := on.Open(ctx, t, "ur", "approve", "device", self.tabletId.String())
		if answer {
			on.Expect(ctx, t, terminal, userOffNoQuestion)
			on.Type(t, terminal, "yes")
		} else {
			go func() {
				if terminal.Expect(ctx, userOffNoQuestion) == nil {
					_ = terminal.Type("yes\n")
				}
			}()
		}
		stepCtx, cancel := userOffStep(ctx)
		defer cancel()
		result, err := terminal.Wait(stepCtx)
		if err != nil {
			t.Fatalf("ur approve device: %v\n%s", err, result.Stdout)
		}
		return result.Stdout, result.Exit
	}
	screen, exit := approve(false)
	if exit == 0 {
		t.Errorf("the laptop approved Cleo's tablet with its clock wrong:\n%s", screen)
	}
	t.Logf("with its clock wrong the laptop's approval ends with %d:\n%s", exit, screen)
	self.quiet("with its clock wrong")

	// she sets the clock right, which the laptop sees at once; its release still holds it
	if err := on.SetClockOffset(0); err != nil {
		t.Fatal(err)
	}
	screen = on.awaitStatus(ctx, t, "that its clock is right and an update is needed", func(screen string) bool {
		return !strings.Contains(screen, "clock:") && strings.Contains(screen, heldWords)
	})
	self.closing.Screens().Showed("Cleo's laptop", "status with its old release", screen)
	updSays(t, "ur status", screen, "the network turned on implicit_tag_owners, which this ur does not know", "run ur update")
	var heldAt uint64
	if _, err := fmt.Sscanf(screen[strings.Index(screen, heldWords)+len(heldWords):], "%d:", &heldAt); err != nil || heldAt <= self.before {
		t.Errorf("the laptop is held at position %d, %v: the feature came after %d", heldAt, err, self.before)
	}
	screen, exit = approve(false)
	if exit == 0 {
		t.Errorf("the held laptop approved Cleo's tablet:\n%s", screen)
	}
	updSays(t, "the held laptop's approval", screen, "a held sidecar signs no", "implicit_tag_owners")
	if upgrades := on.requireNoAlarm(ctx, t); upgrades == 0 {
		t.Error("the held laptop's daemon never told its apps that an update is needed")
	}

	// 3. while it waits it locks itself; Cleo opens it, takes a new pass and turns the keychain's keys
	on.awaitIdleLock(ctx, t)
	if err := on.SetClockOffset(0); err != nil {
		t.Fatal(err)
	}
	on.Unlock(ctx, t)
	on.Do(ctx, t, 0, "ur", "lock")
	on.withoutKeyFile(t, func() {
		updSays(t, "ur unlock with a wrong pass", on.unlockWith(ctx, t, 1, userStart6NewPass), "pass refused")
		on.unlockWith(ctx, t, 0, userStart6OldPass)
	})
	updSays(t, "ur keychain pass with a wrong pass", on.changePass(ctx, t, 1, userStart6NewPass, userStart6NewPass), "pass refused")
	on.changePass(ctx, t, 0, userStart6OldPass, userStart6NewPass)
	self.world.Settings.Pass = userStart6NewPass
	on.Do(ctx, t, 0, "ur", "lock")
	on.requireRefused(ctx, t, "the locked laptop", "ur", "evs", "log", repoId.String(), userStart6SharedPath)
	on.withoutKeyFile(t, func() {
		updSays(t, "ur unlock with the old pass", on.unlockWith(ctx, t, 1, userStart6OldPass), "pass refused")
		on.unlockWith(ctx, t, 0, userStart6NewPass)
	})
	updSays(t, "ur keychain pass with the old pass", on.changePass(ctx, t, 1, userStart6OldPass, userStart6OldPass), "pass refused")
	keychain := []string{"unlock.wrap", "keystore", "net/" + networkId + "/keychain.wrap"}
	stolen, whole := filepath.Join(self.backups, "stolen"), filepath.Join(self.backups, "whole")
	on.copyOut(ctx, t, stolen, keychain...)
	on.At(ctx, t, 0, []string{"ur", "keychain", "rotate"}, userOffAnswer{Asked: "pass: ", Typed: userStart6NewPass})
	on.awaitStatus(ctx, t, "that it still waits for the update", func(screen string) bool { return strings.Contains(screen, heldWords) })
	self.quiet("held by its old release")

	// the update ends the hold: the laptop checks the change, takes both late keys and sends the draft once
	updSays(t, "ur update", on.At(ctx, t, 0, []string{"ur", "update"}, userOffAnswer{Asked: updQuestion(updRelease2, updRelease3), Typed: "y"}), "ur is "+updRelease3+" now.")
	self.world.release = self.next
	self.cut()
	on.unit(ctx, t, "restart")
	on.Unlock(ctx, t)
	screen = on.awaitPosition(ctx, t, heldAt)
	self.closing.Screens().Showed("Cleo's laptop", "status after the update", screen)
	updSays(t, "ur status after the update", screen, "version:    "+updRelease3+"\n")
	updSaysNot(t, "ur status after the update", screen, "clock:", heldWords, "run ur update")
	var landed *sidecar.EvsFileInfo
	if err := s5Wait(ctx, func() error {
		var content bytes.Buffer
		info, err := self.repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: self.draftRef, Path: self.draftPath, Fresh: true}, &content)
		if err != nil {
			return err
		}
		if content.String() != self.draft || info.SignerSidecarId != on.Binding.SidecarId {
			return fmt.Errorf("the draft reads %q, signed by %s", content.String(), info.SignerSidecarId)
		}
		landed = info
		return nil
	}); err != nil {
		t.Fatalf("the draft did not reach the network: %v\n%s\n%s", err, self.world.recentCalls(on.Name), updService(on.userOffComputer, "", "log"))
	}
	if history, err := self.repo.History(ctx, &sidecar.EvsReadArgs{RefName: self.draftRef, Path: self.draftPath, Fresh: true}); err != nil || len(history.Versions) != 1 {
		t.Errorf("the draft was delivered %+v times: %v", history, err)
	}
	on.git(ctx, t, 0, "fetch", "--quiet", "origin")
	if read := on.git(ctx, t, 0, "show", "origin/main:"+userStart6SharedPath); read != userStart6Shared {
		t.Errorf("the updated laptop's git reads the shared notes as %q, want %q", read, userStart6Shared)
	}
	// what the others wrote meanwhile, sealed with the two late keys, is on a ref of files, which no branch of git's shows
	for path, content := range self.away {
		if read := on.Do(ctx, t, 0, "ur", "rg", "--no-filename", "--no-line-number", "Notes", on.address+"@"+userStart6AwayRef+"/"+path); read != content {
			t.Errorf("the laptop reads %s as %q, want %q", path, read, content)
		}
	}
	if self.admitted() {
		t.Error("Cleo's tablet was admitted while the laptop was held")
	}
	if screen, exit := approve(true); exit != 0 {
		t.Errorf("the updated laptop did not approve Cleo's tablet: exit %d\n%s", exit, screen)
	}
	if !self.admitted() {
		t.Error("the updated laptop's approval of the tablet did not reach the network")
	}
	if upgrades := on.requireNoAlarm(ctx, t); upgrades != 0 {
		t.Errorf("the updated laptop's daemon says %d times that an update is needed", upgrades)
	}

	// the keychain as it was before its keys turned opens nothing the laptop holds now, and nothing else has changed
	on.unit(ctx, t, "stop")
	on.copyOut(ctx, t, whole, ".")
	on.copyIn(ctx, t, stolen, keychain...)
	on.unit(ctx, t, "start")
	terminal := on.Open(ctx, t, "ur", "unlock")
	stepCtx, stepCancel := userOffStep(ctx)
	// the old key file came with it, and where that opens nothing Cleo types her pass
	if err := terminal.Expect(stepCtx, "pass: "); err == nil {
		on.Type(t, terminal, userStart6NewPass)
	} else if !errors.Is(err, computer.ErrNotShown) {
		t.Fatal(err)
	}
	result, err := terminal.Wait(stepCtx)
	stepCancel()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the old keychain's unlock ends with %d:\n%s", result.Exit, result.Stdout)
	for _, argv := range [][]string{{"ur", "evs", "log", repoId.String(), "--ref=" + string(self.draftRef), self.draftPath}, {"git", "clone", "--quiet", on.address, on.Home() + "/stolen"}} {
		on.requireRefused(ctx, t, "with the old keychain", argv...)
	}
	if state, _, err := on.networkState(ctx); err != nil {
		t.Errorf("with the old keychain the laptop's daemon doesn't say how its network is: %v\n%s", err, on.waitsFor(ctx))
	} else if state == string(sidecar.SidecarStateOnline) || state == string(sidecar.SidecarStateOffline) {
		t.Errorf("with the old keychain the laptop's network is %q", state)
	}
	on.unit(ctx, t, "stop")
	on.copyIn(ctx, t, whole, ".")
	on.unit(ctx, t, "start")
	on.Unlock(ctx, t)
	on.AwaitStorage(ctx, t, self.mode)
	if networks, err := on.networks(ctx); err != nil || networks[0].SidecarId == nil || *networks[0].SidecarId != on.Binding.SidecarId {
		t.Errorf("the laptop is another device after its keychain's keys turned: %+v, %v", networks, err)
	}
	updSays(t, "the draft's history", on.Do(ctx, t, 0, "ur", "evs", "log", repoId.String(), "--ref="+string(self.draftRef), self.draftPath), "by sidecar "+on.Binding.SidecarId.String())
	if err := on.CheckRoot(on.RootSteps()...); err != nil {
		t.Error(err)
	}
	on.unit(ctx, t, "stop")
	self.atClose(t, landed)
	return landed
}

// What the daemon of the person's own computer does as it doesn't answer: it is ended by SIGQUIT, at which a program writes
// down where each of its goroutines stands, and its log is the answer.
func (self *userOffComputer) waitsFor(ctx context.Context) string {
	const written = "SIGQUIT: quit"
	pid := strings.TrimSpace(updService(self, "", "pid"))
	if result, err := self.Run(ctx, &computer.Command{Argv: []string{"kill", "-QUIT", pid}, Env: self.Env}); err != nil || result.Exit != 0 {
		return fmt.Sprintf("the daemon %s could not be asked: %+v, %v", pid, result, err)
	}
	stepCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	log := ""
	if err := s5Wait(stepCtx, func() error {
		log = updService(self, "", "log")
		if at := strings.LastIndex(log, written); at < 0 || !strings.HasSuffix(log, "\n") || !strings.Contains(log[at:], "goroutine 1 ") {
			return errors.New("the daemon has not written it down yet")
		}
		return nil
	}); err != nil {
		return fmt.Sprintf("%v\n%s", err, log)
	}
	return log
}

// Holds the close to what the laptop's screens said, and to the one version the draft landed as.
func (self *userStart6Back) atClose(t testing.TB, landed *sidecar.EvsFileInfo) {
	t.Helper()
	screens, effects := self.closing.Screens(), self.closing.Effects()
	screens.Says("Cleo's laptop", "status after the trip", userStart6WrongClock)
	screens.Says("Cleo's laptop", "status with its old release", "run ur update")
	screens.Says("Cleo's laptop", "status after the update", updRelease3)
	effects.Did("draft", fmt.Sprintf("version %d", landed.Version))
	effects.Read("draft", func(ctx context.Context) ([]string, error) {
		history, err := self.repo.History(ctx, &sidecar.EvsReadArgs{RefName: self.draftRef, Path: self.draftPath, Fresh: true})
		if err != nil {
			return nil, err
		}
		keys := []string{}
		for _, version := range history.Versions {
			keys = append(keys, fmt.Sprintf("version %d", version.Version))
		}
		return keys, nil
	})
}
