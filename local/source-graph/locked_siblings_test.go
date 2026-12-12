// A source lock must pin sibling commits that build server main. A build of the
// sibling checkouts proves nothing about the lock once those checkouts stand
// past it: on 2026-12-11 main needed connect's CreateContract.RequestId while
// the lock still pinned an older connect, and every check that read the
// checkouts passed. Builds here compose the locked commits themselves.
package sourcegraph

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/mod/modfile"
	"gopkg.in/yaml.v3"
)

// Go resolves and compiles from the module cache and the given trees only.
func offlineGoEnvironment() []string {
	return append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "GOENV=off", "CGO_ENABLED=0", "GOFLAGS=-mod=readonly", "GOPROXY=off", "GOSUMDB=off")
}

// Git reads only what a sibling repository already holds, and takes no
// optional lock in a shared checkout.
func offlineGitEnvironment() []string {
	return append(os.Environ(), "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
}

func offlineGit(ctx context.Context, directory string, arguments ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", arguments...)
	command.Dir = directory
	command.Env = offlineGitEnvironment()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git %s in %s: %w: %s", strings.Join(arguments, " "), directory, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return strings.TrimSpace(string(output)), nil
}

// An alternate go.mod under scratch that points each ../<sibling> directory
// replacement in server's go.mod at that sibling's tree at the commit the lock
// pins, for go commands run in server with -modfile. server's go.mod and go.sum
// stay as they are. Also says which tree each sibling is, for messages.
func lockedGraph(ctx context.Context, server string, lock sourceLock, scratch string) (modFile, siblingTrees string, err error) {
	raw, err := os.ReadFile(filepath.Join(server, "go.mod"))
	if err != nil {
		return "", "", err
	}
	module, err := modfile.Parse("go.mod", raw, nil)
	if err != nil {
		return "", "", err
	}
	revisions := map[string]string{}
	for _, checkout := range lock.Siblings {
		revisions[checkout.Path] = checkout.Ref
	}
	var siblings []string
	for _, replacement := range module.Replace {
		sibling, _, ok := siblingReplacement(replacement)
		if !ok {
			continue
		}
		if _, pinned := revisions[sibling]; !pinned {
			return "", "", fmt.Errorf("go.mod replaces %s with %s, a sibling the source lock does not pin", replacement.Old.Path, replacement.New.Path)
		}
		if !slices.Contains(siblings, sibling) {
			siblings = append(siblings, sibling)
		}
	}

	trees := make([]string, len(siblings))
	descriptions := make([]string, len(siblings))
	failures := make([]error, len(siblings))
	var exports sync.WaitGroup
	for i, sibling := range siblings {
		exports.Go(func() {
			trees[i], descriptions[i], failures[i] = lockedSiblingTree(ctx, filepath.Join(server, "..", sibling), filepath.Join(scratch, "siblings", sibling), sibling, revisions[sibling])
		})
	}
	exports.Wait()
	if err := errors.Join(failures...); err != nil {
		return "", "", err
	}
	for _, replacement := range slices.Clone(module.Replace) {
		sibling, within, ok := siblingReplacement(replacement)
		if !ok {
			continue
		}
		tree := trees[slices.Index(siblings, sibling)]
		if err := module.AddReplace(replacement.Old.Path, replacement.Old.Version, filepath.Join(tree, within), ""); err != nil {
			return "", "", err
		}
	}
	locked, err := module.Format()
	if err != nil {
		return "", "", err
	}
	modFile = filepath.Join(scratch, "go.mod")
	if err := os.WriteFile(modFile, locked, 0o644); err != nil {
		return "", "", err
	}
	// -modfile reads its go.sum beside it.
	if sums, err := os.ReadFile(filepath.Join(server, "go.sum")); err == nil {
		if err := os.WriteFile(filepath.Join(scratch, "go.sum"), sums, 0o644); err != nil {
			return "", "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	return modFile, strings.Join(descriptions, ", "), nil
}

// Compiles packages of the module in server against its lockedGraph.
func buildWithLockedSiblings(ctx context.Context, server string, lock sourceLock, scratch string, packages ...string) error {
	modFile, siblingTrees, err := lockedGraph(ctx, server, lock, scratch)
	if err != nil {
		return err
	}
	binaries := filepath.Join(scratch, "bin")
	if err := os.MkdirAll(binaries, 0o755); err != nil {
		return err
	}
	arguments := append([]string{"build", "-modfile=" + modFile, "-mod=readonly", "-p", "2", "-trimpath", "-o", binaries + string(filepath.Separator)}, packages...)
	command := exec.CommandContext(ctx, "go", arguments...)
	command.Dir = server
	command.Env = offlineGoEnvironment()
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("server does not build with the sibling commits the source lock pins (%s): main needs a sibling API the lock does not pin, so bump local/source-graph/lock.yml to sibling commits that have it: %w\n%s", siblingTrees, err, output)
	}
	return nil
}

// A directory replacement ../<sibling>[/<within>].
func siblingReplacement(replacement *modfile.Replace) (sibling, within string, ok bool) {
	if replacement.New.Version != "" {
		return "", "", false
	}
	relative, found := strings.CutPrefix(filepath.ToSlash(replacement.New.Path), "../")
	if !found {
		return "", "", false
	}
	sibling, within, _ = strings.Cut(relative, "/")
	return sibling, within, sibling != "" && sibling != "." && sibling != ".."
}

// A directory holding exactly the locked commit's tree: the sibling's own
// checkout when it is clean at that commit, ignored files included, otherwise
// the commit exported to export. Nothing is fetched.
func lockedSiblingTree(ctx context.Context, repository, export, sibling, revision string) (tree, description string, err error) {
	top, err := offlineGit(ctx, repository, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	canonicalTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", "", err
	}
	canonicalRepository, err := filepath.EvalSymlinks(repository)
	if err != nil {
		return "", "", err
	}
	if canonicalTop != canonicalRepository {
		return "", "", fmt.Errorf("%s must be its own checkout, not a directory of %s", repository, top)
	}
	commit, err := offlineGit(ctx, repository, "rev-parse", "--verify", "--quiet", revision+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("the source lock pins %s at %s, which %s does not hold; fetch it there, as this check never fetches", sibling, revision, repository)
	}
	head, err := offlineGit(ctx, repository, "rev-parse", "HEAD")
	if err != nil {
		return "", "", err
	}
	if head == commit {
		status, err := offlineGit(ctx, repository, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching")
		if err != nil {
			return "", "", err
		}
		if status == "" {
			return repository, fmt.Sprintf("%s %.10s, its checkout", sibling, revision), nil
		}
	}
	if err := exportCommit(ctx, repository, commit, export); err != nil {
		return "", "", fmt.Errorf("export %s at %s: %w", sibling, revision, err)
	}
	return export, fmt.Sprintf("%s %.10s, exported beside its checkout at %.10s", sibling, revision, head), nil
}

// Writes revision's tree, as git archive gives it, under destination.
func exportCommit(ctx context.Context, repository, revision, destination string) error {
	command := exec.CommandContext(ctx, "git", "archive", "--format=tar", revision)
	command.Dir = repository
	command.Env = offlineGitEnvironment()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	archive, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	extracted := extractTree(archive, destination)
	// Drain what is left so git can exit before it is waited on.
	_, _ = io.Copy(io.Discard, archive)
	if err := command.Wait(); err != nil {
		return fmt.Errorf("git archive: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return extracted
}

func extractTree(archive io.Reader, destination string) error {
	entries := tar.NewReader(archive)
	for {
		header, err := entries.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// git archive's comment that names the commit
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if !filepath.IsLocal(header.Name) {
			return fmt.Errorf("archive entry %q is outside the tree", header.Name)
		}
		target := filepath.Join(destination, filepath.FromSlash(header.Name))
		switch header.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(target, 0o755)
		case tar.TypeReg:
			err = writeTreeFile(target, header.FileInfo().Mode().Perm(), entries)
		case tar.TypeSymlink:
			if err = os.MkdirAll(filepath.Dir(target), 0o755); err == nil {
				err = os.Symlink(header.Linkname, target)
			}
		default:
			err = fmt.Errorf("archive entry %q has unexpected type %q", header.Name, header.Typeflag)
		}
		if err != nil {
			return err
		}
	}
}

func writeTreeFile(target string, mode os.FileMode, contents io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, contents)
	return errors.Join(err, file.Close())
}

// The 2026-12-11 failure in miniature. Main uses CreateContract.RequestId,
// which its sibling gained after the commit the lock pins, while the sibling's
// checkout stands past both. Only a lock that pins the field may build.
func TestReleaseSourceGraphBuildRefusesALockBehindMainsSiblingApi(t *testing.T) {
	root := t.TempDir()
	connect := filepath.Join(root, "connect")
	writeFixtureTree(t, connect, map[string]string{
		"go.mod":               "module example.com/connect\n\ngo 1.24\n",
		"protocol/transfer.go": "package protocol\n\ntype CreateContract struct {\n\tDestinationId string\n}\n",
	})
	withoutRequestId := commitFixtureTree(t, connect, "CreateContract")
	writeFixtureTree(t, connect, map[string]string{
		"protocol/transfer.go": "package protocol\n\ntype CreateContract struct {\n\tDestinationId string\n\tRequestId     string\n}\n",
	})
	withRequestId := commitFixtureTree(t, connect, "CreateContract carries a request id")
	writeFixtureTree(t, connect, map[string]string{"README.md": "connect\n"})
	later := commitFixtureTree(t, connect, "A later change")

	server := filepath.Join(root, "server")
	writeFixtureTree(t, server, map[string]string{
		"go.mod":          "module example.com/server\n\ngo 1.24\n\nrequire example.com/connect v0.0.0\n\nreplace example.com/connect => ../connect\n",
		"cli/api/main.go": "package main\n\nimport \"example.com/connect/protocol\"\n\nfunc main() {\n\t_ = protocol.CreateContract{DestinationId: \"d\", RequestId: \"r\"}\n}\n",
	})
	buildWithLockAt := func(revision string) error {
		var lock sourceLock
		raw := fmt.Sprintf("go: 1.24\nsiblings:\n  - repository: urnetwork/connect\n    path: connect\n    ref: %s\n", revision)
		if err := yaml.Unmarshal([]byte(raw), &lock); err != nil {
			t.Fatal(err)
		}
		return buildWithLockedSiblings(t.Context(), server, lock, t.TempDir(), "./cli/api")
	}

	// A build of the checkouts passes whatever the lock pins.
	command := exec.CommandContext(t.Context(), "go", "build", "-mod=readonly", "-o", t.TempDir()+string(filepath.Separator), "./cli/api")
	command.Dir = server
	command.Env = offlineGoEnvironment()
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("fixture main does not build against its sibling checkout: %v\n%s", err, output)
	}

	err := buildWithLockAt(withoutRequestId)
	if err == nil {
		t.Fatal("a lock that pins connect without CreateContract.RequestId built server main")
	}
	for _, want := range []string{"connect " + withoutRequestId[:10], "bump local/source-graph/lock.yml", "RequestId"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
	// the bumped lock, exported and as the clean checkout at its commit
	for _, revision := range []string{withRequestId, later} {
		if err := buildWithLockAt(revision); err != nil {
			t.Errorf("a lock that pins connect at %s: %v", revision, err)
		}
	}
	if err := buildWithLockAt(strings.Repeat("0", 40)); err == nil || !strings.Contains(err.Error(), "does not hold") {
		t.Errorf("a lock pinning a commit connect does not hold: %v", err)
	}
}

func writeFixtureTree(t *testing.T, directory string, files map[string]string) {
	t.Helper()
	for name, contents := range files {
		path := filepath.Join(directory, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Commits everything in repository with a fixed identity and date and no user
// or system git configuration, so each fixture commit has the same id every run.
func commitFixtureTree(t *testing.T, repository, message string) string {
	t.Helper()
	environment := append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_AUTHOR_DATE=2026-12-11T16:10:49Z",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid", "GIT_COMMITTER_DATE=2026-12-11T16:10:49Z")
	var revision []byte
	for _, arguments := range [][]string{
		{"init", "--quiet", "--initial-branch=main"},
		{"add", "--all"},
		{"commit", "--quiet", "--message", message},
		{"rev-parse", "HEAD"},
	} {
		command := exec.CommandContext(t.Context(), "git", arguments...)
		command.Dir = repository
		command.Env = environment
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(arguments, " "), err, output)
		}
		revision = output
	}
	return strings.TrimSpace(string(revision))
}
