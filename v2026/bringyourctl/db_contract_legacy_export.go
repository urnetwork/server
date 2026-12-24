// `bringyourctl db contract-legacy-export <step>`: the export-and-drop of the
// contract tables' legacy partition (server/db_contract_legacy_export.go), the
// fallback that returns its disk at once. Every step is resumable and, until the
// first drop, undone by undo.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The steps, in order, and the reads beside them.
var contractLegacyExportSteps = []string{"inputs-sql", "plan", "status", "prepare", "capture", "keep", "check", "swap", "verify", "drop", "finish", "undo"}

// The steps that only read: the process connects read only for them.
var contractLegacyExportReads = []string{"inputs-sql", "plan", "status"}

// What one command line asks for.
type contractLegacyExportCommand struct {
	step     string
	inputs   string
	settings *server.ContractLegacyExportSettings
	gates    *server.ContractLegacyExportGates
	drop     server.ContractLegacyExportDrop
}

// 0 done, 1 failed or refused, 2 bad arguments, 4 a capture that paused between
// batches and goes on when it is run again.
func dbContractLegacyExportCommand(opts docopt.Opts) int {
	command, err := contractLegacyExportOptions(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "db contract-legacy-export: %s\n", err)
		return 2
	}
	if command.settings.DryRun || slices.Contains(contractLegacyExportReads, command.step) {
		server.RequirePgReadOnly()
	}
	return runContractLegacyExport(context.Background(), os.Stdout, os.Stderr, command)
}

func runContractLegacyExport(ctx context.Context, stdout io.Writer, stderr io.Writer, command *contractLegacyExportCommand) int {
	settings := command.settings
	settings.Logf = func(format string, args ...any) {
		fmt.Fprintf(stdout, "%s %s\n", server.NowUtc().Format(time.RFC3339), fmt.Sprintf(format, args...))
	}
	if settings.DryRun || command.step == "plan" || command.step == "inputs-sql" {
		// a plan's statements as they are
		settings.Logf = func(format string, args ...any) {
			fmt.Fprintf(stdout, format+"\n", args...)
		}
	}
	err := func() error {
		switch command.step {
		case "inputs-sql":
			fmt.Fprintln(stdout, server.ContractLegacyExportInputsSql())
			return nil
		case "plan":
			lines, err := contractLegacyExportPlan(ctx, command)
			for _, line := range lines {
				fmt.Fprintln(stdout, line)
			}
			return err
		case "status":
			return server.ContractLegacyExportStatus(ctx, settings)
		}
		if slices.Contains([]string{"prepare", "keep", "check", "swap", "capture"}, command.step) {
			policy, err := model.ContractLegacyExportPolicyAt(ctx, server.NowUtc())
			if err != nil {
				return fmt.Errorf("the reaper's payment and block rules: %w", err)
			}
			settings.Policy = policy
		}
		switch command.step {
		case "prepare":
			return server.PrepareContractLegacyExport(ctx, settings, command.gates)
		case "capture":
			return server.CaptureContractLegacyExport(ctx, settings, command.gates)
		case "keep":
			return server.KeepContractLegacyExport(ctx, settings, command.gates)
		case "check":
			return server.CheckContractLegacyExport(ctx, settings)
		case "swap":
			return server.SwapContractLegacyExport(ctx, settings, command.gates)
		case "verify":
			return server.VerifyContractLegacyExport(ctx, settings)
		case "drop":
			return server.DropContractLegacyExport(ctx, settings, command.gates, command.drop)
		case "finish":
			return server.FinishContractLegacyExport(ctx, settings, command.gates)
		case "undo":
			return server.UndoContractLegacyExport(ctx, settings, command.gates)
		default:
			return fmt.Errorf("no step %q", command.step)
		}
	}()
	var paused *server.ContractLegacyExportPaused
	switch {
	case err == nil:
		return 0
	case errors.As(err, &paused):
		fmt.Fprintf(stdout, "%s: %s; run it again to go on\n", command.step, paused)
		return 4
	default:
		fmt.Fprintf(stderr, "db contract-legacy-export %s: %s\n", command.step, err)
		return 1
	}
}

// The plan over a file of inputs, as `inputs-sql` run through psql wrote them,
// or over the database.
func contractLegacyExportPlan(ctx context.Context, command *contractLegacyExportCommand) ([]string, error) {
	if command.inputs == "" {
		return server.PlanContractLegacyExport(ctx, command.settings)
	}
	document, err := os.ReadFile(command.inputs)
	if err != nil {
		return nil, err
	}
	inputs, err := server.ParseContractLegacyExportInputs(document)
	if err != nil {
		return nil, err
	}
	return server.ContractLegacyExportPlanText(command.settings, inputs), nil
}

// The command the options ask for.
func contractLegacyExportOptions(opts docopt.Opts) (command *contractLegacyExportCommand, err error) {
	command = &contractLegacyExportCommand{
		settings: server.DefaultContractLegacyExportSettings(),
		gates:    &server.ContractLegacyExportGates{},
	}
	settings := command.settings
	command.step, _ = opts.String("<export_step>")
	if !slices.Contains(contractLegacyExportSteps, command.step) {
		return nil, fmt.Errorf("%q is not a step (%s)", command.step, strings.Join(contractLegacyExportSteps, ", "))
	}
	text := func(name string) string {
		value, _ := opts.String(name)
		return strings.TrimSpace(value)
	}
	parse := func(name string, set func(value string) error) {
		if value := text(name); value != "" && err == nil {
			if setErr := set(value); setErr != nil {
				err = fmt.Errorf("%s: %w", name, setErr)
			}
		}
	}
	duration := func(name string, target *time.Duration) {
		parse(name, func(value string) (setErr error) {
			*target, setErr = time.ParseDuration(value)
			return
		})
	}
	integer := func(name string, target *int64) {
		parse(name, func(value string) (setErr error) {
			*target, setErr = strconv.ParseInt(value, 10, 64)
			return
		})
	}
	parse("--from-week", func(value string) (setErr error) {
		settings.FromWeek, setErr = time.Parse(time.DateOnly, value)
		return
	})
	duration("--horizon", &settings.Horizon)
	duration("--min-close-age", &settings.MinCloseAge)
	duration("--sn-margin", &settings.SnMargin)
	duration("--max-duration", &settings.MaxDuration)
	duration("--swap-lock-timeout", &settings.SwapLockTimeout)
	duration("--swap-work-timeout", &settings.SwapWorkTimeout)
	duration("--max-locked-check", &settings.MaxLockedCheck)
	duration("--validator-idle", &command.gates.ValidatorIdle)
	integer("--sn-amended-from-epoch", &settings.SnAmendedFromEpoch)
	integer("--max-keep", &settings.MaxKeepContracts)
	integer("--export-batch-rows", &settings.BatchRows)
	integer("--free-bytes", &command.gates.FreeBytes)
	integer("--confirm-rows", &command.drop.ConfirmRows)
	parse("--max-rows-per-second", func(value string) (setErr error) {
		settings.MaxRowsPerSecond, setErr = strconv.ParseFloat(value, 64)
		return
	})
	parse("--gates-at", func(value string) (setErr error) {
		command.gates.At, setErr = time.Parse(time.RFC3339, value)
		return
	})
	if err != nil {
		return nil, err
	}
	settings.DropWithinHorizon, _ = opts.Bool("--drop-within-horizon")
	settings.CancelRoutine, _ = opts.Bool("--cancel-routine-vacuums")
	settings.DryRun, _ = opts.Bool("--dry-run")
	command.inputs = text("--inputs")
	command.gates.DeployLock = text("--deploy-lock")
	command.gates.OwnerGo = text("--owner-go")
	command.drop.Table = text("--table")
	command.drop.ConfirmTable = text("--confirm-table")
	// a run in progress carries its first week; a plan, a prepare and an undo
	// without one need it
	if settings.FromWeek.IsZero() && slices.Contains([]string{"plan", "prepare"}, command.step) {
		return nil, fmt.Errorf("%s needs --from-week=<a Monday>", command.step)
	}
	if command.inputs != "" && command.step != "plan" {
		return nil, fmt.Errorf("--inputs is for plan")
	}
	if command.step == "drop" && command.drop.Table == "" {
		return nil, fmt.Errorf("drop needs --table, --confirm-table, --confirm-rows and --owner-go")
	}
	return command, nil
}
