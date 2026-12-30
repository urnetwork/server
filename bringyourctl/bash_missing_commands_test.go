package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Pure: both days are optional.
func TestBashMissingCommandsCommandLine(t *testing.T) {
	for _, args := range [][]string{
		{"bash", "missing-commands"},
		{"bash", "missing-commands", "--from=2026-12-01", "--to=2026-12-28"},
	} {
		opts, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
		if err != nil {
			t.Fatal(args, err)
		}
		bash, _ := opts.Bool("bash")
		missingCommands, _ := opts.Bool("missing-commands")
		from, _ := opts.String("--from")
		to, _ := opts.String("--to")
		if !bash || !missingCommands || (from == "2026-12-01") != (len(args) == 4) || (to == "2026-12-28") != (len(args) == 4) {
			t.Fatal("command line", args, from, to)
		}
	}
}

// Pure: the days asked for, 30 without them.
func TestBashMissingCommandsDays(t *testing.T) {
	now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
	for _, c := range []struct{ from, to, want string }{
		{want: "2026-11-29 2026-12-28"},
		{to: "2026-12-10", want: "2026-11-11 2026-12-10"},
		{from: "2026-12-01", want: "2026-12-01 2026-12-28"},
		{from: "2026-12-01", to: "2026-12-01", want: "2026-12-01 2026-12-01"},
		{from: "2026-12-02", to: "2026-12-01", want: "error"},
		{from: "yesterday", want: "error"},
		{to: "2026-13-01", want: "error"},
	} {
		minDay, maxDay, err := bashMissingCommandsDays(c.from, c.to, now, defaultBashMissingCommandsSettings())
		got := minDay.Format(time.DateOnly) + " " + maxDay.Format(time.DateOnly)
		if err != nil {
			got = "error"
		}
		if got != c.want {
			t.Errorf("--from=%q --to=%q: %s, want %s", c.from, c.to, got, c.want)
		}
	}
}

// Pure: the most asked for first, as the model answers them.
func TestBashMissingCommandsText(t *testing.T) {
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	text := bashMissingCommandsText([]*model.MissingCommandTally{
		{Name: "ffmpeg", MissingCount: 70, ReportCount: 9},
		{Name: model.MissingCommandOther, MissingCount: 12, ReportCount: 1},
	}, day, day)
	want := `commands missing in ur bash, 2026-12-28 to 2026-12-28: 2
command  times  reports
ffmpeg   70     9
other    12     1
`
	if text != want {
		t.Errorf("the text is\n%s\nwant\n%s", text, want)
	}
	if text := bashMissingCommandsText(nil, day, day); text != "commands missing in ur bash, 2026-12-28 to 2026-12-28: 0\n" {
		t.Errorf("no names: %q", text)
	}
}

// DB-backed: the command reads the tally where the build has it, and says so where it doesn't.
func TestBashMissingCommandsReadsTheTally(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, 12, 28, 20, 0, 0, 0, time.UTC)
		run := func(from string) (int, string, string) {
			stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
			code := runBashMissingCommands(ctx, stdout, stderr, from, "", now, defaultBashMissingCommandsSettings())
			return code, stdout.String(), stderr.String()
		}
		if code, stdout, stderr := run("yesterday"); code != 2 || stdout != "" || !strings.Contains(stderr, "--from") {
			t.Fatalf("no day: %d %q %q", code, stdout, stderr)
		}
		if !server.MissingCommandLinked() {
			if code, stdout, stderr := run(""); code != 1 || stdout != "" || !strings.Contains(stderr, "table") {
				t.Fatalf("without the table: %d %q %q", code, stdout, stderr)
			}
			return
		}
		model.AddMissingCommands(ctx, now, map[string]int64{"ffmpeg": 3})
		model.AddMissingCommands(ctx, now.AddDate(0, 0, -30), map[string]int64{"jq": 5})
		if code, stdout, stderr := run(""); code != 0 || stderr != "" || !strings.Contains(stdout, "ffmpeg   3      1\n") || strings.Contains(stdout, "jq") {
			t.Fatalf("the last 30 days: %d %q %q", code, stdout, stderr)
		}
		if code, stdout, _ := run("2026-11-28"); code != 0 || !strings.Contains(stdout, "jq       5      1\nffmpeg   3      1\n") {
			t.Fatalf("from the day before them: %d %q", code, stdout)
		}
	})
}
