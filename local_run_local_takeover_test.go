package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// run-local.sh -f takes the local environment over: a lock whose owner record
// is missing, malformed or names a process that is gone is reclaimed at once,
// and a running launcher, the lock's owner or one whose lock files were
// removed under it, is stopped with TERM so its own cleanup runs, then
// replaced. Without -f a held lock still refuses, and the refusal names -f.
// A running launcher refreshes its lock files so the macOS temp cleaner
// (files untouched for three days) never removes them under it, which is how
// the 2026-12-21 06:00Z failure began.
//
// Every test runs the launcher's real lifecycle section or state helpers
// against temporary paths. The process table is limited to the fixture's own
// processes, and kill refuses any pid outside the fixture, so a launcher that
// runs on the host is never seen or signalled.

const takeoverTestOwnerNonce = "0123456789abcdef0123456789abcdef"

// Runs the launcher's lifecycle section (lock acquisition, the -f takeover
// and cleanup) and prints the owner it acquired before cleanup releases it.
// Nothing that invokes sudo, changes host networking or starts Docker runs.
func runLocalLifecycleTakeover(t *testing.T, lockDir string, force bool, timeoutSeconds int, fixturePids ...int) ([]byte, error) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("local", "run-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	lifecycleStart := bytes.Index(content, []byte("# --- lifecycle / cleanup"))
	lifecycleEnd := bytes.Index(content, []byte("# --- run ---"))
	if lifecycleStart < 0 || lifecycleEnd <= lifecycleStart {
		t.Fatal("local launcher lifecycle boundaries are missing")
	}
	script := `set -euo pipefail
source "$1"
RUN_LOCK_DIR="$2"
RECLAIM_STALE_HOSTS="$3"
RUN_LOCK_TAKEOVER_SECONDS="$4"
fixture_pids=" $5 "
RUN_OWNER_NONCE=` + takeoverTestOwnerNonce + `
KEEP_UP=0
EPHEMERAL_RANGE_CHANGED=0
CONNTRACK_MAX_CHANGED=0
NETDEV_BACKLOG_CHANGED=0
SYN_BACKLOG_CHANGED=0
SOMAXCONN_CHANGED=0
log() { printf '%s\n' "$*"; }
local_state_log() { log "$*"; }
die() { printf '%s\n' "$*" >&2; exit 1; }
# the scan sees the fixture's processes only, as ps renders them
local_run_process_table() {
  local pid
  for pid in $fixture_pids; do
    LC_ALL=C command ps -ww -o pid= -o ppid= -o stat= -o command= -p "$pid" 2>/dev/null || true
  done
}
# signals reach the fixture's processes and their children only
kill() {
  local target
  local parent
  for target in "$@"; do :; done
  target="${target#-}"
  if [[ "$1" != -0 ]]; then
    parent="$(command ps -o ppid= -p "$target" 2>/dev/null | tr -d '[:space:]')" || parent=""
    if [[ "$fixture_pids" != *" $target "* && ( -z "$parent" || "$fixture_pids" != *" $parent "* ) ]]; then
      printf 'refused a signal to pid %s outside the fixture\n' "$target" >&2
      return 1
    fi
  fi
  builtin kill "$@"
}
` + string(content[lifecycleStart:lifecycleEnd]) + `
printf 'acquired %s\n' "$(cat "$RUN_LOCK_DIR/owner")"
`
	forceValue := "0"
	if force {
		forceValue = "1"
	}
	pidValues := []string{}
	for _, pid := range fixturePids {
		pidValues = append(pidValues, strconv.Itoa(pid))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSeconds+30)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", script, "local-takeover-test",
		filepath.Join("local", "run-local-state.sh"), lockDir, forceValue,
		strconv.Itoa(timeoutSeconds), strings.Join(pidValues, " "))
	cmd.Env = testCommandEnvironment(map[string]string{"TMPDIR": t.TempDir()}, "BASH_ENV", "ENV")
	return cmd.CombinedOutput()
}

// The launcher under test acquires with this owner, its own pid aside.
func assertTakeoverAcquired(t *testing.T, output []byte, err error, lockDir string) {
	t.Helper()
	if err != nil {
		t.Fatalf("takeover failed: %v\n%s", err, output)
	}
	acquired := false
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, "acquired v2:") && strings.HasSuffix(line, ":"+takeoverTestOwnerNonce) {
			acquired = true
		}
	}
	if !acquired {
		t.Fatalf("takeover did not acquire the lock with its own owner:\n%s", output)
	}
	// cleanup released the lock it took over as any lock it acquired
	if _, err := os.Stat(lockDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("taken-over lock was not released by cleanup: %v\n%s", err, output)
	}
}

type takeoverFakeLauncher struct {
	cmd        *exec.Cmd
	recordPath string
	token      string
	waited     bool
	waitErr    error
}

// Starts a stand-in launcher named run-local.sh that carries an owner nonce,
// acquires the lock and publishes readiness through the real helpers, and on
// TERM runs a cleanup that withdraws readiness and releases the lock, as the
// launcher's does. In the foreground it runs a sleep, as the launcher runs
// `compose logs -f`: bash runs its TERM trap only once that child exits.
func startTakeoverFakeLauncher(t *testing.T, lockDir string, groupLeader bool, ignoreTerm bool) *takeoverFakeLauncher {
	t.Helper()
	fakeDir := t.TempDir()
	scriptPath := filepath.Join(fakeDir, "run-local.sh")
	if err := os.WriteFile(scriptPath, []byte(`set -euo pipefail
nonce="${1#--urnetwork-local-owner-nonce=}"
source "$FAKE_STATE_HELPER"
token="v2:$$:$nonce"
cleanup() {
  trap '' HUP INT TERM
  trap - EXIT
  local_run_attestation_remove "$FAKE_LOCK_DIR" "$token" 2>/dev/null || printf 'withdraw refused\n' >> "$FAKE_RECORD"
  printf 'restored hosts, stopped containers\n' >> "$FAKE_RECORD"
  local_run_lock_release "$FAKE_LOCK_DIR" "$token" 2>/dev/null || printf 'release refused\n' >> "$FAKE_RECORD"
  printf 'exited\n' >> "$FAKE_RECORD"
}
trap cleanup EXIT
trap 'exit 143' TERM
if [[ "$FAKE_IGNORE_TERM" == 1 ]]; then
  trap '' TERM
fi
local_run_lock_acquire "$FAKE_LOCK_DIR" "$token"
local_run_attestation_publish "$FAKE_LOCK_DIR" "$token" "$FAKE_HOST_IP" "$FAKE_POSTGRES_HOST" 5432 "$FAKE_REDIS_HOST" 6379
printf '%s\n' "$token"
while :; do
  sleep 600
done
`), 0o600); err != nil {
		t.Fatal(err)
	}
	helperPath, err := filepath.Abs(filepath.Join("local", "run-local-state.sh"))
	if err != nil {
		t.Fatal(err)
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		t.Fatal(err)
	}
	ignoreTermValue := "0"
	if ignoreTerm {
		ignoreTermValue = "1"
	}
	fake := &takeoverFakeLauncher{recordPath: filepath.Join(fakeDir, "record")}
	fake.cmd = exec.Command("bash", scriptPath, "--urnetwork-local-owner-nonce="+hex.EncodeToString(nonceBytes))
	fake.cmd.Env = testCommandEnvironment(map[string]string{
		"FAKE_STATE_HELPER":  helperPath,
		"FAKE_LOCK_DIR":      lockDir,
		"FAKE_RECORD":        fake.recordPath,
		"FAKE_IGNORE_TERM":   ignoreTermValue,
		"FAKE_HOST_IP":       localDedicatedAddress,
		"FAKE_POSTGRES_HOST": localPostgresHost,
		"FAKE_REDIS_HOST":    localRedisHost,
		"TMPDIR":             fakeDir,
	}, "BASH_ENV", "ENV")
	if groupLeader {
		fake.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	output, err := fake.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	fake.cmd.Stderr = &stderr
	if err := fake.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if fake.waited {
			return
		}
		pid := fake.cmd.Process.Pid
		_ = exec.Command("pkill", "-KILL", "-P", strconv.Itoa(pid)).Run()
		if groupLeader {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		_ = fake.cmd.Process.Kill()
		fake.wait()
	})
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "v2:"+strconv.Itoa(fake.cmd.Process.Pid)+":") {
		t.Fatalf("fake launcher barrier = %q, %v; stderr=%s", line, err, stderr.String())
	}
	fake.token = strings.TrimSuffix(line, "\n")
	return fake
}

func (self *takeoverFakeLauncher) wait() error {
	if !self.waited {
		self.waitErr = self.cmd.Wait()
		self.waited = true
	}
	return self.waitErr
}

func (self *takeoverFakeLauncher) record(t *testing.T) string {
	t.Helper()
	record, err := os.ReadFile(self.recordPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(record)
}

func (self *takeoverFakeLauncher) live() bool {
	return self.cmd.Process.Signal(syscall.Signal(0)) == nil
}

// The 06:00Z state after the launcher stopped: the cleaner had removed the
// owner and ready files, so the launcher's cleanup could not release the
// directory. A malformed owner record or a stray readiness record is the same:
// no live owner. -f reclaims each at once; on main it refused, and the owner
// had to remove the directory by hand.
func TestRunLocalForceTakesOverOwnerlessLock(t *testing.T) {
	cases := []struct {
		name    string
		entries map[string]string
	}{
		{name: "empty", entries: map[string]string{}},
		{name: "readiness without owner", entries: map[string]string{"ready": "format=urnetwork-server-run-local-ready-v1\n"}},
		{name: "malformed owner", entries: map[string]string{"owner": "foreign-owner\n"}},
		{name: "two owner lines", entries: map[string]string{"owner": "v2:1:" + strings.Repeat("a", 32) + "\nsecond\n"}},
	}
	for _, c := range cases {
		lockDir := filepath.Join(t.TempDir(), "run-local.lock")
		if err := os.Mkdir(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, contents := range c.entries {
			if err := os.WriteFile(filepath.Join(lockDir, name), []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		output, err := runLocalLifecycleTakeover(t, lockDir, true, 60)
		assertTakeoverAcquired(t, output, err, lockDir)
		if !strings.Contains(string(output), "reclaiming "+lockDir) {
			t.Errorf("%s: takeover did not log the reclaim:\n%s", c.name, output)
		}
	}
}

// A lock whose owner token names a process that has exited is reclaimed at
// once. The pid may be reused by now; its nonce cannot match.
func TestRunLocalForceTakesOverDeadOwner(t *testing.T) {
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	deadToken := "v2:" + strconv.Itoa(exited.Process.Pid) + ":" + strings.Repeat("e", 32)
	if err := os.WriteFile(filepath.Join(lockDir, "owner"), []byte(deadToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	attestation := "format=urnetwork-server-run-local-ready-v1\nowner_token=" + deadToken + "\nhost_ip=" +
		localDedicatedAddress + "\npostgres_host=" + localPostgresHost + "\npostgres_port=5432\nredis_host=" +
		localRedisHost + "\nredis_port=6379\n"
	if err := os.WriteFile(filepath.Join(lockDir, "ready"), []byte(attestation), 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := runLocalLifecycleTakeover(t, lockDir, true, 60)
	assertTakeoverAcquired(t, output, err, lockDir)
	if !strings.Contains(string(output), "its owner process is gone") {
		t.Errorf("takeover did not say why the lock was stale:\n%s", output)
	}
}

// A running launcher that owns the lock is sent TERM through its process
// group, as Ctrl-C in its terminal would, so its foreground child ends and
// its own cleanup withdraws readiness and releases the lock; then -f acquires.
func TestRunLocalForceStopsLiveOwnerAndTakesOver(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	fake := startTakeoverFakeLauncher(t, lockDir, true, false)
	output, err := runLocalLifecycleTakeover(t, lockDir, true, 60, fake.cmd.Process.Pid)
	assertTakeoverAcquired(t, output, err, lockDir)
	for _, step := range []string{
		"taking over " + lockDir,
		"stopping local launcher pid " + strconv.Itoa(fake.cmd.Process.Pid) + ": TERM to its process group",
		"the local launcher exited after",
		"took over " + lockDir,
	} {
		if !strings.Contains(string(output), step) {
			t.Errorf("takeover did not log %q:\n%s", step, output)
		}
	}
	if exitError, ok := fake.wait().(*exec.ExitError); !ok || exitError.ExitCode() != 143 {
		t.Errorf("fake launcher exit = %v; want 143 from its TERM trap", fake.waitErr)
	}
	if record := fake.record(t); record != "restored hosts, stopped containers\nexited\n" {
		t.Errorf("fake launcher cleanup = %q; want a complete cleanup", record)
	}
}

// A launcher started without job control does not lead a process group, so
// -f sends TERM to it and to its direct children, among them the foreground
// child its trap waits on, and never to the group the two share.
func TestRunLocalForceStopsLiveOwnerOutsideItsOwnProcessGroup(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	fake := startTakeoverFakeLauncher(t, lockDir, false, false)
	output, err := runLocalLifecycleTakeover(t, lockDir, true, 60, fake.cmd.Process.Pid)
	assertTakeoverAcquired(t, output, err, lockDir)
	if !strings.Contains(string(output), "stopping local launcher pid "+strconv.Itoa(fake.cmd.Process.Pid)+": TERM to it and its child processes") {
		t.Errorf("takeover did not signal the launcher and its children:\n%s", output)
	}
	if exitError, ok := fake.wait().(*exec.ExitError); !ok || exitError.ExitCode() != 143 {
		t.Errorf("fake launcher exit = %v; want 143 from its TERM trap", fake.waitErr)
	}
	if record := fake.record(t); record != "restored hosts, stopped containers\nexited\n" {
		t.Errorf("fake launcher cleanup = %q; want a complete cleanup", record)
	}
}

// The 06:00Z failure itself: the launcher still runs and holds its hosts
// block, alias and containers, but its owner and ready files are gone. -f
// finds it by its nonce, stops it, and reclaims the directory its cleanup
// could no longer release.
func TestRunLocalForceStopsLauncherThatLostItsOwnerFile(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	fake := startTakeoverFakeLauncher(t, lockDir, true, false)
	for _, name := range []string{"owner", "ready"} {
		if err := os.Remove(filepath.Join(lockDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	output, err := runLocalLifecycleTakeover(t, lockDir, true, 60, fake.cmd.Process.Pid)
	assertTakeoverAcquired(t, output, err, lockDir)
	for _, step := range []string{
		"stopping local launcher pid " + strconv.Itoa(fake.cmd.Process.Pid) + ": TERM to its process group",
		"reclaiming " + lockDir + ": it has no owner record",
	} {
		if !strings.Contains(string(output), step) {
			t.Errorf("takeover did not log %q:\n%s", step, output)
		}
	}
	if exitError, ok := fake.wait().(*exec.ExitError); !ok || exitError.ExitCode() != 143 {
		t.Errorf("fake launcher exit = %v; want 143 from its TERM trap", fake.waitErr)
	}
	want := "withdraw refused\nrestored hosts, stopped containers\nrelease refused\nexited\n"
	if record := fake.record(t); record != want {
		t.Errorf("fake launcher cleanup = %q; want %q", record, want)
	}
}

// Without -f a held lock still refuses and changes nothing, and the refusal
// says to rerun with -f.
func TestRunLocalWithoutForceRefusesHeldLock(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	fake := startTakeoverFakeLauncher(t, lockDir, true, false)
	ownerlessDir := filepath.Join(t.TempDir(), "run-local.lock")
	if err := os.Mkdir(ownerlessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lockDir, ownerlessDir} {
		before := snapshotLockDir(t, dir)
		output, err := runLocalLifecycleTakeover(t, dir, false, 60, fake.cmd.Process.Pid)
		if err == nil || !strings.Contains(string(output), "rerun with -f to stop that launcher and take over") {
			t.Errorf("%s: refusal = %v; want one that names -f:\n%s", dir, err, output)
		}
		if strings.Contains(string(output), "stopping local launcher") || strings.Contains(string(output), "reclaiming") {
			t.Errorf("%s: a run without -f took over:\n%s", dir, output)
		}
		if after := snapshotLockDir(t, dir); after != before {
			t.Errorf("%s: refusal changed the lock from %q to %q", dir, before, after)
		}
	}
	if !fake.live() {
		t.Error("a run without -f stopped the live launcher")
	}
}

// A launcher that does not exit within the takeover window is never killed:
// -f stops with a message, and the lock stays the launcher's.
func TestRunLocalForceNeverKillsALauncherThatDoesNotExit(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	fake := startTakeoverFakeLauncher(t, lockDir, true, true)
	before := snapshotLockDir(t, lockDir)
	output, err := runLocalLifecycleTakeover(t, lockDir, true, 2, fake.cmd.Process.Pid)
	if err == nil || !strings.Contains(string(output), "did not exit within 2s of TERM") {
		t.Fatalf("takeover of a launcher that ignores TERM = %v; want a timeout refusal:\n%s", err, output)
	}
	if !fake.live() {
		t.Error("takeover killed a launcher that did not exit")
	}
	if after := snapshotLockDir(t, lockDir); after != before {
		t.Errorf("failed takeover changed the lock from %q to %q", before, after)
	}
}

// Anything but launcher records in a lock left behind fails closed.
func TestRunLocalForceRefusesUnexpectedLockContents(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockDir, "notes"), []byte("kept\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshotLockDir(t, lockDir)
	output, err := runLocalLifecycleTakeover(t, lockDir, true, 60)
	if err == nil || !strings.Contains(string(output), "lock contains unexpected state") {
		t.Fatalf("reclaim of a lock with unexpected contents = %v:\n%s", err, output)
	}
	if after := snapshotLockDir(t, lockDir); after != before {
		t.Errorf("refused reclaim changed the lock from %q to %q", before, after)
	}
}

func snapshotLockDir(t *testing.T, lockDir string) string {
	t.Helper()
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot strings.Builder
	for _, entry := range entries {
		contents, err := os.ReadFile(filepath.Join(lockDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&snapshot, "%s=%q;", entry.Name(), contents)
	}
	return snapshot.String()
}

// A forked subshell carries its launcher's argv, so only a process whose
// parent has a different nonce is a launcher; the caller's own nonce, zombies,
// and processes that are not run-local.sh never are.
func TestRunLocalLauncherScanFindsLaunchersByNonce(t *testing.T) {
	first := strings.Repeat("a", 32)
	second := strings.Repeat("b", 32)
	own := strings.Repeat("c", 32)
	table := strings.Join([]string{
		"4242 1 S+ /bin/bash ./run-local.sh --urnetwork-local-owner-nonce=" + first + " -f",
		"4243 4242 S+ /bin/bash ./run-local.sh --urnetwork-local-owner-nonce=" + first + " -f",
		"5000 1 S bash /srv/checkout/server/local/run-local.sh --urnetwork-local-owner-nonce=" + second,
		"5100 1 S bash ./run-local.sh --urnetwork-local-owner-nonce=" + own,
		"5200 1 Z bash ./run-local.sh --urnetwork-local-owner-nonce=" + strings.Repeat("d", 32),
		"5300 1 S server.test -test.run=X -- --urnetwork-local-owner-nonce=" + strings.Repeat("e", 32),
		"5400 1 S bash ./run-local.sh --urnetwork-local-owner-nonce=" + strings.Repeat("f", 31),
		"5500 1 S bash ../cli/api/run-local.sh",
	}, "\n")
	output, err := runLocalStateHelper(t, `source "$1"
fixture_table="$2"
local_run_process_table() { printf '%s\n' "$fixture_table"; }
local_run_launcher_processes "$3"`, table, own)
	want := "4242 " + first + "\n5000 " + second + "\n"
	if err != nil || string(output) != want {
		t.Fatalf("launcher scan = %v %q; want %q", err, output, want)
	}
}

// Freshness as the macOS temp cleaner judges it: access and modify times
// within the last day.
func lockPathFresh(t *testing.T, path string) bool {
	t.Helper()
	output, err := exec.Command("find", path, "-prune", "-atime", "-1", "-mtime", "-1").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(output)) == path
}

// The heartbeat refreshes the lock records and the hosts snapshots after
// every interval. A stub sleep stands in for the clock: each interval ages
// every file past the cleaner's three days, and the next interval records
// whether the refresh in between made them fresh again.
func TestRunLocalLockHeartbeatKeepsLockFilesFresh(t *testing.T) {
	stateDir := t.TempDir()
	lockDir := filepath.Join(stateDir, "run-local.lock")
	backupPath := filepath.Join(stateDir, "hosts-backup")
	appliedPath := filepath.Join(stateDir, "hosts-applied")
	for _, path := range []string{backupPath, appliedPath} {
		if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(stateDir, "freshness")
	counterPath := filepath.Join(stateDir, "intervals")
	output, err := runLocalStateHelper(t, `set -euo pipefail
source "$1"
lock="$2"
log_path="$5"
counter_path="$6"
token="v2:$$:`+takeoverTestOwnerNonce+`"
local_run_lock_acquire "$lock" "$token"
local_run_attestation_publish "$lock" "$token" "$7" "$8" 5432 "$9" 6379
paths=("$lock/owner" "$lock/ready" "$lock" "$3" "$4")
printf '0\n' > "$counter_path"
sleep() {
  local count
  local path
  count=$(($(cat "$counter_path") + 1))
  printf '%s\n' "$count" > "$counter_path"
  if (( count > 1 )); then
    for path in "${paths[@]}"; do
      if [[ "$(find "$path" -prune -atime -1 -mtime -1)" == "$path" ]]; then
        printf 'fresh %s\n' "$path" >> "$log_path"
      else
        printf 'stale %s\n' "$path" >> "$log_path"
      fi
    done
  fi
  touch -c -t 200001010000 "${paths[@]}"
}
# the launcher stays live for two intervals and exits during the third
kill() {
  if [[ "$1" == -0 && "$2" == "$$" ]]; then
    (( $(cat "$counter_path") < 3 ))
    return
  fi
  builtin kill "$@"
}
local_run_lock_heartbeat "$lock" "$token" 3600 "$$" "$3" "$4"
printf 'heartbeat ended after %s intervals\n' "$(cat "$counter_path")"
`, lockDir, backupPath, appliedPath, logPath, counterPath, localDedicatedAddress, localPostgresHost, localRedisHost)
	if err != nil || !strings.Contains(string(output), "heartbeat ended after 3 intervals") {
		t.Fatalf("heartbeat run: %v\n%s", err, output)
	}
	record, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	want := ""
	for round := 0; round < 2; round++ {
		for _, path := range []string{filepath.Join(lockDir, "owner"), filepath.Join(lockDir, "ready"), lockDir, backupPath, appliedPath} {
			want += "fresh " + path + "\n"
		}
	}
	if string(record) != want {
		t.Fatalf("freshness after each interval:\n%s\nwant:\n%s", record, want)
	}
}

// A refresh touches nothing unless the lock still carries the caller's token,
// and never recreates a lost record: readers keep failing closed.
func TestRunLocalLockRefreshNeverTouchesAnotherOwnersLock(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "run-local.lock")
	if err := os.Mkdir(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ownerPath := filepath.Join(lockDir, "owner")
	if err := os.WriteFile(ownerPath, []byte("other-owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, path := range []string{ownerPath, lockDir} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	output, err := runLocalStateHelper(t, `source "$1"
local_run_lock_refresh "$2" this-owner`, lockDir)
	if err == nil || !strings.Contains(string(output), "lock ownership changed") {
		t.Fatalf("refresh of another owner's lock = %v %q", err, output)
	}
	for _, path := range []string{ownerPath, lockDir} {
		if lockPathFresh(t, path) {
			t.Errorf("refresh touched %s of another owner's lock", path)
		}
	}
	if err := os.Remove(ownerPath); err != nil {
		t.Fatal(err)
	}
	output, err = runLocalStateHelper(t, `source "$1"
local_run_lock_refresh "$2" other-owner`, lockDir)
	if err == nil || !strings.Contains(string(output), "no readable owner") {
		t.Fatalf("refresh of a lock without owner = %v %q", err, output)
	}
	if _, err := os.Stat(ownerPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refresh recreated a lost owner record: %v", err)
	}
}

// The launcher starts the heartbeat once it holds the lock, with the hosts
// snapshots in the per-user temp directory, and its cleanup stops the
// heartbeat before it withdraws anything.
func TestRunLocalStartsLockHeartbeatWhileItHoldsTheLock(t *testing.T) {
	contentBytes, err := os.ReadFile(filepath.Join("local", "run-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(contentBytes)
	start := `local_run_lock_heartbeat "$RUN_LOCK_DIR" "$RUN_LOCK_OWNER" "$RUN_LOCK_HEARTBEAT_SECONDS" "$MAIN_PID" \
  "$HOSTS_BACKUP" "$HOSTS_APPLIED" &
LOCK_HEARTBEAT_PID=$!`
	startAt := strings.Index(content, start)
	heldAt := strings.Index(content, `die "another local launcher owns $RUN_LOCK_DIR`)
	runAt := strings.Index(content, "# --- run ---")
	sudoAt := strings.Index(content, `log "requesting sudo`)
	if startAt < 0 || heldAt < 0 || startAt < heldAt || startAt < runAt || startAt > sudoAt {
		t.Error("the launcher does not start the lock heartbeat once it holds the lock, before it waits on sudo")
	}
	stopAt := strings.Index(content, `kill "$LOCK_HEARTBEAT_PID"`)
	withdrawAt := strings.Index(content, `local_run_attestation_remove "$RUN_LOCK_DIR" "$RUN_LOCK_OWNER"`)
	if stopAt < 0 || withdrawAt < 0 || stopAt > withdrawAt {
		t.Error("cleanup does not stop the lock heartbeat before it withdraws readiness")
	}
	if !strings.Contains(content, "RUN_LOCK_HEARTBEAT_SECONDS=3600") {
		t.Error("the heartbeat interval is not an hour")
	}
}

// test-env.sh names the 06:00Z state: a lock directory without its owner
// file while a launcher still runs. It says so and points at -f instead of
// only refusing.
func TestTestEnvNamesALauncherThatLostItsOwnerFile(t *testing.T) {
	cases := []struct {
		table string
		want  string
	}{
		{
			table: "4242 1 S+ /bin/bash ./run-local.sh --urnetwork-local-owner-nonce=" + strings.Repeat("a", 32) + " -f\n" +
				"4243 4242 S+ /bin/bash ./run-local.sh --urnetwork-local-owner-nonce=" + strings.Repeat("a", 32) + " -f\n",
			want: "has no owner file, but local launcher pid 4242 (run-local.sh) is still running",
		},
		{
			table: "1 0 Ss /sbin/launchd\n",
			want:  "has no owner file and no local launcher is running; start ./local/run-local.sh -f",
		},
	}
	for _, c := range cases {
		lockDir, hostsPath := writeTestEnvironmentLauncherState(t, localPostgresHost, "5432", localRedisHost, "6379")
		if err := os.Remove(filepath.Join(lockDir, "owner")); err != nil {
			t.Fatal(err)
		}
		tempDir := t.TempDir()
		tablePath := filepath.Join(tempDir, "process-table")
		if err := os.WriteFile(tablePath, []byte(c.table), 0o600); err != nil {
			t.Fatal(err)
		}
		probePath := filepath.Join(tempDir, "probe")
		if err := os.WriteFile(probePath, []byte("#!/bin/sh\nprintf 'probed %s\\n' \"$1\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, "bash", "./test-env.sh")
		cmd.Env = testCommandEnvironment(map[string]string{
			"TMPDIR":                                tempDir,
			"WARP_TEST_ENV_TEST_HOSTS_FILE":         hostsPath,
			"WARP_TEST_ENV_TEST_RUN_LOCAL_LOCK_DIR": lockDir,
			"WARP_TEST_ENV_TEST_PROCESS_TABLE":      tablePath,
			"WARP_TEST_ENV_TCP_PROBE":               probePath,
			"WARP_TEST_ENV_USE_PORTABLE_RESOURCES":  "1",
			"BRINGYOUR_POSTGRES_HOSTNAME":           localPostgresHost,
			"BRINGYOUR_REDIS_HOSTNAME":              localRedisHost,
		}, "WARP_ENV", "WARP_HOME", "WARP_VAULT_HOME", "WARP_CONFIG_HOME", "BASH_ENV", "ENV")
		output, err := cmd.CombinedOutput()
		cancel()
		if err == nil || !strings.Contains(string(output), c.want) {
			t.Errorf("test-env with a lost owner file = %v; want %q:\n%s", err, c.want, output)
		}
		if strings.Contains(string(output), "probed") {
			t.Errorf("test-env probed services behind a lock without owner:\n%s", output)
		}
	}
}

// The process table is a test-only input, honored only with the other
// test-only local-state paths.
func TestTestEnvRefusesProcessTableOutsideTestOnlyPaths(t *testing.T) {
	cmd := exec.Command("bash", "./test-env.sh")
	cmd.Env = testCommandEnvironment(map[string]string{
		"TMPDIR":                           t.TempDir(),
		"WARP_TEST_ENV_TEST_PROCESS_TABLE": filepath.Join(t.TempDir(), "process-table"),
	}, "WARP_ENV", "WARP_HOME", "WARP_VAULT_HOME", "WARP_CONFIG_HOME", "BASH_ENV", "ENV")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "WARP_TEST_ENV_TEST_PROCESS_TABLE requires the test-only local-state paths") {
		t.Fatalf("test-env with only a process table = %v:\n%s", err, output)
	}
}
