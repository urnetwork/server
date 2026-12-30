// The timer census connect serves on request (timer_census.go): the connect
// library's and quic-go's sites are in it, its hooks go with it, and Run
// serves it on the loopback without one running before or after.
package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	clientconnect "github.com/urnetwork/connect/v2026"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof/loopbackpproftest"
	"github.com/urnetwork/server/v2026/router"
)

// The report's lines of one site.
func timerCensusReportLines(text string, site server.TimerCensusSite) []string {
	lines := []string{}
	for _, line := range strings.Split(text, "\n") {
		if fields := strings.Fields(line); 0 < len(fields) && fields[0] == site.String() {
			lines = append(lines, line)
		}
	}
	return lines
}

// Makes changes at one site of each library: a reset and a stop of quic-go's
// HTTP/3 idle timer, and two waits of a connect write that has no route.
func changeTestLibraryTimers(t *testing.T) {
	t.Helper()
	quic.TimerCensusReset(quic.TimerCensusSiteHTTP3IdleTimer, 47*time.Second)
	quic.TimerCensusStop(quic.TimerCensusSiteHTTP3IdleTimer)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	selector := clientconnect.NewMultiRouteSelector(ctx, "synthetic-census", clientconnect.NewNoopLogger(), clientconnect.DestinationId(clientconnect.NewId()), false)
	defer selector.Close()
	message := clientconnect.MessagePoolGet(31)
	defer clientconnect.MessagePoolReturn(message)
	// the first wait creates the timer, and the second resets it
	for range 2 {
		if err := selector.Write(ctx, message, 7*time.Millisecond); err == nil {
			t.Fatal("a write with no route went out")
		}
	}
}

// A report counts the libraries' sites through their hooks, which its finish
// removes. The next report starts from nothing, and a census of the server's
// sites alone finds no hook left.
func TestTimerCensusReportCountsLibrarySitesUntilItsFinish(t *testing.T) {
	settings := &server.TimerCensusSettings{ReportSamplePeriod: 1}
	finish, err := startTimerCensusReport(settings)
	if err != nil {
		t.Fatal(err)
	}
	changeTestLibraryTimers(t)
	text := finish()
	if lines := timerCensusReportLines(text, server.TimerCensusSiteHttp3IdleTimer); len(lines) != 2 || strings.Fields(lines[0])[1] != "47s" || strings.Fields(lines[1])[1] != "stop" {
		t.Errorf("the idle timer's reset and stop are reported as %q", lines)
	}
	if lines := timerCensusReportLines(text, server.TimerCensusSiteClientRouteWriteTimer); len(lines) == 0 {
		t.Errorf("the connect library's route waits are not in\n%s", text)
	}

	requireNone := func(what string, text string) {
		t.Helper()
		for _, site := range []server.TimerCensusSite{server.TimerCensusSiteHttp3IdleTimer, server.TimerCensusSiteClientRouteWriteTimer} {
			if lines := timerCensusReportLines(text, site); 0 < len(lines) {
				t.Errorf("%s has %q", what, lines)
			}
		}
	}
	changeTestLibraryTimers(t)
	finish, err = startTimerCensusReport(settings)
	if err != nil {
		t.Fatal(err)
	}
	requireNone("a report of changes made before it", finish())

	finishServerReport, err := server.StartTimerCensusReport(1)
	if err != nil {
		t.Fatal(err)
	}
	changeTestLibraryTimers(t)
	requireNone("a census without the libraries, after a report,", finishServerReport().String())
}

// A report refused beside the settings' census leaves that census's hooks.
func TestTimerCensusReportRefusedLeavesTheRunningCensus(t *testing.T) {
	stop, err := startTimerCensus(&server.TimerCensusSettings{SamplePeriod: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, err := startTimerCensusReport(&server.TimerCensusSettings{ReportSamplePeriod: 1}); !errors.Is(err, server.ErrTimerCensusRunning) {
		t.Fatalf("a report beside a running census gave %v", err)
	}
	before := timerCensusCounts(server.TimerCensusSiteHttp3IdleTimer)
	quic.TimerCensusReset(quic.TimerCensusSiteHTTP3IdleTimer, 47*time.Second)
	requireTimerCensusCounts(t, "a reset after the refusal", server.TimerCensusSiteHttp3IdleTimer, before, map[string]float64{"ge_10s": 1})
}

// connect's start serves the census on its loopback port. None runs before
// the request or after its answer, which names a timer moved meanwhile.
func TestRunServesATimerCensusOnRequest(t *testing.T) {
	setTestFrontRunEnv(t)
	t.Setenv(loopbackpprof.Connect.EnvName(), "")
	err := runWithDependencies(
		t.Context(),
		RunOptions{Port: 8081, WarpStatus: &router.WarpStatusState{}, PrivateHeapProfileTarget: "disabled", LoopbackPprof: true},
		func(context.Context) error {
			return fmt.Errorf("the test's readiness failure")
		},
		func(context.Context) func() {
			t.Error("a start that is not ready published a metrics cohort")
			return func() {}
		},
		func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
			if server.Testing_TimerCensusCounts() != nil {
				t.Error("a timer census runs before a request")
			}
			port := loopbackpproftest.Port(t, loopbackpprof.Connect, prometheus.DefaultGatherer)
			type answer struct {
				status int
				text   string
				err    error
			}
			answers := make(chan answer, 1)
			go func() {
				client := &http.Client{
					Transport: &http.Transport{DisableKeepAlives: true},
					// a hang guard for a census of one second
					Timeout: 60 * time.Second,
				}
				response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/debug/timercensus?seconds=1", port))
				if err != nil {
					answers <- answer{err: err}
					return
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				answers <- answer{status: response.StatusCode, text: string(body), err: err}
			}()
			for {
				select {
				case answer := <-answers:
					if answer.err != nil || answer.status != http.StatusOK {
						t.Errorf("the census answered %d (%v): %s", answer.status, answer.err, answer.text)
					} else if lines := timerCensusReportLines(answer.text, server.TimerCensusSiteH3PingTimer); len(lines) != 1 || strings.Fields(lines[0])[1] != "100ms" {
						t.Errorf("the timer moved during the census is reported as %q in\n%s", lines, answer.text)
					}
					if server.Testing_TimerCensusCounts() != nil {
						t.Error("a timer census runs after its answer")
					}
					return nil
				default:
					// no connection in this test moves the h3 heartbeat
					server.CountTimerReset(server.TimerCensusSiteH3PingTimer, 100*time.Millisecond)
					runtime.Gosched()
				}
			}
		},
	)
	if err != nil {
		t.Fatal(err)
	}
}
