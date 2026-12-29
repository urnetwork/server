//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Witnesses that the newly admitted native exporter can read the already
// verified signed seed before testing the full, one-shot stock export.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The RPC code alone denotes any application failure. The ordinary CLI gives
// the exact code and message together and exits 1. The message ends with why no
// generation is held: a device just let in has opened none, or none has been
// delivered to it yet.
const userStore5ExportKeyPending = "ur evs: daemon rpc -32002: gkm unavailable: no generation of the repo is held: gkm key missing: no generation of the repo is opened"

const userStore5ExportDeliveryPending = "ur evs: daemon rpc -32002: gkm unavailable: no generation of the repo is held: gkm key missing: no delivery of generation 3 reached this device yet"

var userStore5ExportPending = regexp.MustCompile(`^ur evs: daemon rpc -32002: gkm unavailable: no generation of the repo is held: gkm key missing: ` +
	`(no generation of the repo is opened|no delivery of generation [1-9][0-9]* reached this device yet)$`)

// The shell-facing process exit, including an exec.ExitError wrapped by run.
type userStore5ExportCliExit interface {
	error
	ExitCode() int
}

// Opens a named read of the existing seed, not a substitute for the export.
// Reuse the caller's wait budget. An empty or wrong signed answer is a failure,
// as is every error other than the precisely observed key-availability result.
func waitUserStore5NativeSeed(
	ctx context.Context,
	wait func(context.Context, func() error) error,
	run func(context.Context, ...string) (string, error),
	repoId, refName, seedPath, signerId string,
	refVersion uint64,
) (int, error) {
	pendingCount := 0
	var terminalErr error
	if err := wait(ctx, func() error {
		if cause := context.Cause(ctx); cause != nil {
			terminalErr = cause
			return nil
		}
		output, err := run(ctx, "evs", "log", repoId, "--ref="+refName, seedPath)
		if err != nil {
			var exit userStore5ExportCliExit
			if errors.As(err, &exit) && exit.ExitCode() == 1 && userStore5ExportPending.MatchString(strings.TrimSpace(output)) {
				pendingCount++
				return err
			}
			terminalErr = err
			return nil
		}
		want := fmt.Sprintf("version 1 at ref version %d by sidecar %s, ", refVersion, signerId)
		value, matches := strings.CutPrefix(strings.TrimSpace(output), want)
		if at, kept := strings.CutSuffix(value, ", kept"); matches && kept {
			// The signed row reports its timestamp but the server's response
			// arrival time is not the timestamp signed by the device.
			if _, err := time.Parse("2006-01-02 15:04:05Z", at); err == nil {
				return nil
			}
		}
		terminalErr = fmt.Errorf("the native %s history for %s did not keep the exact signed seed (%s): %q",
			refName, seedPath, strings.TrimSuffix(want, ", "), output)
		return nil
	}); err != nil {
		return pendingCount, err
	}
	return pendingCount, terminalErr
}

// A deterministic CLI result without a shell or native daemon.
type userStore5TestCliExit struct{ code int }

func (self userStore5TestCliExit) Error() string { return fmt.Sprintf("exit status %d", self.code) }

func (self userStore5TestCliExit) ExitCode() int { return self.code }

// A missing key followed by the exact verified history row advances on the
// same repo, ref and path. The waiter receives the original context.
func TestStore5NativeSeedWaitsForOnlyTheObservedKeyAvailability(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{}{}, "existing case context")
	var calls int
	wait := func(gotCtx context.Context, check func() error) error {
		t.Helper()
		if gotCtx != ctx {
			t.Fatal("readiness changed the caller's context")
		}
		for range 2 {
			if err := check(); err == nil {
				t.Fatal("the missing generation did not request another read")
			}
		}
		return check()
	}
	run := func(gotCtx context.Context, args ...string) (string, error) {
		t.Helper()
		if gotCtx != ctx || !slices.Equal(args, []string{"evs", "log", "synthetic-repo", "--ref=main", "start.txt"}) {
			t.Fatalf("readiness used another context or command: %v", args)
		}
		calls++
		if calls <= 2 {
			return []string{userStore5ExportDeliveryPending, userStore5ExportKeyPending}[calls-1] + "\n", fmt.Errorf("CLI: %w", userStore5TestCliExit{1})
		}
		return "version 1 at ref version 1 by sidecar synthetic-signer, 2026-01-02 03:04:05Z, kept\n", nil
	}
	if pendingCount, err := waitUserStore5NativeSeed(ctx, wait, run, "synthetic-repo", "main", "start.txt", "synthetic-signer", 1); err != nil || calls != 3 || pendingCount != 2 {
		t.Fatalf("expected the signed seed after three reads, two of them with a pending key: %v (%d, %d)", err, calls, pendingCount)
	}
}

// Wrong code, status or message ends this readiness check without a second
// read. Suffixes can carry transport failures and are not the observed result.
func TestStore5NativeSeedRefusesOtherAvailabilityAndProcessErrors(t *testing.T) {
	for _, option := range []struct {
		output string
		status int
	}{
		{userStore5ExportKeyPending + ": another failure", 1},
		{"ur evs: daemon rpc -32002: gkm unavailable: no generation of the repo is held: gkm unavailable: the connection was reset", 1},
		{"ur evs: daemon rpc -32002: authorization denied", 1},
		{strings.Replace(userStore5ExportKeyPending, "-32002", "-32001", 1), 1},
		{userStore5ExportKeyPending, 2},
	} {
		original := userStore5TestCliExit{option.status}
		wait := func(_ context.Context, check func() error) error {
			t.Helper()
			if err := check(); err != nil {
				t.Fatalf("permanent failure was retried: %v", err)
			}
			return nil
		}
		run := func(_ context.Context, _ ...string) (string, error) { return option.output, original }
		if pendingCount, got := waitUserStore5NativeSeed(context.Background(), wait, run, "repo", "main", "start.txt", "signer", 1); !errors.Is(got, original) || pendingCount != 0 {
			t.Fatalf("permanent CLI error changed: got %v (%d pending), want %v", got, pendingCount, original)
		}
	}
}

// A command exit of zero cannot establish possession without the exact seed
// signer, path/ref versions, and kept state in the signed history row.
func TestStore5NativeSeedRefusesAnEmptyOrMismatchedSignedHistory(t *testing.T) {
	const row = "version 1 at ref version 1 by sidecar synthetic-signer, 2026-01-02 03:04:05Z, kept"
	for _, output := range []string{"", strings.Replace(row, "version 1 at", "version 2 at", 1),
		strings.Replace(row, "ref version 1", "ref version 2", 1), strings.Replace(row, "synthetic-signer", "wrong-signer", 1),
		strings.Replace(row, "kept", "removed", 1), row + ", ignored: prefix rule", row + "\n" + row,
		strings.Replace(row, "2026-01-02", "not-a-date", 1)} {
		run := func(_ context.Context, _ ...string) (string, error) { return output, nil }
		wait := func(_ context.Context, check func() error) error {
			if err := check(); err != nil {
				t.Fatalf("unexpected retry for a wrong signed row: %v", err)
			}
			return nil
		}
		if pendingCount, err := waitUserStore5NativeSeed(context.Background(), wait, run, "repo", "main", "start.txt", "synthetic-signer", 1); err == nil || pendingCount != 0 {
			t.Fatalf("accepted a wrong history row: %q", output)
		}
	}
}

// Cancellation before a read cannot start a command.
func TestStore5NativeSeedRespectsCancelledCaseContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wait := func(_ context.Context, check func() error) error { return check() }
	run := func(_ context.Context, _ ...string) (string, error) {
		t.Fatal("started the CLI after the case context ended")
		return "", nil
	}
	if pendingCount, err := waitUserStore5NativeSeed(ctx, wait, run, "repo", "main", "start.txt", "signer", 1); !errors.Is(err, context.Canceled) || pendingCount != 0 {
		t.Fatalf("expected case cancellation, got %v", err)
	}
}
