// Local beta administration. Preview a draw or a manual admission and use
// its digest to commit. The pause switch is immediate unless previewed.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A preview runs in a read-only process, in addition to the model's read-only
// transaction. Bare pause and resume follow the onboarding switch convention.
func earlyAccessCommand(opts docopt.Opts, stdout, stderr io.Writer) int {
	if earlyAccessPreview(opts) {
		server.RequirePgReadOnly()
	}
	if err := runEarlyAccessCommand(context.Background(), opts, stdout, server.NowUtc()); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// A run or admission defaults to review. Pausing can be previewed explicitly.
func earlyAccessPreview(opts docopt.Opts) bool {
	preview, _ := opts.Bool("--dry-run")
	run, _ := opts.Bool("run")
	admit, _ := opts.Bool("admit")
	commit, _ := opts.Bool("--commit")
	return preview || ((run || admit) && !commit)
}

// Only the current UTC day is eligible. No catch-up or advance admissions.
func runEarlyAccessCommand(ctx context.Context, opts docopt.Opts, stdout io.Writer, now time.Time) error {
	program, _ := opts.String("--program")
	if program == "" {
		program = model.EarlyAccessProgramSidecar
	}
	reason, _ := opts.String("--reason")
	commit, _ := opts.Bool("--commit")
	digest, _ := opts.String("<digest>")
	if commit && digest == "" {
		return model.ErrEarlyAccessStaleDigest
	}
	if run, _ := opts.Bool("run"); run {
		date, _ := opts.String("--date")
		if date != now.UTC().Format(time.DateOnly) {
			return errors.New("early access: choose today's UTC date")
		}
		result, err := model.ReviewEarlyAccessDay(ctx, program, now, digest)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(result)
	}
	operation := model.EarlyAccessOperation{Program: program, Reason: reason}
	for _, name := range []string{"pause", "resume", "admit"} {
		if ok, _ := opts.Bool(name); ok {
			operation.Action = name
		}
	}
	if operation.Action == "admit" {
		raw, _ := opts.String("--network")
		id, err := server.ParseId(raw)
		if err != nil {
			return err
		}
		operation.NetworkId = &id
	}
	decision, err := model.DecideEarlyAccess(ctx, operation, now, earlyAccessPreview(opts), digest)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(decision)
}
