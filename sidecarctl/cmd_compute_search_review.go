// `sidecarctl compute search-review <env>`: the networks that the monitor's compute-search-volume-review counts and
// never names (DESIGN-COMPUTE §21.10; sidecar's computeservice/search_review.go): each network new to paying that
// reached its web search cap on each of its last days, which is what a stolen card spent on searches looks like. It
// reads the env WARP_ENV names and changes nothing; `compute search-cap` lowers a network's cap and `compute suspend`
// holds its compute.
//
//	network <id>, first paid <time>
//	  <day>  <searches> of <cap>

package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar/computeservice"
)

// How the command reaches its env and runs the review. A test replaces both.
type computeSearchReviewDeps struct {
	timeout time.Duration
	openEnv func(ctx context.Context, env string) (operator.Env, error)
	review  func(ctx context.Context, env operator.Env) ([]*computeservice.ComputeSearchVolumeFlag, error)
}

// The command's own: the ledger of the env named, and computeservice's review of it.
func defaultComputeSearchReviewDeps() *computeSearchReviewDeps {
	return &computeSearchReviewDeps{
		timeout: 2 * time.Minute,
		openEnv: openServerComputeLedgerEnv,
		review: func(ctx context.Context, env operator.Env) ([]*computeservice.ComputeSearchVolumeFlag, error) {
			review, err := computeservice.NewComputeSearchVolumeReview(&computeservice.ComputeSearchVolumeReviewArgs{Env: env})
			if err != nil {
				return nil, err
			}
			return review.Run(ctx)
		},
	}
}

// Registers compute search-review.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute search-review",
		usage:   "<env>",
		summary: "In the env WARP_ENV names: list the networks new to paying that reached their web search cap on each of their last days, for a look at the card behind them. It changes nothing.",
		run: func(args []string, out io.Writer) error {
			return runComputeSearchReview(context.Background(), args, defaultComputeSearchReviewDeps(), out)
		},
	})
}

// Reads the env named and lists on out what the review found. It writes nothing to the env.
func runComputeSearchReview(ctx context.Context, args []string, deps *computeSearchReviewDeps, out io.Writer) error {
	positionals, err := parseSidecarctlArgs(flag.NewFlagSet("compute search-review", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(positionals) != 1 || !computeLedgerEnvRegex.MatchString(positionals[0]) {
		return sidecarctlUsageErrorf("want the env's name, one directory under config/, got %q", positionals)
	}
	ctx, cancel := context.WithTimeout(ctx, deps.timeout)
	defer cancel()
	env, err := deps.openEnv(ctx, positionals[0])
	if err != nil {
		return err
	}
	flags, err := deps.review(ctx, env)
	if err != nil {
		return err
	}
	if len(flags) == 0 {
		fmt.Fprintln(out, "no network to look at")
		return nil
	}
	for _, found := range flags {
		fmt.Fprintf(out, "network %s, first paid %s\n", found.NetworkId, found.FirstPaidTime.UTC().Format(time.RFC3339))
		for i, day := range found.Days {
			fmt.Fprintf(out, "  %s  %d of %d\n", day.UTC().Format(time.DateOnly), found.Searches[i], found.Caps[i])
		}
	}
	return nil
}
