package main

// shared helpers. Per the design, only performance stats go to stdout; all
// simulation logs go to stderr via logf.

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/urnetwork/server/v2026"
)

var logLock sync.Mutex
var logEvaluationId atomic.Pointer[string]

func setLogEvaluationId(evaluationId string) {
	if evaluationId == "" {
		logEvaluationId.Store(nil)
		return
	}
	value := evaluationId
	logEvaluationId.Store(&value)
}

func logf(format string, args ...any) {
	logLock.Lock()
	defer logLock.Unlock()
	prefix := "[sim-latency]"
	if evaluationId := logEvaluationId.Load(); evaluationId != nil {
		prefix = fmt.Sprintf("[sim-latency eval=%s]", *evaluationId)
	}
	fmt.Fprintf(os.Stderr, prefix+" "+format+"\n", args...)
}

func fatalf(format string, args ...any) {
	logf(format, args...)
	exitCommand(1)
}

// The command's scrubbed stderr, set by main before anything logs. Nil in
// tests, which do not run main.
var commandLogs *server.CommandLogs

// Ends the process with code after forwarding what the scrubber still holds:
// os.Exit at once would lose the last lines written, a failure's report
// among them (server.CommandLogs.Exit).
func exitCommand(code int) {
	if commandLogs != nil {
		commandLogs.Exit(code)
	}
	os.Exit(code)
}

// signalContext returns a context cancelled on SIGINT/SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		cancel()
	}()
	return ctx, cancel
}

func absPath(path string) (string, error) {
	return filepath.Abs(path)
}
