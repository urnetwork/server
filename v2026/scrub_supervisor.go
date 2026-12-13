package server

// The scrubbing parent: a main's process scrubs the logs of a child that runs
// the main, from outside the child, so that what the runtime writes as the
// child crashes is scrubbed and kept.
//
// The descriptor scrubber (scrub.go) forwards a process's stdout and stderr
// from a goroutine of the same process. A panic that no deferred call
// recovers, as in any goroutine but main's, and a fatal error stop every
// goroutine before the runtime writes its report (runtime startpanic_m), the
// scrubber's reader among them, so the report stayed in the pipe as the
// process ended and the log had no line of the crash. Nothing in the process
// can run after that. A crash file read at the next start would be lost with
// the container, and a monitor process started beside the service would be
// killed with the container's PID namespace the moment the service, its first
// process, ended: warpctl starts a service's container with no init and no
// restart policy.
//
// So a main's first call (ScrubCommandLogs, ScrubCommandStderr,
// SuperviseProcessLogs) makes its process the scrubbing parent, when the
// deployment's log key loaded (scrub.go scrubSupervisesWithKeyError); without
// one, the main scrubs in its own process with markers. It starts the
// image it runs again (scrubChildExecutable), with the same arguments and
// environment and scrubChildEnv set, as the child that runs the main, in a
// process group of the child's own. It reads the child's stdout and stderr,
// or only stderr for ScrubCommandStderr, from pipes, and scrubs them with the
// descriptor scrubber's own loop (logScrubber.forward) into its own
// descriptors. When the child ends, it forwards what is left in the pipes,
// waiting at most the settings' FlushTimeout for a process the child started
// that keeps them open, and exits with the child's exit code, or 128 and the
// number of the signal that ended the child. A crash's report goes to a pipe
// whose reader runs on. The parent runs nothing of the main past its first
// call and writes nothing of its own but the notice that there is no key,
// through the scrubber. What packages log as they initialize, before any
// scrubber, the parent and the child each write.
//
// The child takes scrubChildEnv out of its environment as this package
// initializes, so a process it starts scrubs its own logs again, and its first
// call returns at once: its descriptors already are the parent's pipes, which
// keep what it wrote however it ends. A process believes scrubChildEnv only
// when it names the process's parent and the pipe that is its stderr
// (scrubChildMarker). One that started with the variable and does not believe
// it looks at its parent (scrubMaySupervise). A parent that runs another
// image, as an init or a shell does, means the value was set by hand or copied
// from a child's environment (which keeps it after the child takes it out, and
// names pid 1 under an init): the process becomes the scrubbing parent as any
// main does. A parent that runs this image is a scrubbing parent whose check
// failed: the process scrubs in the process and says so
// (scrubChildDistrustedNotice), so the image is re-executed once at most,
// whatever the check finds. Off linux, with no /proc to look at the parent
// by, such a process always scrubs in the process. Where the child cannot be
// started, the call scrubs in the process as before (ScrubProcessLogs), and
// the process refuses to start where that fails too.
//
// A main's signals arrive at the parent. docker's stop and kill, and an init
// such as tini, signal the first process alone; a shell's job control and a
// supervisor's kill(-pgid) (competition_preparation_adapter.go,
// competition_controller.go) signal the parent's process group, which the
// child is not in. The parent forwards each signal a main can be sent to the
// child's group, so the main gets it once however it was sent. ^Z stops the
// parent's group: the parent stops the child's group, then itself, and
// forwards the SIGCONT that resumes it (fg, bg). Only a signal to a whole
// control group reaches the child as well: systemd's stop, with
// KillMode=control-group (systemd's default, and the monitor's), sends SIGTERM
// to every process of the unit, so there the main gets it twice. Every main
// keeps SIGTERM caught until its shutdown has finished, so the copy changes
// nothing. When the parent dies first, as by an OOM kill or a supervisor's
// SIGKILL to its group, the child ends its own group, the main and what it
// started (watchScrubbingParent): nothing would scrub what they write. In a
// group of its own, a main that read its terminal would stop (SIGTTIN); every
// main that reads stdin reads it from a pipe.
//
// As a container's first process, the parent is the parent of every process
// orphaned there, as the helpers of a process group a main killed: it reaps
// each as it ends, so that none stays a zombie, and keeps the main's status
// apart for its own exit code.

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The environment variable that tells a process it is the scrubbing parent's
// child, holding scrubChildMarker.
const scrubChildEnv = "URNETWORK_LOG_SCRUB_CHILD"

// Whether this process started with scrubChildEnv set, and whether it is the
// scrubbing parent's child: the variable names this process's parent and the
// pipe that is its stderr. Taken from the environment as the package
// initializes.
var scrubChildEnvSet, scrubbedByParent = func() (bool, bool) {
	value, ok := os.LookupEnv(scrubChildEnv)
	if !ok {
		return false, false
	}
	// a process the child starts scrubs its own logs again
	os.Unsetenv(scrubChildEnv)
	marker := scrubChildMarker(os.Getppid(), syscall.Stderr)
	return true, marker != "" && value == marker
}()

// What a process that started with scrubChildEnv set, does not believe it and
// scrubs in the process says once, before its scrubber starts.
const scrubChildDistrustedNotice = "[scrub]" + scrubChildEnv + " does not name this process's parent and stderr: its logs are scrubbed in the process, where a crashing goroutine's stack can be lost\n"

// The value of scrubChildEnv for a child of the process parentPid whose
// descriptor fd is the pipe the parent reads: the pid, then the pipe's device
// and inode. Empty when fd is not a pipe.
func scrubChildMarker(parentPid int, fd int) string {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || uint32(stat.Mode)&unix.S_IFMT != unix.S_IFIFO {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d", parentPid, uint64(stat.Dev), uint64(stat.Ino))
}

// Whether this process may become the scrubbing parent. Not when it started
// with scrubChildEnv set and its parent runs this image, a scrubbing parent
// whose check failed, nor when it cannot tell (off linux): it scrubs in the
// process. A process whose parent runs another image, as an init does, had
// the value copied to it and becomes the scrubbing parent as any main does;
// its own child has this image for a parent, so the image is re-executed once
// at most.
func scrubMaySupervise() bool {
	if !scrubChildEnvSet {
		return true
	}
	runsThisImage, known := scrubParentRunsThisImage()
	return known && !runsThisImage
}

// The environment variable that opts a test binary's process in to the
// scrubbing parent (scrubCommandSupervises).
const scrubSuperviseTestEnv = "URNETWORK_SCRUB_SUPERVISE_TEST"

// Whether a main's first call makes its process the scrubbing parent: in every
// built program, and in a test binary only where its test opts in
// (scrubSuperviseTestEnv). Tests scrub in their own process, and run mains in
// children that call main themselves, as they did before.
var scrubCommandSupervises = !testing.Testing() || os.Getenv(scrubSuperviseTestEnv) != ""

// The arguments this process started with, which the child gets: a test that
// stands for a main rewrites os.Args and calls main, rewriting them only for
// itself.
var scrubProcessArgs = slices.Clone(os.Args)

// Ends this process's group, the main and every process it started there,
// once the scrubbing parent has died, as by an OOM kill or a supervisor's
// SIGKILL to the parent's group: nothing would scrub what they write. The
// parent's child starts it, once, from its first call.
var watchScrubbingParent = sync.OnceFunc(func() {
	checkInterval := DefaultLogScrubSettings().ParentCheckInterval
	if checkInterval <= 0 {
		return
	}
	parentPid := os.Getppid()
	go func() {
		for os.Getppid() == parentPid {
			<-time.After(checkInterval)
		}
		syscall.Kill(0, syscall.SIGKILL)
	}()
})

// Makes this process the scrubbing parent of a child that runs the main, with
// the child's descriptors fds, stderr among them, on pipes this process
// scrubs, and ends the process with the child's exit code. Returns only when
// the child cannot be started, with nothing changed.
func superviseScrubbedChild(settings *LogScrubSettings, keyErr error, fds ...int) {
	executable, err := scrubChildExecutable()
	if err != nil || len(scrubProcessArgs) == 0 {
		return
	}
	scrubber := newLogScrubber(settings)
	// for a descriptor of the child, the pipe it writes and where the
	// scrubbed lines go
	type scrubbedPipe struct {
		reader *os.File
		writer *os.File
		out    *os.File
	}
	fdPipes := map[int]*scrubbedPipe{}
	closePipes := func() {
		for _, pipe := range fdPipes {
			pipe.reader.Close()
			pipe.writer.Close()
			pipe.out.Close()
		}
	}
	for _, fd := range fds {
		// the destination under another number, as scrubDescriptor keeps it,
		// so a destination that fails is an error to the scrubber rather than
		// the SIGPIPE a write to 1 or 2 raises
		original, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			closePipes()
			return
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			syscall.Close(original)
			closePipes()
			return
		}
		fdPipes[fd] = &scrubbedPipe{
			reader: reader,
			writer: writer,
			out:    os.NewFile(uintptr(original), "scrub-original"),
		}
	}
	// the child knows its parent by its stderr
	stderrPipe, ok := fdPipes[syscall.Stderr]
	if !ok {
		closePipes()
		return
	}
	marker := scrubChildMarker(os.Getpid(), int(stderrPipe.writer.Fd()))
	if marker == "" {
		closePipes()
		return
	}
	if keyErr != nil {
		// through the scrubber, as scrubProcessLogsWithKeyError says it, and
		// before any line of the child: the pipe holds it until the scrubber
		// reads
		stderrPipe.writer.WriteString(scrubKeyNotice(keyErr))
	}

	child := exec.Command(executable, scrubProcessArgs[1:]...)
	child.Args[0] = scrubProcessArgs[0]
	child.Env = append(os.Environ(), scrubChildEnv+"="+marker)
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	if pipe, ok := fdPipes[syscall.Stdout]; ok {
		child.Stdout = pipe.writer
	}
	child.Stderr = stderrPipe.writer
	// a group of the child's own, which only this process signals whole
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// the signals a main can be sent, caught from before the child starts so
	// that none meant for the main is lost; the rest keep their default
	// action here. One ignored as this process started, as SIGHUP under
	// nohup, stays ignored, and so in the child.
	signals := make(chan os.Signal, 64)
	for _, caught := range []syscall.Signal{
		syscall.SIGHUP,
		syscall.SIGINT,
		syscall.SIGQUIT,
		syscall.SIGABRT,
		syscall.SIGUSR1,
		syscall.SIGUSR2,
		syscall.SIGALRM,
		syscall.SIGTERM,
		syscall.SIGCONT,
		syscall.SIGTSTP,
		syscall.SIGWINCH,
	} {
		if !signal.Ignored(caught) {
			signal.Notify(signals, caught)
		}
	}
	if err := child.Start(); err != nil {
		signal.Stop(signals)
		closePipes()
		return
	}
	for _, pipe := range fdPipes {
		// the child's copy is then the only writer, so each pipe ends when the
		// child and whatever it started have ended
		pipe.writer.Close()
	}
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		var forwarding sync.WaitGroup
		for _, pipe := range fdPipes {
			forwarding.Add(1)
			go func() {
				defer forwarding.Done()
				defer pipe.reader.Close()
				scrubber.forward(pipe.reader, pipe.out)
			}()
		}
		forwarding.Wait()
	}()

	// the child's group while the child runs: once the child has been waited
	// for, its pid can name another process's group
	var childLock sync.Mutex
	childRunning := true
	go func() {
		for received := range signals {
			sent := received.(syscall.Signal)
			childLock.Lock()
			if childRunning {
				syscall.Kill(-child.Process.Pid, sent)
			}
			childLock.Unlock()
			if sent == syscall.SIGTSTP {
				// the job stops: the child's group above, then this process,
				// which the shell waits on
				syscall.Kill(os.Getpid(), syscall.SIGSTOP)
			}
		}
	}()

	// every process that ends under this one: the main, whose status goes to
	// mainEnded, and, as a container's first process, each orphan, which
	// would otherwise stay a zombie
	mainEnded := make(chan syscall.WaitStatus, 1)
	go func() {
		defer close(mainEnded)
		for {
			var status syscall.WaitStatus
			ended, err := syscall.Wait4(-1, &status, 0, nil)
			if err == syscall.EINTR {
				continue
			}
			if err != nil {
				// no child left
				return
			}
			if ended == child.Process.Pid {
				mainEnded <- status
			}
		}
	}()
	status, ok := <-mainEnded
	childLock.Lock()
	childRunning = false
	childLock.Unlock()
	select {
	case <-forwarded:
	case <-time.After(settings.FlushTimeout):
	}
	exitCode := 1
	switch {
	case !ok:
	case status.Exited():
		exitCode = status.ExitStatus()
	case status.Signaled():
		exitCode = 128 + int(status.Signal())
	}
	os.Exit(exitCode)
}
