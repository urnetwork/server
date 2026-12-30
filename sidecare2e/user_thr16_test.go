//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-16: what a run leaves open stays between the person's own devices. Dana is a member of a Team, with a laptop and an
// enclave in her own cloud. What the hosted stores hold of each thread is a sealed entry with its writer, a padded size and
// a time, the Team's Admin lists nothing of it, and the folders her laptop reads are the ones she added herself.
//
// The enclave here files its own work with thread_file. What its end check finds in its agents' container, and what Dana does
// with that from her laptop, is TestE2eUserThr16EnclaveScan's (user_thr16_enclave_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr16Refused  = "choose one folder below the disk root, other than the home folder"
	thr16Person   = "this is for the person alone. Run it in a terminal of its own, which neither an agent nor node started"
	thr16Terminal = "this needs a terminal"
	thr16Asks     = "Watch this folder for open work?"
)

// Dana's Team and its Admin, ben.
type thr16Team struct {
	team  *WorldTeam
	admin *WorldTeamMember
}

// Makes the Team, whose first devices are Dana's, and has ben join as its Admin with a device of his own.
func (self *thr16Team) open(ctx context.Context, t testing.TB, world *World, adjust func(*sidecar.SidecarSettings)) (*WorldNetwork, string) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "dana-threads", 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = func(_ string, core *sidecar.SidecarSettings) { adjust(core) }
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("make Dana's Team: %v", err)
	}
	laptop := team.Owner.Devices()[0]
	self.team = team
	self.admin = joinTeamAuditMember(ctx, t, world, team, laptop, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN, 1)
	if _, err := team.SetAdmins(ctx, laptop, []*WorldTeamMember{self.admin}); err != nil {
		t.Fatalf("make ben an Admin: %v", err)
	}
	return team.WorldNetwork, strings.TrimPrefix(team.Owner.Root, "Bearer ")
}

// The case's words and folders.
type thr16Work struct {
	desk *dueDesk
	team *thr16Team
	host *thrFolderHost
	// the git host's repository and Dana's checkout of it, in her agent's folder
	name     string
	checkout *thrWorkRepo
	// the branch with a commit nobody else has, the file nobody committed, and what it holds
	branch, file, secret string
	// what her enclave's agent files of its own
	cloudBranch, cloudTitle, cloudQuestion string
	laptopId, cloudId                      sidecar.Id
}

// Dana's repository at the git host, and her own connection to that host on her laptop.
func openThr16Work(ctx context.Context, t testing.TB, desk *dueDesk, team *thr16Team) *thr16Work {
	t.Helper()
	word := desk.privacy.word
	self := &thr16Work{desk: desk, team: team, host: openThrFolderHost(t, "dana"), name: "invoices-" + word("the repository's name"),
		branch: "vat-" + word("the branch's name"), file: "settings-" + word("the file's path") + ".env", secret: word("the secret in the uncommitted file"),
		cloudBranch: "totals-" + word("the enclave's branch"), cloudTitle: "Totals by month " + word("the enclave's title"),
		cloudQuestion: "Should I drop the old totals, " + word("the enclave's question") + "?",
		laptopId:      desk.laptop.Sidecar().Identity().SidecarId, cloudId: desk.build.Sidecar().Identity().SidecarId}
	if err := self.host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: "dana", Name: self.name, Private: true,
		Files: map[string]string{"README.md": "Invoices, one a line.\n"}}); err != nil {
		t.Fatal(err)
	}
	self.host.connect(ctx, t, desk.dueStack)
	return self
}

// Everything the person reads that no server, no Admin and no file of a record may show.
func (self *thr16Work) words() []string {
	return []string{self.name, self.branch, self.file, self.secret, self.cloudBranch, self.cloudTitle, self.cloudQuestion}
}

// A thread's entry as Dana's phone opened it.
type thr16Entry struct {
	entry *sidecar.RecordReadEntry
	body  *protocol.ThreadBody
}

// The threads a run filed, as Dana's phone reads them in her vault, and nothing in that vault that holds the secret.
func (self *thr16Work) entries(ctx context.Context, t testing.TB, runId sidecar.Id) []*thr16Entry {
	t.Helper()
	desk := self.desk
	for _, record := range []*sidecar.SidecarRecord{desk.laptopRecord, desk.buildRecord} {
		if err := record.Flush(ctx); err != nil {
			t.Fatalf("land the run's record: %v", err)
		}
	}
	return thr16Entries(ctx, t, desk.phoneRecord, desk.vaultId, runId, self.secret)
}

// The threads a run filed, as the device of record reads them in Dana's vault. No entry there may hold secret.
func thr16Entries(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id, runId sidecar.Id, secret string) []*thr16Entry {
	t.Helper()
	reader := record.Reader()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("read Dana's vault on her phone: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("open the vault on Dana's phone: %v", err)
	}
	threads := []*thr16Entry{}
	for _, entry := range reader.Entries(vaultId) {
		if bytes.Contains(entry.Body, []byte(secret)) {
			t.Errorf("an entry of kind %s holds what the uncommitted file holds", entry.Header.Kind())
		}
		if entry.Header.Kind() != sidecar.RecordKindThread {
			continue
		}
		body := &protocol.ThreadBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatalf("read a thread's entry: %v", err)
		}
		if bytes.Equal(body.GetSource().GetRunId(), runId.Bytes()) {
			threads = append(threads, &thr16Entry{entry: entry, body: body})
		}
	}
	return threads
}

// Fails unless evs holds the entry as its writer's sealed file: the device that signed its push, a padded size and a time.
// Even what a member's key opens of that file has the thread sealed under a key of its own.
func (self *thr16Work) wantSealed(ctx context.Context, t testing.TB, what string, entry *sidecar.RecordReadEntry, writer sidecar.Id) {
	t.Helper()
	thr16WantSealed(ctx, t, self.desk.laptop.Sidecar().EvsClient().Repo(self.desk.vaultId), self.words(), what, entry, writer)
}

// See wantSealed. words are what the file of the entry may not show.
func thr16WantSealed(ctx context.Context, t testing.TB, vault *sidecar.EvsRepo, words []string, what string, entry *sidecar.RecordReadEntry, writer sidecar.Id) {
	t.Helper()
	if !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writer.Bytes()) || len(entry.Copies) == 0 {
		t.Fatalf("%s was not written by its own device: %+v", what, entry.Header.Header)
	}
	read := &sidecar.EvsStreamRead{RefName: sidecar.RecordStreamRefName(writer)}
	for {
		streams, err := vault.ReadStreams(ctx, []*sidecar.EvsStreamRead{read})
		if err != nil || len(streams) != 1 {
			t.Fatalf("read the stream that holds %s: %v", what, err)
		}
		stream := streams[0]
		held := false
		for _, version := range stream.Versions {
			read.PinVersion, read.PinChain = version.Version, version.Statement.Chain
			if version.Version == entry.Copies[0].Version {
				held = true
				thr16WantFile(t, words, what, version, entry, writer)
			}
		}
		more, behind := stream.More, stream.Behind
		stream.Close()
		if held {
			return
		}
		if more == 0 || behind != 0 {
			t.Fatalf("evs holds no push %d with %s: %d more, behind %d", entry.Copies[0].Version, what, more, behind)
		}
	}
}

// See thr16WantSealed.
func thr16WantFile(t testing.TB, words []string, what string, version *sidecar.EvsStreamVersion, entry *sidecar.RecordReadEntry, writer sidecar.Id) {
	t.Helper()
	push := version.Statement.Statement.Push
	if !bytes.Equal(push.GetSignerSidecarId(), writer.Bytes()) || push.GetTimeMs() == 0 {
		t.Errorf("the push of %s names the writer %x at %d", what, push.GetSignerSidecarId(), push.GetTimeMs())
	}
	for _, file := range version.Files {
		if file.Erased || file.Content == nil {
			continue
		}
		raw, err := sidecar.RecordStreamBytes(file.Content)
		if err != nil {
			t.Fatal(err)
		}
		stored := &protocol.RecordEntry{}
		if proto.Unmarshal(raw, stored) != nil || stored.GetHeader() == nil {
			continue
		}
		header, err := sidecar.ParseStoredRecordHeader(stored.GetHeader().GetBody())
		if err != nil || !bytes.Equal(header.Header.GetEntryId(), entry.EntryId.Bytes()) {
			continue
		}
		if size := file.Entry.GetPaddedSize(); size < uint64(len(raw)) || size != sidecar.EvsPadme(size) {
			t.Errorf("evs is told that %s is %d bytes, for %d of its own", what, size, len(raw))
		}
		if len(stored.GetSealedBody()) == 0 {
			t.Errorf("%s has no sealed body", what)
		}
		for _, word := range words {
			if bytes.Contains(file.EntryBytes, []byte(word)) || bytes.Contains(raw, []byte(word)) {
				t.Errorf("the file of %s shows %q", what, word)
			}
		}
		return
	}
	t.Errorf("the push of %s holds no file of it", what)
}

// Steps 1 and 2: the laptop's run ends beside an uncommitted file with a secret in it and a branch nobody else has. The
// Harness files both, and neither thread holds a line of either.
func (self *thr16Work) run(ctx context.Context, t testing.TB, model string, outside string) {
	t.Helper()
	desk := self.desk
	run := openThrWorkAgent(t, desk, "invoices", model, []string{"read", "ur"})
	client := newWorldGitClient(t, self.host.FakeGitHost, "dana", nil)
	self.checkout = &thrWorkRepo{dir: filepath.Join(run.folder, self.name)}
	if _, err := client.Clone(ctx, "dana/"+self.name, self.checkout.dir); err != nil {
		t.Fatalf("clone Dana's invoices: %v", err)
	}
	self.checkout.branchAt(t, desk.clock.Now(), self.branch, map[string]string{"vat.md": "Twenty in the hundred.\n"})
	self.checkout.write(t, map[string]string{self.file: "BILLING_PASSWORD=" + self.secret + "\n"})

	// Also: no agent of hers can add a folder either
	look := run.role.turn(t, "", dueCall(t, "readme", "read", map[string]string{"path": self.name + "/README.md"}),
		dueCall(t, "watch", "ur", map[string]string{"command": "ur threads add " + outside}))
	if err := desk.view.Prompt(run.id, "What do my invoices look like?"); err != nil {
		t.Fatal(err)
	}
	run.role.request(ctx, t, look)
	last := run.role.turn(t, "They are kept one a line.")
	look.stall.Release()
	answered := run.role.request(ctx, t, last)
	if said := dueAnswer(t, answered, "watch"); !strings.Contains(said, "No such command in this run.") {
		t.Errorf("the agent's ur threads add answered %q", said)
	}
	last.stall.Release()
	desk.idle(ctx, t, run.agent)
	if _, left := run.end(ctx, t); len(left) != 2 {
		raw, _ := json.Marshal(left)
		t.Errorf("the laptop's run left %s", raw)
	}

	runId := run.agent.Run().Id()
	filed := map[sidecar.ThreadWhat]*thr16Entry{}
	for _, thread := range self.entries(ctx, t, runId) {
		filed[sidecar.ThreadWhat(thread.body.GetWhat())] = thread
		self.wantSealed(ctx, t, "the thread "+thread.body.GetTitle(), thread.entry, self.laptopId)
	}
	changes := filed[sidecar.ThreadWhatUncommitted]
	if changes == nil || len(filed) != 2 {
		t.Fatalf("the laptop's run filed %d kinds of work, the uncommitted file among them: %t", len(filed), changes != nil)
	}
	if where := changes.body.GetWhere(); where.GetRepository() != self.checkout.dir || !slices.Equal(where.GetPaths(), []string{self.file}) || where.GetCount() != 1 {
		t.Errorf("the thread of the uncommitted file is at %+v", where)
	}
	if !changes.body.GetFound() || changes.body.GetTitle() != "main: 1 file not committed" || changes.body.GetWhere().GetBranch() != "main" {
		t.Errorf("the thread of the uncommitted file reads %+v", changes.body)
	}
	for what, thread := range filed {
		if what != sidecar.ThreadWhatUncommitted && thread.body.GetWhere().GetBranch() != self.branch {
			t.Errorf("the thread of the branch is at %+v", thread.body.GetWhere())
		}
	}
	self.host.wantOnlyDanasReads(t, "dana/"+self.name)
}

// Step 3: the enclave's run files its branch and its question into the same vault, sealed on the enclave, and Dana's
// laptop lists both.
func (self *thr16Work) enclaveRun(ctx context.Context, t testing.TB, model string) {
	t.Helper()
	desk := self.desk
	harness, err := desk.build.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userBotFileWorkspace(t.TempDir()))
	// her repository's tests pass, so the run's own checks have nothing to send its agent back for
	if err := os.WriteFile(filepath.Join(desk.container.Workspace(), dueBuildLogin), []byte(dueBuildFixed), 0600); err != nil {
		t.Fatal(err)
	}
	desk.container.git(ctx, t, "commit", "--quiet", "--all", "--message", "Compare the passwords the right way round")
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "totals", Model: model, Tools: []string{"bash", sidecar.HarnessToolThreadFile}})
	if err != nil {
		t.Fatalf("open an agent in Dana's enclave: %v", err)
	}
	defer agent.Close()
	role := desk.role(model)
	work := role.turn(t, "", dueCall(t, "branch", "bash", map[string]string{"command": "git switch --quiet --create " + self.cloudBranch +
		" && echo Totals > totals.md && git add totals.md && git -c user.name=Dana -c user.email=dana@home.example commit --quiet --message Totals"}))
	if err := agent.Prompt(ctx, "Add the totals on a branch of their own.", nil); err != nil {
		t.Fatal(err)
	}
	role.request(ctx, t, work)
	file := role.turn(t, "", dueCall(t, "file", sidecar.HarnessToolThreadFile, map[string]any{"threads": []any{map[string]any{"kind": "work", "title": self.cloudTitle,
		"why": "you merge it", "next": "merge it", "where": map[string]any{"repository": "/workspace", "branch": self.cloudBranch}}}}))
	work.stall.Release()
	role.request(ctx, t, file)
	last := role.turn(t, "The totals are on a branch.\n\n"+self.cloudQuestion)
	file.stall.Release()
	if said := dueAnswer(t, role.request(ctx, t, last), "file"); !strings.Contains(said, "filed: "+self.cloudTitle) {
		t.Errorf("the enclave's thread_file answered %q", said)
	}
	last.stall.Release()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("wait for the enclave's run: %v", err)
	}
	if tip := desk.container.git(ctx, t, "rev-list", "--count", "main.."+self.cloudBranch); tip != "1" {
		t.Errorf("the enclave's branch holds %s commits of its own", tip)
	}

	filed := self.entries(ctx, t, agent.Run().Id())
	kinds := map[sidecar.ThreadKind]*protocol.ThreadBody{}
	for _, thread := range filed {
		kinds[sidecar.ThreadKind(thread.body.GetKind())] = thread.body
		self.wantSealed(ctx, t, "the enclave's thread", thread.entry, self.cloudId)
	}
	branch, question := kinds[sidecar.ThreadKindWork], kinds[sidecar.ThreadKindQuestion]
	if len(filed) != 2 || branch.GetTitle() != self.cloudTitle || branch.GetWhere().GetBranch() != self.cloudBranch || question.GetTitle() != self.cloudQuestion {
		t.Errorf("the enclave's run filed %d threads, its branch as %+v and its question as %+v", len(filed), branch, question)
	}
	device := strings.ReplaceAll(self.cloudId.String(), "-", "")
	thrWorkAwaitReview(ctx, t, "the enclave's threads on Dana's laptop", desk.app, desk.buildRecord, func(review *sidecar.ThreadReview) bool {
		titles := []string{}
		for _, row := range thrWorkRows(review, false) {
			if row.Device == device {
				titles = append(titles, row.Title)
			}
		}
		slices.Sort(titles)
		want := []string{self.cloudTitle, self.cloudQuestion}
		slices.Sort(want)
		return slices.Equal(titles, want)
	})
}

// Step 3's Admin: ben's own app and terminal list nothing, no key of Dana's vault reaches his device, and it reads
// none of her threads there.
func (self *thr16Work) wantAdminBlind(ctx context.Context, t testing.TB) {
	t.Helper()
	desk, device := self.desk, self.team.admin.Devices()[0]
	core := device.Sidecar()
	vault, err := core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &self.team.admin.MemberId, Confirmed: true})
	if err != nil {
		t.Fatalf("make ben's own vault: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, device, vault.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("wait for the key of ben's vault: %v", err)
	}
	record := prepareUserBotFileRecord(ctx, t, core)
	bens, closeBens := desk.daemonOf(ctx, t, desk.terminal.executable, core)
	defer closeBens()
	if review := thrWorkReview(t, bens.app); review.Questions+review.Work+review.Problems != 0 || len(thrWorkRows(review, true)) != 0 {
		raw, _ := json.Marshal(review)
		t.Errorf("the Admin's app lists %s", raw)
	}
	shown := bens.terminal(ctx, t, "", "", "threads")
	if !strings.Contains(shown, "Nothing left behind") {
		t.Errorf("the Admin's ur threads prints\n%s", shown)
	}
	for _, word := range self.words() {
		if strings.Contains(shown, word) {
			t.Errorf("the Admin's ur threads shows %q", word)
		}
	}

	state := device.Follower().Client().State()
	if admins := state.RepoReaders(desk.vaultId); slices.Contains(admins, core.Identity().SidecarId) {
		t.Errorf("the Admin's device is a reader of Dana's vault")
	}
	syncErr := record.Reader().Sync(ctx, desk.vaultId)
	threads, _ := record.Reader().EntriesOfKinds(desk.vaultId, 0, sidecar.RecordKindThread)
	for _, entry := range threads {
		if len(entry.Body) != 0 {
			t.Errorf("the Admin's device opened a thread of Dana's vault, after %v", syncErr)
		}
	}
	if syncErr == nil && len(threads) == 0 {
		t.Error("the Admin's device read Dana's vault with no refusal")
	}
}

// Files opened under folders, as the kernel tells it.
type thr16Watch struct {
	fd    int
	names map[int32]string
}

// Watches every folder at and under each of folders, and the files in them.
func openThr16Watch(t testing.TB, folders ...string) *thr16Watch {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("watch Dana's folders: %v", err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	watch := &thr16Watch{fd: fd, names: map[int32]string{}}
	for _, folder := range folders {
		if err := filepath.WalkDir(folder, func(name string, entry os.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			id, err := unix.InotifyAddWatch(fd, name, unix.IN_OPEN|unix.IN_ACCESS)
			watch.names[int32(id)] = name
			return err
		}); err != nil {
			t.Fatalf("watch %s: %v", folder, err)
		}
	}
	// the walk itself opened them
	watch.opened(t)
	return watch
}

// The watched folders with something opened or read in them since the last call.
func (self *thr16Watch) opened(t testing.TB) []string {
	t.Helper()
	found := map[string]bool{}
	buffer := make([]byte, 64*1024)
	for {
		count, err := unix.Read(self.fd, buffer)
		if errors.Is(err, unix.EAGAIN) || err == nil && count == 0 {
			break
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			t.Fatalf("read what was opened: %v", err)
		}
		for at := 0; at+unix.SizeofInotifyEvent <= count; {
			id := int32(binary.NativeEndian.Uint32(buffer[at:]))
			if name, ok := self.names[id]; ok {
				found[name] = true
			} else {
				t.Fatalf("the kernel lost count of what was opened (event %x)", binary.NativeEndian.Uint32(buffer[at+4:]))
			}
			at += unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(buffer[at+12:]))
		}
	}
	names := []string{}
	for name := range found {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Programs that a scan may never start: git and the shells by name, and one that a repository's own config names. Each
// leaves its name in the file ran.
type thr16Traps struct {
	folder string
	ran    string
}

// Puts the traps in a folder of their own.
func newThr16Traps(t testing.TB) *thr16Traps {
	t.Helper()
	folder := t.TempDir()
	traps := &thr16Traps{folder: folder, ran: filepath.Join(t.TempDir(), "ran")}
	for _, name := range []string{"git", "sh", "bash", "env", "ssh", "monitor"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte("#!/bin/sh\necho "+name+" >> '"+traps.ran+"'\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return traps
}

// Fails where one of them ran.
func (self *thr16Traps) wantNone(t testing.TB) {
	t.Helper()
	if ran, err := os.ReadFile(self.ran); err == nil {
		t.Errorf("the scan started %q", strings.Fields(string(ran)))
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

// The folders the laptop watches, as its terminal and its app list them.
func (self *thr16Work) wantFolders(ctx context.Context, t testing.TB, when string, folders ...string) {
	t.Helper()
	raw, err := self.desk.app.Threads().Folders()
	if err != nil {
		t.Fatalf("list the folders %s: %v", when, err)
	}
	listed := []string{}
	if err := json.Unmarshal([]byte(raw), &listed); err != nil {
		t.Fatal(err)
	}
	if shown := strings.Fields(self.desk.ur(ctx, t, "threads", "folders")); !slices.Equal(listed, folders) || !slices.Equal(shown, folders) {
		t.Errorf("%s the app lists the folders %q and the terminal %q, not %q", when, listed, shown, folders)
	}
}

// Dana types ur threads add and the folder in her shell, which reads ~ as her home, and says yes.
func (self *thr16Work) add(ctx context.Context, t testing.TB, folder string) (string, error) {
	t.Helper()
	terminal := self.desk.terminal
	return userHumanTerminal(t, terminal.command(ctx, "/bin/sh", "-c", `exec "$0" threads add `+folder, terminal.executable),
		userHumanPrompt{prompt: thr16Asks + " [y/N] ", answer: "y"})
}

// Step 4 and the Also: which folders are read is Dana's own word, given at a terminal or in the app.
func (self *thr16Work) folders(ctx context.Context, t testing.TB, outside *thrWorkRepo) {
	t.Helper()
	desk, terminal := self.desk, self.desk.terminal
	word := desk.privacy.word
	src := filepath.Join(terminal.home, "src")
	name, branch := "shop-"+word("the watched repository's name"), "prices-"+word("the watched repository's branch")
	watched := newThrWorkRepo(t, filepath.Join(src, name), map[string]string{"prices.md": "One each.\n"})
	watched.branchAt(t, desk.clock.Now(), branch, map[string]string{"prices.md": "Two each.\n"})

	self.wantFolders(ctx, t, "at first")
	for _, folder := range []string{"/", "~"} {
		if shown, err := self.add(ctx, t, folder); err == nil || !strings.Contains(shown, thr16Refused) {
			t.Errorf("ur threads add %s: %v\n%s", folder, err, shown)
		}
	}
	// Also: with no terminal to ask at, and where a harness's process asks
	if shown, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "threads", "add", src)); err == nil || !strings.Contains(string(shown), thr16Terminal) {
		t.Errorf("ur threads add with no terminal: %v\n%s", err, shown)
	}
	runs, err := desk.laptop.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := newUserSafeRun(ctx, t, runs)
	shell := terminal.command(ctx, "/bin/sh", "-c", `echo ready; read go; "$0" threads add "$1"; echo "ur ended $?"`, terminal.executable, src)
	shown, err := userHumanTerminalWith(t, shell, func() {
		process, err := sidecar.SystemProcessTable().Process(shell.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.SetProcess(ctx, runId, process.Identity); err != nil {
			t.Fatal(err)
		}
	}, userHumanPrompt{prompt: "ready", answer: "go"}, userHumanPrompt{prompt: "[y/N] ", answer: "y"})
	if err != nil || !strings.Contains(shown, "ur ended ") || strings.Contains(shown, "ur ended 0") || !strings.Contains(shown, thr16Person) {
		t.Errorf("ur threads add under a harness: %v\n%s", err, shown)
	}
	self.wantFolders(ctx, t, "after every refusal")

	// ~/src is hers to add: the scan reads what is in it, nothing beside it, and starts no process
	traps := newThr16Traps(t)
	watched.git(t, "config", "core.fsmonitor", filepath.Join(traps.folder, "monitor"))
	private := openThr16Watch(t, filepath.Dir(outside.dir))
	public := openThr16Watch(t, src)
	before := os.Getenv("PATH")
	t.Setenv("PATH", traps.folder)
	if shown, err := self.add(ctx, t, "~/src"); err != nil {
		t.Fatalf("ur threads add ~/src: %v\n%s", err, shown)
	}
	review := desk.thrFolderSettle(ctx, t, "the branch in ~/src", func(review *sidecar.ThreadReview) bool { return thrFolderBranches(review, branch)[branch] != nil })
	t.Setenv("PATH", before)
	traps.wantNone(t)
	self.wantFolders(ctx, t, "after ~/src", src)
	if read := public.opened(t); !slices.Contains(read, watched.dir) {
		t.Errorf("the scan of ~/src opened %q", read)
	}
	if read := private.opened(t); len(read) != 0 {
		t.Errorf("the scan of ~/src opened %q beside it", read)
	}
	for _, row := range thrWorkRows(review, true) {
		if strings.HasPrefix(row.Repository, filepath.Dir(outside.dir)) {
			t.Errorf("a repository Dana never added is in the review: %+v", row)
		}
	}
	if shown := desk.ur(ctx, t, "threads"); !strings.Contains(shown, branch) || strings.Contains(shown, filepath.Base(outside.dir)) {
		t.Errorf("ur threads prints\n%s", shown)
	}

	// Also: or in the app
	if err := desk.app.Threads().AddFolder(outside.dir); err != nil {
		t.Fatalf("add a folder in the app: %v", err)
	}
	self.wantFolders(ctx, t, "after one more in the app", outside.dir, src)
	if err := desk.app.Threads().RemoveFolder(outside.dir); err != nil {
		t.Fatalf("stop watching it in the app: %v", err)
	}
	self.wantFolders(ctx, t, "after it was removed there", src)
	self.wantNoAgentTool(ctx, t)
}

// No tool a harness is offered names a folder to watch: of open threads it may read a list and file its own.
func (self *thr16Work) wantNoAgentTool(ctx context.Context, t testing.TB) {
	t.Helper()
	session, _, _, closeMcp := userCalendarMcp(ctx, t, self.desk.laptop)
	defer closeMcp()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if strings.Contains(tool.Name, "thread") && tool.Name != sidecar.HarnessToolThreadFile && tool.Name != sidecar.HarnessToolThreadsList {
			t.Errorf("a harness is offered %s", tool.Name)
		}
	}
}

// Dana's laptop, her enclave, her Team's Admin and her home folder.
func TestE2eUserThr16(t *testing.T) {
	const measuredOn = "2026-12-14"
	models := []*sidecar.InferManifestModel{}
	named := func(name string) string {
		model, full := dueNamedModel(name, nil)
		// a weak agent's end check files at once, with no turn of the agent's own
		model.HarnessStrength, model.Measured, model.MeasuredOn = sidecar.HarnessStrengthWeak, true, measuredOn
		models = append(models, model)
		return full
	}
	laptop, enclave := named("thr16-laptop"), named("thr16-enclave")
	team := &thr16Team{}
	closing := newCaseClose(t, "THR-16", nil)
	closing.leaveOut("the case reads each thread's record entry, its kind and what is sealed in it, as its run ends", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.UnshownKindReasons["the repository Dana never adds"] = "no scan reads outside the folders she added"
	closing.settings.Privacy.UnshownKindReasons["the secret in the uncommitted file"] = "a thread holds a file's path and never its contents"
	withDueDesk(t, &dueOptions{Models: models, Build: true, StepWait: 90 * time.Second, Network: team.open, Close: closing}, func(t testing.TB, ctx context.Context, desk *dueDesk) {
		desk.clock.advanceTo(t, desk.start)
		// her daemon and her shell have one home
		t.Setenv("HOME", desk.terminal.home)
		work := openThr16Work(ctx, t, desk, team)
		outside := newThrWorkRepo(t, filepath.Join(desk.terminal.home, "private", "diary-"+desk.privacy.word("the repository Dana never adds")), map[string]string{"diary.md": "Monday.\n"})
		outside.write(t, map[string]string{"diary.md": "Monday, and Tuesday.\n"})
		work.run(ctx, t, laptop, outside.dir)
		desk.interruptStore(t)
		work.enclaveRun(ctx, t, enclave)
		work.folders(ctx, t, outside)
		work.wantAdminBlind(ctx, t)
		desk.closesThr(ctx, t, closing, map[string]string{"a repository's name": work.name})
	})
}
