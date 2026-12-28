// `sidecarctl network plan-end-storage <env>` counts the networks whose files with us go after their plan's end, and what
// they hold (owner decision 1504; model/network_plan_end_notice.go). It reads rows alone: it deletes, queues and sends
// nothing, and changes no day.
//
// It counts what stands, whatever sidecar.yml's downgrade_grace mode is, so an operator reads it before the mode is
// opened: `due` is what a mode of on would delete at once, `kept` what goes on a day that comes. With --list there is a
// line for each network with its day, the last mail that everyone was sent, and why it is held.
//
// It runs under the WARP_ENV that names the env, which the operator names twice, as deleted-storage does.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "network plan-end-storage",
		usage:   "<env> [--list] [--timeout=<duration>]",
		summary: "Count the networks whose files with us go after their plan's end, and what they hold, deleting and queueing nothing.",
		run:     runNetworkPlanEndStorage,
	})
}

// Tests replace the clock and the env.
type networkPlanEndStorageSettings struct {
	// Bounds the whole run. Non-positive expires at once.
	timeout time.Duration
	// The networks one read takes.
	pageSize int
	now      func() time.Time
	// the env that the process's rows are in
	env func() (string, error)
}

// The process's own env and clock, 500 networks a read, ten minutes for all of it.
func defaultNetworkPlanEndStorageSettings() *networkPlanEndStorageSettings {
	return &networkPlanEndStorageSettings{timeout: 10 * time.Minute, pageSize: 500, now: server.NowUtc, env: sidecarctlProcessEnv}
}

// The count over the process's env, until it is done or interrupted.
func runNetworkPlanEndStorage(args []string, out io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runNetworkPlanEndStorageWithSettings(ctx, args, defaultNetworkPlanEndStorageSettings(), out)
}

// Reads the flags, refuses an env that is not the process's own, and prints the count.
func runNetworkPlanEndStorageWithSettings(ctx context.Context, args []string, settings *networkPlanEndStorageSettings, out io.Writer) error {
	flags := flag.NewFlagSet("network plan-end-storage", flag.ContinueOnError)
	listFlag := flags.Bool("list", false, "")
	timeoutFlag := flags.Duration("timeout", settings.timeout, "")
	positionals, err := parseSidecarctlArgs(flags, args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return sidecarctlUsageErrorf("want <env>, got %q", positionals)
	}
	ctx, cancel := context.WithTimeout(ctx, *timeoutFlag)
	defer cancel()

	return sidecarctlServerCall(func() error {
		processEnv, err := settings.env()
		if err != nil {
			return err
		}
		if env := positionals[0]; processEnv != env {
			return fmt.Errorf("this process runs as WARP_ENV=%s and was asked for %s; run it with WARP_ENV=%s", processEnv, env, env)
		}
		now := settings.now()
		networkCounts, byteCounts := map[string]int64{}, map[string]int64{}
		heldCounts := map[string]int64{}
		var after *server.Id
		for {
			standings, err := model.ListNetworkPlanEndStandings(ctx, now, after, settings.pageSize, nil)
			if err != nil {
				return fmt.Errorf("the count did not finish: %w", err)
			}
			for _, standing := range standings {
				networkCounts[standing.Standing] += 1
				byteCounts[standing.Standing] += standing.ContentByteCount
				if standing.HeldReason != "" {
					heldCounts[standing.HeldReason] += 1
				}
				if *listFlag {
					fmt.Fprintln(out, networkPlanEndStorageLine(standing))
				}
				after = &standing.NetworkId
			}
			if len(standings) < settings.pageSize {
				break
			}
		}
		for _, standing := range model.NetworkPlanEndStandings {
			fmt.Fprintf(out, "%-9s %8d networks  %s\n", standing, networkCounts[standing], model.ByteCountHumanReadable(model.ByteCount(byteCounts[standing])))
		}
		for _, reason := range model.NetworkPlanEndHeldReasons {
			if 0 < heldCounts[reason] {
				fmt.Fprintf(out, "held: %d for %s\n", heldCounts[reason], reason)
			}
		}
		fmt.Fprintln(out, "nothing was deleted, queued or sent")
		return nil
	})
}

// A network's line: its id, where it stands, what it holds, and its day once one is fixed.
func networkPlanEndStorageLine(standing *model.NetworkPlanEndStanding) string {
	line := fmt.Sprintf("%s  %-9s %s  plan ended %s, unpaid since %s", standing.NetworkId, standing.Standing,
		model.ByteCountHumanReadable(model.ByteCount(standing.ContentByteCount)), standing.EndTime.Format(time.DateOnly), standing.UnpaidTime.Format(time.DateOnly))
	if !standing.DeleteTime.IsZero() {
		line += "  day " + standing.DeleteTime.Format(time.DateOnly)
	}
	if standing.Chosen {
		line += "  chosen"
	}
	if standing.ToldLeadDays != nil {
		line += fmt.Sprintf("  told %d days before", *standing.ToldLeadDays)
	}
	if standing.HeldReason != "" {
		line += "  held: " + standing.HeldReason
	}
	return line
}
