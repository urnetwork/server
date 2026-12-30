package main

// `bringyourctl bash missing-commands`: the commands that scripts asked `ur bash` for and that it doesn't have, the most
// asked for first (model/missing_command_model.go), over the days --from to --to in UTC, both included; without them,
// the last 30 days. Names on the public list and counts alone: nothing says who reported. "other" is every name that
// isn't on the list. The process is read only.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Tunables of the command.
type bashMissingCommandsSettings struct {
	// The days shown when no --from is given, the last one included. Positive.
	Days int
}

// A new instance on every call.
func defaultBashMissingCommandsSettings() *bashMissingCommandsSettings {
	return &bashMissingCommandsSettings{
		Days: 30,
	}
}

// Returns the exit code: 0, 1 for a build without the table, and 2 for days that aren't any.
func bashMissingCommandsCommand(opts docopt.Opts, stdout io.Writer, stderr io.Writer) int {
	server.RequirePgReadOnly()
	from, _ := opts.String("--from")
	to, _ := opts.String("--to")
	return runBashMissingCommands(context.Background(), stdout, stderr, from, to, server.NowUtc(), defaultBashMissingCommandsSettings())
}

func runBashMissingCommands(
	ctx context.Context,
	stdout io.Writer,
	stderr io.Writer,
	from string,
	to string,
	now time.Time,
	settings *bashMissingCommandsSettings,
) int {
	minDay, maxDay, err := bashMissingCommandsDays(from, to, now, settings)
	if err != nil {
		fmt.Fprintf(stderr, "bash missing-commands: %s\n", err)
		return 2
	}
	if !server.MissingCommandLinked() {
		fmt.Fprintln(stderr, "bash missing-commands: this build doesn't have the table")
		return 1
	}
	fmt.Fprint(stdout, bashMissingCommandsText(model.GetMissingCommandTallies(ctx, minDay, maxDay), minDay, maxDay))
	return 0
}

// The first and the last day asked for.
func bashMissingCommandsDays(from string, to string, now time.Time, settings *bashMissingCommandsSettings) (minDay time.Time, maxDay time.Time, returnErr error) {
	maxDay = now.UTC().Truncate(24 * time.Hour)
	if to != "" {
		if maxDay, returnErr = time.Parse(time.DateOnly, to); returnErr != nil {
			return minDay, maxDay, fmt.Errorf("--to must be YYYY-MM-DD, not %q", to)
		}
	}
	minDay = maxDay.AddDate(0, 0, 1-settings.Days)
	if from != "" {
		if minDay, returnErr = time.Parse(time.DateOnly, from); returnErr != nil {
			return minDay, maxDay, fmt.Errorf("--from must be YYYY-MM-DD, not %q", from)
		}
	}
	if maxDay.Before(minDay) {
		return minDay, maxDay, fmt.Errorf("--from %s is after --to %s", minDay.Format(time.DateOnly), maxDay.Format(time.DateOnly))
	}
	return minDay, maxDay, nil
}

func bashMissingCommandsText(tallies []*model.MissingCommandTally, minDay time.Time, maxDay time.Time) string {
	b := &strings.Builder{}
	fmt.Fprintf(b, "commands missing in ur bash, %s to %s: %d\n", minDay.Format(time.DateOnly), maxDay.Format(time.DateOnly), len(tallies))
	if len(tallies) == 0 {
		return b.String()
	}
	w := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "command\ttimes\treports")
	for _, tally := range tallies {
		fmt.Fprintf(w, "%s\t%d\t%d\n", tally.Name, tally.MissingCount, tally.ReportCount)
	}
	w.Flush()
	return b.String()
}
