// A source lock must not pin a sibling older than the head the nightly builder
// already released with this server lineage. The builder builds every
// sibling's main head, not the lock, and versions each repository with a
// commit tagged v<release>. On 2026-12-18 the lock still pinned connect, sdk,
// warp and sn commits older than the running nightly's, so a hotfix that took
// its siblings from the lock would have rolled the nightly's sn back.
package sourcegraph

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A builder release tag, v<date>-<build number>. The version, the tag without
// its v, is the subject of the builder's version commits.
var builderReleaseTag = regexp.MustCompile(`^v([0-9]{4}\.[0-9]{2}\.[0-9]{2}-([0-9]+))$`)

// The builder builds gVisor's go branch head with no version commit or tag, so
// no repository here records which gVisor a release built.
var untaggedReleaseSiblings = []string{"gvisor"}

// Whether ancestor is descendant or one of its ancestors in repository.
func isAncestor(ctx context.Context, repository, ancestor, descendant string) (bool, error) {
	command := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", ancestor, descendant)
	command.Dir = repository
	command.Env = offlineGitEnvironment()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	err := command.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	default:
		return false, fmt.Errorf("git merge-base --is-ancestor %s %s in %s: %w: %s", ancestor, descendant, repository, err, bytes.TrimSpace(stderr.Bytes()))
	}
}

// The commit a release built from in repository: the commit its tag names,
// less the builder's version commits along first parents.
func releasedHead(ctx context.Context, repository, tag, version string) (string, error) {
	commit, err := offlineGit(ctx, repository, "rev-parse", "--verify", "--quiet", "refs/tags/"+tag+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%s does not hold the builder's tag %s; fetch its tags there, as this check never fetches", repository, tag)
	}
	for {
		line, err := offlineGit(ctx, repository, "log", "-1", "--format=%P%x00%s", commit)
		if err != nil {
			return "", err
		}
		parents, subject, _ := strings.Cut(line, "\x00")
		if subject != version {
			return commit, nil
		}
		parent, _, _ := strings.Cut(parents, " ")
		if parent == "" {
			return "", fmt.Errorf("%s: %s's version commit %s has no parent", repository, tag, commit)
		}
		commit = parent
	}
}

// The newest builder release built from server's HEAD or one of its ancestors.
func newestReleaseOfLineage(ctx context.Context, server string) (tag, version string, err error) {
	listing, err := offlineGit(ctx, server, "for-each-ref", "--format=%(refname:strip=2)", "refs/tags/v*")
	if err != nil {
		return "", "", err
	}
	type release struct {
		tag, version string
		build        uint64
	}
	var releases []release
	for _, tag := range strings.Fields(listing) {
		match := builderReleaseTag.FindStringSubmatch(tag)
		if match == nil {
			continue
		}
		build, err := strconv.ParseUint(match[2], 10, 64)
		if err != nil {
			continue
		}
		releases = append(releases, release{tag: tag, version: match[1], build: build})
	}
	slices.SortFunc(releases, func(a, b release) int {
		return cmp.Or(cmp.Compare(b.build, a.build), strings.Compare(b.tag, a.tag))
	})
	for _, candidate := range releases {
		head, err := releasedHead(ctx, server, candidate.tag, candidate.version)
		if err != nil {
			return "", "", err
		}
		lineage, err := isAncestor(ctx, server, head, "HEAD")
		if err != nil {
			return "", "", err
		}
		if lineage {
			return candidate.tag, candidate.version, nil
		}
	}
	return "", "", fmt.Errorf("%s holds no builder release of its HEAD's lineage; fetch its tags there, as this check never fetches", server)
}

// Refuses a lock that pins any tagged sibling older than the head the newest
// release of server's lineage built.
func lockBehindRelease(ctx context.Context, server string, lock sourceLock) error {
	tag, version, err := newestReleaseOfLineage(ctx, server)
	if err != nil {
		return err
	}
	var failures []error
	for _, checkout := range lock.Siblings {
		if slices.Contains(untaggedReleaseSiblings, checkout.Path) {
			continue
		}
		repository := filepath.Join(server, "..", checkout.Path)
		released, err := releasedHead(ctx, repository, tag, version)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		current, err := isAncestor(ctx, repository, released, checkout.Ref)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !current {
			failures = append(failures, fmt.Errorf("the source lock pins %s %.10s, which lacks %.10s, the %s head the nightly %s built; bump local/source-graph/lock.yml to it or later", checkout.Path, checkout.Ref, released, checkout.Path, tag))
		}
	}
	return errors.Join(failures...)
}

// The checked-in lock against the newest nightly of this server's lineage.
func TestReleaseSourceGraphLockIsNotBehindTheNightly(t *testing.T) {
	if err := lockBehindRelease(t.Context(), serverDirectory(t), readSourceLock(t)); err != nil {
		t.Fatal(err)
	}
}

// The 2026-12-18 drift in miniature: the nightly built connect past the
// lock's commit. Only a lock at or past the head the nightly built passes, and
// a newer release built off this server's lineage does not count.
func TestReleaseSourceGraphRefusesALockBehindTheNightly(t *testing.T) {
	root := t.TempDir()
	connect := filepath.Join(root, "connect")
	writeFixtureTree(t, connect, map[string]string{"go.mod": "module example.com/connect\n\ngo 1.24\n"})
	older := commitFixtureTree(t, connect, "The commit the lock pins")
	writeFixtureTree(t, connect, map[string]string{"protocol/transfer.go": "package protocol\n"})
	released := commitFixtureTree(t, connect, "The head the nightly built")
	versionFixtureRelease(t, connect, released, "2026.12.17-1000", 1)
	writeFixtureTree(t, connect, map[string]string{"README.md": "connect\n"})
	later := commitFixtureTree(t, connect, "A later change")
	versionFixtureRelease(t, connect, later, "2026.12.18-2000", 1)

	server := filepath.Join(root, "server")
	writeFixtureTree(t, server, map[string]string{"go.mod": "module example.com/server\n"})
	built := commitFixtureTree(t, server, "The server the nightly built")
	// two stacked version commits, the tag on the second
	versionFixtureRelease(t, server, built, "2026.12.17-1000", 2)
	fixtureGit(t, server, "checkout", "--quiet", "-b", "side")
	writeFixtureTree(t, server, map[string]string{"side.go": "package main\n"})
	side := commitFixtureTree(t, server, "A side branch a newer nightly built")
	versionFixtureRelease(t, server, side, "2026.12.18-2000", 1)
	fixtureGit(t, server, "checkout", "--quiet", "main")
	writeFixtureTree(t, server, map[string]string{"main.go": "package main\n"})
	commitFixtureTree(t, server, "A server change after the nightly")

	lockAt := func(siblings ...string) sourceLock {
		t.Helper()
		raw := "go: 1.24\nsiblings:\n"
		for i := 0; i < len(siblings); i += 2 {
			raw += fmt.Sprintf("  - repository: urnetwork/%s\n    path: %s\n    ref: %s\n", siblings[i], siblings[i], siblings[i+1])
		}
		var lock sourceLock
		if err := yaml.Unmarshal([]byte(raw), &lock); err != nil {
			t.Fatal(err)
		}
		return lock
	}

	err := lockBehindRelease(t.Context(), server, lockAt("connect", older))
	if err == nil {
		t.Fatal("a lock behind the connect head the nightly built passed")
	}
	for _, want := range []string{"connect " + older[:10], "lacks " + released[:10], "v2026.12.17-1000", "bump local/source-graph/lock.yml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q:\n%v", want, err)
		}
	}
	// the newer release on the side branch is not this lineage's
	for _, revision := range []string{released, later} {
		if err := lockBehindRelease(t.Context(), server, lockAt("connect", revision)); err != nil {
			t.Errorf("a lock that pins connect at %.10s: %v", revision, err)
		}
	}

	// a sibling that does not hold the release's tag
	untagged := filepath.Join(root, "sdk")
	writeFixtureTree(t, untagged, map[string]string{"go.mod": "module example.com/sdk\n"})
	sdk := commitFixtureTree(t, untagged, "An sdk without the nightly's tag")
	if err := lockBehindRelease(t.Context(), server, lockAt("connect", released, "sdk", sdk)); err == nil || !strings.Contains(err.Error(), "does not hold the builder's tag v2026.12.17-1000") {
		t.Errorf("a sibling without the nightly's tag: %v", err)
	}
	// gVisor carries no builder tags
	gvisor := filepath.Join(root, "gvisor")
	writeFixtureTree(t, gvisor, map[string]string{"go.mod": "module gvisor.dev/gvisor\n"})
	gvisorHead := commitFixtureTree(t, gvisor, "gVisor's go branch")
	if err := lockBehindRelease(t.Context(), server, lockAt("connect", released, "gvisor", gvisorHead)); err != nil {
		t.Errorf("a lock with the untagged gVisor: %v", err)
	}
}

// Runs git in repository with commitFixtureTree's fixed identity and date.
func fixtureGit(t *testing.T, repository string, arguments ...string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), "git", arguments...)
	command.Dir = repository
	command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid", "GIT_AUTHOR_DATE=2026-12-18T19:00:00Z",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid", "GIT_COMMITTER_DATE=2026-12-18T19:00:00Z")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(arguments, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// The builder's release of head: count version commits on it, off the
// current branch, the last tagged v<version>.
func versionFixtureRelease(t *testing.T, repository, head, version string, count int) {
	t.Helper()
	branch := fixtureGit(t, repository, "rev-parse", "--abbrev-ref", "HEAD")
	fixtureGit(t, repository, "checkout", "--quiet", "--detach", head)
	for i := range count {
		writeFixtureTree(t, repository, map[string]string{"VERSION": fmt.Sprintf("%s %d\n", version, i)})
		fixtureGit(t, repository, "add", "--all")
		fixtureGit(t, repository, "commit", "--quiet", "--message", version)
	}
	fixtureGit(t, repository, "tag", "v"+version)
	fixtureGit(t, repository, "checkout", "--quiet", branch)
}
