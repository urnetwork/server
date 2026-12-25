//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FIND-3's sparse worktree: Dana clones only the docs of a repo at her laptop's terminal and on her phone's agent, and
// `ur rg` searches the clone as if the whole checkout were there. It fetches the candidates alone: the unfetched paths
// that its globs and ignore files leave in and the repo's index cannot rule out. The rest stay where they are.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	userFindSparsePrefix = "docs"
	userFindSparseGuide  = "docs/guide.md"
	userFindSparseCode   = "src/rs/one.rs"
	// a file that holds none of the words the searches with a word look for: the index rules it out of each
	userFindSparseRuledOut = "src/rs/two.rs"
	// a file an ignore file of the part left out keeps from every search but one whose glob names it
	userFindSparseSkipped = "src/skipped.rs"
)

// FIND-3 in a sparse worktree: a search covers the files that were never fetched, and fetches its candidates alone.
func runUserFind3SparseWorktree(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "FIND-3", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserFindSettings()
		settings.Variant = userVariantHosted
		ctx, world := newUserFindWorld(t, run, settings)
		journey := &userFind3SparseJourney{userFindWorld: world, tree: world.makeRepo(ctx, t, "tree")}
		journey.push(ctx, t)
		journey.searchTerminal(ctx, t)
		journey.searchPhone(ctx, t)
		journey.searchWords(ctx, t)

		world.desk.checkModel(t)
		world.phone.checkModel(t)
		world.privacy.Check(ctx, t)
		closing.Screens().Says(userVariantPhone, "its agent's work", "fn parse_one() {}")
		closing.Screens().Says(userFindDeskName, "its agent's work", "main -> main")
		closing.Screens().Says(userVariantLaptop, "ur rg", "fn parse_one() {}")
		world.finish(ctx, t, closing, &userFindClose{repos: []*userFindRepo{journey.tree}, statements: world.statements("tree")})
		run.Complete()
	})
}

// The repo whose worktree is sparse.
type userFind3SparseJourney struct {
	*userFindWorld
	// a repo that git pushes to
	tree *userFindRepo
}

// The apps' own search finds what git pushed by its words, on the device that pushed it and on another: through ur/index,
// a git repo's one index (DESIGN §11.14).
func (self *userFind3SparseJourney) searchWords(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, agent := range []*userFindAgent{self.desk, self.phone} {
		self.tree.awaitWord(ctx, t, agent, "parse_one")
		if paths, _, err := self.tree.appSearch(ctx, agent, "parse_one"); err != nil || !slices.Equal(paths, []string{userFindSparseCode}) {
			t.Fatalf("the %s's search for a word of the git repo shows %v: %v", agent.name, paths, err)
		}
	}
}

// The laptop's agent pushes the repo's one commit with its bundled git.
func (self *userFind3SparseJourney) push(ctx context.Context, t testing.TB) {
	t.Helper()
	files := map[string]string{
		userFindSparseGuide:    "Ask " + self.privacy.Canary("guide") + " how fn parse_guide works.\n",
		"docs/notes.md":        "Nothing to parse here.\n",
		userFindSparseCode:     "fn parse_one() {}\n",
		userFindSparseRuledOut: "fn unit_two() {}\n",
		"src/go/main.go":       "package main\n\nfunc parse_go() {}\n",
		"src/.ignore":          "skipped.rs\n",
		userFindSparseSkipped:  "fn parse_skipped() {}\n",
		"vendor/dep.go":        "package dep\n\nfunc parse_vendored() {}\n",
	}
	paths := slices.Sorted(maps.Keys(files))
	calls := []*userFindCall{userFindGit("init", self.tree.remote)}
	for _, path := range paths {
		calls = append(calls, &userFindCall{name: "write", writes: true, args: map[string]any{"path": userBot1CloneDir + "/" + path, "content": files[path]}})
	}
	calls = append(calls, userFindGit(append([]string{"add", "--"}, paths...)...), userFindGit("commit", "-m", "Begin the tree"), userFindGit("push", "-u", "origin", "main"))
	shown := self.desk.ask(ctx, t, calls...)
	if text := shown[len(shown)-1].text; !strings.Contains(text, "main -> main") {
		t.Fatalf("the agent's push printed %q", text)
	}
	for _, path := range paths {
		self.tree.took(userFindDeskName, path, files[path], 1)
	}
}

// Those of the repo's files that the clone at dir holds the content of, checked out or not: ur git keeps each blob as
// git's own loose object (DESIGN-COMPUTE §13.4).
func (self *userFind3SparseJourney) held(t testing.TB, dir string) []string {
	t.Helper()
	objects := filepath.Join(dir, ".git", "objects")
	paths := []string{}
	for path, content := range self.tree.files {
		oid := userFindBlobOid(content)
		switch _, err := os.Stat(filepath.Join(objects, oid[:2], oid[2:])); {
		case err == nil:
			paths = append(paths, path)
		case !errors.Is(err, fs.ErrNotExist):
			t.Fatal(err)
		}
	}
	if len(paths) == 0 {
		loose, err := filepath.Glob(filepath.Join(objects, "??", "*"))
		entries, dirErr := os.ReadDir(filepath.Join(dir, ".git"))
		t.Logf("the clone holds none of the repo's files, of %d objects (%v), beside %v (%v)", len(loose), err, entries, dirErr)
	}
	slices.Sort(paths)
	return paths
}

// `ur git clone --sparse` and `ur rg` in the laptop's terminal: each search prints what ripgrep prints over the whole
// checkout, and brings the files it read and no other.
func (self *userFind3SparseJourney) searchTerminal(ctx context.Context, t testing.TB) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "tree")
	ur := func(args ...string) string {
		t.Helper()
		output, err := self.Laptop.command(ctx, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ur %q: %v (%s)", args, err, output)
		}
		return string(output)
	}
	self.awaitGitIndex(ctx, t, self.tree)
	ur("git", "clone", "--sparse", userFindSparsePrefix, self.tree.remote, dir)
	whole := self.tree.checkout(ctx, t)
	check := func(want []string, args ...string) {
		t.Helper()
		// a terminal's search is of the folder it stands in
		command := self.Laptop.command(ctx, slices.Concat([]string{"rg"}, args, []string{"."})...)
		command.Dir = dir
		var output, said bytes.Buffer
		command.Stdout, command.Stderr = &output, &said
		err := command.Run()
		var exit *exec.ExitError
		if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1 && output.Len() == 0) || said.Len() != 0 {
			t.Fatalf("ur rg %q over the sparse clone: %v (%s) %s", args, err, said.String(), output.String())
		}
		printed := output.String()
		showUserFind(userVariantLaptop, "ur rg", printed)
		if err != nil {
			printed += userFindNoMatch
		}
		if wanted := strings.ReplaceAll(userFindRipgrep(ctx, t, whole, dir, args...), dir, "."); printed != wanted {
			t.Fatalf("ur rg %q over the sparse clone printed\n%s\nripgrep over the whole checkout printed\n%s", args, printed, wanted)
		}
		if held := self.held(t, dir); !slices.Equal(held, want) {
			t.Fatalf("after ur rg %q the sparse clone holds %q, wanted %q", args, held, want)
		}
	}
	docs := []string{userFindSparseGuide, "docs/notes.md"}
	if held := self.held(t, dir); !slices.Equal(held, docs) {
		t.Fatalf("the sparse clone holds %q, wanted %q", held, docs)
	}
	// an ignore file decides what is searched, so the search brings it: ripgrep enters every directory whatever the glob
	ignored := append(slices.Clone(docs), "src/.ignore")
	check(ignored, "-n", "parse_", "-g", "docs/**")
	check(ignored, "--files")
	// a glob that takes a file in goes before any ignore file
	rust := append(slices.Clone(ignored), userFindSparseCode, userFindSparseSkipped)
	check(rust, "-n", userFindFnPattern, "-g", "*.rs")
	check(rust, "-n", "no such word anywhere", "-t", "rust")
	every := append(slices.Clone(rust), "src/go/main.go", "vendor/dep.go")
	slices.Sort(every)
	check(every, "-n", "parse_")
	check(every, "-c", "parse_")

	// a search checks nothing out
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(userFindSparseCode))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a search left %s in the sparse clone: %v", userFindSparseCode, err)
	}
	command := self.Laptop.command(ctx, "git", "status", "-s")
	command.Dir = dir
	if status, err := command.CombinedOutput(); err != nil || len(status) != 0 {
		t.Fatalf("after the searches ur git status in the sparse clone printed %q", status)
	}
	// what Dana changed there is found as she left it, beside the files left out
	edited := self.tree.files[userFindSparseGuide] + "And fn parse_again too.\n"
	writeUserFindFile(t, dir, userFindSparseGuide, edited)
	writeUserFindFile(t, whole, userFindSparseGuide, edited)
	check(every, "-n", userFindFnPattern)
	every = append(every, userFindSparseRuledOut)
	slices.Sort(every)
	check(every, "-n", "unit_two")
}

// The phone's agent clones the docs alone and searches its clone with rg.
func (self *userFind3SparseJourney) searchPhone(ctx context.Context, t testing.TB) {
	t.Helper()
	whole := self.tree.checkout(ctx, t)
	clone := &userFindCall{name: sidecar.HarnessToolGit, writes: true, args: map[string]any{"args": []string{"clone", "--sparse", userFindSparsePrefix, self.tree.remote, userBot1CloneDir}}}
	self.phone.ask(ctx, t, clone)
	self.loseStore(ctx, t, self.tree, func() {
		// a file that cannot be fetched is never passed over in silence
		call := userFindRg("-n", "parse_", userBot1CloneDir)
		call.mayFail = true
		if shown := self.phone.ask(ctx, t, call)[0]; !strings.Contains(shown.text, "exit 2\n") || !strings.Contains(shown.text, "of a sparse clone are not fetched and were not read: ") {
			t.Fatalf("with the store away the phone's rg over its sparse clone answered %q", shown.text)
		}
	})
	searches := [][]string{{"--files"}, {"-n", userFindFnPattern, "-g", "*.rs"}, {"-n", "parse_"}, {"-l", "unit_"}, {"-n", "parse_skipped"}}
	check := func(when string, shown []*userToolCall) {
		t.Helper()
		for index, args := range searches {
			text, notices := userFindRgText(shown[index])
			if want := userFindRipgrep(ctx, t, whole, userBot1CloneDir, args...); text != want || len(notices) != 0 {
				t.Fatalf("%s, rg %q over the phone's sparse clone printed\n%s\nand said %q, ripgrep over the whole checkout printed\n%s", when, args, text, notices, want)
			}
		}
	}
	calls := []*userFindCall{}
	for _, args := range searches {
		calls = append(calls, userFindRg(append(slices.Clone(args), userBot1CloneDir)...))
	}
	check("after the clone", self.phone.ask(ctx, t, calls...))

	added := "docs/added.md"
	body := "The phone adds fn parse_added.\n"
	writeUserFindFile(t, whole, added, body)
	write := &userFindCall{name: "write", writes: true, args: map[string]any{"path": userBot1CloneDir + "/" + added, "content": body}}
	shown := self.phone.ask(ctx, t, append(append([]*userFindCall{write}, calls...), userFindGit("status", "-s"))...)
	check("after a new file", shown[1:1+len(searches)])
	if status := shown[len(shown)-1].text; !strings.Contains(status, "?? "+added) || strings.Contains(status, "src/") || strings.Contains(status, "vendor/") {
		t.Fatalf("the status of the phone's sparse clone is %q", status)
	}
}
