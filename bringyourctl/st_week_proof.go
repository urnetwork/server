package main

// st_week_proof.go — st v2-week-proof: a settlement week counted twice from one
// read, with the contracts' names and from their usage answers alone, compared
// to the last unit (model st_week_proof.go, controller st_week_proof.go).
//
// It reads only: PostgreSQL refuses every write of the process and bounds each
// statement and transaction, and the ledger object store is read only. It reads
// one slice at a time on one session, rests between slices, and waits while the
// database is loaded or the operator's own query says so.
//
// The progress file lets it stop after any slice, at a signal, a bound or a
// failure, and go on later. It holds the providers' totals, so only its owner
// can read it; remove it when the proof is over.
//
//	st v2-week-proof --answers=derived --progress=<path> --plans
//	    prints the statements' plans and reads no contract
//	st v2-week-proof --answers=derived --progress=<path> --metrics=<url> --brake=<promql>
//	    the latest ended epoch, with the answers its closes would have stored
//	st v2-week-proof --answers=stored --from=<time> --to=<time> --progress=<path> --metrics=<url> --brake=<promql>
//	    the running epoch, from the answers its closes stored
//	st v2-week-proof --answers=stored --judge --progress=<path> --metrics=<url> --brake=<promql>
//	    the judge of zero-carry providers, asked by the names and by the stored
//	    answers of its last day (model st_week_proof_judge.go); no week is read;
//	    with --plans, the plans of the judge's statements alone
//
// It exits 0 when the sums are equal, 1 when they are not or the read failed,
// and 3 when it stopped before its end with nothing wrong found.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// The bounds of one statement, and of the transaction around a slice's.
const (
	stWeekProofDefaultStatementTimeout = 20 * time.Second
	stWeekProofMinStatementTimeout     = 10 * time.Second
	stWeekProofMaxStatementTimeout     = 30 * time.Second
	stWeekProofTransactionTimeout      = 30 * time.Second
	stWeekProofIdleTimeout             = 10 * time.Second
	stWeekProofBrakeTimeout            = 10 * time.Second
	stWeekProofExitStopped             = 3
)

// An optional RFC 3339 time.
func stWeekProofTimeOption(opts docopt.Opts, name string) time.Time {
	text, _ := opts.String(name)
	if text == "" {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		panic(fmt.Errorf("bad %s %q: a time such as 2027-01-04T06:00:00Z", name, text))
	}
	return at.UTC()
}

func stWeekProofOptions(opts docopt.Opts) *controller.StWeekProofOptions {
	answers, _ := opts.String("--answers")
	switch model.StWeekProofAnswers(answers) {
	case model.StWeekProofDerivedAnswers, model.StWeekProofStoredAnswers:
	default:
		panic(fmt.Errorf("bad --answers %q: derived or stored", answers))
	}
	return &controller.StWeekProofOptions{
		Answers: model.StWeekProofAnswers(answers), Epoch: stV2UintOption(opts, "--epoch"),
		From: stWeekProofTimeOption(opts, "--from"), To: stWeekProofTimeOption(opts, "--to"),
	}
}

// The statement bound, inside what a proof may ever hold.
func stWeekProofStatementTimeout(opts docopt.Opts) time.Duration {
	bound := stV2DurationOption(opts, "--statement_timeout", stWeekProofDefaultStatementTimeout)
	if bound < stWeekProofMinStatementTimeout || stWeekProofMaxStatementTimeout < bound {
		panic(fmt.Errorf("bad --statement_timeout %s: %s to %s", bound, stWeekProofMinStatementTimeout, stWeekProofMaxStatementTimeout))
	}
	return bound
}

func stWeekProofSettings(opts docopt.Opts) *model.StWeekProofSettings {
	settings := model.DefaultStWeekProofSettings()
	settings.Span = stV2DurationOption(opts, "--span", settings.Span)
	if text, _ := opts.String("--read_share"); text != "" {
		share, err := strconv.ParseFloat(text, 64)
		if err != nil || !(0 < share && share <= 1) {
			panic(fmt.Errorf("bad --read_share %q: over 0 and up to 1", text))
		}
		settings.ReadShare = share
	}
	if planned, _ := opts.Bool("--plans"); planned {
		return settings
	}
	brake, _ := opts.String("--brake")
	metrics, _ := opts.String("--metrics")
	switch {
	case brake == "":
		panic(errors.New("--brake must hold the query that says when to wait, or off"))
	case brake == "off":
		settings.Brake = server.DbSaturation
	case metrics == "":
		panic(errors.New("--brake needs --metrics, the address its query is asked at"))
	default:
		settings.Brake = stWeekProofBrake(&http.Client{Timeout: stWeekProofBrakeTimeout}, metrics, brake, server.DbSaturation)
	}
	return settings
}

// Waits while the query returns anything, and while the database says that it
// is loaded. A query that can't be answered waits too, so that a proof never
// reads unwatched. A query of its own for missing data belongs into the query:
// an empty answer means go.
func stWeekProofBrake(client *http.Client, metrics string, query string, saturation func(ctx context.Context) (string, error)) func(ctx context.Context) (string, error) {
	ask := func(ctx context.Context) (string, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(metrics, "/")+"/api/v1/query?"+url.Values{"query": {query}}.Encode(), nil)
		if err != nil {
			return "", errors.New("--metrics is no address")
		}
		response, err := client.Do(request)
		if err != nil {
			return "", errors.New("the metrics don't answer")
		}
		defer response.Body.Close()
		body, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
		if err != nil || response.StatusCode != http.StatusOK {
			return "", fmt.Errorf("the metrics answer %d", response.StatusCode)
		}
		var answer struct {
			Status string `json:"status"`
			Data   *struct {
				ResultType string `json:"resultType"`
				Result     []struct {
					Value []any `json:"value"`
				} `json:"result"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &answer); err != nil || answer.Status != "success" || answer.Data == nil || answer.Data.ResultType != "vector" {
			return "", errors.New("the metrics answer no vector")
		}
		if len(answer.Data.Result) == 0 {
			return "", nil
		}
		values := []string{}
		for _, sample := range answer.Data.Result {
			if len(sample.Value) == 2 {
				values = append(values, fmt.Sprint(sample.Value[1]))
			}
		}
		return "the brake's query returns " + strings.Join(values, ", "), nil
	}
	return func(ctx context.Context) (string, error) {
		if reason, err := ask(ctx); err != nil || reason != "" {
			return reason, err
		}
		return saturation(ctx)
	}
}

// Makes this process read only, with a proof's short bounds and without jit:
// its slices are many, small and planned over every partition.
func stWeekProofReadOnly(statementTimeout time.Duration) {
	server.RequirePgReadOnly()
	server.SetPgReadOnlyBounds(server.PgReadOnlyBounds{
		StatementTimeout:         statementTimeout,
		TransactionTimeout:       stWeekProofTransactionTimeout,
		IdleInTransactionTimeout: stWeekProofIdleTimeout,
		NoJit:                    true,
	})
	server.SetPgDirectApplicationName("bringyourctl st v2-week-proof")
	if err := controller.UseStLedgerV2ReadOnlyObjectStore(); err != nil {
		panic(err)
	}
}

// The progress file, held by one process at a time.
type stWeekProofProgress struct {
	path string
	lock *os.File
}

func openStWeekProofProgress(path string) (*stWeekProofProgress, error) {
	if path == "" {
		return nil, errors.New("--progress must name the file the proof goes on from")
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("--progress: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("--progress %q belongs to a proof that runs", path)
	}
	return &stWeekProofProgress{path: path, lock: lock}, nil
}

// The saved state, nil when there is none yet.
func (self *stWeekProofProgress) Load() ([]byte, error) {
	data, err := os.ReadFile(self.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// Replaces the saved state whole, so that a crash leaves the one before.
func (self *stWeekProofProgress) Save(state []byte) error {
	next, err := os.CreateTemp(filepath.Dir(self.path), filepath.Base(self.path)+".next-*")
	if err != nil {
		return err
	}
	defer os.Remove(next.Name())
	// CreateTemp gives the file to its owner alone
	_, err = next.Write(state)
	if err := errors.Join(err, next.Sync(), next.Close()); err != nil {
		return err
	}
	return os.Rename(next.Name(), self.path)
}

// Gives the file back. The lock's own file stays: another process may hold it
// open already.
func (self *stWeekProofProgress) Close() {
	self.lock.Close()
}

// st v2-week-proof (see the file's comment).
func stWeekProof(opts docopt.Opts) {
	// PostgreSQL refuses every write this process attempts, before anything
	// is read
	stWeekProofReadOnly(stWeekProofStatementTimeout(opts))
	options, settings := stWeekProofOptions(opts), stWeekProofSettings(opts)
	out, _ := opts.String("--out")
	if out != "" {
		// fail before the reads, not after them
		if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
			panic(fmt.Errorf("--out %q already exists or cannot be checked: %v", out, err))
		}
	}
	progressPath, _ := opts.String("--progress")
	progress, err := openStWeekProofProgress(progressPath)
	if err != nil {
		panic(err)
	}
	exit := func() int {
		defer progress.Close()
		if judge, _ := opts.Bool("--judge"); judge {
			return stWeekProofJudge(opts, options, settings)
		}
		return stWeekProofRun(opts, options, settings, progress, out)
	}()
	glog.Flush()
	if exit != 0 {
		os.Exit(exit)
	}
}

// The context of a run: it ends at a signal or at --max_time.
func stWeekProofContext(opts docopt.Opts) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if maxTime := stV2DurationOption(opts, "--max_time", 0); 0 < maxTime {
		bounded, cancel := context.WithTimeout(ctx, maxTime)
		return bounded, func() {
			cancel()
			stop()
		}
	}
	return ctx, stop
}

// How far back the judge is asked: past every contract that can still close
// before it.
const stWeekProofJudgeLag = 1 * time.Hour

func stWeekProofJudge(opts docopt.Opts, options *controller.StWeekProofOptions, settings *model.StWeekProofSettings) (exit int) {
	if options.Answers != model.StWeekProofStoredAnswers {
		panic(errors.New("--judge reads --answers=stored"))
	}
	ctx, stop := stWeekProofContext(opts)
	defer stop()
	now, judge := server.NowUtc().Add(-stWeekProofJudgeLag), model.DefaultProviderZeroCarrySettings()
	if planned, _ := opts.Bool("--plans"); planned {
		plans, err := model.StWeekProofJudgePlans(ctx, now, judge)
		if err != nil {
			panic(err)
		}
		for _, plan := range plans {
			fmt.Println(plan)
		}
		return 0
	}
	judgement, err := model.CompareStWeekProofJudge(ctx, now, judge, settings)
	fmt.Printf("WEEK PROOF, THE JUDGE at %s: %d connected providers, %d candidates; zero-carry by names and answers %d, by the names alone %d, by the answers alone %d, undecided %d; %s reading, %s at rest, %s waiting\n",
		judgement.Time.Format(time.RFC3339), judgement.Providers, judgement.Candidates, judgement.Both, judgement.Names, judgement.Answers, judgement.Undecided,
		judgement.Times.Read.Round(time.Second), judgement.Times.Rest.Round(time.Second), judgement.Times.Brake.Round(time.Second))
	switch {
	case errors.Is(err, model.ErrStWeekProofStopped):
		fmt.Printf("  %s; the next one starts anew\n", err)
		return stWeekProofExitStopped
	case err != nil:
		fmt.Printf("  %s\n", err)
		return 1
	case 0 < judgement.Answers:
		// the answers may only ever miss a verdict
		return 1
	}
	return 0
}

func stWeekProofRun(opts docopt.Opts, options *controller.StWeekProofOptions, settings *model.StWeekProofSettings, progress *stWeekProofProgress, out string) (exit int) {
	ctx, stop := stWeekProofContext(opts)
	defer stop()
	state, err := progress.Load()
	if err != nil {
		panic(err)
	}
	proof, err := controller.NewStWeekProof(ctx, options, settings, state)
	if err != nil {
		panic(err)
	}
	if planned, _ := opts.Bool("--plans"); planned {
		plans, err := proof.Plans(ctx)
		if err != nil {
			panic(err)
		}
		for _, plan := range plans {
			fmt.Println(plan)
		}
		return 0
	}
	runErr := proof.Run(ctx, progress.Save)
	// the record is read after a stop signal as well
	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	report, err := proof.Report(reportCtx)
	if report != nil {
		fmt.Println(controller.StWeekProofSummary(report))
		if out != "" {
			encoded, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				panic(err)
			}
			stV2ExtenderOut(opts, encoded)
		}
	}
	switch {
	case err != nil:
		fmt.Printf("  the epoch's record could not be read: %s\n", err)
		return 1
	case errors.Is(runErr, model.ErrStWeekProofStopped) && report.First == nil:
		fmt.Printf("  %s; the same command goes on\n", runErr)
		return stWeekProofExitStopped
	case runErr != nil:
		fmt.Printf("  %s\n", runErr)
		return 1
	case !report.Proven():
		return 1
	}
	return 0
}
