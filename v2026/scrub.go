package server

// Process-wide log scrubbing.
//
// The lb strips client addresses from nginx's logs, but service containers run
// with `--log-driver=journald` and nothing filtered their output, so any line a
// service wrote with an address in it reached journald as written. That gap was
// defined by call sites -- an `http.Server` with no `ErrorLog`, an SNI logged at
// ERROR, a raw caller address -- and closing it by finding the call sites only
// works until the next one is added.
//
// This closes it by construction instead. The process's own stderr and stdout
// file descriptors are replaced with pipes, and everything written to them is
// scrubbed on the way out. That covers `log`, glog, the net/http default
// `ErrorLog`, anything in a dependency, and anything added later, because it
// operates on the descriptor rather than on the writer.
//
// Two things are scrubbed. Every IPv4 and IPv6 literal becomes `[scrubbed]`
// (scrub_addrs.go). Every identifier of a person or their device that has a
// recognizable shape -- an id in its canonical text form, an email -- becomes
// its keyed hash, "h:" and 12 hex digits (connect log_id_scrub.go), so no line
// carries an unhashed identifier (owner 2026-12-08: "Make no logs true - logs
// should not include unhashed ids."). The key is the deployment's, from vault
// log.yml (LoadLogScrubSettings), and its period key rotates weekly; `bringyourctl
// log id-hash` gives operations the token of an identifier they already know,
// to find its lines. A process without a key drops identifiers for a marker
// such as "[id]" and says so once at start; it never logs one raw.
//
// The address scrubber (scrub_addrs.go) is the lb's, carried here as a copy:
// the root `warp` package is the lb's process runtime, which a service must
// not depend on. The lb's address corpus runs against the copy so a change
// on either side has to be made on both.

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/connect/v2026"
)

// The vault resource that holds the deployment's log id key:
//
//	# base64 of at least MinIdHashKeyLength random bytes
//	id_hash_key: ...
//	# optional, a Go duration; one week when absent
//	id_hash_rotation: 168h
const LogVaultResourceName = "log.yml"

type LogScrubSettings struct {
	// Identifiers are hashed under these. The key is the deployment's
	// (LoadLogScrubSettings); without one, every identifier is dropped for a
	// marker instead of hashed.
	IdHash *connect.LogIdHashSettings
	// Bytes. A key shorter than this is no key: identifiers are dropped rather
	// than hashed under a key that could be guessed. 32 bytes is the strength of
	// the hmac's sha256.
	MinIdHashKeyLength int
	// Bytes. Bounds the data waiting for a newline. A writer that never emits
	// one must not grow this without limit, so reaching this size flushes a
	// safe prefix while retaining only a bounded possible address or
	// identifier suffix. Must exceed MaxAddressCarrySize and
	// connect.LogIdMaxTokenLength.
	MaxLineSize int
	// Bytes. Carry a possible address across a bounded partial-line flush. An
	// oversized address-shaped token is conservatively redacted rather than
	// retained without limit or split into pieces that could bypass address
	// recognition.
	MaxAddressCarrySize int
	// How many times a bounded flush moves its cut back off an identifier or
	// an address the cut would split, when each move lands in another one.
	// Ordinary text needs two moves at most; past this, the text was built to
	// chain them, and the rest of its line is dropped rather than held
	// without limit. Bounds what a flush carries to about
	// connect.LogIdMaxTokenLength + 46 bytes per move. Zero allows no move: a
	// cut that would split anything drops the rest of the line.
	MaxCutMoveCount int
	// How long a command's exit waits for the scrubber to forward what was
	// written before it: far longer than a failing command's last lines take,
	// and short enough that an exit never hangs on a destination that stopped
	// reading.
	FlushTimeout time.Duration
	// How often the scrubbing parent's child checks that its parent still
	// runs (watchScrubbingParent). A child whose parent died, as by an OOM
	// kill, ends its process group within this time; a check is one getppid,
	// and a second is soon enough for an orphan that can no longer log.
	// Non-positive turns the check off.
	ParentCheckInterval time.Duration
}

func DefaultLogScrubSettings() *LogScrubSettings {
	return &LogScrubSettings{
		IdHash:              connect.DefaultLogIdHashSettings(),
		MinIdHashKeyLength:  32,
		MaxLineSize:         64 * 1024,
		MaxAddressCarrySize: 256,
		MaxCutMoveCount:     16,
		FlushTimeout:        5 * time.Second,
		ParentCheckInterval: time.Second,
	}
}

// The default settings with the deployment's log id key and rotation, from
// vault log.yml (LogVaultResourceName). An error says why there is no key:
// the resource is missing, unreadable or malformed, or the key is too short.
// The settings returned with an error have no key, so identifiers are dropped
// rather than logged. The key is never logged.
func LoadLogScrubSettings() (*LogScrubSettings, error) {
	resource, err := Vault.SimpleResource(LogVaultResourceName)
	if err != nil {
		return DefaultLogScrubSettings(), err
	}
	var logConfig struct {
		IdHashKey      string `yaml:"id_hash_key"`
		IdHashRotation string `yaml:"id_hash_rotation"`
	}
	if err := resource.UnmarshalYamlE(&logConfig); err != nil {
		return DefaultLogScrubSettings(), err
	}
	settings := DefaultLogScrubSettings()
	if logConfig.IdHashRotation != "" {
		rotation, err := time.ParseDuration(logConfig.IdHashRotation)
		if err != nil {
			return DefaultLogScrubSettings(), fmt.Errorf("%s id_hash_rotation: %w", LogVaultResourceName, err)
		}
		settings.IdHash.RotationPeriod = rotation
	}
	if logConfig.IdHashKey == "" {
		return DefaultLogScrubSettings(), fmt.Errorf("%s has no id_hash_key", LogVaultResourceName)
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(logConfig.IdHashKey))
	if err != nil {
		return DefaultLogScrubSettings(), fmt.Errorf("%s id_hash_key is not base64", LogVaultResourceName)
	}
	if len(key) < settings.MinIdHashKeyLength {
		return DefaultLogScrubSettings(), fmt.Errorf("%s id_hash_key has %d bytes, fewer than %d", LogVaultResourceName, len(key), settings.MinIdHashKeyLength)
	}
	settings.IdHash.Key = key
	return settings, nil
}

// The id hasher of this process's logs, once ScrubProcessLogs installs one.
var processLogIdHasher atomic.Pointer[connect.LogIdHasher]

// The hasher made from the vault's log key, derived again when the vault's
// log.yml changes or an override is pushed (ResourceValueCache).
var vaultLogIdHasherCache ResourceValueCache[ResourceVersion, *connect.LogIdHasher]

// The hasher this process's logs are scrubbed with, for text that leaves the
// process another way (ScrubLogText), for text the process keeps for a device
// (an uploaded log), and for a caller that masks an identifier itself, such
// as an email it logs. Before ScrubProcessLogs, or in a process that does not
// scrub its descriptors, one made from the deployment's key as the vault holds
// it now (LoadLogScrubSettings), so its tokens are the ones the services' logs
// carry. Safe for concurrent use.
func ProcessLogIdHasher() *connect.LogIdHasher {
	if hasher := processLogIdHasher.Load(); hasher != nil {
		return hasher
	}
	return vaultLogIdHasherCache.Get(Vault.resourceVersion(LogVaultResourceName), nil, func() (*connect.LogIdHasher, bool) {
		settings, _ := LoadLogScrubSettings()
		return connect.NewLogIdHasher(settings.IdHash), true
	})
}

// Applies the descriptor scrubber to text that leaves the process another way,
// such as a monitor alert posted to Slack: identifiers hashed as this
// process's logs hash them, and addresses scrubbed.
func ScrubLogText(text string) string {
	return string(ScrubLogLine(ProcessLogIdHasher(), []byte(text), time.Now()))
}

// ScrubLogText for a line in hand, with hasher at now: for text this process
// keeps on behalf of a device, such as an uploaded log (controller
// log_file_controller.go), which takes ProcessLogIdHasher once for all its
// lines. The result can share line's storage.
//
// Identifiers are hashed again where an address was scrubbed: an identifier
// glued to an address, as in `<uuid>192.0.2.1`, is not one while the address
// follows it, and stands apart once the address is gone.
func ScrubLogLine(hasher *connect.LogIdHasher, line []byte, now time.Time) []byte {
	hashed := hasher.Scrub(line, now)
	scrubbed := scrubAddrs(hashed)
	if !bytes.Equal(scrubbed, hashed) {
		scrubbed = hasher.Scrub(scrubbed, now)
	}
	return scrubbed
}

// ScrubProcessLogs redirects this process's stderr and stdout through the
// address and identifier scrubber, with the deployment's key
// (LoadLogScrubSettings), in the process: the scrubber forwards from a
// goroutine. A command's main calls ScrubCommandLogs as its first statement,
// before anything has had a chance to log, which makes its process the
// scrubbing parent of a child that runs the main (scrub_supervisor.go), and
// scrubs in the process this way only where the child cannot be started.
// Without a key, identifiers are dropped and the scrubbed stderr says so once.
//
// Returns a restore function, which forwards everything written so far and
// puts the original descriptors back; a main restores only as it ends
// (CommandLogs), so its last lines are not lost. An error leaves the
// process's descriptors untouched, and the process must not start: its main
// refuses (RefuseToStartUnscrubbed), so no line is ever written unscrubbed
// (owner, 2026-12-08: "Refuse to start").
func ScrubProcessLogs() (func(), error) {
	settings, keyErr := LoadLogScrubSettings()
	return scrubProcessLogsWithKeyError(settings, keyErr, syscall.Stderr, syscall.Stdout)
}

// scrubProcessDescriptors scrubs each of fds, in order, and installs the
// scrubber's hasher as the process's. A failure puts back every descriptor
// already scrubbed. The restore function puts them back in reverse order.
func scrubProcessDescriptors(settings *LogScrubSettings, fds ...int) (func(), error) {
	scrubber := newLogScrubber(settings)
	restores := make([]func(), 0, len(fds))
	restoreAll := func() {
		for i := len(restores) - 1; 0 <= i; i -= 1 {
			restores[i]()
		}
	}
	for _, fd := range fds {
		restore, err := scrubber.scrubDescriptor(fd)
		if err != nil {
			restoreAll()
			return func() {}, err
		}
		restores = append(restores, restore)
	}
	previousHasher := processLogIdHasher.Swap(scrubber.idHasher)
	var once sync.Once
	return func() {
		once.Do(func() {
			restoreAll()
			processLogIdHasher.CompareAndSwap(scrubber.idHasher, previousHasher)
		})
	}, nil
}

// scrubProcessDescriptors, then the notice that there is no key when keyErr
// says why.
func scrubProcessLogsWithKeyError(settings *LogScrubSettings, keyErr error, fds ...int) (func(), error) {
	if scrubChildEnvSet {
		// constant text, with nothing to scrub, straight to stderr before the
		// scrubber takes it: a crash right after cannot leave it in the
		// scrubber's pipe
		os.Stderr.WriteString(scrubChildDistrustedNotice)
	}
	restore, err := scrubProcessDescriptors(settings, fds...)
	if err == nil && keyErr != nil {
		// through the scrubber, which has no key: nothing in the notice is
		// logged raw
		os.Stderr.WriteString(scrubKeyNotice(keyErr))
	}
	return restore, err
}

// The line a process whose logs have no key says once, keyErr saying why.
func scrubKeyNotice(keyErr error) string {
	return fmt.Sprintf("[scrub]no log id key (%s): identifiers are dropped from this process's logs, not hashed\n", keyErr)
}

// ScrubProcessLogs for a main that runs its command itself rather than
// through CommandLogs (cli/monitor). With the deployment's log key it makes
// the process the scrubbing parent (scrub_supervisor.go), as ScrubCommandLogs
// does, so it returns only in the child, whose descriptors already are the
// parent's pipes and whose restore does nothing; without a key, or where the
// child cannot be started, it returns as ScrubProcessLogs.
func SuperviseProcessLogs() (func(), error) {
	if scrubbedByParent {
		watchScrubbingParent()
		return func() {}, nil
	}
	settings, keyErr := LoadLogScrubSettings()
	// only with the deployment's log key (scrubSupervisesWithKeyError)
	if scrubCommandSupervises && scrubSupervisesWithKeyError(keyErr) && scrubMaySupervise() {
		superviseScrubbedChild(settings, keyErr, syscall.Stderr, syscall.Stdout)
	}
	return scrubProcessLogsWithKeyError(settings, keyErr, syscall.Stderr, syscall.Stdout)
}

// CommandLogs is a command's scrubbed stdout and stderr (ScrubProcessLogs) and
// the ways out of the process that keep what it wrote. The scrubber forwards
// from a pipe on a goroutine, so a line written just before the process ends
// can still be in the pipe when it ends: a main that wrote its failure and
// called os.Exit at once lost the line, and exited 1 with no message. Every
// way a scrubbing main ends goes through Flush first: Exit in place of
// os.Exit, a deferred Flush for a return or a panic in main, and DocoptHelp
// for the exits docopt makes itself on --help, --version and a usage error.
//
// A panic in main is reported by the deferred Flush itself, through the
// scrubber, before it restores the descriptors: the runtime would report it
// only after deferred calls run, on the restored descriptors, where nothing
// hashes the identifiers its message can name.
//
// In the scrubbing parent's child (scrub_supervisor.go), the descriptors are
// the parent's pipes, which the parent forwards in full after the child ends,
// so Flush and Exit only end the process; a panic in main is reported as
// above.
type CommandLogs struct {
	restore      func()
	flushTimeout time.Duration
}

// ScrubCommandLogs is ScrubProcessLogs for a command's main. Call it as the
// first statement, before anything can log, and defer Flush. With the
// deployment's log key it makes the process the scrubbing parent of a child
// that runs the main (scrub_supervisor.go), so it returns only in the child;
// without a key, or where the child cannot be started, it returns having
// scrubbed in the process. When the scrubber cannot
// be installed the process refuses to start: it says why on stderr and exits
// with ScrubSetupFailureExitCode, so the deploy's health check fails at once
// and nothing is logged unscrubbed.
func ScrubCommandLogs() *CommandLogs {
	return scrubCommandDescriptors(syscall.Stderr, syscall.Stdout)
}

// ScrubCommandStderr is ScrubCommandLogs for a command whose stdout is a data
// channel, such as the result a supervisor reads from it: only stderr goes
// through the scrubber, and stdout carries exactly what the command writes.
// Everything the command logs must go to stderr.
func ScrubCommandStderr() *CommandLogs {
	return scrubCommandDescriptors(syscall.Stderr)
}

// Whether a main whose log key loaded with keyErr becomes the scrubbing
// parent: only when the deployment's key loaded. Without one, identifiers are
// dropped for markers in the main's own process, as before the scrubbing
// parent, and the main stays the process its caller started: a container's
// first process (docker's State.Pid), which a monitor older than the
// scrubbing parent joins with the main's own start
// (monitor provider_connections_native.go). So services can roll out before
// their key and that monitor's censuses still match; once the key is in the
// vault, the next start makes the scrubbing parent (owner, 2026-12-10).
func scrubSupervisesWithKeyError(keyErr error) bool {
	return keyErr == nil
}

func scrubCommandDescriptors(fds ...int) *CommandLogs {
	if scrubbedByParent {
		watchScrubbingParent()
		return &CommandLogs{
			restore:      func() {},
			flushTimeout: DefaultLogScrubSettings().FlushTimeout,
		}
	}
	settings, keyErr := LoadLogScrubSettings()
	// only with the deployment's log key (scrubSupervisesWithKeyError)
	if scrubCommandSupervises && scrubSupervisesWithKeyError(keyErr) && scrubMaySupervise() {
		superviseScrubbedChild(settings, keyErr, fds...)
	}
	restore, err := scrubProcessLogsWithKeyError(settings, keyErr, fds...)
	if err != nil {
		RefuseToStartUnscrubbed(os.Stderr, err)
		os.Exit(ScrubSetupFailureExitCode)
	}
	return &CommandLogs{
		restore:      restore,
		flushTimeout: settings.FlushTimeout,
	}
}

// The exit status of a process that refuses to start because its logs could
// not be scrubbed.
const ScrubSetupFailureExitCode = 1

// RefuseToStartUnscrubbed says on stderr, which the failed setup left as it
// was, why the process will not start. setupErr names only a descriptor and a
// system error (scrubDescriptor), so the line holds nothing to scrub. The
// caller then exits with ScrubSetupFailureExitCode without running anything
// that could log.
func RefuseToStartUnscrubbed(stderr io.Writer, setupErr error) {
	fmt.Fprintf(stderr, "[scrub]cannot scrub this process's logs (%s): refusing to start, so that nothing is logged unscrubbed\n", setupErr)
}

// Flush forwards everything written to stdout and stderr so far and puts the
// original descriptors back, so whatever is written afterwards goes to them
// directly. It waits at most the settings' FlushTimeout, and is safe to call
// more than once.
//
// Deferred in main, it also ends a panic in main: it writes the panic's report
// (the value and the stack, as the runtime would) through the scrubber, then
// flushes and exits with the runtime's panic status, 2.
func (self *CommandLogs) Flush() {
	if r := recover(); r != nil {
		fmt.Fprintf(os.Stderr, "panic: %v\n\n%s", r, debug.Stack())
		self.flush()
		os.Exit(2)
	}
	self.flush()
}

func (self *CommandLogs) flush() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		self.restore()
	}()
	select {
	case <-done:
	case <-time.After(self.flushTimeout):
	}
}

// Exit flushes and ends the process with code, in place of os.Exit.
func (self *CommandLogs) Exit(code int) {
	self.flush()
	os.Exit(code)
}

// DocoptHelp is docopt's PrintHelpAndExit with the logs flushed before the
// process exits: the usage on stderr and exit 1 for a usage error, and the
// help or version on stdout and exit 0 when asked for. It is the HelpHandler
// of a scrubbing main's docopt.Parser.
func (self *CommandLogs) DocoptHelp(err error, usage string) {
	if err != nil {
		fmt.Fprintln(os.Stderr, usage)
		self.Exit(1)
	}
	fmt.Println(usage)
	self.Exit(0)
}

// The scrubbing of a process's descriptors: its settings, and the hasher its
// identifiers go through. Safe for concurrent use; each descriptor has its own
// forwarding goroutine.
type logScrubber struct {
	settings *LogScrubSettings
	idHasher *connect.LogIdHasher
}

func newLogScrubber(settings *LogScrubSettings) *logScrubber {
	return &logScrubber{
		settings: settings,
		idHasher: connect.NewLogIdHasher(settings.IdHash),
	}
}

// scrubDescriptor points fd at a pipe this process owns and starts a reader
// that scrubs and forwards to fd's original destination.
func (self *logScrubber) scrubDescriptor(fd int) (func(), error) {
	// The original destination has to be kept open under a different number:
	// once fd is re-pointed at the pipe, it is the only remaining handle on
	// where the logs actually go.
	// Duplicate atomically with close-on-exec: only this process may keep the
	// original destination; exec children still use the scrubbed stdout/stderr.
	original, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return func() {}, fmt.Errorf("dup fd %d: %w", fd, err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		syscall.Close(original)
		return func() {}, fmt.Errorf("pipe for fd %d: %w", fd, err)
	}
	if err := dup2(int(writer.Fd()), fd); err != nil {
		reader.Close()
		writer.Close()
		syscall.Close(original)
		return func() {}, fmt.Errorf("redirect fd %d: %w", fd, err)
	}

	// `os.Stderr`/`os.Stdout` wrap fd 2/1, which now refer to the pipe, so
	// every Go-level writer follows without being reassigned. `writer` is kept
	// open deliberately: closing it would leave fd as the only handle and make
	// the restore path harder to reason about.
	out := os.NewFile(uintptr(original), "scrub-original")
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A destination failure ends the consumer. Release its read end too:
		// retaining an unread pipe would block every subsequent writer forever.
		// Closing it makes failure observable to writers as EPIPE (or the
		// process's normal SIGPIPE behavior for stdout/stderr). Never silently
		// discard output or fall back to an unscrubbed destination.
		defer reader.Close()
		self.forward(reader, out)
	}()

	return func() {
		// put the original back first, so anything logging during teardown
		// still lands somewhere
		dup2(original, fd)
		writer.Close()
		<-done
		reader.Close()
		out.Close()
	}, nil
}

// forward reads whole lines, scrubs them, and forwards them. Every line is
// scrubbed the same way, a crash's included: a Go traceback's frames print
// pointers, offsets and registers as 0x hex, which the address scrubber leaves
// whole (TestScrubLoopKeepsARealStacksFrames), so no line can switch
// scrubbing off.
//
// It must never log. It is the only reader of the pipe, and the pipe's kernel
// buffer is finite, so a blocked or panicking reader blocks every writer in the
// process -- which is every goroutine that logs. Everything here is bounded and
// allocation-light for that reason, and a write failure ends the loop rather
// than retrying into a stall.
func (self *logScrubber) forward(reader io.Reader, out io.Writer) {
	maxLineSize := self.settings.MaxLineSize
	maxAddressCarrySize := self.settings.MaxAddressCarrySize
	buffered := []byte{}
	chunk := make([]byte, 16*1024)
	discardAddressContinuation := false
	discardClosingBracket := false
	// the rest of the line is dropped, up to its newline
	discardLine := false
	write := func(line []byte) bool {
		n, err := out.Write(line)
		return err == nil && n == len(line)
	}

	flush := func(line []byte) bool {
		return write(ScrubLogLine(self.idHasher, line, time.Now()))
	}

	// keeps buffered[carryStart:] for the next read
	keep := func(carryStart int) {
		copy(buffered, buffered[carryStart:])
		buffered = buffered[:len(buffered)-carryStart]
	}

	// Moves cut back until it splits neither an identifier nor an address, so
	// that text[:cut] and text[cut:] scrub as the whole text would. A cut in
	// an address run, between a run and its brackets, at a run's start after
	// its '[', or in a byte list moves to the run's start and before its '[',
	// however far back that is (addrSafeCut): where an address starts in a
	// run depends on the bytes before it. A cut in an identifier moves to the
	// identifier's start (connect.LogIdSafeCut). Either move can land in the
	// other, so the moves repeat, at most MaxCutMoveCount times. False when
	// the cut is still unsafe after them.
	safeCut := func(text []byte, cut int) (int, bool) {
		for moves := 0; ; moves += 1 {
			next := addrSafeCut(text, cut)
			next = connect.LogIdSafeCut(text, next)
			if next == cut {
				return cut, true
			}
			if self.settings.MaxCutMoveCount <= moves {
				return next, false
			}
			cut = next
		}
	}

	for {
		n, err := reader.Read(chunk)
		if 0 < n {
			incoming := chunk[:n]
			if discardLine {
				end := bytes.IndexByte(incoming, '\n')
				if end < 0 {
					incoming = incoming[:0]
				} else {
					incoming = incoming[end:]
					discardLine = false
				}
			}
			if discardAddressContinuation {
				end := 0
				for end < len(incoming) && isAddrByte(incoming[end]) {
					end++
				}
				incoming = incoming[end:]
				if 0 < len(incoming) {
					if discardClosingBracket && incoming[0] == ']' {
						incoming = incoming[1:]
					}
					discardAddressContinuation = false
					discardClosingBracket = false
				}
			}
			buffered = append(buffered, incoming...)
			for {
				end := bytes.IndexByte(buffered, '\n')
				if end < 0 {
					break
				}
				if !flush(buffered[:end+1]) {
					return
				}
				buffered = buffered[end+1:]
			}
			// Flush only a safe prefix: a trailing address or identifier may
			// continue in the next read, and the cut never splits an address
			// or identifier the buffer already holds.
			if maxLineSize <= len(buffered) {
				// Keep the address's opening bracket too, so bracketed IPv6
				// retains the same redaction and port behavior as a complete
				// line.
				tokenStart := len(buffered)
				for 0 < tokenStart && isAddrByte(buffered[tokenStart-1]) {
					tokenStart--
				}
				carryStart := tokenStart
				if 0 < carryStart && buffered[carryStart-1] == '[' {
					carryStart--
				}
				oversized := maxAddressCarrySize < len(buffered)-tokenStart
				cut := min(carryStart, connect.LogIdCarryStart(buffered))
				if oversized {
					cut = carryStart
				}
				cut, safe := safeCut(buffered, cut)
				switch {
				case !safe || (!oversized && cut == 0):
					// No cut short of the moves' bound splits nothing, as
					// only text built to chain identifiers and addresses
					// together does. Holding it would grow without limit
					// and cutting it could leak, so the rest of the line
					// is dropped.
					if !write([]byte(scrubbedRestOfLine)) {
						return
					}
					discardLine = true
					discardAddressContinuation = false
					discardClosingBracket = false
					buffered = buffered[:0]
				case oversized:
					// the oversized token is redacted whole, with any
					// identifier or address that runs into it
					if !flush(buffered[:cut]) {
						return
					}
					if !write([]byte(scrubbedAddr)) {
						return
					}
					discardAddressContinuation = true
					discardClosingBracket = carryStart < tokenStart
					buffered = buffered[:0]
				default:
					if !flush(buffered[:cut]) {
						return
					}
					keep(cut)
				}
			}
		}
		if err != nil {
			if 0 < len(buffered) {
				flush(buffered)
			}
			return
		}
	}
}

// dupFd and closeFd keep the raw descriptor calls in one place so the
// platform-specific dup2 above is the only build-tagged piece.
func dupFd(fd int) (int, error) {
	return syscall.Dup(fd)
}

func closeFd(fd int) error {
	return syscall.Close(fd)
}
