//go:build linux

// An expired bridge record is authority only under root custody: uid and gid
// 0, mode 0400, one link, and root-owned ancestors up to / that no group or
// other may write. An unprivileged test cannot create such a file, so a test
// that reads one runs again in a child of the same test binary, in a private
// user and mount namespace. There the caller's uid and gid map to 0, / is a
// namespace-owned tmpfs with the host's top-level directories bound below it,
// and each record lives in a fresh protected directory, so every production
// custody check still runs on real I/O. A run that is already root, such as
// the full-package QA, supplies its own protected TMPDIR and runs in process.
package controller

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Set only in a namespace child, to the one test it runs.
const competitionExpiredBridgeCustodyTestEnv = "URNETWORK_TEST_EXPIRED_BRIDGE_CUSTODY_TEST"

// An empty directory of the parent's, where the child mounts its new root.
const competitionExpiredBridgeCustodyMountEnv = "URNETWORK_TEST_EXPIRED_BRIDGE_CUSTODY_MOUNT"

// The protected record directory below the child's namespace-owned root.
const competitionExpiredBridgeCustodyDirectory = "/expired-bridge-custody"

// The child builds its namespace-owned root once and enters it. Mounts are
// private to the namespace and vanish with it; nothing reaches the host.
var competitionExpiredBridgeEnterCustody = sync.OnceValue(func() error {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		return errors.New("the namespace child is not root")
	}
	root := os.Getenv(competitionExpiredBridgeCustodyMountEnv)
	if !filepath.IsAbs(root) {
		return errors.New("the namespace child has no root mount point")
	}
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make the namespace mounts private: %w", err)
	}
	if err := syscall.Mount("expired-bridge-custody", root, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV, "mode=0755,size=16777216"); err != nil {
		return fmt.Errorf("mount the namespace root: %w", err)
	}
	entries, err := os.ReadDir("/")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		source, target := filepath.Join("/", entry.Name()), filepath.Join(root, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(source)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		} else if entry.IsDir() {
			if err := os.Mkdir(target, 0o755); err != nil {
				return err
			}
			// Recursive, so the host's locked submounts stay covered.
			if err := syscall.Mount(source, target, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
				return fmt.Errorf("bind %s into the namespace root: %w", source, err)
			}
		}
	}
	if err := os.Mkdir(filepath.Join(root, competitionExpiredBridgeCustodyDirectory), 0o700); err != nil {
		return err
	}
	directory, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := syscall.Chroot(root); err != nil {
		return fmt.Errorf("enter the namespace root: %w", err)
	}
	return os.Chdir(directory)
})

// Reports whether this test ran in a namespace child, whose result is now this
// test's own; the caller then returns. Otherwise the test runs in process: in
// the child under root custody, or in a run that is already root.
func competitionExpiredBridgeRootCustody(t *testing.T) bool {
	t.Helper()
	if name := os.Getenv(competitionExpiredBridgeCustodyTestEnv); name != "" {
		if name != t.Name() {
			t.Fatal("namespace child reached another test", name)
		}
		if err := competitionExpiredBridgeEnterCustody(); err != nil {
			t.Fatal("namespace child could not enter root custody", err)
		}
		return false
	}
	if os.Geteuid() == 0 {
		return false
	}
	arguments := []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.count=1", "-test.v", fmt.Sprintf("-test.short=%t", testing.Short())}
	if deadline, ok := t.Deadline(); ok {
		arguments = append(arguments, "-test.timeout="+time.Until(deadline).String())
	}
	command := exec.CommandContext(t.Context(), os.Args[0], arguments...)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, competitionExpiredBridgeCustodyTestEnv+"=") && !strings.HasPrefix(entry, competitionExpiredBridgeCustodyMountEnv+"=") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, competitionExpiredBridgeCustodyTestEnv+"="+t.Name(), competitionExpiredBridgeCustodyMountEnv+"="+t.TempDir())
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Geteuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getegid(), Size: 1}},
		Pdeathsig:   syscall.SIGKILL,
	}
	output, err := command.CombinedOutput()
	// Prefixed, so no relayed line reads as this binary's own test result.
	relayed := "namespace child: " + strings.ReplaceAll(strings.TrimRight(string(output), "\n"), "\n", "\nnamespace child: ")
	result := func(status string) bool {
		for _, line := range strings.Split(string(output), "\n") {
			if strings.HasPrefix(line, "--- "+status+": "+t.Name()+" (") {
				return true
			}
		}
		return false
	}
	var exit *exec.ExitError
	switch {
	case err != nil && !errors.As(err, &exit):
		t.Fatalf("expired bridge root custody needs root or a user namespace child, which could not start: %v\n%s", err, relayed)
	case err != nil:
		t.Fatalf("namespace child failed: %v\n%s", err, relayed)
	case result("SKIP"):
		t.Skipf("namespace child skipped\n%s", relayed)
	case !result("PASS"):
		t.Fatalf("namespace child did not run the test\n%s", relayed)
	}
	t.Log("ran in a user namespace child as root, with root custody of its records")
	return true
}

// A fresh directory for one record: protected below the namespace root in a
// child, and otherwise the test's own temporary directory.
func competitionExpiredBridgeRecordDir(tb testing.TB) string {
	tb.Helper()
	if os.Getenv(competitionExpiredBridgeCustodyTestEnv) == "" {
		return tb.TempDir()
	}
	directory, err := os.MkdirTemp(competitionExpiredBridgeCustodyDirectory, "record-")
	if err != nil {
		tb.Fatal(err)
	}
	return directory
}
