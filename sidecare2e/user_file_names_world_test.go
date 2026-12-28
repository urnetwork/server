//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What FILE-1 to FILE-5 stage beside the world of FILE-6 to FILE-11 (user_file_reach_test.go): Dana's other computer with
// stock git, folders she adds in her app and the watch a Linux daemon keeps on them, and an agent in its own worktree of
// a repo.
package sidecare2e

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How large the fixtures are.
type userFileSettings struct {
	// FILE-1's notes repo: every file it holds, the scanned receipts among them, and the files one push carries. evs
	// reads what stands at each of them within one attempt at the push, 25 s, and begins anew at the next: a push of
	// 20,000 never got through on a busy host.
	NotesFileCount int
	ReceiptCount   int
	PushFileCount  int
	// The drives of the cluster the notes are pushed to. One drive's writes would hold each push back an interval or two.
	NotesDriveCount int64
	// FILE-2's folder: every path, those of its node_modules, and the finds it times.
	PathCount    int
	IgnoredCount int
	FindCount    int
	// The files of the folder whose index is told while it is read.
	ScanFileCount int
}

// Fixtures as large as FILE-1 and FILE-2 ask for, in pushes that a busy host can take.
func defaultUserFileSettings() *userFileSettings {
	return &userFileSettings{
		NotesFileCount: 120_000, ReceiptCount: 300, PushFileCount: 5_000, NotesDriveCount: 16,
		PathCount: 1_000_000, IgnoredCount: 40_000, FindCount: 200,
		ScanFileCount: 20_000,
	}
}

// Dana's words for a day some days before now, as the finds say them: with its year once another began.
func userFileDay(at, now time.Time) string {
	if at.Year() != now.Year() {
		return at.Format("Jan 2, 2006")
	}
	return at.Format("Jan 2")
}

// Her other computer, with stock git and a clone of app that holds files, pushed.
func (self *userFileReach) openGit(ctx context.Context, t testing.TB, app *userFileRepo, files map[string]string) *userStoreGitDevice {
	t.Helper()
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	bin, state := t.TempDir(), t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(self.desk.cli.executable, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	git := openUserStoreGitDeviceNamed(ctx, t, self.network.Devices()[1], gitBinary, bin, state, "")
	git.run("clone", "--quiet", self.gitRemote(app), git.cloneDir)
	git.mount(app.id, "Dana")
	for path, text := range files {
		writeUserFile(t, filepath.Join(git.cloneDir, path), text)
	}
	git.git("add", "--all")
	git.git("commit", "--quiet", "-m", "Start the app")
	git.git("push", "--quiet", "origin", "HEAD:refs/heads/main")
	return git
}

// How git names app, by its id.
func (self *userFileReach) gitRemote(app *userFileRepo) string {
	return "ur://" + self.network.NetworkId.String() + "/id:" + app.id.String()
}

// The files an agent works in, and the tools it is given: none starts a process.
func (self *userFileReach) workspaces() string {
	return filepath.Join(filepath.Dir(self.desk.cli.home), "work")
}

// Clones app into the root of the agent's workspace, so its paths are the repo's.
func userFileClone(t testing.TB, id, remote string) *computetest.ScriptedToolCall {
	return userToolScriptedCall(t, id, sidecar.HarnessToolGit, map[string]any{"args": []string{"clone", remote, "."}})
}

func userFileGit(t testing.TB, id string, args ...string) *computetest.ScriptedToolCall {
	return userToolScriptedCall(t, id, sidecar.HarnessToolGit, map[string]any{"args": args})
}

func userFileAfter(id string) *computetest.ScriptedMatch {
	return &computetest.ScriptedMatch{ToolCallId: id}
}

// The rows of a find as an agent reads them.
func userFileRows(t testing.TB, turn *userToolTurn, id string) []string {
	t.Helper()
	call := turn.call(t, id)
	if call.failed {
		t.Fatalf("%s failed: %s", id, call.text)
	}
	return strings.Split(strings.TrimSpace(userFileResult(call.text)), "\n")
}

// Has the computer index the folders its person adds, watched as ur daemon watches them on Linux. The home folder is the
// person's, which no added folder may be.
func (self *userFileReach) watchFolders(t testing.TB, native sidecar.FileFolderEventSource) {
	t.Helper()
	t.Setenv("HOME", self.desk.cli.home)
	self.desk.core.SetFileFolderWatch(watchUserFileFolder, native)
}

// Adds a folder in Settings › Agents › Folders.
func (self *userFileReach) addFolder(t testing.TB, folder string) {
	t.Helper()
	if err := self.desk.app.Threads().AddFolder(folder); err != nil {
		t.Fatalf("add %s in the app: %v", folder, err)
	}
	t.Cleanup(func() { self.desk.core.UnwatchFileFolder(folder) })
}

// Waits until the app says the folder's index is whole.
func (self *userFileReach) awaitFolder(ctx context.Context, t testing.TB, folder string, limit time.Duration) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, limit, "the index of "+folder, func(context.Context) (bool, error) {
		raw, err := self.desk.app.Threads().FolderCoverage()
		if err != nil {
			return false, err
		}
		rows := []sidecar.ThreadFolderCoverage{}
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			return false, err
		}
		return slices.ContainsFunc(rows, func(row sidecar.ThreadFolderCoverage) bool { return row.Path == folder && row.State == "ready" }), nil
	})
}

// A watch on each directory below root, which reports the path of whatever changes in one and "" where the system lost
// events. A directory is watched before its own files are looked at, so none is missed.
func watchUserFileFolder(root string, changed func(string)) (func(), error) {
	handle, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	const mask = unix.IN_CREATE | unix.IN_CLOSE_WRITE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_DELETE | unix.IN_ONLYDIR
	folders := map[int32]string{}
	add := func(directory string) error {
		return filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				// a directory removed under the walk is no fault of the watch's
				return nil
			}
			if entry.Name() == ".git" {
				return filepath.SkipDir
			}
			folder, err := unix.InotifyAddWatch(handle, path, mask)
			if err != nil {
				return err
			}
			folders[int32(folder)] = path
			return nil
		})
	}
	events := os.NewFile(uintptr(handle), "inotify")
	if err := add(root); err != nil {
		events.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buffer := make([]byte, 64*1024)
		for {
			count, err := events.Read(buffer)
			if err != nil {
				return
			}
			for data := buffer[:count]; unix.SizeofInotifyEvent <= len(data); {
				folder, mask := int32(binary.NativeEndian.Uint32(data)), binary.NativeEndian.Uint32(data[4:])
				end := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(data[12:]))
				path := filepath.Join(folders[folder], strings.TrimRight(string(data[unix.SizeofInotifyEvent:end]), "\x00"))
				data = data[end:]
				if mask&unix.IN_Q_OVERFLOW != 0 {
					changed("")
					continue
				}
				if mask&unix.IN_ISDIR != 0 && mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
					_ = add(path)
				}
				if name, err := filepath.Rel(root, path); err == nil {
					changed(filepath.ToSlash(name))
				}
			}
		}
	}()
	return func() {
		events.Close()
		<-done
	}, nil
}

// The kinds of a node's links, each beside the path it was written as.
func userFileKinds(links []*protocol.FileLink) []string {
	names := []string{"", "mention", "read", "wrote", "created", "moved", "deleted", "opened", "exported"}
	kinds := []string{}
	for _, link := range links {
		kinds = append(kinds, names[link.GetKind()]+" "+link.GetWritten())
	}
	slices.Sort(kinds)
	return kinds
}

// The first of links with this kind and written path, nil for none.
func userFileLink(links []*protocol.FileLink, kind uint32, written string) *protocol.FileLink {
	for _, link := range links {
		if link.GetKind() == kind && link.GetWritten() == written {
			return link
		}
	}
	return nil
}

// Files of a folder made at once, each named by its path below root. They share a few inodes, since a find reads no
// more of a file than its name, and a million inodes would fill the disk the tests share.
func linkUserFiles(t testing.TB, root string, count int, name func(index int) string) {
	t.Helper()
	const linksOfOne = 30_000
	seed, made := "", map[string]bool{}
	for index := range count {
		path := filepath.Join(root, name(index))
		if directory := filepath.Dir(path); !made[directory] {
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			made[directory] = true
		}
		if index%linksOfOne == 0 {
			if err := os.WriteFile(path, []byte("synthetic\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			seed = path
			continue
		}
		if err := os.Link(seed, path); err != nil {
			t.Fatal(err)
		}
	}
}
