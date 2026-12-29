package main

// st_ledger_v2_shadow.go — the operator's settlement v2 shadow close and the
// break-glass epoch step (resilience review of 2026-12-14, proposals P1 and
// P4).
//
// st v2-shadow-close builds the root the epoch step would build at its epoch's
// boundary, ahead of it, to a finalized block, checks it with the validators'
// own audit code, prints PASS or FAIL with the first failing check and the
// timings, and writes nothing: PostgreSQL refuses every write of the process
// and bounds every statement and transaction, the ledger object store is read
// only, and nothing is sent (controller st_ledger_v2_shadow_close.go).
//
// st v2-epoch-step runs one attempt of the epoch step the task worker runs,
// for an operator whose task worker cannot: it closes, finalizes and commits
// on chain as the task worker would, through the same durable transaction
// intents, so a send either made is never made twice.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"
	"github.com/holiman/uint256"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// stV2ShadowAuditSource names the sn source of the validators' audit code this
// binary carries. A pinned build sets it, with -ldflags
// "-X main.stV2ShadowAuditSource=...", to the sn commit it compiled and the
// running validator release it was compared with.
var stV2ShadowAuditSource = "the sn sibling of this server commit's source lock (an unpinned build)"

// The shadow's defaults: the epoch step attempt's own bound for the build
// (taskworker DefaultStLedgerV2StepSettings, 80 minutes), two hours for the
// whole run, and on Main at most five minutes for any one statement and ten
// for any one transaction, a minute idle inside one.
const (
	stV2ShadowDefaultBudget                   = 80 * time.Minute
	stV2ShadowDefaultMaxTime                  = 2 * time.Hour
	stV2ShadowDefaultStatementTimeout         = 5 * time.Minute
	stV2ShadowDefaultTransactionTimeout       = 10 * time.Minute
	stV2ShadowDefaultIdleInTransactionTimeout = 1 * time.Minute
)

// The break-glass step's default bound: the task worker's attempt bound.
const stV2EpochStepDefaultMaxTime = 80 * time.Minute

// An optional duration option, or its default.
func stV2DurationOption(opts docopt.Opts, name string, fallback time.Duration) time.Duration {
	text, _ := opts.String(name)
	if text == "" {
		return fallback
	}
	duration, err := time.ParseDuration(text)
	if err != nil || duration < 0 {
		panic(fmt.Errorf("bad %s %q: a duration such as 90m", name, text))
	}
	return duration
}

// An optional whole-number option, or zero.
func stV2UintOption(opts docopt.Opts, name string) uint64 {
	text, _ := opts.String(name)
	if text == "" {
		return 0
	}
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		panic(fmt.Errorf("bad %s %q: %s", name, text, err))
	}
	return value
}

// The shadow's options from the command line.
func stV2ShadowOptions(opts docopt.Opts) *controller.StLedgerV2ShadowCloseOptions {
	options := &controller.StLedgerV2ShadowCloseOptions{
		Epoch:  stV2UintOption(opts, "--epoch"),
		Block:  stV2UintOption(opts, "--block"),
		Budget: stV2DurationOption(opts, "--budget", stV2ShadowDefaultBudget),
	}
	if text, _ := opts.String("--funding_rao"); text != "" {
		funding, err := uint256.FromDecimal(text)
		if err != nil {
			panic(fmt.Errorf("bad --funding_rao %q: %s", text, err))
		}
		options.FundingRao = funding
	}
	return options
}

// Makes this process read only everywhere a shadow close could write: on
// PostgreSQL, with every statement and transaction bounded and the sessions
// named, and on the ledger object store.
func stV2ShadowReadOnly(statementTimeout time.Duration) {
	server.RequirePgReadOnly()
	server.SetPgReadOnlyBounds(server.PgReadOnlyBounds{
		StatementTimeout:         statementTimeout,
		TransactionTimeout:       max(statementTimeout, stV2ShadowDefaultTransactionTimeout),
		IdleInTransactionTimeout: stV2ShadowDefaultIdleInTransactionTimeout,
	})
	server.SetPgDirectApplicationName("bringyourctl st v2-shadow-close")
	if err := controller.UseStLedgerV2ReadOnlyObjectStore(); err != nil {
		panic(err)
	}
}

// st v2-shadow-close: prints the report's summary, writes the whole report as
// JSON to --out, and exits 0 on PASS or SKIP, 1 on FAIL.
func stV2ShadowClose(opts docopt.Opts) {
	// PostgreSQL refuses every write this process attempts, before anything
	// is read
	stV2ShadowReadOnly(stV2DurationOption(opts, "--statement_timeout", stV2ShadowDefaultStatementTimeout))
	options := stV2ShadowOptions(opts)
	out, _ := opts.String("--out")
	if out != "" {
		// fail before the reads, not after them
		if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
			panic(fmt.Errorf("--out %q already exists or cannot be checked: %v", out, err))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), stV2DurationOption(opts, "--max_time", stV2ShadowDefaultMaxTime))
	defer cancel()
	report, err := controller.StLedgerV2ShadowClose(ctx, options)
	if err != nil {
		panic(err)
	}
	fmt.Println(controller.StLedgerV2ShadowSummary(report))
	fmt.Printf("  audit code: sn validator ledger.Verify and EvaluateDepositUsage from %s\n", stV2ShadowAuditSource)
	if out != "" {
		encoded, err := json.MarshalIndent(struct {
			*controller.StLedgerV2ShadowCloseReport
			AuditSource string `json:"audit_source"`
		}{report, stV2ShadowAuditSource}, "", "  ")
		if err != nil {
			panic(err)
		}
		stV2ExtenderOut(opts, encoded)
	}
	glog.Flush()
	if report.Status == controller.StLedgerV2ShadowFail {
		os.Exit(1)
	}
}

// st v2-epoch-step: one attempt of the epoch step for --epoch, as the task
// worker runs it, bounded by --max_time. It prints the outcome and exits 0
// once the step concluded the epoch (confirmed, skipped or missed), 1 while
// it is still to be retried, as the task worker would. --epoch=open names the
// epoch whose root window is open now with no root (controller
// StLedgerV2OpenWindowEpoch), so a standing break-glass rule names no epoch;
// with none open it exits 2 and runs nothing.
func stV2EpochStep(opts docopt.Opts) {
	by, _ := opts.String("--by")
	if by == "" {
		panic(errors.New("--by must name the operator who runs the step"))
	}
	if !controller.InstallStLedgerBuilder() {
		panic(errors.New("settlement v2 is not configured in st.yml"))
	}
	var epoch uint64
	if text, _ := opts.String("--epoch"); text == "open" {
		readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		open, err := controller.StLedgerV2OpenWindowEpoch(readCtx)
		cancel()
		if err != nil {
			glog.Errorf("[st]v2 break-glass epoch step by %s refused: %s\n", by, err)
			glog.Flush()
			fmt.Printf("EPOCH-STEP refused: %s\n", err)
			os.Exit(2)
		}
		epoch = open
		fmt.Printf("EPOCH-STEP --epoch=open is epoch %d: its root window is open with no root\n", epoch)
	} else {
		epoch = stV2ExtenderEpoch(opts)
	}
	maxTime := stV2DurationOption(opts, "--max_time", stV2EpochStepDefaultMaxTime)
	glog.Infof("[st]v2 break-glass epoch step epoch %d run by %s, bounded by %s\n", epoch, by, maxTime)
	ctx, cancel := context.WithTimeout(context.Background(), maxTime)
	defer cancel()
	started := time.Now()
	outcome, err := controller.StLedgerV2RunStep(ctx, &controller.StLedgerV2Step{Kind: controller.StLedgerV2StepEpoch, Epoch: epoch})
	elapsed := time.Since(started).Round(time.Second)
	if err != nil {
		glog.Errorf("[st]v2 break-glass epoch step epoch %d by %s failed after %s: %s\n", epoch, by, elapsed, err)
		glog.Flush()
		fmt.Printf("EPOCH-STEP epoch %d by %s: error after %s: %s\n", epoch, by, elapsed, err)
		os.Exit(1)
	}
	retry := ""
	if outcome.Retry {
		retry = "; retry"
		if !outcome.RetryAt.IsZero() {
			retry = fmt.Sprintf("; retry at %s", outcome.RetryAt.UTC().Format(time.RFC3339))
		}
	}
	glog.Infof("[st]v2 break-glass epoch step epoch %d by %s after %s: %s %s%s\n", epoch, by, elapsed, outcome.Status, outcome.Reason, retry)
	glog.Flush()
	fmt.Printf("EPOCH-STEP epoch %d by %s after %s: %s tx %q: %s%s\n", epoch, by, elapsed, outcome.Status, outcome.TxHash, outcome.Reason, retry)
	if outcome.Retry || outcome.Status == model.StPublishStatusFailed {
		os.Exit(1)
	}
}
