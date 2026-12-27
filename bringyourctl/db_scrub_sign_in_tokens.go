package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// `bringyourctl db scrub-sign-in-tokens` rewrites the Google, Apple, Microsoft
// and X identity tokens on the sign-in rows to what the server keeps of one, its
// subject and email (model/auth_sso_stored.go): the name, the picture's address
// and the signature go. With them it empties network_user.user_name where that is
// the name in one of the account's tokens. Without --apply it is a read-only dry
// run that counts, the tokens by table and provider. Run it after the release
// that stores only that is deployed everywhere people sign in or make a network
// (api), and again after a rollback of it. A stopped --apply is run again as it
// was: it passes over the rows it has rewritten.

// The largest --batch.
const dbScrubSignInTokensMaxBatch = 5000

// Runs the command line and returns the exit code.
func dbScrubSignInTokensCommand(opts docopt.Opts) int {
	batchStr, _ := opts.String("--batch")
	batchPauseStr, _ := opts.String("--batch-pause")
	apply, _ := opts.Bool("--apply")
	settings, err := parseDbScrubSignInTokensSettings(batchStr, batchPauseStr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "db scrub-sign-in-tokens: %s\n", err)
		return 1
	}
	// The dry run writes nothing to the database: its process is read only, so
	// PostgreSQL refuses any write on its path.
	if !apply {
		server.RequirePgReadOnly()
	}
	return runDbScrubSignInTokens(context.Background(), os.Stdout, os.Stderr, settings, apply)
}

func parseDbScrubSignInTokensSettings(batchStr string, batchPauseStr string) (*model.NetworkCreateAuditScrubSettings, error) {
	settings := model.DefaultStoredSsoTokenScrubSettings()
	if batchStr != "" {
		batch, err := strconv.Atoi(batchStr)
		if err != nil || batch <= 0 || dbScrubSignInTokensMaxBatch < batch {
			return nil, fmt.Errorf("--batch: %q is not a row count from 1 to %d", batchStr, dbScrubSignInTokensMaxBatch)
		}
		settings.BatchSize = batch
	}
	if batchPauseStr != "" {
		batchPause, err := time.ParseDuration(batchPauseStr)
		if err != nil || batchPause < 0 {
			return nil, fmt.Errorf("--batch-pause: %q is not a duration", batchPauseStr)
		}
		settings.BatchPause = batchPause
	}
	return settings, nil
}

// Runs the dry run or the apply and returns the exit code. Prints counts only,
// never an id, an email, a name or anything else of a row.
func runDbScrubSignInTokens(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	settings *model.NetworkCreateAuditScrubSettings,
	apply bool,
) int {
	start := time.Now()
	lastReport := start
	result, err := model.ScrubStoredSsoTokens(ctx, apply, settings, func(result *model.StoredSsoTokenScrubResult) {
		if time.Since(lastReport) < 10*time.Second {
			return
		}
		lastReport = time.Now()
		total := result.Total()
		fmt.Fprintf(stderr, "db scrub-sign-in-tokens: %d tokens to rewrite or rewritten so far\n", total.Rewrite)
	})
	switch {
	case err != nil && apply:
		fmt.Fprintf(stdout, "db scrub-sign-in-tokens STOPPED: what it rewrote stays; run the same command again to go on\n")
	case err != nil:
		fmt.Fprintf(stdout, "db scrub-sign-in-tokens DRY RUN STOPPED: nothing was changed; the counts are of a part\n")
	case apply:
		fmt.Fprintf(stdout, "db scrub-sign-in-tokens APPLY: done in %s\n", time.Since(start).Round(time.Second))
	default:
		fmt.Fprintf(stdout, "db scrub-sign-in-tokens DRY RUN: nothing was changed\n")
	}
	writeDbScrubSignInTokensCounts(stdout, result, apply)
	if err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return 1
	}
	total := result.Total()
	if !apply {
		if 0 < total.Rewrite {
			fmt.Fprintf(stdout, "to rewrite them: bringyourctl db scrub-sign-in-tokens%s --apply\n", dbScrubSignInTokensFlags(settings))
		}
		return 0
	}
	fmt.Fprintf(stdout, "[audit]db scrub-sign-in-tokens rewritten=%d names_emptied=%d held=%d unreadable=%d changed=%d\n", total.Rewrite, result.UserNames.Empty, total.Held, total.Unreadable, total.Changed)
	return 0
}

// The flags of the command that runs at the same pace.
func dbScrubSignInTokensFlags(settings *model.NetworkCreateAuditScrubSettings) string {
	defaults := model.DefaultStoredSsoTokenScrubSettings()
	flags := ""
	if settings.BatchSize != defaults.BatchSize {
		flags += " --batch=" + strconv.Itoa(settings.BatchSize)
	}
	if settings.BatchPause != defaults.BatchPause {
		flags += " --batch-pause=" + settings.BatchPause.String()
	}
	return flags
}

// Prints a line for each table and provider, and the sums that need a word.
func writeDbScrubSignInTokensCounts(out io.Writer, result *model.StoredSsoTokenScrubResult, apply bool) {
	rewrite, empty := "to rewrite", "to empty"
	if apply {
		rewrite, empty = "rewritten", "emptied"
	}
	if len(result.Counts) == 0 {
		fmt.Fprintf(out, "no sign-in row holds a token\n")
	}
	for _, count := range result.Counts {
		fmt.Fprintf(out, "  %s %s: %d %s, %d hold only the subject and email already, %d under a legal hold, %d unreadable\n",
			count.Table, count.AuthType, count.Rewrite, rewrite, count.Stored, count.Held, count.Unreadable)
	}
	total := result.Total()
	fmt.Fprintf(out, "tokens %s: %d\n", rewrite, total.Rewrite)
	fmt.Fprintf(out, "names %s in network_user.user_name, the same as in the account's token: %d\n", empty, result.UserNames.Empty)
	if 0 < total.Held {
		fmt.Fprintf(out, "left as they are, their network is under a legal hold: %d tokens, %d names; run again after it ends\n", total.Held, result.UserNames.Held)
	}
	if 0 < total.Unreadable {
		fmt.Fprintf(out, "left as they are, not readable as a token of their provider: %d\n", total.Unreadable)
	}
	if 0 < total.Changed || 0 < result.UserNames.Changed {
		fmt.Fprintf(out, "changed by somebody else meanwhile: %d tokens, %d names; run again\n", total.Changed, result.UserNames.Changed)
	}
}
