// `sidecarctl searchsigner status|resume|facilitator` (DESIGN-COMPUTE §21.5): what a person does to a search signer that
// runs, in the signer's own database, which every host of it reads.
//
//   - status says what the payer held at the last read, what is signed and not yet final, today's payments by search
//     engine, whether something stops signing and what, and the lists and addresses it depends on. It changes nothing.
//   - resume clears the stop the signer's own watcher raised, for a transfer or a nonce it could not explain. Read
//     "Signing has stopped" in xops' COMPUTE-OPERATIONS.md first: the stop means that the payer key may have leaked. It
//     refuses until the signer has read Base's final blocks past the one that raised the stop, about half an hour, since
//     the signer would stop at it again. A running signer also holds the stop in its memory, so the block is restarted on
//     each host after it.
//   - facilitator keeps the addresses that settle searches for an engine that makes an address for each search. Such an
//     engine stays closed until one is recorded.
//
// Each runs as `searchsigner migrate` does (cmd_searchsigner_migrate.go): the env named twice, as the signer's own
// service, with its own role file in the vault. They use the database alone, never the signer's Redis, so a tunnel to
// the database is enough.

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/searchsigner"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/searchsignerhost"
)

// The commands' registration. It is the only change to the binary they need.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "searchsigner status",
		usage:   "<env>",
		summary: "Say what the search payer holds, whether the signer signs and what stops it, and today's payments by search engine.",
		run: func(args []string, out io.Writer) error {
			return runSearchSignerStatusWithSettings(args, defaultSearchSignerOperatorCommandSettings(), out)
		},
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "searchsigner resume",
		usage:   "<env>",
		summary: "Clear the stop the search signer's own watcher raised, once its cause is known; then restart the signer on each host.",
		run: func(args []string, out io.Writer) error {
			return runSearchSignerResumeWithSettings(args, defaultSearchSignerOperatorCommandSettings(), out)
		},
	})
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "searchsigner facilitator",
		usage:   "<env> ls | <env> add|rm <0x address>",
		summary: "List, record or forget the addresses that settle searches for an engine that makes an address for each search.",
		run: func(args []string, out io.Writer) error {
			return runSearchSignerFacilitatorWithSettings(args, defaultSearchSignerOperatorCommandSettings(), out)
		},
	})
}

// What the commands read and change: searchsigner.SearchSignerOperator over the signer's database, or a test's.
type searchSignerOperatorCommandStore interface {
	State(ctx context.Context) (*searchsigner.SearchSignerOperatorState, error)
	ClearWatcherStop(ctx context.Context) (string, error)
	AddFacilitator(ctx context.Context, address sidecar.WebSearchAddress) error
	RemoveFacilitator(ctx context.Context, address sidecar.WebSearchAddress) (bool, error)
}

// How a run reaches its env. Tests replace each.
type searchSignerOperatorCommandSettings struct {
	// Bounds the whole run: a minute.
	timeout time.Duration
	// How it enters the env, and its database's version.
	migrate *searchSignerMigrateCommandSettings
	store   func() searchSignerOperatorCommandStore
	// What this checkout's config/searchsigner.yml says, over the program's own.
	config func() *searchsigner.SearchSignerSettings
}

// The env's own.
func defaultSearchSignerOperatorCommandSettings() *searchSignerOperatorCommandSettings {
	return &searchSignerOperatorCommandSettings{
		timeout: 1 * time.Minute,
		migrate: defaultSearchSignerMigrateCommandSettings(),
		store: func() searchSignerOperatorCommandStore {
			return searchsigner.NewSearchSignerOperator(core.NewDb(), nil)
		},
		config: func() *searchsigner.SearchSignerSettings {
			return searchsignerhost.HostConfigSettings(searchsigner.DefaultSearchSignerSettings())
		},
	}
}

// Enters env's signer database and runs callback on it, refusing a database whose tables aren't this binary's.
func (self *searchSignerOperatorCommandSettings) run(env string, callback func(ctx context.Context, store searchSignerOperatorCommandStore) error) error {
	if err := self.migrate.enter(env); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), self.timeout)
	defer cancel()
	return sidecarctlServerCall(func() error {
		version, err := self.migrate.version(ctx)
		if err != nil {
			return err
		}
		if head := self.migrate.head(); version != head {
			return fmt.Errorf("the signer's database is at version %d, and this binary's tables are at %d: run sidecarctl searchsigner migrate %s with the release's binary first", version, head, env)
		}
		return callback(ctx, self.store())
	})
}

// A command's one env, or a usage error.
func searchSignerCommandEnv(words string, args []string) (string, error) {
	positionals, err := parseSidecarctlArgs(flag.NewFlagSet(words, flag.ContinueOnError), args)
	if err != nil {
		return "", err
	}
	if len(positionals) != 1 {
		return "", sidecarctlUsageErrorf("%s takes one env", words)
	}
	return positionals[0], nil
}

// An amount of the asset's units in US dollars, whole to its last unit.
func searchSignerUsdText(units uint64) string {
	return fmt.Sprintf("$%d.%06d", units/1_000_000, units%1_000_000)
}

// A time to the minute in UTC, or never.
func searchSignerTimeText(at time.Time) string {
	if at.IsZero() {
		return "never"
	}
	return at.UTC().Format("2006-01-02 15:04") + " UTC"
}

// `sidecarctl searchsigner status`.
func runSearchSignerStatusWithSettings(args []string, settings *searchSignerOperatorCommandSettings, out io.Writer) error {
	env, err := searchSignerCommandEnv("searchsigner status", args)
	if err != nil {
		return err
	}
	return settings.run(env, func(ctx context.Context, store searchSignerOperatorCommandStore) error {
		state, err := store.State(ctx)
		if err != nil {
			return err
		}
		config := settings.config()
		stops := searchSignerStops(state, config)
		if len(stops) == 0 {
			fmt.Fprintf(out, "%s: nothing recorded here stops the signer; it signs once its hosts run with this config and hold the signed policy\n", env)
		} else {
			fmt.Fprintf(out, "%s: the signer signs nothing:\n", env)
			for _, stop := range stops {
				fmt.Fprintf(out, "  - %s\n", stop)
			}
		}
		if state.FloatTime.IsZero() {
			fmt.Fprintf(out, "payer: its balance has not been read yet\n")
		} else {
			low := ""
			if state.FloatBalance < config.FloatLowAmount {
				low = ", which is low"
			}
			fmt.Fprintf(out, "payer: %s held %s at %s%s\n", state.Payer.ChecksumHex(), searchSignerUsdText(state.FloatBalance), searchSignerTimeText(state.FloatTime), low)
		}
		fmt.Fprintf(out, "signed and not yet final: %s\n", searchSignerUsdText(state.OpenValue))
		fmt.Fprintf(out, "Base read to: block %d of %s\n", state.FinalizedBlock, searchSignerTimeText(state.FinalizedBlockTime))
		for _, engine := range sidecar.WebSearchEngines {
			today := searchSignerUsdText(state.TodayValues[engine])
			engineSettings := config.SearchEngines[engine]
			if engineSettings == nil {
				fmt.Fprintf(out, "%s: closed in this checkout's %s; signed today %s\n", engine, searchsignerhost.HostConfigFileName, today)
				continue
			}
			fmt.Fprintf(out, "%s: signed today %s of at most %s\n", engine, today, searchSignerUsdText(engineSettings.DayMaxValue))
		}
		if len(state.Facilitators) == 0 {
			fmt.Fprintf(out, "facilitators: none recorded, so an engine that makes an address for each search (%s) stays closed\n", sidecar.WebSearchEngineParallel)
		} else {
			fmt.Fprintf(out, "facilitators: %d recorded\n", len(state.Facilitators))
		}
		for _, list := range state.Lists {
			fmt.Fprintf(out, "list %s: fetched %s\n", list.Name, searchSignerTimeText(list.FetchTime))
		}
		return nil
	})
}

// What stops every payment, each with what lifts it.
func searchSignerStops(state *searchsigner.SearchSignerOperatorState, config *searchsigner.SearchSignerSettings) []string {
	stops := []string{}
	if state.WatcherStop != "" {
		stops = append(stops, fmt.Sprintf("its watcher stopped it at block %d: %s. Treat the payer key as leaked until the cause is known, then sidecarctl searchsigner resume", state.StopBlock, state.WatcherStop))
	}
	if state.ChainsStopped {
		stops = append(stops, "the platform's payments on its chains are stopped: sidecarctl compute chains")
	}
	if !config.Enabled {
		stops = append(stops, "signing_enabled is off in this checkout's "+searchsignerhost.HostConfigFileName)
	}
	if state.ListsStale {
		stops = append(stops, "a sanctions list was never fetched, or not for 72 hours: it signs again with the next good fetch")
	}
	return stops
}

// `sidecarctl searchsigner resume`.
func runSearchSignerResumeWithSettings(args []string, settings *searchSignerOperatorCommandSettings, out io.Writer) error {
	env, err := searchSignerCommandEnv("searchsigner resume", args)
	if err != nil {
		return err
	}
	return settings.run(env, func(ctx context.Context, store searchSignerOperatorCommandStore) error {
		state, err := store.State(ctx)
		if err != nil {
			return err
		}
		if state.WatcherStop != "" && state.FinalizedBlock < state.StopBlock {
			return fmt.Errorf("the signer has read Base's final blocks to %d and would stop again at block %d: run this again once status shows a later block, about half an hour after the stop; nothing was changed", state.FinalizedBlock, state.StopBlock)
		}
		stop, err := store.ClearWatcherStop(ctx)
		if err != nil {
			return err
		}
		if stop == "" {
			fmt.Fprintf(out, "%s: no stop of the signer's watcher stands: nothing was changed\n", env)
			return nil
		}
		fmt.Fprintf(out, "%s: cleared the watcher's stop, %s\n", env, stop)
		fmt.Fprintf(out, "restart searchsigner on each of its hosts: a running one keeps the stop until then\n")
		return nil
	})
}

// `sidecarctl searchsigner facilitator`.
func runSearchSignerFacilitatorWithSettings(args []string, settings *searchSignerOperatorCommandSettings, out io.Writer) error {
	positionals, err := parseSidecarctlArgs(flag.NewFlagSet("searchsigner facilitator", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(positionals) < 2 {
		return sidecarctlUsageErrorf("searchsigner facilitator takes an env and ls, add or rm")
	}
	env, action, rest := positionals[0], positionals[1], positionals[2:]
	var address sidecar.WebSearchAddress
	switch action {
	case "ls":
		if len(rest) != 0 {
			return sidecarctlUsageErrorf("searchsigner facilitator ls takes no address")
		}
	case "add", "rm":
		if len(rest) != 1 {
			return sidecarctlUsageErrorf("searchsigner facilitator %s takes one address", action)
		}
		if address, err = sidecar.ParseWebSearchAddress(strings.ToLower(rest[0])); err != nil {
			return sidecarctlUsageErrorf("%q is no address on Base: 0x and 40 hex digits", rest[0])
		}
		// letters in both cases are the address's own checksum
		if rest[0] != strings.ToLower(rest[0]) && rest[0] != address.ChecksumHex() {
			return sidecarctlUsageErrorf("%s fails its own checksum: a character of it was mistyped", rest[0])
		}
		if address == (sidecar.WebSearchAddress{}) {
			return sidecarctlUsageErrorf("the zero address settles nothing")
		}
	default:
		return sidecarctlUsageErrorf("searchsigner facilitator takes ls, add or rm, not %q", action)
	}
	return settings.run(env, func(ctx context.Context, store searchSignerOperatorCommandStore) error {
		switch action {
		case "add":
			if err := store.AddFacilitator(ctx, address); err != nil {
				return err
			}
			fmt.Fprintf(out, "%s: %s is a facilitator's address\n", env, address.ChecksumHex())
		case "rm":
			removed, err := store.RemoveFacilitator(ctx, address)
			if err != nil {
				return err
			}
			if !removed {
				fmt.Fprintf(out, "%s: %s was not recorded: nothing was changed\n", env, address.ChecksumHex())
				return nil
			}
			fmt.Fprintf(out, "%s: %s is no longer a facilitator's address\n", env, address.ChecksumHex())
		default:
			state, err := store.State(ctx)
			if err != nil {
				return err
			}
			for _, facilitator := range state.Facilitators {
				fmt.Fprintln(out, facilitator.ChecksumHex())
			}
			if len(state.Facilitators) == 0 {
				fmt.Fprintf(out, "%s: none recorded\n", env)
			}
		}
		return nil
	})
}
