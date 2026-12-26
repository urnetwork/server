package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// `bringyourctl network reindex-names` indexes, in the network name search,
// each network whose entry is not its current name: renames before the search
// followed them left the entry on the old name, or none
// (model/network_name_index_backfill.go). Without --commit it is a read-only
// dry run that counts the networks of the scope by class, lists a sample of
// the networks to index by id, the rows indexing them writes, and prints the
// digest and the command that indexes exactly those. It prints network ids and
// counts only, never a network's name.

// The scope and pace of a run.
type networkReindexNamesOptions struct {
	// the scope's lower bound, exclusive; nil from the first network
	after *server.Id
	// the scope's upper bound, inclusive; nil for the dry run's default
	through  *server.Id
	settings *model.NetworkNameIndexBackfillSettings
}

// The networks to index a dry run lists by id, at most.
const networkReindexNamesSampleCount = 10

// The most networks one write batch may index: each network is a few
// statements in the batch's transaction.
const networkReindexNamesMaxBatch = 200

// Runs the command line and returns the exit code.
func networkReindexNamesCommand(opts docopt.Opts) int {
	afterStr, _ := opts.String("--after")
	throughStr, _ := opts.String("--through")
	batchStr, _ := opts.String("--batch")
	batchPauseStr, _ := opts.String("--batch-pause")
	maxNetworksStr, _ := opts.String("--max_networks")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	options, err := parseNetworkReindexNamesOptions(afterStr, throughStr, batchStr, batchPauseStr, maxNetworksStr, commit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "network reindex-names: %s\n", err)
		return 1
	}
	// The dry run writes nothing to the database: its process is read only, so
	// PostgreSQL refuses any write on its path.
	if !commit {
		server.RequirePgReadOnly()
	}
	return runNetworkReindexNames(context.Background(), os.Stdout, os.Stderr, options, commit, expect)
}

// The options of the command line; --commit needs --through.
func parseNetworkReindexNamesOptions(
	afterStr string,
	throughStr string,
	batchStr string,
	batchPauseStr string,
	maxNetworksStr string,
	commit bool,
) (*networkReindexNamesOptions, error) {
	options := &networkReindexNamesOptions{
		settings: model.DefaultNetworkNameIndexBackfillSettings(),
	}
	if afterStr != "" {
		after, err := server.ParseId(afterStr)
		if err != nil {
			return nil, fmt.Errorf("--after: %q is not a network id", afterStr)
		}
		options.after = &after
	}
	if throughStr != "" {
		through, err := server.ParseId(throughStr)
		if err != nil {
			return nil, fmt.Errorf("--through: %q is not a network id", throughStr)
		}
		options.through = &through
	}
	if commit && options.through == nil {
		return nil, errors.New("--commit needs --through, the scope the dry run printed")
	}
	if batchStr != "" {
		batch, err := strconv.Atoi(batchStr)
		if err != nil || batch <= 0 || networkReindexNamesMaxBatch < batch {
			return nil, fmt.Errorf("--batch: %q is not a network count from 1 to %d", batchStr, networkReindexNamesMaxBatch)
		}
		options.settings.BatchSize = batch
	}
	if batchPauseStr != "" {
		batchPause, err := time.ParseDuration(batchPauseStr)
		if err != nil || batchPause < 0 {
			return nil, fmt.Errorf("--batch-pause: %q is not a duration", batchPauseStr)
		}
		options.settings.BatchPause = batchPause
	}
	if maxNetworksStr != "" {
		maxNetworks, err := strconv.Atoi(maxNetworksStr)
		if err != nil || maxNetworks <= 0 {
			return nil, fmt.Errorf("--max_networks: %q is not a positive network count", maxNetworksStr)
		}
		options.settings.MaxNetworks = maxNetworks
	}
	return options, nil
}

// The flags of the command that runs the same scope and pace.
func networkReindexNamesFlags(options *networkReindexNamesOptions) string {
	defaults := model.DefaultNetworkNameIndexBackfillSettings()
	flags := ""
	if options.after != nil {
		flags += " --after=" + options.after.String()
	}
	if options.through != nil {
		flags += " --through=" + options.through.String()
	}
	if options.settings.BatchSize != defaults.BatchSize {
		flags += " --batch=" + strconv.Itoa(options.settings.BatchSize)
	}
	if options.settings.BatchPause != defaults.BatchPause {
		flags += " --batch-pause=" + options.settings.BatchPause.String()
	}
	if options.settings.MaxNetworks != defaults.MaxNetworks {
		flags += " --max_networks=" + strconv.Itoa(options.settings.MaxNetworks)
	}
	return flags
}

// Runs the dry run or the commit and returns the exit code. Prints ids and
// counts only, never a network's name.
func runNetworkReindexNames(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	options *networkReindexNamesOptions,
	commit bool,
	expect string,
) int {
	lastCensusReport := time.Time{}
	progress := func(progress model.NetworkNameIndexBackfillProgress) {
		switch progress.Stage {
		case "census":
			if time.Since(lastCensusReport) < 10*time.Second {
				return
			}
			lastCensusReport = time.Now()
			fmt.Fprintf(stderr, "network reindex-names: census read through %s, %d networks, %d to index\n", progress.NetworkId, progress.Count, progress.Total)
		case "index":
			fmt.Fprintf(stdout, "  %s indexed %d of %d networks (committed through %s)\n", time.Now().UTC().Format("15:04:05Z"), progress.Count, progress.Total, progress.NetworkId)
		}
	}

	if !commit {
		if options.through == nil {
			through, found, err := model.NetworkNameIndexBackfillDefaultThrough(ctx, options.settings)
			if err != nil {
				fmt.Fprintf(stderr, "%s\n", err)
				return 1
			}
			if !found {
				fmt.Fprintf(stdout, "network reindex-names DRY RUN: no network was created %s or longer ago; nothing to index\n", options.settings.SettleMargin)
				return 0
			}
			options.through = &through
		}
		census, err := model.CensusNetworkNameIndex(ctx, options.after, *options.through, options.settings, progress)
		if err != nil {
			fmt.Fprintf(stderr, "%s\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "network reindex-names DRY RUN: nothing was changed\n")
		writeNetworkReindexNamesCensus(stdout, census)
		fmt.Fprintf(stdout, "to index exactly these: bringyourctl network reindex-names%s --commit --expect=%s\n", networkReindexNamesFlags(options), census.Digest)
		return 0
	}

	start := time.Now()
	result, err := model.ApplyNetworkNameIndexBackfill(ctx, options.after, *options.through, expect, options.settings, progress)
	if err != nil {
		switch {
		case errors.Is(err, model.ErrNetworkNameIndexBackfillDigestMismatch) && result != nil && result.Census != nil:
			fmt.Fprintf(stdout, "network reindex-names COMMIT REFUSED: nothing was changed; the networks as they are now:\n")
			writeNetworkReindexNamesCensus(stdout, result.Census)
		case result != nil && result.LastNetworkId != nil:
			fmt.Fprintf(stdout, "network reindex-names STOPPED after indexing %d networks, committed through %s\n", result.IndexedCount, result.LastNetworkId)
			fmt.Fprintf(stdout, "to go on, dry run again: bringyourctl network reindex-names --after=%s --through=%s\n", result.LastNetworkId, options.through)
		case result != nil && result.Census != nil:
			fmt.Fprintf(stdout, "network reindex-names STOPPED before indexing any network\n")
		}
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "network reindex-names COMMIT: indexed %d of %d networks in %s\n", result.IndexedCount, len(result.Census.NetworkIds), time.Since(start).Round(time.Second))
	fmt.Fprintf(stdout, "[audit]network reindex-names digest=%s after=%s through=%s indexed=%d\n", expect, networkReindexNamesIdString(options.after), options.through, result.IndexedCount)
	if result.StoppedAtMax {
		fmt.Fprintf(stdout, "network reindex-names STOPPED at --max_networks=%d, committed through %s\n", options.settings.MaxNetworks, result.LastNetworkId)
		fmt.Fprintf(stdout, "to go on, dry run again: bringyourctl network reindex-names --after=%s --through=%s\n", result.LastNetworkId, options.through)
	}
	return 0
}

// Prints the scope, the count of each class, the networks to index and a
// sample of them by id, the rows indexing them writes, and the digest.
func writeNetworkReindexNamesCensus(out io.Writer, census *model.NetworkNameIndexBackfillCensus) {
	fmt.Fprintf(out, "scope: network ids after %s through %s\n", networkReindexNamesIdString(census.After), census.Through)
	readCount := 0
	for _, class := range model.NetworkNameIndexClasses() {
		readCount += census.ClassCounts[class]
	}
	fmt.Fprintf(out, "networks read: %d\n", readCount)
	for _, class := range model.NetworkNameIndexClasses() {
		fmt.Fprintf(out, "  %s: %d (%s)\n", class, census.ClassCounts[class], networkReindexNamesClassMeaning(class))
	}
	fmt.Fprintf(out, "networks to index: %d (stale %d, missing %d)\n", len(census.NetworkIds), census.ClassCounts[model.NetworkNameIndexClassStale], census.ClassCounts[model.NetworkNameIndexClassMissing])
	fmt.Fprintf(out, "rows to write: %d (search_value %d, search_projection %d, search_value_update %d)\n", census.ValueRowCount+census.ProjectionRowCount+census.UpdateRowCount, census.ValueRowCount, census.ProjectionRowCount, census.UpdateRowCount)
	for i, networkId := range census.NetworkIds {
		if i == networkReindexNamesSampleCount {
			fmt.Fprintf(out, "  ... and %d more\n", len(census.NetworkIds)-i)
			break
		}
		fmt.Fprintf(out, "  %s %s\n", networkId, census.Classes[i])
	}
	fmt.Fprintf(out, "digest: %s\n", census.Digest)
}

// What a class means, as the census report says it.
func networkReindexNamesClassMeaning(class model.NetworkNameIndexClass) string {
	switch class {
	case model.NetworkNameIndexClassCurrent:
		return "indexed under its name"
	case model.NetworkNameIndexClassStale:
		return "indexed under another name: to index"
	case model.NetworkNameIndexClassMissing:
		return "not indexed: to index"
	case model.NetworkNameIndexClassGuest:
		return "a guest's, never indexed: left"
	case model.NetworkNameIndexClassDrawn:
		return "a seedphrase sign-up's drawn name, which sign-up does not index: left"
	case model.NetworkNameIndexClassProber:
		return "a prober's machine network: left"
	default:
		return ""
	}
}

// The id, or "start" for none.
func networkReindexNamesIdString(networkId *server.Id) string {
	if networkId == nil {
		return "start"
	}
	return networkId.String()
}
