//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// uninstall.sh on Linux, on computers that people installed ur on, set up and signed in (INTEGRATION.md 10.10):
//
//	INST-14  every install method's own way back, the data kept
//	INST-16  --dry-run changes nothing

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The four Linux computers of INST-14 and INST-16: how ur came, how the plan names that, and what sudo removes it with.
var userOffLinux = []struct {
	name   string
	method computetest.FakeInstallMethod
	ur     string
	plan   string
	// the one step of a package manager's, or none for install.sh's files
	remove string
}{
	{name: "debian script", method: computetest.FakeInstallByScript, ur: "/usr/local/bin/ur", plan: "/usr/local/bin/ur (script install)"},
	{name: "debian deb", method: computetest.FakeInstallByApt, ur: "/usr/bin/ur", plan: "URnetwork's ur package (apt) at /usr/bin/ur", remove: "apt-get remove -y ur"},
	{name: "fedora rpm", method: computetest.FakeInstallByDnf, ur: "/usr/bin/ur", plan: "URnetwork's ur package (dnf) at /usr/bin/ur", remove: "dnf remove -y ur"},
	{name: "arch package", method: computetest.FakeInstallByPacman, ur: "/usr/bin/ur", plan: "URnetwork's ur package (pacman) at /usr/bin/ur", remove: "pacman -R --noconfirm ur"},
}

// What install.sh puts on a Linux computer: its releases' folder and the links that lead there.
const userOffScriptFolder = "/usr/local/lib/ur"

var userOffScriptLinks = []string{"/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur"}

// Claude Code's files ur writes into, below the home.
var userOffClaudeFiles = []string{".claude.json", ".claude/settings.json"}

// The world of a variant with Dana's phone, and no `ur` device yet; its computers get the promoted release.
func newUserOffWorld(outer *testing.T, t testing.TB, kit *releaseKit, release *computetest.FakeRelease, settings *userVariantSettings) *userOffWorld {
	t.Helper()
	settings.Laptop = false
	world := &userOffWorld{userVariantWorld: newUserVariantBase(t, settings), kit: kit, release: release, t: outer,
		closing: caseCloseRunning.Load(), names: map[sidecar.Id]string{}}
	t.Cleanup(installSite1DeviceGrant(t))
	world.dana = newCasePerson(world.closing, "dana", nil)
	if world.closing != nil {
		const kind = "a token in her harness settings"
		world.closing.settings.Privacy.UnshownKindReasons[kind] = "it stays in Dana's own file on her computers, which no view shows"
		world.token = world.World.T3().Net().Capture().CanaryText(kind)
	}
	return world
}

// Puts the token into the computer's own settings of Claude Code, a file ur edits beside it.
func (self *userOffWorld) keepToken(t testing.TB, on *userOffComputer) {
	t.Helper()
	const file = ".claude/settings.json"
	own, had := on.Own[file]
	if self.token == "" || !had {
		return
	}
	name := on.Home() + "/" + file
	info, err := os.Stat(on.Host(name))
	if err != nil {
		t.Fatal(err)
	}
	own = strings.Replace(own, "{\n", "{\n  \"env\": {\"TRACKER_TOKEN\": \""+self.token+"\"},\n", 1)
	if !strings.Contains(own, self.token) {
		t.Fatalf("%s: no place for the token in %q", on.Name, own)
	}
	if err := on.WriteFile(name, []byte(own), info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	on.Own[file] = own
}

// How the close names Dana's phone, and the note it holds.
const (
	userOffPhone    = "phone"
	userOffNotePath = "note.txt"
)

// A note of Dana's, and the repo it is in.
type userOffNote struct {
	repo *sidecar.EvsRepo
	text string
}

// Dana's phone keeps a note from before ur was on any computer, which it still reads once ur has left them.
func (self *userOffWorld) WriteNote(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	app, text := self.Phone.app, privacy.Canary("a note on the phone")
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().Write(repoId, userOffNotePath, []byte(text), "", callback)
	})
	self.note = &userOffNote{repo: app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())), text: text}
	self.statements = append(self.statements, "repo_create by "+userOffPhone)
}

// Dana compares the safety number her computer shows with the one on her phone's card, and approves it there. The phone
// lists the computer by itself, once api names it among her devices.
func (self *userOffWorld) Admit(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	number := userTerminalSafetyNumber(t, on.SignedIn, userTerminalWaits)
	item := self.dana.approve(ctx, t, userOffPhone, self.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{number}})
	if item.SidecarId == nil || item.SidecarId.String() != on.Binding.SidecarId.String() {
		t.Fatalf("the card with the %s's number is another device's: %v", on.Name, item.SidecarId)
	}
	self.Signed(on, "sidecar_admit by "+userOffPhone)
}

// Keeps what a statement of the network's log said of a computer, for the close.
func (self *userOffWorld) Signed(on *userOffComputer, statement string) {
	self.names[on.Binding.SidecarId] = on.Name
	self.statements = append(self.statements, statement)
}

// The case's end: no service holds what only a device may, and the shared close, which holds the network to the
// computers it admitted, to what each device signed, and to the note, which the phone still reads.
func (self *userOffWorld) Finish(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	privacy.Check(ctx, t)
	core, screens := self.Phone.app.Core(), self.closing.Screens()
	names, statements := maps.Clone(self.names), self.statements
	names[core.Identity().SidecarId] = userOffPhone
	if self.Owner != nil {
		names[self.Owner.Sidecar().Identity().SidecarId] = "first device"
		statements = append([]string{"sidecar_admit by first device"}, statements...)
	}
	screens.Reads(userOffPhone, "note", func(ctx context.Context) (string, error) {
		var content bytes.Buffer
		_, err := self.note.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userOffNotePath, Fresh: true}, &content)
		return content.String(), err
	})
	screens.Says(userOffPhone, "note", self.note.text)
	self.closing.expect(&caseNetwork{
		network: self.Network, client: core.ConfigFollower().Client(), deviceNames: names, community: self.Settings.Variant != userVariantHosted,
		files:      []*caseRepoFile{{repo: self.note.repo, path: userOffNotePath, versions: []*caseFileWrite{{deviceName: userOffPhone, byteCount: len(self.note.text)}}}},
		statements: statements,
	})
	self.closing.finish(ctx, t)
}

// A computer signed in to the hosted network and admitted by Dana, with ur in each of its harnesses.
func (self *userOffWorld) SetUp(ctx context.Context, t testing.TB, name string, method computetest.FakeInstallMethod, harnesses ...string) *userOffComputer {
	t.Helper()
	on := self.NewComputer(ctx, t, name, method, nil, harnesses...)
	self.Enroll(ctx, t, on, harnesses...)
	return on
}

// Signs a computer in to the hosted network, has Dana admit it, and puts ur in its harnesses.
func (self *userOffWorld) Enroll(ctx context.Context, t testing.TB, on *userOffComputer, harnesses ...string) {
	t.Helper()
	on.SignIn(ctx, t)
	self.Admit(ctx, t, on)
	on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	on.Do(ctx, t, 0, append([]string{"ur", "install", "--yes"}, harnesses...)...)
}

// The screen of a run of uninstall.sh up to its first question, or a dry run's to its last line.
func userOffPlan(t testing.TB, screen string) string {
	t.Helper()
	for _, end := range []string{userOffRemoveQuestion, "Dry run. Nothing changed."} {
		if plan, _, found := strings.Cut(screen, end); found {
			return plan
		}
	}
	t.Fatalf("no plan: %q", screen)
	return ""
}

var userOffSize = regexp.MustCompile(`\([0-9.]+[KMG]\)`)

// Holds what a plan names on a Linux computer with ur in Claude Code: the method, the binary, its links, the unit, the
// entries and the data with its size.
func requireUserOffPlan(t testing.TB, on *userOffComputer, plan string, method string) {
	t.Helper()
	names := []string{method, "git-remote-ur", "git-credential-ur", "ur@default.service"}
	for _, file := range userOffClaudeFiles {
		names = append(names, "ur's entries for claude in "+on.Home()+"/"+file)
	}
	for _, name := range names {
		if !strings.Contains(plan, name) {
			t.Errorf("%s: the plan does not name %q:\n%s", on.Name, name, plan)
		}
	}
	at := strings.Index(plan, "Data: "+on.State()+" (")
	if at < 0 || userOffSize.FindString(strings.SplitN(plan[at:], "\n", 2)[0]) == "" {
		t.Errorf("%s: the plan does not name the data with its size:\n%s", on.Name, plan)
	}
}

// Holds that a harness's files hold the person's own settings again and nothing of ur's.
func requireUserOffOwn(t testing.TB, on *userOffComputer, files ...string) {
	t.Helper()
	for _, file := range files {
		data, err := on.ReadFile(on.Home() + "/" + file)
		if own, had := on.Own[file]; !had {
			if err == nil && strings.Contains(string(data), "ur") {
				t.Errorf("%s: %s, which ur made, still holds its entries:\n%s", on.Name, file, data)
			}
		} else if err != nil {
			t.Errorf("%s: %v", on.Name, err)
		} else if path.Ext(file) != ".json" {
			if string(data) != own {
				t.Errorf("%s: %s is not the person's own again:\n%s", on.Name, file, data)
			}
		} else {
			var got, want any
			if json.Unmarshal(data, &got) != nil || json.Unmarshal([]byte(own), &want) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s is not the person's own again:\n%s", on.Name, file, data)
			}
		}
	}
}

// Holds that nothing of ur's is left on a Linux computer outside its data: no program, link, unit or process.
func requireUserOffGone(ctx context.Context, t testing.TB, on *userOffComputer) {
	t.Helper()
	for _, name := range []string{"/usr/local/bin/ur", "/usr/local/bin/git-remote-ur", "/usr/local/bin/git-credential-ur", "/usr/local/lib/ur", "/usr/bin/ur",
		"/usr/bin/git-remote-ur", "/usr/bin/git-credential-ur", "/usr/lib/ur", on.Home() + "/.config/systemd/user/ur@default.service",
		on.Home() + "/.config/systemd/user/ur@default.socket", on.Home() + "/.config/systemd/user/default.target.wants/ur@default.service",
		on.Home() + "/.local/state/ur/update.json", on.Home() + "/.local/state/ur/update.lock", on.Home() + "/.cache/ur/update"} {
		if on.Exists(name) {
			t.Errorf("%s: %s", on.Name, userOffStays(t, on, name))
		}
	}
	on.RequireNoDaemon(ctx, t)
}

// Says that name is still on the computer, with every file and folder below it. A folder of ur's stays for a file in it
// that uninstall.sh does not name: the release's own, where the kit's scripts are older than the tree the release is
// packed from, or a fault of the script's.
func userOffStays(t testing.TB, on *userOffComputer, name string) string {
	t.Helper()
	return fmt.Sprintf("%s is still there: %q", name, slices.Sorted(maps.Keys(userOffFiles(t, on, name, nil))))
}

// The files of a folder but those match names, for two looks at it.
func userOffFiles(t testing.TB, on *userOffComputer, folder string, but func(name string) bool) map[string]string {
	t.Helper()
	files, err := on.Files(folder)
	if err != nil {
		t.Fatal(err)
	}
	maps.DeleteFunc(files, func(name string, _ string) bool { return but != nil && but(name) })
	return files
}

// What differs between two looks at a folder.
func userOffChanges(before map[string]string, after map[string]string) []string {
	changes := []string{}
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if now, there := after[name]; !there {
			changes = append(changes, "gone "+name)
		} else if now != before[name] {
			changes = append(changes, "changed "+name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if _, there := before[name]; !there {
			changes = append(changes, "new "+name)
		}
	}
	return changes
}

// What of <state> changes while the commands of an uninstall run.
var (
	// The daemon writes its logs, its push versions and its bridge's posture for as long as it runs, and, as Dana's phone
	// writes on in her vault, how far it has read each repo (§11.9's pins, and the reads beside them), which it is
	// subscribed to, which it ends as it stops, and the map of a ref's names it is making, which it goes on with when it
	// runs again (evs/epoch). Each write goes first to the end of the network's log (DESIGN-COMPUTE §53.2), which
	// userOffStateLook's appended holds.
	userOffDaemonChange = regexp.MustCompile(`^(gone|changed|new) support-log/[0-9-]+\.seg$|^(gone|changed|new) log/ur\.log(\.[0-9])?$|^(changed|new) net/[0-9a-f-]+/subprotocol/push-versions$|` +
		`^(gone|changed|new) bridge/[0-9a-f-]+/(posture|state-[0-9]+)$|^(changed|new) net/[0-9a-f-]+/(evs/pins|evs/reads|record/read)(/[0-9a-f-]+)?$|` +
		`^(gone|changed|new) net/[0-9a-f-]+/evs/epoch(/[0-9a-f-]+){0,2}(/(job|run|part(/[0-9]+)?))?$|` +
		`^(gone|changed|new) net/[0-9a-f-]+/evs/subscriptions(/[0-9a-f-]+)?$`)
	// A file the daemon is writing stands in tmp/ until it is whole and takes its name: one that stood at the first look is
	// gone by the second, and beside a daemon that runs on the second look can meet another.
	userOffWrittenChange = regexp.MustCompile(`^gone tmp/write-[0-9]+$`)
	userOffWritingChange = regexp.MustCompile(`^(gone|new) tmp/write-[0-9]+$`)
	// What a daemon removes of its own as it works: its bridge's older entries and rows, once newer ones stand in their
	// place, a spool it has sent, and as it ends in order the empty file a crash of its own would be written to (DESIGN
	// 5.9's log/, REC-7). The identity, the keys, the configuration and what Dana keeps never go, whichever
	// program removes them.
	userOffDaemonDrops = regexp.MustCompile(`^(bridge/[0-9a-f-]+/(entries-[0-9]+|rows-[0-9]+-[0-9]+)|net/[0-9a-f-]+/ingest/spool-epoch(/[0-9a-f-]+)*|log/ur-crash\.txt)$`)
	// A segment of a network's log (state_network_log.go), and a change kept beside the file it changes, <file>.<number>
	// (state_document.go). Only a daemon removes them, once their content stands elsewhere (userOffFolded; DESIGN-COMPUTE
	// 53.2).
	userOffNetworkLog = regexp.MustCompile(`/net/[0-9a-f-]+/log/[0-9]{20}$`)
	userOffFileChange = regexp.MustCompile(`^(.*/net/[0-9a-f-]+/.+)\.[0-9]{20}$`)
	// ur uninstall retires its records of the harnesses it left, and with the last one the port and the token that their
	// telemetry reached this daemon by.
	userOffRetiredChange = regexp.MustCompile(`^gone harness/((edits/|skills/)?claude|telemetry)\.json$`)
	// ur uninstall-daemon removes the script by which the browsers started ur, with their manifests that name it.
	userOffLauncherChange = regexp.MustCompile(`^gone native-host/ur-native-host$`)
	// A config head the daemon keeps for a restart, <version>-<chain> (evs_config_head_kept.go). The next base's takes the
	// oldest one's place, which only a daemon may remove and only for that (userOffHeadReplaced).
	userOffKeptHead = regexp.MustCompile(`/net/[0-9a-f-]+/evs/config-heads/[0-9]{20}-[0-9a-f]{16}$`)
	// Where a daemon's own crash would be told, which stands empty while it runs (DESIGN.md 5.9's log/; userOffNoCrash). The
	// crashes of the daemons before it, ur-crash.txt.1 and on, stay.
	userOffCrashFile = regexp.MustCompile(`/log/ur-crash\.txt$`)
)

// A look at <state>, and what tells afterwards which program changed it.
type userOffStateLook struct {
	files map[string]string
	// how many writes the kernel had seen, and the units' daemons that ran, by process id
	writeCount int
	daemons    map[int]bool
	// each segment of a network's log, whole: a daemon appends to one it opened before the look, which the kernel is not
	// asked about again
	logs map[string][]byte
}

// Looks at a computer's <state> as it is now.
func lookUserOffState(t testing.TB, on *userOffComputer) *userOffStateLook {
	t.Helper()
	look := &userOffStateLook{writeCount: len(on.Writes()), daemons: on.daemons(t), logs: map[string][]byte{}}
	look.files = userOffFiles(t, on, on.State(), nil)
	for name := range look.files {
		if !userOffNetworkLog.MatchString(name) {
			continue
		}
		data, err := on.ReadFile(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if err == nil {
			look.logs[name] = data
		}
	}
	return look
}

// Whether name is a segment of a network's log that a daemon only appended to since the look: all it held is there still.
func (self *userOffStateLook) appended(on *userOffComputer, name string) bool {
	before, held := self.logs[name]
	if !held || len(self.daemons) == 0 {
		return false
	}
	now, err := on.ReadFile(name)
	return err == nil && bytes.HasPrefix(now, before)
}

// The changes of <state> that the kernel saw the daemons make since the look: what another device changes in the
// network's configuration reaches a computer whenever it does, and its daemon then writes its copy, its keys and its
// bridge's entries, whatever command runs beside it. A change that no daemon was seen to make stays a fault, and so does
// a file a daemon removed, but for userOffDaemonDrops, a kept config head that newer ones replaced in after, the files
// of <state> now, what after holds in another file, and the crash file of a daemon that had no crash.
func (self *userOffStateLook) daemonsWrote(t testing.TB, on *userOffComputer, after map[string]string) *regexp.Regexp {
	t.Helper()
	written, dropped, logged := []string{}, []string{}, userOffLogged(t, on)
	for _, write := range on.Writes()[self.writeCount:] {
		if name, inside := strings.CutPrefix(write.Path, on.State()+"/"); inside && self.daemons[write.Pid] && !write.Refused {
			written = append(written, regexp.QuoteMeta(name))
			if userOffDaemonDrops.MatchString(name) || write.Kind == "unlink" && (userOffHeadReplaced(write.Path, after) || userOffFolded(write.Path, self.files, after, logged) || userOffNoCrash(write.Path, self.files)) {
				dropped = append(dropped, regexp.QuoteMeta(name))
			}
		}
	}
	return regexp.MustCompile(`^(changed|new) (` + strings.Join(written, "|") + `)$|^gone (` + strings.Join(dropped, "|") + `)$`)
}

// Whether name, a path in a computer's <state>, is a kept config head whose place newer ones took: as many as a daemon
// keeps stand beside it in files, each of a later version, so the network's policy is still known where the daemon starts
// again with its store away.
func userOffHeadReplaced(name string, files map[string]string) bool {
	if !userOffKeptHead.MatchString(name) {
		return false
	}
	newer := 0
	for file := range files {
		if userOffKeptHead.MatchString(file) && path.Dir(file) == path.Dir(name) && path.Base(name) < path.Base(file) {
			newer++
		}
	}
	return sidecar.DefaultEvsConfigHeadSettings().KeptHeadCount <= newer
}

// Whether name, a path in a computer's <state>, is a daemon's crash file with nothing in it in files, which it takes away as
// it ends in order. One that tells of a crash stays for Dana, so its removal is a fault.
func userOffNoCrash(name string, files map[string]string) bool {
	// the mode, the size and the digest (computer.Files)
	fields := strings.Fields(files[name])
	return userOffCrashFile.MatchString(name) && len(fields) == 3 && fields[1] == "0"
}

// Whether name, a path in a computer's <state>, is a file whose content a daemon has moved into another one of after: a
// change kept beside its file, whose whole was written again since before, or a part of the network's log,
// which a later part follows. A daemon that stops in order leaves no part, once every file holds what the log did: then
// logged, the networks of which the daemon says otherwise (userOffLogged), has not this one.
func userOffFolded(name string, before map[string]string, after map[string]string, logged []sidecar.Id) bool {
	if whole := userOffFileChange.FindStringSubmatch(name); whole != nil {
		content, there := after[whole[1]]
		return there && content != before[whole[1]]
	}
	if !userOffNetworkLog.MatchString(name) {
		return false
	}
	parts := []string{}
	for file := range after {
		if userOffNetworkLog.MatchString(file) && path.Dir(file) == path.Dir(name) {
			parts = append(parts, file)
		}
	}
	if len(parts) == 0 {
		networkId, err := sidecar.ParseId(path.Base(path.Dir(path.Dir(name))))
		return err == nil && !slices.Contains(logged, networkId)
	}
	return name < slices.Max(parts)
}

// The networks whose files may be behind their log, as sidecar.json has them: a daemon names one before its first write to
// the log, and takes it back only once it stopped and the files hold everything (DESIGN-COMPUTE 53.2's version).
func userOffLogged(t testing.TB, on *userOffComputer) []sidecar.Id {
	t.Helper()
	data, err := on.ReadFile(on.State() + "/sidecar.json")
	document := struct {
		Version          int          `json:"version"`
		LoggedNetworkIds []sidecar.Id `json:"logged_network_ids"`
	}{}
	if err == nil {
		err = json.Unmarshal(data, &document)
	}
	if err != nil || document.Version < 1 || (document.Version == 1) != (len(document.LoggedNetworkIds) == 0) {
		t.Fatalf("%s: what sidecar.json says of the networks' logs: version %d, %v: %v", on.Name, document.Version, document.LoggedNetworkIds, err)
	}
	return document.LoggedNetworkIds
}

// Holds that <state> is as it was but for what its daemons wrote and changes one of allowed names: its identity, keys,
// configuration and content byte for byte.
func requireUserOffState(t testing.TB, on *userOffComputer, before *userOffStateLook, allowed ...*regexp.Regexp) {
	t.Helper()
	after := userOffFiles(t, on, on.State(), nil)
	allowed = append(allowed, before.daemonsWrote(t, on, after))
	for _, change := range userOffChanges(before.files, after) {
		if name, changed := strings.CutPrefix(change, "changed "); changed && before.appended(on, name) {
			continue
		}
		change = strings.Replace(change, on.State()+"/", "", 1)
		if !slices.ContainsFunc(allowed, func(each *regexp.Regexp) bool { return each.MatchString(change) }) {
			t.Errorf("%s: %s is not as it was: %s", on.Name, on.State(), change)
		}
	}
}

// The same after an uninstall that keeps the data, and changes one of allowed names beside it.
func requireUserOffAsItWas(t testing.TB, on *userOffComputer, before *userOffStateLook, allowed ...*regexp.Regexp) {
	t.Helper()
	requireUserOffState(t, on, before, append(allowed, userOffDaemonChange, userOffWrittenChange, userOffRetiredChange)...)
}

// Holds that a Linux computer ur came to and left is what it was before ur, beside the data: every file and link of the
// computer is the one it was, and the only new ones are the package the person fetched and what the computer's package
// manager keeps for itself. The harnesses' files are held by requireUserOffOwn.
func requireUserOffBare(t testing.TB, on *userOffComputer, bare map[string]string, others ...string) {
	t.Helper()
	after := userOffTree(t, on)
	for _, change := range userOffChanges(bare, after) {
		_, name, _ := strings.Cut(change, " ")
		inHome, home := strings.CutPrefix(name, on.Home()+"/")
		switch {
		case slices.Contains(others, name) || home && slices.Contains(userOffClaudeFiles, inHome):
		case name == path.Dir(on.State()) || name == on.State():
		case home && slices.ContainsFunc([]computetest.FakeReleaseForm{computetest.FakeReleaseDeb, computetest.FakeReleaseRpm, computetest.FakeReleasePacman}, func(form computetest.FakeReleaseForm) bool {
			return inHome == computetest.FakeReleaseArtifactName(on.World.release.Version, form, "linux", runtime.GOARCH)
		}):
			// the package, where curl put it for her
		case regexp.MustCompile(`^/var/(lib|cache|log)/`).MatchString(name):
			// what apt, dpkg, dnf, rpm and pacman write of every package that comes and goes
		case strings.HasPrefix(after[name], "d") && !regexp.MustCompile(`\b(ur|sidecar)\b`).MatchString(name):
			// a folder other programs share, as ~/.config/systemd/user
		default:
			t.Errorf("%s: once ur has gone, %s", on.Name, change)
		}
	}
}

// Dana takes ur off four Linux computers by the one command on ur.io, each by the way it came. She keeps its data by the
// return key alone, and her phone still lists every one of them, offline.
func TestE2eUserInst14(t *testing.T) {
	run := newUserVariantRun(t, "INST-14", "default")
	newCaseClose(t, "INST-14", nil)
	kit := newReleaseKit(t, 114)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		world.WriteNote(ctx, tb, privacy)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		for i, test := range userOffLinux {
			on := world.LayOut(tb, test.name, test.method, nil, "claude")
			bare := userOffTree(tb, on)
			if result, err := on.Install(ctx, release); err != nil {
				tb.Fatalf("install ur on the %s: %v\n%+v", on.Name, err, result)
			}
			world.Enroll(ctx, tb, on, "claude")
			on.AwaitKeys(ctx, tb)
			// a tool of another vendor's of the same name, first in this person's own folder
			const other = "#!/bin/sh\necho 'ur, a tool of another vendor'\n"
			vendor := on.Home() + "/bin/ur"
			if test.method == computetest.FakeInstallByScript {
				if err := on.WriteFile(vendor, []byte(other), 0o755); err != nil {
					tb.Fatal(err)
				}
				for i, pair := range on.Env {
					if value, found := strings.CutPrefix(pair, "PATH="); found {
						on.Env[i] = "PATH=" + value + ":" + path.Dir(vendor)
					}
				}
			}
			on.AwaitListed(ctx, tb, true)
			on.CutUninstall(ctx, tb, run, uint64(i), uint64(len(userOffLinux)))
			data := lookUserOffState(tb, on)
			started, steps := len(on.Execs()), len(on.RootSteps())

			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"}, userOffAnswer{Asked: userOffDataQuestion, Typed: ""})
			tb.Logf("%s:\n%s\nas root: %q", on.Name, screen, on.RootSteps()[steps:])
			plan, rest, _ := strings.Cut(screen, userOffRemoveQuestion)
			requireUserOffPlan(tb, on, plan, test.plan)
			if named := strings.Contains(plan, vendor+" is not URnetwork's: left alone."); named != on.Exists(vendor) {
				tb.Errorf("%s: the plan names another vendor's ur: %t", on.Name, named)
			}

			// ur's own steps ran first, as the person, and then sudo removed what root owns and nothing else
			if ran, want := on.UrRan(started), []string{"ur --version", "ur --instance=default uninstall --all --yes", "ur --instance=default uninstall-daemon"}; !slices.Equal(ran, want) {
				tb.Errorf("%s: ur ran as %q, want %q", on.Name, ran, want)
			}
			ordered := on.Ran(started, func(exec *computer.Exec) bool { return path.Base(exec.Path) == "ur" || path.Base(exec.Path) == "sudo" })
			if len(ordered) < 4 || !strings.HasPrefix(ordered[2], "ur ") || !strings.HasPrefix(ordered[3], "sudo ") {
				tb.Errorf("%s: the order was %q", on.Name, ordered)
			}
			removals := on.RootSteps()[steps:]
			if test.remove != "" && !slices.Equal(removals, []string{test.remove}) {
				tb.Errorf("%s: sudo ran %q, want %q", on.Name, removals, test.remove)
			}
			if test.remove == "" {
				requireUserOffScriptSteps(tb, on, removals)
			}
			if err := on.CheckRoot(on.RootSteps()...); err != nil {
				tb.Errorf("%s: %v", on.Name, err)
			}

			// nothing of ur's is left but the data, which is as it was
			requireUserOffGone(ctx, tb, on)
			requireUserOffOwn(tb, on, userOffClaudeFiles...)
			requireUserOffAsItWas(tb, on, data, userOffLauncherChange)
			if launcher := on.State() + "/native-host/ur-native-host"; on.Exists(launcher) {
				tb.Errorf("%s: %s is still there, and runs a ur that is gone", on.Name, launcher)
			}
			requireUserOffBare(tb, on, bare, vendor, path.Dir(vendor))
			if data, err := on.ReadFile(vendor); on.Exists(vendor) && (err != nil || string(data) != other) {
				tb.Errorf("%s: another vendor's ur changed: %v", on.Name, err)
			}

			// the summary: what went, the data with its size, linger
			_, gone, _ := strings.Cut(rest, "\nRemoved:\n")
			gone, kept, found := strings.Cut(gone, "\nKept:\n")
			for _, name := range []string{test.ur, "ur@default.service", "ur's entries for claude in " + on.Home() + "/.claude.json", "ur's entries for claude in " + on.Home() + "/.claude/settings.json"} {
				if !found || !strings.Contains(gone, name) {
					tb.Errorf("%s: the summary does not say %q went:\n%s", on.Name, name, rest)
				}
			}
			if !regexp.MustCompile(regexp.QuoteMeta(on.State())+` \([0-9.]+[KMG]\)`).MatchString(kept) || !strings.Contains(kept, "Linger, left on") {
				tb.Errorf("%s: the summary does not name the data kept with its size, and linger:\n%s", on.Name, rest)
			}
			if words := on.Do(ctx, tb, 0, "loginctl", "show-user", "dana", "--property=Linger"); !strings.Contains(words, "yes") {
				tb.Errorf("%s: linger is off: %q", on.Name, words)
			}
			on.AwaitListed(ctx, tb, false)
			on.AwaitShown(ctx, tb, sdk.SidecarDeviceLive)
			on.Showed("uninstall.sh", screen, test.plan, "ur's entries for claude in "+on.Home()+"/.claude.json", on.State()+" (", "Linger, left on")
			if tb.Failed() {
				tb.FailNow()
			}
		}
		world.Finish(ctx, tb, privacy)
		run.Complete()
	})
}

// Holds that each step sudo took removes what install.sh put on the computer, and nothing else.
func requireUserOffScriptSteps(t testing.TB, on *userOffComputer, steps []string) {
	t.Helper()
	for _, step := range steps {
		if words := strings.Fields(step); words[0] != "rm" && words[0] != "rmdir" || slices.ContainsFunc(words[1:], func(word string) bool {
			return word != "-f" && !slices.Contains(userOffScriptLinks, word) && word != userOffScriptFolder && !strings.HasPrefix(word, userOffScriptFolder+"/")
		}) {
			t.Errorf("%s: sudo ran %q", on.Name, step)
		}
	}
}

// Everything on the computer but what its daemons write while they run, for two looks with a command between them.
func userOffTree(t testing.TB, on *userOffComputer) map[string]string {
	t.Helper()
	return userOffFiles(t, on, "/", func(name string) bool {
		// inside an instance's state folder
		rest, state := strings.CutPrefix(name, path.Dir(on.State())+"/")
		return state && strings.Contains(rest, "/") || strings.HasPrefix(name, "/run/") || strings.HasPrefix(name, "/proc") || strings.HasPrefix(name, "/dev")
	})
}

// Runs a command that says it changes nothing, at a terminal where a question would wait for ever, and holds that it
// asked none and changed nothing. Answers its screen.
func requireUserOffDry(ctx context.Context, t testing.TB, on *userOffComputer, argv ...string) string {
	t.Helper()
	unit := "/run/user/1000/units/ur@default.service.pid"
	if on.windows() {
		unit = inst19TaskProcess
	}
	if !on.Exists(unit) {
		t.Fatalf("%s: the daemon does not run", on.Name)
	}
	screen, state := "", lookUserOffState(t, on)
	requireUserOffIdle(t, on, fmt.Sprintf("%q", argv), func() { screen = on.At(ctx, t, 0, argv) })
	requireUserOffState(t, on, state, userOffDaemonChange, userOffWritingChange)
	if strings.Contains(screen, "[y/N]") {
		t.Errorf("%s: %q asked a question:\n%s", on.Name, argv, screen)
	}
	return screen
}

// Has the person do what says, and holds that it started no sudo, asked the kernel for no change and left every file as
// it was, what the units' daemons write for themselves aside.
func requireUserOffIdle(t testing.TB, on *userOffComputer, what string, act func()) {
	t.Helper()
	tree, execs, writes := userOffTree(t, on), len(on.Execs()), len(on.Writes())
	daemons := on.daemons(t)
	act()
	if ran := on.Ran(execs, func(exec *computer.Exec) bool { return exec.Root || path.Base(exec.Path) == "sudo" }); len(ran) != 0 {
		t.Errorf("%s: %s ran %q", on.Name, what, ran)
	}
	// a daemon looks for a release once a day, at a minute it draws, and keeps when it did, under a lock beside it
	looked := path.Dir(on.State()) + "/update.json"
	lookedNow := false
	for _, write := range on.Writes()[writes:] {
		lookedNow = lookedNow || daemons[write.Pid] && write.Kind == "rename" && write.Path == looked
		// rpm asks whose a file is through SQLite, which tries for its two files in the package database and is refused
		rpm := write.Kind == "open" && write.Refused && (write.Path == "/var/lib/rpm/rpmdb.sqlite-wal" || write.Path == "/var/lib/rpm/rpmdb.sqlite-shm")
		if !daemons[write.Pid] && !rpm && !userOffUnitAsked(&write) && !on.shellKeeps(write.Path) {
			t.Errorf("%s: %s asked for %s %s", on.Name, what, write.Kind, write.Path)
		}
	}
	changes := slices.DeleteFunc(userOffChanges(tree, userOffTree(t, on)), func(change string) bool {
		_, name, _ := strings.Cut(change, " ")
		return on.shellKeeps(name) || lookedNow && (name == looked || name == path.Dir(looked)+"/update.lock")
	})
	if len(changes) != 0 {
		t.Errorf("%s: %s changed the computer: %q", on.Name, what, changes)
	}
}

// Whether a write is systemctl's, asked whether a unit is active: it takes the unit's lock, as systemd's own asks
// systemd over its socket.
func userOffUnitAsked(write *computer.Write) bool {
	return write.Kind == "open" && strings.HasPrefix(write.Path, "/run/user/1000/units/") && strings.HasSuffix(write.Path, ".lock")
}

// The programs of the units that run, a Mac's LaunchAgents and a Windows account's tasks among them, by process id.
func (self *userOffComputer) daemons(t testing.TB) map[int]bool {
	t.Helper()
	pids := map[int]bool{}
	for _, folder := range []string{"/run/user/1000/units", "/run/user/1000/launchd", path.Dir(inst19TaskProcess)} {
		units, err := os.ReadDir(self.Host(folder))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		for _, unit := range units {
			if !strings.HasSuffix(unit.Name(), ".pid") {
				continue
			}
			data, err := self.ReadFile(folder + "/" + unit.Name())
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatalf("%s: %s names no process: %v", self.Name, unit.Name(), err)
			}
			pids[pid] = true
		}
	}
	return pids
}

// The absolute paths a plan says go, one for each line that starts with Remove and names one, and the unit's file.
func userOffRemovals(on *userOffComputer, plan string) []string {
	paths := []string{on.Home() + "/.config/systemd/user/ur@default.service"}
	for _, line := range strings.Split(plan, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "Remove ") {
			continue
		}
		if _, skills, found := strings.Cut(line, "Remove ur's skills for "); found {
			_, skills, _ = strings.Cut(skills, " in ")
			folder, names, _ := strings.Cut(skills, ":")
			for _, name := range strings.Fields(names) {
				paths = append(paths, folder+"/"+name)
			}
			continue
		}
		for _, name := range regexp.MustCompile(`/(?:usr|home)/[^ ]+`).FindAllString(line, -1) {
			paths = append(paths, strings.TrimRight(name, ".,"))
		}
	}
	return paths
}

// Dana looks before she removes: a dry run of uninstall.sh and of ur's own two commands prints what would happen on each
// of the four computers, asks nothing and changes nothing. The real run after it shows the same plan and does that.
func TestE2eUserInst16(t *testing.T) {
	run := newUserVariantRun(t, "INST-16", "default")
	newCaseClose(t, "INST-16", nil)
	kit := newReleaseKit(t, 116)
	release := kit.promote(t, kit.release(t, releaseKitFirst, nil))
	e2eTestEnv().Run(t, func(tb testing.TB) {
		privacy := newUserVariantPrivacy(tb)
		world := newUserOffWorld(t, tb, kit, release, DefaultUserVariantSettings(userVariantHosted))
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, tb)
		world.OpenDevices(ctx, tb)
		world.WriteNote(ctx, tb, privacy)
		privacy.Capture.AddSecret("the keychains' pass", []byte(world.Settings.Pass))

		for i, test := range userOffLinux {
			on := world.SetUp(ctx, tb, test.name, test.method, "claude")
			on.AwaitKeys(ctx, tb)
			// a harness ur is not in yet, for ur install's preview
			for _, harness := range computetest.FakeHomeHarnesses() {
				if harness.Name == "codex" {
					if err := on.Harness.Install(harness); err != nil {
						tb.Fatal(err)
					}
				}
			}

			dry := requireUserOffDry(ctx, tb, on, "/bin/sh", "-c", userOffUninstall+" -s -- --dry-run")
			tb.Logf("%s:\n%s", on.Name, dry)
			plan := userOffPlan(tb, dry)
			requireUserOffPlan(tb, on, plan, test.plan)

			purge := requireUserOffDry(ctx, tb, on, "/bin/sh", "-c", userOffUninstall+" -s -- --dry-run --purge")
			if !regexp.MustCompile(`Data: `+regexp.QuoteMeta(on.State())+` \([0-9.]+[KMG]\), deleted`).MatchString(purge) || strings.Contains(plan, "deleted after") {
				tb.Errorf("%s: --dry-run --purge does not list the data it would delete:\n%s", on.Name, purge)
			}

			uninstall := requireUserOffDry(ctx, tb, on, "ur", "uninstall", "--all", "--dry-run")
			install := requireUserOffDry(ctx, tb, on, "ur", "install", "--all", "--dry-run")
			for _, preview := range []struct{ of, screen, name string }{
				{of: "ur uninstall", screen: uninstall, name: ".claude.json"}, {of: "ur uninstall", screen: uninstall, name: ".claude/settings.json"},
				{of: "ur install", screen: install, name: ".codex/config.toml"}, {of: "ur install", screen: install, name: ".codex/hooks.json"},
			} {
				if !strings.Contains(preview.screen, preview.name) {
					tb.Errorf("%s: %s --all --dry-run does not show %s:\n%s", on.Name, preview.of, preview.name, preview.screen)
				}
			}

			// the real run shows the same plan, and then removes what it named and nothing else
			on.CutUninstall(ctx, tb, run, uint64(i), uint64(len(userOffLinux)))
			before := userOffTree(tb, on)
			screen := on.At(ctx, tb, 0, []string{"/bin/sh", "-c", userOffUninstall}, userOffAnswer{Asked: userOffRemoveQuestion, Typed: "y"}, userOffAnswer{Asked: userOffDataQuestion, Typed: ""})
			if real := userOffPlan(tb, screen); userOffSize.ReplaceAllString(real, "") != userOffSize.ReplaceAllString(plan, "") {
				tb.Errorf("%s: the dry run's plan was\n%s\nand the real run's\n%s", on.Name, plan, real)
			}
			named := userOffRemovals(on, plan)
			for _, name := range named {
				if !slices.Contains([]string{on.Home() + "/.claude.json", on.Home() + "/.claude/settings.json"}, name) && on.Exists(name) {
					tb.Errorf("%s: the plan says it goes, and %s", on.Name, userOffStays(tb, on, name))
				}
			}
			for _, change := range userOffChanges(before, userOffTree(tb, on)) {
				kind, name, _ := strings.Cut(change, " ")
				if kind != "gone" || strings.HasPrefix(name, "/tmp/") || test.remove != "" && !strings.HasPrefix(name, on.Home()) {
					continue // a package's own files are its manager's to name
				}
				if !slices.ContainsFunc(named, func(one string) bool { return name == one || strings.HasPrefix(name, one+"/") }) &&
					!strings.HasPrefix(name, "/usr/local/bin/git-") && !strings.HasSuffix(name, "/default.target.wants/ur@default.service") {
					tb.Errorf("%s: %s went, and the plan does not name it", on.Name, name)
				}
			}
			requireUserOffGone(ctx, tb, on)
			on.AwaitShown(ctx, tb, sdk.SidecarDeviceLive)
			on.Showed("uninstall.sh --dry-run", dry, test.plan, on.State()+" (", "Dry run. Nothing changed.")
			on.Showed("uninstall.sh --dry-run --purge", purge, "Dry run. Nothing changed.")
			on.Showed("ur uninstall --dry-run", uninstall, ".claude.json")
			on.Showed("ur install --dry-run", install, ".codex/config.toml")
			on.Showed("uninstall.sh", screen, test.ur)
			if tb.Failed() {
				// what the script itself says went and stayed
				tb.Logf("%s: the real run:\n%s", on.Name, screen)
				tb.FailNow()
			}
		}
		world.Finish(ctx, tb, privacy)
		run.Complete()
	})
}
