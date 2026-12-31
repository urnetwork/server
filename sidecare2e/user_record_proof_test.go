//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-5: Ben proves one change to an auditor outside his network, and takes one entry of it back. Ben's laptop runs the
// stock `ur` with Claude Code recorded on it (user_inst_laptop_test.go, user_record_harnesses_test.go), and he types each
// command of his record there. His phone is the app, which reads the same logs as a device of its own. The auditor has no
// account, no daemon and no network: a folder with the files Ben sent, the team's published log key and `ur record verify`.
//
// A packet is what `ur record disclose` writes; `ur record export` writes lines nobody outside can prove. A log key is a
// pair, its Ed25519 half and its ML-DSA-44 half, pinned side by side.
//
// A receipt names a relay only where its endpoint proves it, which is a mail's (DESIGN 16.8). The first device files one of a
// received mail and one of a forward, as its mail and its bridge do, and the auditor reads the one's relay and that none is
// known of the other.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The times of REC-5.
type rec5Settings struct {
	CaseTimeout time.Duration
	// How long an entry, an erasure or a revocation takes at most to reach another device.
	ArriveTimeout time.Duration
	// How long the tagged runner stays admitted.
	RunnerLife time.Duration
}

// Long enough for a loaded machine.
func defaultRec5Settings() *rec5Settings {
	return &rec5Settings{CaseTimeout: 6 * time.Minute, ArriveTimeout: 90 * time.Second, RunnerLife: time.Hour}
}

// What Ben types of whom a packet is for and why.
const (
	rec5Recipient = "audit.example"
	rec5Purpose   = "Show the auditor how the ledger's limit was fixed"
)

// The file the run fixes, as it was and as it is.
const (
	rec5Broken = "package ledger\n\n// The most lines one page holds.\nconst PageLines = 10\n"
	rec5Fixed  = "package ledger\n\n// The most lines one page holds.\nconst PageLines = 100\n"
)

// Ben's laptop and phone, the record his network keeps for its team, and the auditor.
type rec5World struct {
	*rec6World
	limits    *rec5Settings
	TeamLogId sidecar.Id
	Auditor   *rec5Auditor
}

// Runs a case at Ben's laptop, with Claude Code recorded on it and the team's record open, and ends it with the shared
// close.
func runRec5(t *testing.T, run func(ctx context.Context, t testing.TB, world *rec5World)) {
	t.Helper()
	binary := nativeInst1Ur(t)
	qualification := newUserVariantRun(t, "REC-5", "hosted")
	closing := newCaseClose(t, "REC-5", nil)
	e2eTestEnv().Run(t, func(outer testing.TB) {
		t := &inst1Scope{TB: outer}
		defer t.close()
		home := &computetest.FakeHomeArgs{Person: "ben", Path: []string{"/usr/bin", "/bin"}, Harnesses: []*computetest.FakeHomeHarness{
			{Name: "claude", Form: computetest.FakeHomeNative, Version: "2.1.40", Configured: true},
		}}
		world := &rec5World{rec6World: &rec6World{inst1World: newInst1World(t.Context(), t, qualification, closing, home, binary),
			settings: defaultRec6Settings(), harness: rec6Harnesses()}, limits: defaultRec5Settings()}
		ctx, cancel := world.World.StepContext(t.Context(), world.limits.CaseTimeout)
		defer cancel()
		world.Laptop.Install(ctx, t, "claude")
		world.openTeamRecord(ctx, t)
		run(ctx, t, world)
		world.Finish(ctx, t)
	})
	qualification.Complete()
}

// Ben's network made a team, and its team record, which its first device files with the directory once it reads the team
// tier (§7.5), administered by Ben's laptop too, its verifiable log turned on there. The auditor gets the log's published
// key.
func (self *rec5World) openTeamRecord(ctx context.Context, t testing.TB) {
	t.Helper()
	team := DefaultWorldTeamSettings()
	t.Cleanup(worldInstallTeamData(team.GrantDataByteCount))
	t.Cleanup(worldInstallTeamLimits(team.SidecarLimits))
	// Ben makes his network a team, which keeps its id, its devices and his membership (§7.5; owner decision 831)
	created, err := self.World.createTeam(ctx, &WorldPerson{PersonalRoot: "Bearer " + self.Credential}, worldTeamNetworkName("ben"), team.GrantPeriod)
	if err != nil {
		t.Fatalf("make Ben's network a team: %v", err)
	}
	if *created.NetworkId != self.Network.NetworkId || created.ByJwt == "" {
		t.Fatalf("the conversion of Ben's network answered %s", created)
	}
	self.Credential = created.ByJwt
	wait, cancel := context.WithTimeout(ctx, team.RepoFilingTimeout)
	defer cancel()
	// a device asks for its network's plan when it starts, and then each 15 minutes
	if err := self.Owner.Restart(wait); err != nil {
		t.Fatalf("restart the first device: %v", err)
	}
	if _, err := self.Owner.EvsClient(); err != nil {
		t.Fatal(err)
	}
	config := self.Owner.Follower().Client()
	for _, kind := range []protocol.RepoKind{protocol.RepoKind_REPO_KIND_DIRECTORY, protocol.RepoKind_REPO_KIND_TEAM_RECORD} {
		repoId, err := worldAwaitTeamRepo(wait, self.World, config, kind, team.RepoPollInterval)
		if err != nil {
			t.Fatalf("the first device files the network's %s: %v\n%s", kind, err, strings.Join(self.World.SidecarLogLines(self.Owner.Name), "\n"))
		}
		self.TeamLogId = repoId
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.Owner, self.TeamLogId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("the team record's key: %v", err)
	}
	pin, err := self.Network.FileStatement(ctx, self.Owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: self.TeamLogId.Bytes(), SidecarId: self.Laptop.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	})
	if err != nil {
		t.Fatalf("make the laptop an admin of the team record: %v", err)
	}
	self.statements = append(self.statements, [2]string{"repo_create(directory)", "by first device"},
		[2]string{"repo_create(team_record)", "by first device"}, [2]string{"repo_admin", "by first device"})
	self.Laptop.AwaitConfig(ctx, t, pin.GetVersion())

	if said := self.confirm(ctx, t, "Turn on the verifiable log of team, with this device as its checkpointer?", "record", "log", "on", "--log=team"); said != "the verifiable log of team is on" {
		t.Fatalf("the verifiable log did not go on: %q", said)
	}
	status, complaints, code := self.Laptop.Script(ctx, t, "record", "log", "status", "--log=team")
	halves := []string{}
	for _, half := range []string{"Ed25519", "ML-DSA-44"} {
		if found := regexp.MustCompile(`(?m)^log key's ` + half + ` half: (.+)$`).FindStringSubmatch(status); found != nil {
			halves = append(halves, found[1])
		}
	}
	if code != 0 || len(halves) != 2 {
		t.Fatalf("the log publishes no key of two halves: %d %q %q", code, status, complaints)
	}
	folder, err := os.MkdirTemp("", "ur-rec5-auditor-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	self.Auditor = &rec5Auditor{binary: self.Laptop.profile.binary, folder: folder, logId: self.TeamLogId, logKeys: halves}
}

// Runs `ur arguments...` at the laptop's terminal and says yes to the one question it ends on. Answers what it said then.
func (self *rec5World) confirm(ctx context.Context, t testing.TB, question string, arguments ...string) string {
	t.Helper()
	_, said := self.confirmShown(ctx, t, question, arguments...)
	return said
}

// confirm, with what the command showed before its question.
func (self *rec5World) confirmShown(ctx context.Context, t testing.TB, question string, arguments ...string) (string, string) {
	t.Helper()
	terminal := self.Laptop.Terminal(ctx, t, arguments...)
	shown := terminal.Shown("[y/N] ")
	if !strings.HasSuffix(shown, question+" [y/N] ") {
		t.Fatalf("ur %s asks %q, not %q", strings.Join(arguments, " "), shown, question)
	}
	terminal.Answer("y")
	// the terminal echoes the answer
	said := strings.TrimPrefix(strings.TrimSpace(terminal.Exit(0)), "y\n")
	return strings.TrimSuffix(shown, question+" [y/N] "), strings.TrimSpace(said)
}

// The recorded run that fixed the ledger's limit.
type rec5Fix struct {
	Run *inst1Run
	// What Ben asked for, whom the report came from, and the file, none of which the team's log says.
	Goal     string
	Personal string
	Path     string
	Base     string
	Commit   string
}

// Ben has Claude Code fix the limit and commit it, and pastes a customer's address into the session on the way.
func (self *rec5World) FixLimit(ctx context.Context, t testing.TB) *rec5Fix {
	t.Helper()
	laptop := self.Laptop
	unshown := func(kind string, reason string) string {
		self.Closing.settings.Privacy.UnshownKindReasons["inst "+kind] = reason
		return self.Canary(kind)
	}
	fix := &rec5Fix{
		Goal:     "Pages of the ledger stop too early, raise the limit " + self.Canary("goal"),
		Personal: "The report is from Ada Example, 12 Hill Road " + unshown("personal", "Ben erased the entry that held it"),
		Path:     "ledger_" + unshown("file name", "the case reads it in the packet and in the export, not on a view") + ".go",
	}
	file := filepath.Join(laptop.Project, fix.Path)
	if err := os.WriteFile(file, []byte(rec5Broken), 0o644); err != nil {
		t.Fatal(err)
	}
	inst12Git(ctx, t, laptop.Project, "init", "--quiet")
	inst12Git(ctx, t, laptop.Project, "add", "--all")
	inst12Git(ctx, t, laptop.Project, "commit", "--quiet", "--message", "Start the ledger")
	fix.Base = strings.TrimSpace(inst12Git(ctx, t, laptop.Project, "rev-parse", "HEAD"))
	laptop.Write(t, ".gitconfig", "[user]\n\tname = Ben\n\temail = ben@mail.example\n")

	disturbed := self.Disturb(t)
	window := self.Open(ctx, t, self.named(t, "claude"), rec6Start{Trusted: true})
	window.Prompt(fix.Goal)
	window.Prompt(fix.Personal)
	window.Shell("sed -i 's/PageLines = 10$/PageLines = 100/' " + fix.Path + " && git commit --quiet --all --message 'Raise the page limit'")
	window.End()
	fix.Run = self.AwaitWindow(ctx, t, window, false)
	disturbed()
	fix.Commit = strings.TrimSpace(inst12Git(ctx, t, laptop.Project, "rev-parse", "HEAD"))
	if content, err := os.ReadFile(file); err != nil || string(content) != rec5Fixed || fix.Commit == fix.Base {
		t.Fatalf("the session did not commit the fix: %v %q", err, content)
	}
	return fix
}

// The entries of a log as Ben's phone reads and verifies them now, their bodies open where they still do.
func (self *rec5World) entries(ctx context.Context, logId sidecar.Id) ([]*sidecar.RecordReadEntry, error) {
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		return nil, err
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, logId); err != nil {
		return nil, err
	}
	if _, err := reader.FetchBodies(ctx, logId, nil); err != nil {
		return nil, err
	}
	return reader.Entries(logId), nil
}

// The entries of a log that take holds of, once the phone reads as many as count.
func (self *rec5World) await(ctx context.Context, t testing.TB, logId sidecar.Id, what string, count int, take func(entry *sidecar.RecordReadEntry) bool) []*sidecar.RecordReadEntry {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, self.limits.ArriveTimeout)
	defer cancel()
	var found []*sidecar.RecordReadEntry
	if err := s5Wait(waitCtx, func() error {
		entries, err := self.entries(waitCtx, logId)
		if err != nil {
			return err
		}
		found = slices.DeleteFunc(slices.Clone(entries), func(entry *sidecar.RecordReadEntry) bool { return entry.Header == nil || !take(entry) })
		if len(found) != count {
			return fmt.Errorf("the phone reads %d of %s, not %d", len(found), what, count)
		}
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, self.recentCalls(userVariantLaptop))
	}
	return found
}

// The body of an entry the phone opened.
func rec5Body[T proto.Message](t testing.TB, entry *sidecar.RecordReadEntry, body T) T {
	t.Helper()
	if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || proto.Unmarshal(entry.Body, body) != nil {
		t.Fatalf("the phone does not open the %s %s: %s", entry.Kind(), entry.EntryId, entry.State)
	}
	return body
}

// A file Ben sends: a packet, with the entries the terminal listed for it.
type rec5Packet struct {
	name   string
	data   []byte
	sha256 string
	items  []*rec5Item
}

// A line of the plan `ur record disclose` shows.
type rec5Item struct {
	EntryId sidecar.Id
	Kind    string
	// The fields it opens, or why it is a header alone.
	Shows string
}

var (
	rec5ItemLine  = regexp.MustCompile(`(?m)^  (\S+)  (\w+)  \S+Z  (.+)$`)
	rec5WroteLine = regexp.MustCompile(`^wrote (.+), sha256 ([0-9a-f]{64}); (.+)$`)
)

// Ben has the packet arguments name written, once he read what it opens.
func (self *rec5World) Disclose(ctx context.Context, t testing.TB, name string, arguments ...string) *rec5Packet {
	t.Helper()
	command := slices.Concat([]string{"record", "disclose", "--log=team"}, arguments, []string{"--recipient=" + rec5Recipient, "--purpose=" + rec5Purpose, "--out=" + self.Laptop.Path(name)})
	shown, said := self.confirmShown(ctx, t, `Write this packet for "`+rec5Recipient+`" and record the disclosure in the log?`, command...)
	packet := self.wrote(t, name, said, "its disclosure entry is in the log")
	for _, line := range rec5ItemLine.FindAllStringSubmatch(shown, -1) {
		packet.items = append(packet.items, &rec5Item{EntryId: rec5Id(t, line[1]), Kind: line[2], Shows: line[3]})
	}
	if len(packet.items) == 0 || !strings.Contains(shown, "A copy that leaves is beyond recall.") {
		t.Fatalf("the packet's plan lists nothing: %q", shown)
	}
	return packet
}

// The file a command said it wrote, held to the digest it told Ben.
func (self *rec5World) wrote(t testing.TB, name string, said string, record string) *rec5Packet {
	t.Helper()
	line := rec5WroteLine.FindStringSubmatch(said)
	if line == nil || line[1] != self.Laptop.Path(name) || line[3] != record {
		t.Fatalf("the command wrote no %s: %q", name, said)
	}
	packet := &rec5Packet{name: name, data: []byte(self.Laptop.Read(t, name)), sha256: line[2]}
	if digest := sha256.Sum256(packet.data); hex.EncodeToString(digest[:]) != packet.sha256 {
		t.Fatalf("%s is not the file of the digest %s", name, packet.sha256)
	}
	return packet
}

// The Id that a line of the terminal names.
func rec5Id(t testing.TB, text string) sidecar.Id {
	t.Helper()
	id, err := sidecar.ParseId(text)
	if err != nil {
		t.Fatalf("%q is no id: %v", text, err)
	}
	return id
}

// The auditor's folder and what they were told apart from any packet: the log's id and its published key.
type rec5Auditor struct {
	binary  string
	folder  string
	logId   sidecar.Id
	logKeys []string
}

// Runs the verifier over a file with no daemon, account or network, and answers what it says of it in format and its exit
// status.
func (self *rec5Auditor) run(ctx context.Context, t testing.TB, name string, data []byte, format string) ([]byte, int) {
	t.Helper()
	path := filepath.Join(self.folder, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	arguments := []string{"record", "verify", path, "--format=" + format}
	for _, half := range self.logKeys {
		arguments = append(arguments, "--log-key="+half)
	}
	command := exec.CommandContext(ctx, self.binary, arguments...)
	command.Dir = self.folder
	command.Env = []string{"HOME=" + self.folder, "XDG_CONFIG_HOME=" + self.folder, "XDG_RUNTIME_DIR=" + self.folder, "XDG_STATE_HOME=" + self.folder, "PATH=/usr/bin:/bin"}
	var complaints bytes.Buffer
	command.Stderr = &complaints
	output, err := caseTyped(command).Output()
	casePrinted(command, string(output))
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || ctx.Err() != nil) {
		t.Fatalf("the auditor cannot verify %s: %v", name, err)
	}
	if len(output) == 0 {
		t.Fatalf("the verifier says nothing of %s: %s", name, complaints.String())
	}
	return output, command.ProcessState.ExitCode()
}

// The verifier's report of a file, and its exit status.
func (self *rec5Auditor) Verify(ctx context.Context, t testing.TB, name string, data []byte) (*sidecar.RecordVerifyReport, int) {
	t.Helper()
	output, status := self.run(ctx, t, name, data, "json")
	report := &sidecar.RecordVerifyReport{}
	if err := json.Unmarshal(output, report); err != nil {
		t.Fatalf("the verifier reports nothing of %s: %v %s", name, err, output)
	}
	return report, status
}

// Whether a report is of the entries Ben's letter lists, in the order the log holds them.
func (self *rec5Auditor) complete(report *sidecar.RecordVerifyReport, items []*rec5Item) bool {
	if !report.Ok || report.LogId != self.logId || len(report.Entries) != len(items) {
		return false
	}
	for index, entry := range report.Entries {
		if entry.EntryId != items[index].EntryId || 0 < index && entry.LeafIndex <= report.Entries[index-1].LeafIndex {
			return false
		}
	}
	return true
}

// The packet proves every entry it lists, each header, body and place in the log. Answers the report and what it holds.
func (self *rec5Auditor) Accept(ctx context.Context, t testing.TB, packet *rec5Packet) (*sidecar.RecordVerifyReport, []*rec5Proved) {
	t.Helper()
	report, status := self.Verify(ctx, t, packet.name, packet.data)
	if status != 0 || !self.complete(report, packet.items) || len(report.Checkpoints) == 0 || report.Purpose != rec5Purpose {
		t.Fatalf("the auditor does not accept %s: exit %d, %+v", packet.name, status, report)
	}
	parsed, err := sidecar.ParseRecordDisclosurePacket(packet.data)
	if err != nil {
		t.Fatal(err)
	}
	proved := []*rec5Proved{}
	for index, entry := range parsed.GetEntries() {
		reported := report.Entries[index]
		opened, err := sidecar.VerifyRecordOpening(entry.GetOpening())
		if err != nil || !reported.Header || !reported.Inclusion || !reported.Body || !reported.Content || len(reported.Failures) != 0 {
			t.Fatalf("%s does not prove the entry %s: %v %+v", packet.name, reported.EntryId, err, reported)
		}
		each := &rec5Proved{Report: reported, Header: opened.Header.Header, Body: rec5Read(t, opened)}
		for _, content := range entry.GetContent() {
			behind, err := sidecar.VerifyRecordOpening(content)
			if err != nil {
				t.Fatal(err)
			}
			each.Content = append(each.Content, rec5Read(t, behind))
		}
		proved = append(proved, each)
	}
	return report, proved
}

// The message of an opened entry, nil for a header alone.
func rec5Read(t testing.TB, opened *sidecar.RecordOpened) []byte {
	t.Helper()
	if len(opened.Salt) == 0 {
		return nil
	}
	body, _, err := opened.KindBody(nil, sidecar.DefaultSidecarAgentSubkeySettings())
	if err != nil {
		t.Fatalf("the packet's %s does not read: %v", opened.Header.Kind(), err)
	}
	return body
}

// One entry of a packet as the auditor reads it: its body where it is open, and the openings of the entries it stands for.
type rec5Proved struct {
	Report  *sidecar.RecordVerifyEntry
	Header  *protocol.RecordHeader
	Body    []byte
	Content [][]byte
}

// The one entry of kind a packet proves, its body read into body.
func rec5One(t testing.TB, proved []*rec5Proved, kind sidecar.RecordKind, body proto.Message) *rec5Proved {
	t.Helper()
	found := slices.DeleteFunc(slices.Clone(proved), func(each *rec5Proved) bool { return each.Report.Kind != kind })
	if len(found) != 1 || !found[0].Report.Opened || proto.Unmarshal(found[0].Body, body) != nil {
		t.Fatalf("the packet proves %d entries of %s, or does not open its one", len(found), kind)
	}
	return found[0]
}

// The packet of the run proves the change to the auditor, who holds the commit's file: which commit it made and on which,
// and the file's bytes before and after, by hash. Without the file's name, which the packet withholds.
func (self *rec5World) checkChange(t testing.TB, proved []*rec5Proved, fix *rec5Fix) *rec5Proved {
	t.Helper()
	change := &protocol.ChangeBody{}
	entry := rec5One(t, proved, sidecar.RecordKindChange, change)
	before, after := sha256.Sum256([]byte(rec5Broken)), sha256.Sum256([]byte(rec5Fixed))
	if !slices.Equal(change.GetCommits(), []string{fix.Commit}) || change.GetBaseCommit() != fix.Base || change.GetPathCount() != 1 || len(change.GetPaths()) != 1 {
		t.Fatalf("the packet proves the change %v on %s, not %s on %s", change.GetCommits(), change.GetBaseCommit(), fix.Commit, fix.Base)
	}
	if path := change.GetPaths()[0]; path.GetPath() != "" || !bytes.Equal(path.GetBeforeSha256(), before[:]) || !bytes.Equal(path.GetAfterSha256(), after[:]) {
		t.Fatalf("the packet proves other bytes than the commit's: %+v", path)
	}
	if !bytes.Equal(entry.Header.GetRunId(), fix.Run.RunId.Bytes()) || entry.Report.WriterSidecarId != self.Laptop.Binding.SidecarId {
		t.Fatalf("the change is run %x's by %s", entry.Header.GetRunId(), entry.Report.WriterSidecarId)
	}
	return entry
}

// The ids of the vault's entries an entry of the team's log stands for.
func rec5Vaulted(t testing.TB, header *protocol.RecordHeader, vaultId sidecar.Id) sidecar.Id {
	t.Helper()
	content := header.GetContent()
	if len(content) != 1 || !bytes.Equal(content[0].GetRepoId(), vaultId.Bytes()) {
		t.Fatalf("the entry %x stands for %d entries of the vault", header.GetEntryId(), len(content))
	}
	id, err := sidecar.IdFromBytes(content[0].GetObjectId())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// See the file's comment.
func TestE2eUserRec5(t *testing.T) {
	runRec5(t, func(ctx context.Context, t testing.TB, world *rec5World) {
		fix := world.FixLimit(ctx, t)
		mailed, forwarded := world.fileReach(ctx, t)
		// what the log holds so far comes before what Ben says next
		if said, complaints, code := world.Laptop.Script(ctx, t, "record", "log", "checkpoint", "--log=team"); code != 0 {
			t.Fatalf("the laptop cuts no checkpoint: %d %q %q", code, said, complaints)
		}

		// Ben says he reviewed the commit, and the auditor can hold him to it
		note := "Read the diff and ran the ledger's tests"
		shown, said := world.confirmShown(ctx, t, "File this statement in your name?", "record", "attest", "--statement=reviewed", "--commit="+fix.Commit, "--note="+note)
		stated := regexp.MustCompile(`^stated: reviewed, 1 commits; entry (\S+) of log (\S+), entry (\S+) of log (\S+)$`).FindStringSubmatch(said)
		if stated == nil || rec5Id(t, stated[2]) != world.VaultId || rec5Id(t, stated[4]) != world.TeamLogId || !strings.Contains(shown, strconv.Quote(fix.Commit)) {
			t.Fatalf("Ben's statement is not in his vault and the team's log: %q %q", shown, said)
		}
		world.await(ctx, t, world.VaultId, "Ben's statement", 1, func(entry *sidecar.RecordReadEntry) bool { return entry.EntryId == rec5Id(t, stated[1]) })

		// without bodies: what the team's log says of the run, and that more stands behind it
		run := "--run=" + fix.Run.RunId.String()
		plain := world.Disclose(ctx, t, "run.packet", run)
		_, proved := world.Auditor.Accept(ctx, t, plain)
		change := world.checkChange(t, proved, fix)
		var goal *rec5Proved
		for _, each := range proved {
			if !each.Report.Opened || each.Report.ContentCount != 0 || len(each.Header.GetContent()) != 1 {
				t.Errorf("the packet does not show that the %s stands for a withheld entry: %+v", each.Report.Kind, each.Report)
			}
		}
		rec5One(t, proved, sidecar.RecordKindCoverage, &protocol.Coverage{})
		for what, text := range map[string]string{"goal": fix.Goal, "customer": fix.Personal, "file's name": fix.Path} {
			if bytes.Contains(plain.data, []byte(text)) {
				t.Errorf("the packet without bodies tells the %s", what)
			}
		}

		// with bodies: Ben opens the vault's entries of the goal and of the change, and only those
		held := map[sidecar.Id]*sidecar.RecordReadEntry{}
		entries, err := world.entries(ctx, world.VaultId)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			held[entry.EntryId] = entry
		}
		for _, each := range proved {
			// the later ones name the run by its first prompt, and hold their own
			if entry := held[rec5Vaulted(t, each.Header, world.VaultId)]; entry != nil && entry.Kind() == sidecar.RecordKindContext &&
				slices.Equal(rec5Body(t, entry, &protocol.ContextBody{}).GetPrompts(), []string{fix.Goal}) {
				goal = each
			}
		}
		if goal == nil {
			t.Fatal("no entry of the packet stands for Ben's first prompt")
		}
		opened := []sidecar.Id{rec5Vaulted(t, goal.Header, world.VaultId), rec5Vaulted(t, change.Header, world.VaultId)}
		openings := world.OpenEntries(ctx, t, "opened", opened...)
		withBodies := world.Disclose(ctx, t, "run-with-bodies.packet", run, "--content="+world.Laptop.Path("opened"))
		_, bodied := world.Auditor.Accept(ctx, t, withBodies)
		for index, each := range bodied {
			wanted := 0
			if each.Report.EntryId == goal.Report.EntryId || each.Report.EntryId == change.Report.EntryId {
				wanted = 1
			}
			if each.Report.EntryId != proved[index].Report.EntryId || each.Report.ContentCount != wanted {
				t.Errorf("the packet with bodies opens %d entries behind the %s, not %d", each.Report.ContentCount, each.Report.Kind, wanted)
			}
		}
		for _, content := range world.checkChange(t, bodied, fix).Content {
			whole := &protocol.ChangeBody{}
			if err := proto.Unmarshal(content, whole); err != nil || len(whole.GetPaths()) != 1 || whole.GetPaths()[0].GetPath() != fix.Path {
				t.Errorf("the packet with bodies does not name the file: %v %+v", err, whole)
			}
		}
		if !bytes.Contains(withBodies.data, []byte(fix.Goal)) {
			t.Error("the packet with bodies does not hold the goal")
		}
		if bytes.Contains(withBodies.data, []byte(fix.Personal)) {
			t.Error("the packet with bodies holds the customer's address")
		}

		// the statement and the relays, by the entries they are
		statement := world.Disclose(ctx, t, "statement.packet", "--entry="+mailed.EntryId.String(), "--entry="+forwarded.EntryId.String(), "--entry="+stated[3])
		_, stood := world.Auditor.Accept(ctx, t, statement)
		attestation := &protocol.AttestationBody{}
		if entry := rec5One(t, stood, sidecar.RecordKindAttestation, attestation); attestation.GetStatement() != uint32(sidecar.RecordStatementReviewed) ||
			!slices.Equal(attestation.GetCommits(), []string{fix.Commit}) || attestation.GetNote() != note || entry.Report.WriterSidecarId != world.Laptop.Binding.SidecarId {
			t.Errorf("the packet does not hold Ben to his review: %+v", attestation)
		}
		world.Auditor.checkRelays(ctx, t, statement, mailed.EntryId, forwarded.EntryId)

		world.checkTampered(ctx, t, withBodies)
		world.checkExport(ctx, t, fix)
		world.checkDisclosed(ctx, t, openings, plain, withBodies, statement)

		// Ben takes the customer's address back
		erased := world.erasePersonal(ctx, t, fix, proved)
		again := world.Disclose(ctx, t, "run-after.packet", run)
		report, gap := world.Auditor.Accept(ctx, t, again)
		if len(report.Entries) != len(proved) {
			t.Fatalf("the packet after the erasure holds %d entries, not %d", len(report.Entries), len(proved))
		}
		for index, each := range gap {
			gone := each.Report.EntryId == erased
			if each.Report.EntryId != proved[index].Report.EntryId || each.Report.Opened == gone || gone && len(each.Body) != 0 ||
				(again.items[index].Shows == "erased: its header alone") != gone {
				t.Errorf("the packet after the erasure shows the %s %s as %q, opened %t", each.Report.Kind, each.Report.EntryId, again.items[index].Shows, each.Report.Opened)
			}
		}
		world.checkChange(t, gap, fix)
		// what the auditor already holds still proves what it did
		world.Auditor.Accept(ctx, t, withBodies)
	})
}

// The relay a mail's receipt names, the sender's own mail host.
var rec5Relay = sidecar.RecordReachRelay{Host: "mx-7.relays.example", Ip: netip.MustParseAddr("203.0.113.7"), Operator: "north-relays"}

// The first device files the receipts of a mail it received and of a forward it took from the laptop, as its mail and its
// bridge do. Answers both as the phone reads them.
func (self *rec5World) fileReach(ctx context.Context, t testing.TB) (mailed *sidecar.RecordReadEntry, forwarded *sidecar.RecordReadEntry) {
	t.Helper()
	config := self.Owner.Follower().Client()
	record := bindUserCloudRecordWriter(t, self.Owner.Sidecar(), config)
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare the first device's stream: %v", err)
	}
	for _, note := range []*sidecar.RecordReachNote{
		{Kind: sidecar.RecordReachKindReceive, Relays: []sidecar.RecordReachRelay{rec5Relay}},
		{Kind: sidecar.RecordReachKindForward},
	} {
		grantId := sha256.Sum256([]byte(fmt.Sprintf("the grant of the reach of kind %d in REC-5", note.Kind)))
		note.GrantId, note.PolicyVersion, note.Peers, note.StreamCount = grantId[:], config.Pin().GetVersion(), [][]byte{self.Laptop.Binding.SidecarId.Bytes()}, 1
		if err := record.Reach().Note(note); err != nil {
			t.Fatalf("note the reach of kind %d: %v", note.Kind, err)
		}
	}
	record.Reach().Flush()
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("file the reaches: %v", err)
	}
	for _, entry := range self.await(ctx, t, self.TeamLogId, "the reach receipts", 2, func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == sidecar.RecordKindReach }) {
		if rec5Body(t, entry, &protocol.ReachReceipt{}).GetKind() == uint32(sidecar.RecordReachKindReceive) {
			mailed = entry
		} else {
			forwarded = entry
		}
	}
	if mailed == nil || forwarded == nil {
		t.Fatal("the team's log holds no receipt of each reach")
	}
	return mailed, forwarded
}

// The verifier names the relay of the mail's receipt, and says of the forward's that none is known.
func (self *rec5Auditor) checkRelays(ctx context.Context, t testing.TB, packet *rec5Packet, mailed sidecar.Id, forwarded sidecar.Id) {
	t.Helper()
	relay := strings.Join([]string{rec5Relay.Host, rec5Relay.Ip.String(), rec5Relay.Operator}, " ")
	said, status := self.run(ctx, t, packet.name, packet.data, "text")
	if status != 0 {
		t.Fatalf("the auditor does not accept %s: exit %d, %s", packet.name, status, said)
	}
	for entryId, words := range map[sidecar.Id]string{mailed: "relays: " + strconv.Quote(relay), forwarded: "no relay is known"} {
		if !regexp.MustCompile(`(?m)^entry ` + entryId.String() + `  reach  .*; ` + regexp.QuoteMeta(words) + `$`).Match(said) {
			t.Errorf("the verifier does not say %q of the reach %s: %s", words, entryId, said)
		}
	}
}

// Ben opens entries of his vault into a file for his own packet.
func (self *rec5World) OpenEntries(ctx context.Context, t testing.TB, name string, entryIds ...sidecar.Id) *rec5Packet {
	t.Helper()
	arguments := []string{"record", "open"}
	for _, entryId := range entryIds {
		arguments = append(arguments, "--entry="+entryId.String())
	}
	arguments = append(arguments, "--recipient="+rec5Recipient, "--purpose="+rec5Purpose, "--out="+self.Laptop.Path(name))
	said := self.confirm(ctx, t, fmt.Sprintf("Open the bodies of %d entries of your vault for %q, and record it there?", len(entryIds), rec5Recipient), arguments...)
	return self.wrote(t, name, said, "its disclosure entry is in your vault")
}

// A changed body, header or path fails the verifier. So does a packet that hides a missing or moved entry behind another's
// place, and one that does not hide it shows it.
func (self *rec5World) checkTampered(ctx context.Context, t testing.TB, packet *rec5Packet) {
	t.Helper()
	for _, tampered := range []struct {
		name   string
		change func(packet *protocol.DisclosurePacket)
		// the verifier itself refuses it
		refused bool
	}{
		{"changed-body", func(packet *protocol.DisclosurePacket) { packet.Entries[0].Opening.Body[0] ^= 1 }, true},
		{"changed-header", func(packet *protocol.DisclosurePacket) {
			header := packet.Entries[0].Opening.Header
			header[len(header)-1] ^= 1
		}, true},
		{"changed-opening", func(packet *protocol.DisclosurePacket) {
			at := slices.IndexFunc(packet.Entries, func(entry *protocol.DisclosedEntry) bool { return 0 < len(entry.Content) })
			packet.Entries[at].Content[0].Body[0] ^= 1
		}, true},
		{"missing-and-closed-up", func(packet *protocol.DisclosurePacket) {
			first := packet.Entries[0]
			packet.Entries = packet.Entries[1:]
			packet.Entries[0].LeafIndex, packet.Entries[0].InclusionPath = first.LeafIndex, first.InclusionPath
		}, true},
		{"moved", func(packet *protocol.DisclosurePacket) {
			first, second := packet.Entries[0], packet.Entries[1]
			first.LeafIndex, second.LeafIndex = second.LeafIndex, first.LeafIndex
			first.InclusionPath, second.InclusionPath = second.InclusionPath, first.InclusionPath
		}, true},
		{"missing", func(packet *protocol.DisclosurePacket) { packet.Entries = packet.Entries[1:] }, false},
		{"reordered", func(packet *protocol.DisclosurePacket) { slices.Reverse(packet.Entries) }, false},
	} {
		parsed, err := sidecar.ParseRecordDisclosurePacket(packet.data)
		if err != nil {
			t.Fatal(err)
		}
		tampered.change(parsed)
		data, err := proto.Marshal(parsed)
		if err != nil {
			t.Fatal(err)
		}
		report, status := self.Auditor.Verify(ctx, t, tampered.name+".packet", data)
		if self.Auditor.complete(report, packet.items) || tampered.refused != (status == 1) || tampered.refused == report.Ok {
			t.Errorf("the packet with an entry %s passes: exit %d, %+v", tampered.name, status, report)
		}
	}
	// under another log's key nothing of it stands
	other := *self.Auditor
	other.logKeys = []string{self.Auditor.logKeys[0]}
	if report, status := other.Verify(ctx, t, "half-key.packet", packet.data); status != 1 || report.Ok {
		t.Errorf("the packet passes under half the log's key: exit %d", status)
	}
}

// The lines `ur record export` writes of the run, with and without bodies.
func (self *rec5World) checkExport(ctx context.Context, t testing.TB, fix *rec5Fix) {
	t.Helper()
	run := "--run=" + fix.Run.RunId.String()
	if _, complaints, code := self.Laptop.Script(ctx, t, "record", "export", "--log=vault", run, "--out="+self.Laptop.Path("run.jsonl")); code != 0 {
		t.Fatalf("the export without bodies: %d %q", code, complaints)
	}
	// with bodies it is a person's to allow, so a script gets none
	if _, _, code := self.Laptop.Script(ctx, t, "record", "export", "--log=vault", run, "--bodies", "--out="+self.Laptop.Path("refused.jsonl")); code == 0 {
		t.Error("a script exported bodies with nobody asked")
	}
	self.confirm(ctx, t, "Export vault: bodies leave the log, with the addresses of relays, routes and actions and any captured text they hold. A copy that leaves is beyond recall. Go on?",
		"record", "export", "--log=vault", run, "--bodies", "--kind=change", "--out="+self.Laptop.Path("changes.jsonl"))
	type line struct {
		Entry string  `json:"entry"`
		Kind  string  `json:"kind"`
		State string  `json:"state"`
		Body  *string `json:"body"`
	}
	read := func(name string) []*line {
		t.Helper()
		lines := []*line{}
		decoder := json.NewDecoder(bufio.NewReader(strings.NewReader(self.Laptop.Read(t, name))))
		for {
			each := &line{}
			if err := decoder.Decode(each); errors.Is(err, io.EOF) {
				return lines
			} else if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			lines = append(lines, each)
		}
	}
	kinds := []string{}
	for _, each := range read("run.jsonl") {
		if each.Body != nil || each.State != string(sidecar.RecordEntryLive) {
			t.Errorf("the export without bodies carries the %s of %s, %s", each.Kind, each.Entry, each.State)
		}
		kinds = append(kinds, each.Kind)
	}
	for _, kind := range []sidecar.RecordKind{sidecar.RecordKindContext, sidecar.RecordKindChange, sidecar.RecordKindToolCall, sidecar.RecordKindCoverage} {
		if !slices.Contains(kinds, kind.String()) {
			t.Errorf("the export of the run has no %s: %v", kind, kinds)
		}
	}
	changes := read("changes.jsonl")
	if len(changes) != 1 || changes[0].Kind != sidecar.RecordKindChange.String() || changes[0].Body == nil {
		t.Fatalf("the export with bodies holds %d changes", len(changes))
	}
	body, err := base64.StdEncoding.DecodeString(*changes[0].Body)
	if err != nil || !bytes.Contains(body, []byte(fix.Path)) || !bytes.Contains(body, []byte(fix.Commit)) {
		t.Errorf("the exported change does not name the file and the commit: %v", err)
	}
}

// Each packet is on the team's log, and the openings and both exports in Ben's vault: for whom, why, which
// entries, and the digest of the very file.
func (self *rec5World) checkDisclosed(ctx context.Context, t testing.TB, openings *rec5Packet, packets ...*rec5Packet) {
	t.Helper()
	disclosures := func(logId sidecar.Id, count int) []*protocol.DisclosureBody {
		t.Helper()
		bodies := []*protocol.DisclosureBody{}
		for _, entry := range self.await(ctx, t, logId, "the disclosures", count, func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == sidecar.RecordKindDisclosure }) {
			if !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), self.Laptop.Binding.SidecarId.Bytes()) {
				t.Errorf("a disclosure is by %x, not the laptop", entry.Header.Header.GetWriterSidecarId())
			}
			bodies = append(bodies, rec5Body(t, entry, &protocol.DisclosureBody{}))
		}
		return bodies
	}
	for index, body := range disclosures(self.TeamLogId, len(packets)) {
		packet := packets[index]
		entryIds := []string{}
		for _, item := range packet.items {
			entryIds = append(entryIds, hex.EncodeToString(item.EntryId.Bytes()))
		}
		recorded := []string{}
		for _, entryId := range body.GetEntryIds() {
			recorded = append(recorded, hex.EncodeToString(entryId))
		}
		if body.GetAct() != sidecar.RecordDisclosureActPacket || hex.EncodeToString(body.GetPacketSha256()) != packet.sha256 || body.GetRecipient() != rec5Recipient ||
			body.GetPurpose() != rec5Purpose || !slices.Equal(recorded, entryIds) {
			t.Errorf("the team's log does not hold %s's disclosure: %+v", packet.name, body)
		}
	}
	vaulted := disclosures(self.VaultId, 3)
	if vaulted[0].GetAct() != sidecar.RecordDisclosureActOpening || hex.EncodeToString(vaulted[0].GetPacketSha256()) != openings.sha256 || vaulted[0].GetRecipient() != rec5Recipient {
		t.Errorf("the vault does not hold the openings' disclosure: %+v", vaulted[0])
	}
	for index, bodies := range []bool{false, true} {
		if export := vaulted[index+1]; export.GetAct() != sidecar.RecordDisclosureActExport || export.GetBodies() != bodies {
			t.Errorf("the vault does not hold the disclosure of the export with bodies %t: %+v", bodies, export)
		}
	}
}

// Ben erases what holds the customer's address: the entries of his vault first, and then the team's entry that stands for
// the prompt, whose copy his phone still shows until he does. Answers that one.
func (self *rec5World) erasePersonal(ctx context.Context, t testing.TB, fix *rec5Fix, proved []*rec5Proved) sidecar.Id {
	t.Helper()
	entries, err := self.entries(ctx, self.VaultId)
	if err != nil {
		t.Fatal(err)
	}
	vaulted := []*sidecar.RecordReadEntry{}
	for _, entry := range entries {
		if bytes.Contains(entry.Body, []byte(fix.Personal)) {
			vaulted = append(vaulted, entry)
		}
	}
	var stands *rec5Proved
	for _, each := range proved {
		at := slices.IndexFunc(vaulted, func(entry *sidecar.RecordReadEntry) bool {
			return entry.EntryId == rec5Vaulted(t, each.Header, self.VaultId)
		})
		if 0 <= at && vaulted[at].Kind() == sidecar.RecordKindContext {
			stands = each
		}
	}
	if stands == nil {
		t.Fatalf("no entry of the team's log stands for the prompt among the %d that hold the address", len(vaulted))
	}

	erasures := func(logId sidecar.Id) map[string]string {
		t.Helper()
		shown := map[string]string{}
		list := readUserVaultErasures(t, ctx, self.Phone.app.GetEvs(), logId)
		for index := range list.Len() {
			erasure := list.Get(index)
			shown[erasure.ErasureId.String()] = fmt.Sprintf("%s, %d objects and %d bytes left", erasure.State, erasure.ObjectsLeft, erasure.BytesLeft)
		}
		return shown
	}
	erase := func(name string, logId sidecar.Id, taken []*sidecar.RecordReadEntry) {
		t.Helper()
		arguments := []string{"record", "erase", "--log=" + name}
		for _, entry := range taken {
			arguments = append(arguments, "--entry="+entry.EntryId.String())
		}
		plan, said := self.confirmShown(ctx, t, fmt.Sprintf("Erase %d entries of log %s for good?", len(taken), logId), arguments...)
		for _, entry := range taken {
			if !regexp.MustCompile(`(?m)^  ` + entry.EntryId.String() + `  ` + entry.Kind().String() + `  \S+  1 copies$`).MatchString(plan) {
				t.Errorf("the erasure does not say it takes the %s %s and its one copy: %q", entry.Kind(), entry.EntryId, plan)
			}
		}
		if !strings.Contains(plan, "Copies in other logs are not reached.") {
			t.Errorf("the erasure does not say what it leaves: %q", plan)
		}
		line := regexp.MustCompile(`^erased (\d+) entries of log (\S+) by \d+ keys, erasure (\S+); its erasure entry follows`).FindStringSubmatch(said)
		if line == nil || line[1] != strconv.Itoa(len(taken)) || line[2] != logId.String() {
			t.Fatalf("the entries were not erased: %q", said)
		}
		waitCtx, cancel := context.WithTimeout(ctx, self.limits.ArriveTimeout)
		defer cancel()
		if err := s5Wait(waitCtx, func() error {
			if shown := erasures(logId); len(shown) != 1 || shown[rec5Id(t, line[3]).String()] != "done, 0 objects and 0 bytes left" {
				return fmt.Errorf("the phone shows the erasures %v", shown)
			}
			return nil
		}); err != nil {
			t.Fatalf("the erasure %s did not end on the phone: %v", line[3], err)
		}
		// the phone names whose copy may remain, beside the words that none can name a copy made outside UR: the first device's,
		// which has shown nothing of reading past the erasure, and neither the laptop's, which erased, nor its own
		first := self.Owner.Sidecar().Identity().SidecarId.String()
		if listed := fileEraseListed(ctx, t, self.Phone.app.GetEvs(), userTeam6SdkId(t, logId)); !listed.HoldersKnown || !slices.Equal(fileEraseHolders(listed.Holders), []string{first}) ||
			listed.EraserSidecarId.String() != self.Laptop.Binding.SidecarId.String() {
			t.Errorf("the phone shows the erasure of the %s's entries by %s, known %t, with copies on %v, not on the first device %s alone", name, listed.EraserSidecarId, listed.HoldersKnown,
				fileEraseHolders(listed.Holders), first)
		}
		for _, entry := range self.await(ctx, t, logId, "the erased entries", len(taken), func(entry *sidecar.RecordReadEntry) bool { return entry.State == sidecar.RecordEntryErased }) {
			at := slices.IndexFunc(taken, func(before *sidecar.RecordReadEntry) bool { return before.EntryId == entry.EntryId })
			if at < 0 || len(entry.Body) != 0 || len(entry.Salt) != 0 || len(entry.Sealed) != 0 || entry.Leaf != taken[at].Leaf || !bytes.Equal(entry.SignedBytes, taken[at].SignedBytes) {
				t.Errorf("the phone does not keep the erased %s's header alone", entry.Kind())
			}
		}
		// the erasure is itself on the record, by the entries it took and who asked for it
		erasureId := rec5Id(t, line[3])
		for _, entry := range self.await(ctx, t, logId, "the erasure's entry", 1, func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == sidecar.RecordKindErasure }) {
			body, named := rec5Body(t, entry, &protocol.ErasureBody{}), map[string]bool{}
			for _, entryId := range body.GetEntryIds() {
				named[string(entryId)] = true
			}
			for _, each := range taken {
				if !named[string(each.EntryId.Bytes())] {
					t.Errorf("the erasure's entry does not name the %s %s", each.Kind(), each.EntryId)
				}
			}
			if len(body.GetEntryIds()) != len(taken) || !bytes.Equal(body.GetErasureId(), erasureId.Bytes()) ||
				body.GetReason() != uint32(sidecar.RecordErasureReasonPerson) || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), self.Laptop.Binding.SidecarId.Bytes()) {
				t.Errorf("the %s does not record the erasure %s of %d entries by the laptop for the person: %+v", name, line[3], len(taken), body)
			}
		}
	}

	erase("vault", self.VaultId, vaulted)
	// a consented device that did not make the vault is an admin of it, which its person's erasure there took
	requireVaultAdmins(t, self.Owner.Follower().Client(), self.Laptop.userVariantNative)
	self.erased = map[sidecar.Id]bool{}
	for _, entry := range vaulted {
		self.erased[entry.EntryId] = true
	}
	fix.Run.Prompts = slices.DeleteFunc(fix.Run.Prompts, func(prompt string) bool { return prompt == fix.Personal })
	// the team's copy is another log's, and still there
	if shown := erasures(self.TeamLogId); len(shown) != 0 {
		t.Errorf("the phone shows the erasures %v of the team's log before Ben made one", shown)
	}
	teamId := stands.Report.EntryId
	erase("team", self.TeamLogId, self.await(ctx, t, self.TeamLogId, "the team's entry of the prompt", 1, func(entry *sidecar.RecordReadEntry) bool {
		return entry.EntryId == teamId && entry.State == sidecar.RecordEntryLive
	}))

	// nobody opens it: neither its author at the terminal nor a model of his
	gone := self.OpenEntries(ctx, t, "gone", vaulted[0].EntryId)
	parsed, err := sidecar.ParseRecordDisclosurePacket(gone.data)
	if err != nil || len(parsed.GetEntries()) != 1 || len(parsed.GetEntries()[0].GetOpening().GetBody()) != 0 || len(parsed.GetEntries()[0].GetOpening().GetSalt()) != 0 {
		t.Errorf("Ben's own opening of the erased entry holds more than its header: %v", err)
	}
	window := self.Open(ctx, t, self.named(t, "claude"), rec6Start{Trusted: true})
	window.Prompt("Whose report was it? " + self.Canary("question"))
	for name, entryId := range map[string]sidecar.Id{"vault": vaulted[0].EntryId, "team": teamId} {
		var page struct {
			Rows []*struct {
				EntryId string         `json:"entry_id"`
				State   string         `json:"state"`
				Body    map[string]any `json:"body"`
			} `json:"rows"`
		}
		reply := window.Call("record_query", map[string]any{"log": name, "entry": hex.EncodeToString(entryId.Bytes())})
		window.data(reply, &page)
		if len(page.Rows) != 1 || page.Rows[0].EntryId != entryId.String() || page.Rows[0].State != string(sidecar.RecordEntryErased) ||
			len(page.Rows[0].Body) != 0 || bytes.Contains(reply.Result, []byte(fix.Personal)) {
			t.Errorf("a model reads of the erased entry in the %s log: %s", name, reply.Result)
		}
	}
	window.End()
	self.AwaitWindow(ctx, t, window, false)
	return teamId
}

// The laptop that wrote the packet is lost and revoked: the packet proves what it did, and the laptop writes no other.
func TestE2eUserRec5ExporterRevoked(t *testing.T) {
	runRec5(t, func(ctx context.Context, t testing.TB, world *rec5World) {
		fix := world.FixLimit(ctx, t)
		run := "--run=" + fix.Run.RunId.String()
		packet := world.Disclose(ctx, t, "run.packet", run)
		_, proved := world.Auditor.Accept(ctx, t, packet)
		world.checkChange(t, proved, fix)

		if _, err := world.Network.FileStatement(ctx, world.Owner, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: world.Laptop.Binding.SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
		}); err != nil {
			t.Fatalf("revoke the laptop: %v", err)
		}
		world.statements = append(world.statements, [2]string{"sidecar_revoke", "by first device"})
		waitCtx, cancel := context.WithTimeout(ctx, world.limits.ArriveTimeout)
		defer cancel()
		if err := s5Wait(waitCtx, func() error {
			if shown, _, code := world.Laptop.Script(waitCtx, t, "record", "disclose", "--log=team", run, "--dry-run", "--out="+world.Laptop.Path("late.packet")); code == 0 {
				return fmt.Errorf("the revoked laptop still plans a packet: %q", shown)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		_, after := world.Auditor.Accept(ctx, t, packet)
		world.checkChange(t, after, fix)
		// and the record it wrote while it was Ben's stays his
		for _, entry := range world.await(ctx, t, world.TeamLogId, "the packet's entries", len(proved), func(entry *sidecar.RecordReadEntry) bool {
			return slices.ContainsFunc(packet.items, func(item *rec5Item) bool { return item.EntryId == entry.EntryId })
		}) {
			if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid {
				t.Errorf("the phone no longer opens the %s of the revoked laptop: %s", entry.Kind(), entry.State)
			}
		}
	})
}

const rec5RunnerTag = "ci"

// The tests of the commit ran on a tagged runner, which reads nothing of the team's log and deposits what it did there. A
// device of Ben's takes the deposit into the log, and the packet of the runner's run proves it as the runner's.
func TestE2eUserRec5TaggedDeposit(t *testing.T) {
	runRec5(t, func(ctx context.Context, t testing.TB, world *rec5World) {
		fix := world.FixLimit(ctx, t)
		runner := world.addRunner(ctx, t)
		runnerId := runner.Sidecar().Identity().SidecarId
		record := bindUserCloudRecordWriter(t, runner.Sidecar(), runner.Follower().Client())
		runId := sidecar.NewId()
		drafts := []*sidecar.RecordDraft{
			{Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceHook, Body: &protocol.ContextBody{Stage: 1, Harness: "claude", Model: "recorded-model"}},
			{Kind: sidecar.RecordKindChange, Source: sidecar.RecordSourceObserved, Body: &protocol.ChangeBody{BaseCommit: fix.Base, Commits: []string{fix.Commit}, Capture: 1}},
			{Kind: sidecar.RecordKindCoverage, Source: sidecar.RecordSourceObserved, Body: &protocol.Coverage{RunId: runId.Bytes(), Harness: "claude", Sources: []string{sidecar.RecordCoverageSourceHooks}}},
		}
		for _, draft := range drafts {
			draft.RunId = &runId
			refs, err := record.Writer().Append(draft)
			if err != nil || !slices.ContainsFunc(refs, func(ref *sidecar.RecordEntryRef) bool { return ref.LogId == world.TeamLogId }) {
				t.Fatalf("the runner's %s goes to no team log: %v", draft.Kind, err)
			}
		}
		if err := flushCaseRecord(ctx, record); err != nil {
			t.Fatalf("deposit the runner's record: %v", err)
		}
		if err := record.Reader().Sync(ctx, world.TeamLogId); err == nil && len(record.Reader().Entries(world.TeamLogId)) != 0 {
			t.Error("the tagged runner reads the team's log")
		}

		landed := world.await(ctx, t, world.TeamLogId, "the runner's entries in a stream of Ben's", len(drafts), func(entry *sidecar.RecordReadEntry) bool {
			return bytes.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) && slices.ContainsFunc(entry.Copies, func(copy *sidecar.RecordEntryCopy) bool {
				return copy.StreamSidecarId != runnerId
			})
		})
		packet := world.Disclose(ctx, t, "runner.packet", "--run="+runId.String())
		report, proved := world.Auditor.Accept(ctx, t, packet)
		if len(proved) != len(landed) {
			t.Fatalf("the packet proves %d of the runner's %d entries", len(proved), len(landed))
		}
		for _, each := range proved {
			if each.Report.WriterSidecarId != runnerId {
				t.Errorf("the %s is by %s, not the runner", each.Report.Kind, each.Report.WriterSidecarId)
			}
		}
		change := &protocol.ChangeBody{}
		rec5One(t, proved, sidecar.RecordKindChange, change)
		if !slices.Equal(change.GetCommits(), []string{fix.Commit}) {
			t.Errorf("the runner's change is %v, not Ben's commit", change.GetCommits())
		}
		if len(report.Keys) != 1 || report.Keys[0].SidecarId != runnerId || !strings.Contains(report.Keys[0].Label, runnerId.String()) {
			t.Errorf("the packet does not say whose key signs: %+v", report.Keys)
		}
	})
}

// A runner of Ben's, enrolled with an auth key of the tag and admitted by the first device with that tag alone.
func (self *rec5World) addRunner(ctx context.Context, t testing.TB) *sidecart3.T3Device {
	t.Helper()
	tagId := self.declareTag(ctx, t, rec5RunnerTag)
	devices, err := self.Network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "runner", Count: 1, Tags: []string{hex.EncodeToString(tagId.Bytes())}})
	if err != nil {
		t.Fatalf("enroll the runner: %v", err)
	}
	if err := WorldAdmitTagged(ctx, self.Network, self.Owner, devices[0], tagId, self.limits.RunnerLife); err != nil {
		t.Fatal(err)
	}
	if err := self.Network.Follow(ctx, devices); err != nil {
		t.Fatalf("the runner follows Ben's network: %v", err)
	}
	self.devices = map[sidecar.Id]string{devices[0].Sidecar().Identity().SidecarId: "runner"}
	self.statements = append(self.statements, [2]string{"sidecar_admit", "by first device"})
	return devices[0]
}

// Puts the network under its starting policy with one tag more, which its admins hand out, and answers the tag's id.
func (self *rec6World) declareTag(ctx context.Context, t testing.TB, tag string) sidecar.Id {
	t.Helper()
	const grants = `{ "grants": [`
	implicit := string(sidecar.AclImplicitPolicySource())
	if strings.Count(implicit, grants) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	policy := []byte(strings.Replace(implicit, grants, `{ "tagOwners": { "tag:`+tag+`": ["autogroup:admin"] }, "grants": [`, 1))
	version := self.savePolicy(ctx, t, policy)
	self.Laptop.AwaitConfig(ctx, t, version)
	// the saved head is the next plan's base, which names the tag's id
	plan, err := self.Owner.Sidecar().PlanAclPolicy(ctx, policy)
	if err != nil {
		t.Fatalf("read the saved policy: %v", err)
	}
	table := &protocol.ConfigAtomTable{}
	if err := proto.Unmarshal(plan.BaseHead.File(sidecar.ConfigHeadTagsPath), table); err != nil {
		t.Fatal(err)
	}
	for _, atom := range table.GetAtoms() {
		if atom.GetName() != tag {
			continue
		}
		tagId, err := sidecar.IdFromBytes(atom.GetAtomId())
		if err != nil {
			t.Fatal(err)
		}
		return tagId
	}
	t.Fatalf("the saved policy names no tag %s", tag)
	return sidecar.Id{}
}
