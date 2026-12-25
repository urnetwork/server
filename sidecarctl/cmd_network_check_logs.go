// `sidecarctl network check-logs <env>` replays every hosted log once and prints which of them the apps would refuse
// (sidecarrestore/check_logs.go). It writes nothing: no object, no row, no request.
//
// It is run before the first Team goes live, once every api host compares bases with the log (an older api still takes a
// false one after the check), and again when a build judges a log by a new rule. It exits 0 only when it found logs and
// every one of an account that exists replays from its first entry to its end. Each other one gets a line:
//
//	would be refused   the entry, why, and the device that signed a refused base. The network's apps stop there for good,
//	                   and api takes no more entries for it
//	from a later base  the entries before that base are gone, so nothing here shows whether what it claims is true
//	not judged         the network turned on a feature this build lacks: run a newer build's command
//	did not read       an object that is missing or is no entry, or a store that did not answer: run it again
//
// It runs as taskworker does, under the WARP_ENV that names the env, with taskworker's cluster credentials. The operator
// names the env twice, as for network deleted-storage.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarrestore"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "network check-logs",
		usage:   "<env> [--timeout=<duration>]",
		summary: "Replay every hosted network log once and print which would be refused, changing nothing; exits 0 only when none would.",
		run:     runNetworkCheckLogs,
	})
}

// How a run reaches its env. Tests replace both.
type networkCheckLogsSettings struct {
	// Bounds the whole run: about 2 s for a log of 1,000 entries, one log after another. A run that ends first says how
	// many it looked at and is run again with a longer one. Non-positive expires at once.
	timeout time.Duration
	// The env's first cluster, and what closes it, refusing an env that is not the process's.
	openDeps func(ctx context.Context, env string) (*sidecarrestore.CheckLogsDeps, func(), error)
}

// The settings of a run. A caller changes its own copy.
func defaultNetworkCheckLogsSettings() *networkCheckLogsSettings {
	return &networkCheckLogsSettings{
		timeout:  6 * time.Hour,
		openDeps: openNetworkCheckLogsDeps,
	}
}

// The deps of a run against the env WARP_ENV names, which must be env, and what closes them.
func openNetworkCheckLogsDeps(ctx context.Context, env string) (*sidecarrestore.CheckLogsDeps, func(), error) {
	processEnv, err := sidecarctlProcessEnv()
	if err != nil {
		return nil, nil, err
	}
	if processEnv != env {
		return nil, nil, fmt.Errorf("this process runs as WARP_ENV=%s and was asked for %s; run it with WARP_ENV=%s", processEnv, env, env)
	}
	clusters, err := server.LoadFileClusters(ctx, deletedStorageFileClustersService, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("the file clusters: %w", err)
	}
	firstCluster, err := clusters.FirstCluster()
	if err != nil {
		clusters.Close()
		return nil, nil, err
	}
	return &sidecarrestore.CheckLogsDeps{FirstCluster: firstCluster}, func() { clusters.Close() }, nil
}

// `sidecarctl network check-logs`, ending early on SIGINT or SIGTERM.
func runNetworkCheckLogs(args []string, out io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runNetworkCheckLogsWithSettings(ctx, args, defaultNetworkCheckLogsSettings(), out)
}

// Parses the command line, replays and prints.
func runNetworkCheckLogsWithSettings(ctx context.Context, args []string, settings *networkCheckLogsSettings, out io.Writer) error {
	flags := flag.NewFlagSet("network check-logs", flag.ContinueOnError)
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
		deps, closeDeps, err := settings.openDeps(ctx, positionals[0])
		if err != nil {
			return err
		}
		defer closeDeps()
		checked, err := sidecarrestore.CheckLogs(ctx, deps)
		if checked != nil {
			printLogsCheck(out, checked)
		}
		if err != nil {
			return fmt.Errorf("the check did not finish, so it clears no log it doesn't count: %w", err)
		}
		if checked.LogCount == 0 {
			return errors.New("no log was found, so nothing was checked: is this the storage the networks' logs are in?")
		}
		if openCount := checked.OpenCount(); 0 < openCount {
			return fmt.Errorf("%d logs did not pass: no Team goes live before each of them is settled", openCount)
		}
		return nil
	})
}

// The counts, and a line for each log that did not pass: ids, positions and the reader's reason alone.
func printLogsCheck(out io.Writer, checked *sidecarrestore.LogsCheck) {
	fmt.Fprintf(out, "%d hosted logs, %d of them of accounts that are gone, which are not replayed\n", checked.LogCount, checked.GoneCount)
	fmt.Fprintf(out, "%d replayed whole, from their first entry to their last\n", checked.WholeCount)
	fmt.Fprintf(out, "%d replayed only from a later base, taken as found: the entries before it are gone\n", len(checked.Cut))
	for _, check := range checked.Cut {
		fmt.Fprintf(out, "  %s  from %d to %d\n", check.NetworkId, check.From, check.Tip)
	}
	fmt.Fprintf(out, "%d would be refused\n", len(checked.Refused))
	for _, check := range checked.Refused {
		fmt.Fprintf(out, "  %s  at %d: %s", check.NetworkId, check.Refused.N, check.Refused.Reason)
		if check.Refused.BaseSignerId != nil {
			fmt.Fprintf(out, ", a base signed by %s", *check.Refused.BaseSignerId)
		}
		fmt.Fprintf(out, "\n")
	}
	fmt.Fprintf(out, "%d not judged: they use a feature this build lacks\n", len(checked.Held))
	for _, check := range checked.Held {
		fmt.Fprintf(out, "  %s  at %d: %s\n", check.NetworkId, check.Refused.N, check.Refused.UpgradeRequired)
	}
	fmt.Fprintf(out, "%d did not read\n", len(checked.Unread))
	for _, check := range checked.Unread {
		fmt.Fprintf(out, "  %s  %v\n", check.NetworkId, check.Err)
	}
	fmt.Fprintf(out, "nothing was changed\n")
}
