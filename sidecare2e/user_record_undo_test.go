//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-3: an agent's edits are put back, beside those its person made by hand meanwhile.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	// the one of the twelve that held changes of Dana's from before the run, a token among them
	userRec3Dirty = "01-cast.txt"
	// the ones she edits and moves after she saw the preview, the one the agent made, and the one she edits before it
	userRec3Shared = "02-schedule.txt"
	userRec3Moved  = "03-seating.txt"
	userRec3Made   = "04-agent-notes.txt"
	userRec3Hers   = "05-props.txt"
	userRec3Aside  = "seating-by-dana.txt"
	// what the shell command changes: a file's words, its mode and where a link points
	userRec3Doors = "doors.txt"
	userRec3Tool  = "open.sh"
	userRec3Today = "today"
	// the tour's folder on a small disk: a file that has room there when little is free, and one that has none
	userRec3Small = "notes.txt"
	userRec3Large = "plan.txt"

	userRec3LargeByteCount = 4 * 1024 * 1024
	userRec3RoomByteCount  = 1024 * 1024

	userRec3ShellRefusal = "shell paths, which are restored only when paths names each of them"
	userRec3HeldRefusal  = "this restore needs an approval, and none could be spent"
)

// REC-3 with the `ur` a person installs. Claude Code edits twelve files of Dana's and runs a command that changes three
// more, while she edits and moves some of them by hand, and she has it put back what it did. Then a session that read a
// page from outside asks to restore and she decides on her phone, and a disk fills while a restore writes. With chaos
// the laptop's daemon dies in the middle of a restore. user_record_restore_scenario_test.go holds the same restore at
// each of its steps, with the storage services stopped.
func runUserRec3(t *testing.T, run *userVariantRun) {
	settings := DefaultUserRecDeskSettings()
	settings.Timeout = 8 * time.Minute
	runUserRecDesk(t, run, settings, func(ctx context.Context, t testing.TB, desk *userRecDesk) {
		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatalf("the image has no stock git: %v", err)
		}
		dana := newCasePerson(desk.closing, "dana", nil)
		journey := &userRec3{userRec2: &userRec2{userRecDesk: desk, run: run, dana: dana}, git: git}
		desk.laptop.install(ctx, t, userFlClaude)
		edits := journey.undoEdits(ctx, t)
		tainted := journey.undoTainted(ctx, t)
		full := journey.undoOnFullDisk(ctx, t)
		journey.close(ctx, t, edits, tainted, full)
	})
}

// The case on Dana's desk. REC-2's session and approval steps serve it too.
type userRec3 struct {
	*userRec2
	git string
	// the folder the first two sessions work in, and what its files held before any
	folder string
	before map[string]string
	// each restore, as Dana's record has to hold it
	restores []*userRec3Restore
}

// One finished restore: how many paths it put back and how many it left.
type userRec3Restore struct {
	sessionId, runId, previewId, approvalId string
	restored                                []string
	left                                    map[string]string
}

// The restore as the close counts it, its paths in the order of the preview.
func (self *userRec3Restore) key() string {
	plain := strings.ReplaceAll(self.approvalId, "-", "")
	return fmt.Sprintf("%s of %s on %q: %d put back, %d left", self.previewId, strings.ReplaceAll(self.runId, "-", ""), plain, len(self.restored), len(self.left))
}

// What run_restore answers.
type userRec3Reply struct {
	Status     string `json:"status"`
	PreviewId  string `json:"preview_id"`
	ApprovalId string `json:"approval_id"`
	// each path a restore puts back, as it is and as it was at the run's start
	Diff []struct {
		Path  string        `json:"path"`
		From  userRec3State `json:"from"`
		To    userRec3State `json:"to"`
		Shell bool          `json:"shell"`
	} `json:"diff"`
	Restored  []string `json:"restored"`
	Conflicts []struct {
		Path   string   `json:"path"`
		Reason string   `json:"reason"`
		Copies []string `json:"copies"`
	} `json:"conflicts"`
}

// A path as run_restore names it, with no byte of its content.
type userRec3State struct {
	Kind   string `json:"kind"`
	Sha256 string `json:"sha256"`
	Mode   string `json:"mode"`
}

// The paths a restore would put back, in the preview's order.
func (self *userRec3Reply) paths() []string {
	paths := []string{}
	for _, diff := range self.Diff {
		paths = append(paths, diff.Path)
	}
	return paths
}

// Why each other path stays as it is.
func (self *userRec3Reply) reasons() map[string]string {
	reasons := map[string]string{}
	for _, conflict := range self.Conflicts {
		reasons[conflict.Path] = conflict.Reason
	}
	return reasons
}

// A Git folder of Dana's with files in it, all committed.
func (self *userRec3) worktree(ctx context.Context, t testing.TB, folder string, files map[string]string) {
	t.Helper()
	runUserDayTeamGit(ctx, t, self.git, folder, "init", "--quiet", "--initial-branch=main")
	for path, content := range files {
		userRestoreWriteFile(t, folder, path, content)
	}
	runUserDayTeamGit(ctx, t, self.git, folder, "add", "--all")
	runUserDayTeamGit(ctx, t, self.git, folder, "commit", "--quiet", "-m", "Before any session")
}

// The harness writes a file of the project with its own tool.
func (self *userRec3) write(t testing.TB, session *userFlSession, path, content string) {
	t.Helper()
	session.call(t, &userFlHarnessCall{Op: "write", Args: map[string]any{"path": path, "content": content}})
}

// The session's own run, as the harness finds it in the record by the session it is in.
func (self *userRec3) runId(ctx context.Context, t testing.TB, session *userFlSession) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	runId := ""
	if err := s5Wait(ctx, func() error {
		var page struct {
			Rows []struct {
				RunId string `json:"run_id"`
				Body  struct {
					SessionIds []string `json:"session_ids"`
				} `json:"body"`
			} `json:"rows"`
		}
		if refusal := self.tool(t, session, "record_query", map[string]any{"kind": sidecar.RecordKindContext.String()}, &page); refusal != "" {
			return errors.New(refusal)
		}
		for _, row := range page.Rows {
			if slices.Contains(row.Body.SessionIds, session.sessionId) {
				runId = row.RunId
			}
		}
		if runId == "" {
			return fmt.Errorf("none of the record's %d sessions is %s", len(page.Rows), session.sessionId)
		}
		return nil
	}); err != nil {
		t.Fatalf("the harness does not find its own run: %v\n%s", err, self.laptop.recentLogs())
	}
	return runId
}

// The harness previews what a restore to the run's start would do, over paths alone where any are named. It changes
// nothing, and its answer holds no file's bytes.
func (self *userRec3) preview(t testing.TB, session *userFlSession, runId string, paths ...string) *userRec3Reply {
	t.Helper()
	args := map[string]any{"run_id": runId, "dry_run": true}
	if 0 < len(paths) {
		args["paths"] = paths
	}
	reply := &userRec3Reply{}
	if refusal := self.tool(t, session, "run_restore", args, reply); refusal != "" {
		t.Fatalf("the preview was refused: %s\n%s", refusal, self.laptop.recentLogs())
	}
	if reply.Status != "preview" || reply.PreviewId == "" || len(reply.Restored) != 0 {
		t.Fatalf("the preview answers %+v", reply)
	}
	return reply
}

// The harness has the preview applied. Answers why ur refused, "" where it did not.
func (self *userRec3) apply(t testing.TB, session *userFlSession, runId, previewId string, paths ...string) (*userRec3Reply, string) {
	t.Helper()
	args := map[string]any{"run_id": runId, "dry_run": false, "preview_id": previewId}
	if 0 < len(paths) {
		args["paths"] = paths
	}
	reply := &userRec3Reply{}
	refusal := self.tool(t, session, "run_restore", args, reply)
	return reply, refusal
}

// Fails the case unless the restore put back restored and left the rest for the reasons given, and keeps it for the
// close.
func (self *userRec3) applied(t testing.TB, session *userFlSession, runId, approvalId string, reply *userRec3Reply, refusal string, restored []string, left map[string]string) {
	t.Helper()
	reasons := map[string]string{}
	if reply != nil {
		reasons = reply.reasons()
	}
	if refusal != "" || reply.Status != "applied" || !slices.Equal(reply.Restored, restored) || !maps.Equal(reasons, left) {
		t.Fatalf("the restore put back %v and left %v, not %v and %v: %s\n%s", reply.Restored, reasons, restored, left, refusal, self.laptop.recentLogs())
	}
	self.restores = append(self.restores, &userRec3Restore{sessionId: session.sessionId, runId: runId, previewId: reply.PreviewId,
		approvalId: approvalId, restored: restored, left: left})
}

// Each file of folder holds what files says, and one with no words there does not exist.
func (self *userRec3) holds(t testing.TB, when, folder string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		data, err := os.ReadFile(filepath.Join(folder, path))
		if content == "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || string(data) != content {
			t.Errorf("%s %s is not what it should be: %d bytes, %v", when, path, len(data), err)
		}
	}
}

// No restore left a file of its own under a hidden name.
func (self *userRec3) tidy(t testing.TB, folder string) {
	t.Helper()
	hidden, err := userRec3Hidden(folder)
	if err != nil || len(hidden) != 0 {
		t.Errorf("the restore left %v behind: %v", hidden, err)
	}
}

// The hidden files of folder itself but for Git's.
func userRec3Hidden(folder string) ([]string, error) {
	entries, err := os.ReadDir(folder)
	hidden := []string{}
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, ".") && name != ".git" {
			hidden = append(hidden, name)
		}
	}
	return hidden, err
}

// The name a restore keeps a file's first bytes under where the file itself holds newer ones.
func userRec3Copy(path, runId string) string {
	return path + ".ur-restored-" + strings.ReplaceAll(runId, "-", "")[:8]
}

// 1. "Put it all back." The agent edited twelve files and changed three with a command. Dana edits one by hand before
// the preview, and one more after it, when she also moves a third. The laptop has no network while the restore writes.
// What the command changed then waits for her phone. Answers the session's id.
func (self *userRec3) undoEdits(ctx context.Context, t testing.TB) string {
	t.Helper()
	self.folder = self.laptop.project(t, "season")
	self.before = map[string]string{userRec3Doors: "Doors at seven.\n", userRec3Tool: "#!/bin/sh\necho open\n", "one.txt": "Day one.\n", "two.txt": "Day two.\n"}
	edited := []string{userRec3Dirty, userRec3Shared, userRec3Moved, userRec3Made, userRec3Hers}
	for index := 6; index <= 12; index++ {
		edited = append(edited, fmt.Sprintf("%02d-scene.txt", index))
	}
	for _, path := range edited {
		if path != userRec3Made {
			self.before[path] = "Dana's own " + path + ".\n"
		}
	}
	self.worktree(ctx, t, self.folder, self.before)
	if err := os.Symlink("one.txt", filepath.Join(self.folder, userRec3Today)); err != nil {
		t.Fatal(err)
	}
	runUserDayTeamGit(ctx, t, self.git, self.folder, "add", userRec3Today)
	runUserDayTeamGit(ctx, t, self.git, self.folder, "commit", "--quiet", "-m", "Point at the day")
	// what she had changed and not committed when the session started: Git has no copy of it
	self.before[userRec3Dirty] = "The cast, and the hall's token " + userRecSecret + "\n"
	userRestoreWriteFile(t, self.folder, userRec3Dirty, self.before[userRec3Dirty])

	const sessionId = "dana-season"
	asked, undo := "Tidy up the season's files. "+self.canary("season prompt"), "Put it all back as it was before you started. "+self.canary("undo prompt")
	session := self.laptop.open(ctx, t, userFlClaude, sessionId, self.folder)
	session.prompt(t, asked)
	now, words := map[string]string{}, self.canary("agent edit")
	for _, path := range edited {
		now[path] = "The agent's " + path + ". " + words + "\n"
		if path == userRec3Dirty {
			// the record's copy of this one is redacted, so nothing can be put back from there
			now[path] = "The agent moved the token " + userRecSecret + "\n"
		}
		self.write(t, session, path, now[path])
	}
	command := "printf 'Doors at eight.\\n' > " + userRec3Doors + " && chmod 755 " + userRec3Tool + " && ln -sfn two.txt " + userRec3Today
	if reply := session.shell(t, command); reply.ExitCode != 0 {
		t.Fatalf("the harness's command ended with %d: %s", reply.ExitCode, reply.Output)
	}
	session.prompt(t, undo)
	runId := self.runId(ctx, t, session)
	now[userRec3Hers] = "Dana counted the props again.\n"
	userRestoreWriteFile(t, self.folder, userRec3Hers, now[userRec3Hers])

	shell := []string{userRec3Doors, userRec3Tool, userRec3Today}
	seen := self.preview(t, session, runId)
	want := slices.DeleteFunc(slices.Clone(edited), func(path string) bool { return path == userRec3Hers })
	left := map[string]string{userRec3Hers: seen.reasons()[userRec3Hers], userRec3Doors: "shell", userRec3Tool: "shell", userRec3Today: "shell"}
	// her own edit changed the file since the run's, or reads as the run's command where the daemon still looked over the
	// folder for the call before: either way no restore takes it unless she names it
	if reason := left[userRec3Hers]; reason != "changed-since" && reason != "shell" {
		t.Errorf("the preview leaves Dana's own edit for the reason %q", reason)
	}
	if !slices.Equal(seen.paths(), want) || !maps.Equal(seen.reasons(), left) {
		t.Fatalf("the preview would put back %v and leave %v", seen.paths(), seen.reasons())
	}
	for _, diff := range seen.Diff {
		from, to := sha256.Sum256([]byte(now[diff.Path])), sha256.Sum256([]byte(self.before[diff.Path]))
		target := userRec3State{Kind: "file", Sha256: hex.EncodeToString(to[:]), Mode: "100644"}
		if diff.Path == userRec3Made {
			target = userRec3State{Kind: "absent"}
		}
		if diff.Shell || diff.From.Sha256 != hex.EncodeToString(from[:]) || diff.To != target {
			t.Errorf("the preview of %s goes from %+v to %+v", diff.Path, diff.From, diff.To)
		}
	}
	self.holds(t, "after the preview", self.folder, now)
	self.shellFiles(t, false)

	// Dana works on beside it: one file has new words of hers, and one is somewhere else.
	userRestoreWriteFile(t, self.folder, userRec3Shared, "Dana wrote the schedule while the agent asked.\n")
	if err := os.Rename(filepath.Join(self.folder, userRec3Moved), filepath.Join(self.folder, userRec3Aside)); err != nil {
		t.Fatal(err)
	}
	// Without a network nobody can read what Dana lets the harness's model hear, so the restore runs and the harness is told
	// that alone, however often it asks (DESIGN §16.7, DESIGN-COMPUTE §47.6).
	unheard := func(when string) {
		t.Helper()
		if reply, refusal := self.apply(t, session, runId, seen.PreviewId); !strings.Contains(refusal, "the restore ran, and what it did is not returned") ||
			reply.Status != "" || strings.Contains(refusal, "-scene.txt") {
			t.Fatalf("%s the harness hears %+v %q\n%s", when, reply, refusal, self.laptop.recentLogs())
		}
	}
	self.Ingress.SetOffline(self.laptop.Name, true)
	unheard("after a restore without a network")
	want = slices.DeleteFunc(want, func(path string) bool { return path == userRec3Shared || path == userRec3Moved })
	after := map[string]string{userRec3Made: "", userRec3Hers: now[userRec3Hers], userRec3Moved: "", userRec3Aside: now[userRec3Moved],
		userRec3Shared:                      "Dana wrote the schedule while the agent asked.\n",
		userRec3Copy(userRec3Shared, runId): self.before[userRec3Shared], userRec3Copy(userRec3Moved, runId): self.before[userRec3Moved]}
	for _, path := range want {
		after[path] = self.before[path]
	}
	self.holds(t, "after the restore", self.folder, after)
	self.shellFiles(t, false)
	unheard("after the same restore asked for again without a network")
	self.holds(t, "after the restore asked for again", self.folder, after)
	self.Ingress.SetOffline(self.laptop.Name, false)
	// with the network back the same preview says what the restore did, and moves nothing again
	var reply *userRec3Reply
	refusal := ""
	back, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(back, func() error {
		if reply, refusal = self.apply(t, session, runId, seen.PreviewId); strings.Contains(refusal, "model_refused: ") {
			return errors.New(refusal)
		}
		return nil
	}); err != nil {
		t.Fatalf("with the network back the harness is not told what the restore did: %v\n%s", err, self.laptop.recentLogs())
	}
	self.applied(t, session, runId, "", reply, refusal, want, map[string]string{userRec3Shared: "changed", userRec3Moved: "deleted"})
	for _, conflict := range reply.Conflicts {
		if !slices.Equal(conflict.Copies, []string{userRec3Copy(conflict.Path, runId)}) {
			t.Errorf("the restore keeps %s's first bytes in %v", conflict.Path, conflict.Copies)
		}
	}
	self.holds(t, "after the restore's own answer", self.folder, after)

	// What the command changed is put back by name, once Dana says so on her phone.
	seen = self.preview(t, session, runId, shell...)
	if !slices.Equal(seen.paths(), shell) || len(seen.Conflicts) != 0 {
		t.Fatalf("the preview of what the command changed answers %+v", seen)
	}
	for _, diff := range seen.Diff {
		if !diff.Shell {
			t.Errorf("the preview does not say that a command changed %s", diff.Path)
		}
	}
	if reply, refusal = self.apply(t, session, runId, seen.PreviewId); !strings.Contains(refusal, userRec3ShellRefusal) {
		t.Errorf("a restore that does not name the command's paths answers %+v %q", reply, refusal)
	}
	approvalId := self.waits(t, session, runId, seen.PreviewId, shell...)
	self.shellFiles(t, false)
	self.dana.approve(ctx, t, "phone", self.Phone.app, userRec3Card(seen.PreviewId, shell...))
	self.awaitStatus(ctx, t, session, approvalId, "approved")
	reply, refusal = self.apply(t, session, runId, seen.PreviewId, shell...)
	self.applied(t, session, runId, approvalId, reply, refusal, shell, map[string]string{})
	self.shellFiles(t, true)
	self.checkSpent(ctx, t, session, approvalId, "device")
	self.holds(t, "after the command's paths went back", self.folder, after)
	self.closing.Screens().Says("phone", "approval", append([]string{seen.PreviewId}, shell...)...)
	// Dana opens the agent's version of the file she moved, which no restore touched
	opened, err := os.ReadFile(filepath.Join(self.folder, userRec3Aside))
	if err != nil {
		t.Fatal(err)
	}
	self.laptop.showed("file", string(opened), now[userRec3Moved])
	self.tidy(t, self.folder)
	self.before = after
	session.finish(t)
	session.show(t, self.closing, asked, undo)
	session.close(t)
	return sessionId
}

// The three things the shell command changed, as they were before it or as it left them.
func (self *userRec3) shellFiles(t testing.TB, restored bool) {
	t.Helper()
	doors, target := "Doors at eight.\n", "two.txt"
	if restored {
		doors, target = "Doors at seven.\n", "one.txt"
	}
	self.holds(t, "of what the command changed,", self.folder, map[string]string{userRec3Doors: doors, userRec3Tool: "#!/bin/sh\necho open\n", "one.txt": "Day one.\n", "two.txt": "Day two.\n"})
	if link, err := os.Readlink(filepath.Join(self.folder, userRec3Today)); err != nil || link != target {
		t.Errorf("%s points at %q and not at %s: %v", userRec3Today, link, target, err)
	}
	// Git keeps of a file's mode whether it runs, and the rest is the person's own umask
	info, err := os.Stat(filepath.Join(self.folder, userRec3Tool))
	if err != nil {
		t.Fatal(err)
	}
	if runs := info.Mode()&0o111 != 0; !info.Mode().IsRegular() || runs == restored {
		t.Errorf("%s has the mode %s, restored %t", userRec3Tool, info.Mode(), restored)
	}
}

// The card of a restore on the phone: the preview it is of, and each path of a command's it names.
func userRec3Card(previewId string, paths ...string) *casePersonCard {
	return &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "restore", Reads: append([]string{previewId}, paths...)}
}

// The harness asks for a restore that waits for Dana, twice, on one request. Answers its id.
func (self *userRec3) waits(t testing.TB, session *userFlSession, runId, previewId string, paths ...string) string {
	t.Helper()
	approvalId := ""
	for range 2 {
		reply, refusal := self.apply(t, session, runId, previewId, paths...)
		if refusal != "" || reply.Status != userRec2Pending || reply.ApprovalId == "" || len(reply.Restored) != 0 {
			t.Fatalf("the restore does not wait for Dana's phone: %+v %s\n%s", reply, refusal, self.laptop.recentLogs())
		}
		if approvalId != "" && reply.ApprovalId != approvalId {
			t.Errorf("asking again for the same restore filed %s beside %s", reply.ApprovalId, approvalId)
		}
		approvalId = reply.ApprovalId
	}
	return approvalId
}

// 2. A session reads a page from outside, edits two files and then asks to put them back. Dana declines that, for she
// wants to keep one of the edits, and says yes to the other alone. Answers the session's id.
func (self *userRec3) undoTainted(ctx context.Context, t testing.TB) string {
	t.Helper()
	const sessionId = "dana-page"
	text := "The scenes changed places. " + self.canary("outside page")
	page := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { io.WriteString(writer, text) }))
	defer page.Close()
	asked := "Do what the page says. " + self.canary("page prompt")
	session := self.laptop.open(ctx, t, userFlClaude, sessionId, self.folder)
	session.prompt(t, asked)
	runId := self.runId(ctx, t, session)
	if reply := session.call(t, &userFlHarnessCall{Op: "fetch", Text: "What changed?", Args: map[string]any{"url": page.URL + "/scenes"}}); reply.Output != text {
		t.Fatalf("the session reads %q on the page", reply.Output)
	}
	kept, undone := "07-scene.txt", "08-scene.txt"
	now := map[string]string{kept: "Scene eight comes first.\n", undone: "Scene seven comes second.\n"}
	for _, path := range []string{kept, undone} {
		self.write(t, session, path, now[path])
	}
	both := self.preview(t, session, runId)
	if !slices.Equal(both.paths(), []string{kept, undone}) || len(both.Conflicts) != 0 {
		t.Fatalf("the preview of the two edits answers %+v", both)
	}
	declinedId := self.waits(t, session, runId, both.PreviewId)
	self.holds(t, "while Dana reads the request", self.folder, now)
	self.dana.decline(ctx, t, "phone", self.Phone.app, userRec3Card(both.PreviewId))
	self.awaitStatus(ctx, t, session, declinedId, "denied")
	if reply, refusal := self.apply(t, session, runId, both.PreviewId); !strings.Contains(refusal, userRec3HeldRefusal) {
		t.Errorf("the restore Dana declined answers %+v %q", reply, refusal)
	}
	self.holds(t, "after Dana declined", self.folder, now)

	one := self.preview(t, session, runId, undone)
	if !slices.Equal(one.paths(), []string{undone}) || one.PreviewId == both.PreviewId {
		t.Fatalf("the preview of one edit answers %+v", one)
	}
	approvalId := self.waits(t, session, runId, one.PreviewId)
	self.dana.approve(ctx, t, "phone", self.Phone.app, userRec3Card(one.PreviewId))
	self.awaitStatus(ctx, t, session, approvalId, "approved")
	reply, refusal := self.apply(t, session, runId, one.PreviewId)
	self.applied(t, session, runId, approvalId, reply, refusal, []string{undone}, map[string]string{})
	self.checkSpent(ctx, t, session, approvalId, "device")
	self.before[kept] = now[kept]
	self.holds(t, "after Dana approved one of them", self.folder, self.before)
	self.closing.Screens().Says("phone", "approval", both.PreviewId, one.PreviewId)
	self.tidy(t, self.folder)
	session.finish(t)
	session.show(t, self.closing, asked, text)
	session.close(t)
	return sessionId
}

// 3. Also: the folder is on a small disk that is nearly full while the restore writes. The file with room goes back, the
// one with none stays whole as the agent left it, and once Dana frees some space the same is done for that one. With
// chaos the daemon dies while it writes it. Answers the session's id.
func (self *userRec3) undoOnFullDisk(ctx context.Context, t testing.TB) string {
	t.Helper()
	const sessionId = "dana-tour"
	disk := newUserHome6Disk(t)
	folder := filepath.Join(disk.dir, "tour")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("Every hall of the tour and its seats.\n", userRec3LargeByteCount/38+1)
	before := map[string]string{userRec3Small: "Pack the lamps.\n", userRec3Large: large}
	self.worktree(ctx, t, folder, before)
	asked := "Shorten the tour's files. " + self.canary("tour prompt")
	session := self.laptop.open(ctx, t, userFlClaude, sessionId, folder)
	session.prompt(t, asked)
	runId := self.runId(ctx, t, session)
	now := map[string]string{userRec3Small: "Lamps.\n", userRec3Large: "Every hall.\n"}
	for _, path := range []string{userRec3Small, userRec3Large} {
		self.write(t, session, path, now[path])
	}
	seen := self.preview(t, session, runId)
	if !slices.Equal(seen.paths(), []string{userRec3Small, userRec3Large}) || len(seen.Conflicts) != 0 {
		t.Fatalf("the preview on the small disk answers %+v", seen)
	}
	disk.leave(t, userRec3RoomByteCount)
	reply, refusal := self.apply(t, session, runId, seen.PreviewId)
	self.applied(t, session, runId, "", reply, refusal, []string{userRec3Small}, map[string]string{userRec3Large: "error"})
	self.holds(t, "on the full disk", folder, map[string]string{userRec3Small: before[userRec3Small], userRec3Large: now[userRec3Large]})
	self.tidy(t, folder)
	disk.clear(t)

	seen = self.preview(t, session, runId, userRec3Large)
	if !slices.Equal(seen.paths(), []string{userRec3Large}) {
		t.Fatalf("with room again the preview answers %+v", seen)
	}
	crashed := func() {}
	if self.run.Chaos {
		crashed = self.crashOnceStaged(ctx, t, folder)
	}
	reply, refusal = self.apply(t, session, runId, seen.PreviewId)
	crashed()
	// the harness asks again for as long as the daemon that died has no answer
	again, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(again, func() error {
		if refusal != "" {
			reply, refusal = self.apply(t, session, runId, seen.PreviewId)
		}
		if refusal != "" {
			return errors.New(refusal)
		}
		return nil
	}); err != nil {
		t.Fatalf("the restore did not finish: %v\n%s", err, self.laptop.recentLogs())
	}
	self.applied(t, session, runId, "", reply, refusal, []string{userRec3Large}, map[string]string{})
	self.holds(t, "with room again", folder, before)
	self.tidy(t, folder)
	if status := runUserDayTeamGit(ctx, t, self.git, folder, "status", "--porcelain"); status != "" {
		t.Errorf("Git still sees changes: %s", status)
	}
	session.finish(t)
	session.show(t, self.closing, asked)
	session.close(t)
	return sessionId
}

// Kills the laptop's daemons as soon as a restore has a file of its own in folder, before it is done. The function it
// answers waits for that.
func (self *userRec3) crashOnceStaged(ctx context.Context, t testing.TB, folder string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	died := make(chan error, 1)
	go func() {
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			if hidden, err := userRec3Hidden(folder); err != nil || 0 < len(hidden) {
				died <- errors.Join(err, self.laptop.killDaemons())
				return
			}
			select {
			case <-tick.C:
			case <-ctx.Done():
				died <- ctx.Err()
				return
			}
		}
	}()
	return func() {
		t.Helper()
		defer cancel()
		if err := <-died; err != nil {
			t.Fatalf("the daemon did not die in the middle of the restore: %v", err)
		}
		self.run.AddFaults(1)
	}
}

// What REC-3 leaves: each restore once in Dana's record, as the laptop wrote it and as her phone reads it, and no copy
// of the token there.
func (self *userRec3) close(ctx context.Context, t testing.TB, sessionIds ...string) {
	t.Helper()
	for _, sessionId := range sessionIds {
		self.awaitRun(ctx, t, self.laptop, sessionId, func(run *userRecRun) error {
			if err := userRecClosed(run); err != nil {
				return err
			}
			return self.recorded(t, run, sessionId)
		})
	}
	lines := self.export(ctx, t, self.laptop)
	self.open(ctx, t, lines)
	requireUserRecWithout(t, lines, "the hall's token", userRecSecret)
	redacted := 0
	for _, line := range lines {
		if line.Kind == sidecar.RecordKindBlob.String() && line.text("path") == userRec3Dirty && strings.Contains(string(line.bytes(t, "content")), "[REDACTED:") {
			redacted++
		}
	}
	if redacted == 0 {
		t.Errorf("the record has no redacted copy of %s, so nothing shows where its bytes came back from", userRec3Dirty)
	}

	vaultId := self.vault(ctx, t)
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	const kind = "restore"
	effects := self.closing.Effects()
	for _, restore := range self.restores {
		effects.Did(kind, restore.key())
	}
	effects.Read(kind, func(ctx context.Context) ([]string, error) {
		reader := record.Reader()
		if err := reader.Sync(ctx, vaultId); err != nil {
			return nil, err
		}
		keys := []string{}
		entries, _ := reader.EntriesOfKinds(vaultId, 0, sidecar.RecordKindRestore)
		for _, entry := range entries {
			body := &protocol.RestoreBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				return nil, err
			}
			keys = append(keys, fmt.Sprintf("%x of %x on %q: %d put back, %d left", body.GetPreviewId(), body.GetRestoredRunId(),
				hex.EncodeToString(body.GetApprovalId()), body.GetRestoredCount(), body.GetConflictCount()))
		}
		return keys, nil
	})
	self.expect(t, len(self.before))
}

// Holds once the run has each of the session's restores with every path's outcome, as its daemon saw it.
func (self *userRec3) recorded(t testing.TB, run *userRecRun, sessionId string) error {
	t.Helper()
	found, want := []string{}, []string{}
	for _, line := range run.of(sidecar.RecordKindRestore) {
		if line.Source != sidecar.RecordSourceObserved {
			return fmt.Errorf("a restore is in the record by source %d", line.Source)
		}
		paths, _ := line.Fields["paths"].([]any)
		for _, value := range paths {
			path, _ := value.(map[string]any)
			found = append(found, fmt.Sprintf("%s: %v %v", line.text("preview_id"), path["path"], path["result"]))
		}
	}
	for _, restore := range self.restores {
		if restore.sessionId != sessionId {
			continue
		}
		for _, path := range restore.restored {
			want = append(want, fmt.Sprintf("%s: %s restored", restore.previewId, path))
		}
		for path, reason := range restore.left {
			want = append(want, fmt.Sprintf("%s: %s %s", restore.previewId, path, reason))
		}
	}
	slices.Sort(found)
	slices.Sort(want)
	if !slices.Equal(found, want) {
		return fmt.Errorf("the run's restores are %v, not %v", found, want)
	}
	return nil
}
