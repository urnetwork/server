package main

// `bringyourctl network embed-starter` (EMBED1.md §6): the command line, the
// arguments, the dry run's commit line, and against the database a dry run
// that writes nothing and a commit that writes the plan once.

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func parseNetworkEmbedStarterCommandLine(args ...string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network", "embed-starter"}, args...), "test")
}

// Pure: a show, a set (with and without --months), a stop, and a commit of
// either parse; a commit needs an action and the digest, a set needs the
// client limit, and a set and a stop are exclusive.
func TestNetworkEmbedStarterCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	set := []string{"--network_id=" + networkId, "--monthly-bytes=1tib", "--client-limit=100000"}
	for _, args := range [][]string{
		{"--network_id=" + networkId},
		set,
		append(slices.Clone(set), "--months=6"),
		append(slices.Clone(set), "--commit", "--expect=digest"),
		{"--network_id=" + networkId, "--stop"},
		{"--network_id=" + networkId, "--stop", "--commit", "--expect=digest"},
	} {
		opts, err := parseNetworkEmbedStarterCommandLine(args...)
		if err != nil {
			t.Fatal(args, err)
		}
		network, _ := opts.Bool("network")
		embedStarter, _ := opts.Bool("embed-starter")
		embed, _ := opts.Bool("embed")
		clientLimitCommand, _ := opts.Bool("client-limit")
		networkIdValue, _ := opts.String("--network_id")
		if !network || !embedStarter || embed || clientLimitCommand || networkIdValue != networkId {
			t.Fatal("command line", args, opts)
		}
	}
	opts, err := parseNetworkEmbedStarterCommandLine(append(slices.Clone(set), "--months=6", "--commit", "--expect=digest")...)
	if err != nil {
		t.Fatal(err)
	}
	monthlyBytes, _ := opts.String("--monthly-bytes")
	clientLimit, _ := opts.String("--client-limit")
	months, _ := opts.String("--months")
	commit, _ := opts.Bool("--commit")
	expect, _ := opts.String("--expect")
	stop, _ := opts.Bool("--stop")
	if monthlyBytes != "1tib" || clientLimit != "100000" || months != "6" || !commit || expect != "digest" || stop {
		t.Fatal("set command line", opts)
	}

	for _, args := range [][]string{
		{},
		{"--network_id=" + networkId, "--commit", "--expect=digest"},
		append(slices.Clone(set), "--commit"),
		append(slices.Clone(set), "--expect=digest"),
		append(slices.Clone(set), "--stop"),
		{"--network_id=" + networkId, "--monthly-bytes=1tib"},
		{"--network_id=" + networkId, "--client-limit=100000"},
		{"--network_id=" + networkId, "--months=6"},
		{"--network_id=" + networkId, "--stop", "--months=6"},
	} {
		if _, err := parseNetworkEmbedStarterCommandLine(args...); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}

	// `network embed` is unchanged beside it
	if _, err := (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, []string{"network", "embed", "--network_id=" + networkId, "--enable", "--client-limit=5000"}, "test"); err != nil {
		t.Fatal(err)
	}
}

// Pure: the arguments parse into the action, with binary units and the
// default term; one that does not parse names its option.
func TestNetworkEmbedStarterArguments(t *testing.T) {
	networkId := server.NewId()
	args, err := parseNetworkEmbedStarterArgs(networkId.String(), "1tib", "100000", "", false)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args.Action, model.NetworkEmbedStarterSet)
	connect.AssertEqual(t, args.MonthlyByteCount, model.Tib)
	connect.AssertEqual(t, args.MonthlyByteCount, model.ByteCount(1_099_511_627_776))
	connect.AssertEqual(t, args.ClientLimit, 100_000)
	connect.AssertEqual(t, args.Months, networkEmbedStarterDefaultMonths)
	connect.AssertEqual(t, networkEmbedStarterDefaultMonths, 12)

	args, err = parseNetworkEmbedStarterArgs(networkId.String(), "1000000000000", "5000", "3", false)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args.MonthlyByteCount, model.ByteCount(1_000_000_000_000))
	connect.AssertEqual(t, args.Months, 3)

	args, err = parseNetworkEmbedStarterArgs(networkId.String(), "", "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args.Action, model.NetworkEmbedStarterStop)

	args, err = parseNetworkEmbedStarterArgs(networkId.String(), "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args.Action, model.NetworkEmbedStarterShow)

	for _, test := range []struct {
		networkId    string
		monthlyBytes string
		clientLimit  string
		months       string
		option       string
	}{
		{"not-an-id", "1tib", "100000", "", "--network_id"},
		{networkId.String(), "1TB", "100000", "", "--monthly-bytes"},
		{networkId.String(), "1tib", "lots", "", "--client-limit"},
		{networkId.String(), "1tib", "100000", "a year", "--months"},
	} {
		var stdout, stderr bytes.Buffer
		exit := runNetworkEmbedStarter(context.Background(), &stdout, &stderr, test.networkId, test.monthlyBytes, test.clientLimit, test.months, false, false, "")
		if exit != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), test.option) {
			t.Fatal("an unparsed argument", test, exit, stdout.String(), stderr.String())
		}
	}

	// a commit without an action runs nothing
	var stdout, stderr bytes.Buffer
	exit := runNetworkEmbedStarter(context.Background(), &stdout, &stderr, networkId.String(), "", "", "", false, true, "digest")
	if exit != 2 || stdout.Len() != 0 {
		t.Fatal("a commit without an action", exit, stdout.String(), stderr.String())
	}
}

// Pure: the dry run's commit line parses back to the same arguments.
func TestNetworkEmbedStarterCommitLineRoundTrips(t *testing.T) {
	networkId := server.NewId()
	for _, args := range []model.NetworkEmbedStarterArgs{
		{NetworkId: networkId, Action: model.NetworkEmbedStarterSet, MonthlyByteCount: model.Tib, Months: 12, ClientLimit: 100_000},
		{NetworkId: networkId, Action: model.NetworkEmbedStarterStop},
	} {
		line := networkEmbedStarterCommandLine(args) + " --commit --expect=digest"
		fields := strings.Fields(line)
		if fields[0] != "bringyourctl" || fields[1] != "network" || fields[2] != "embed-starter" {
			t.Fatal("commit line", line)
		}
		opts, err := parseNetworkEmbedStarterCommandLine(fields[3:]...)
		if err != nil {
			t.Fatal(line, err)
		}
		networkIdValue, _ := opts.String("--network_id")
		monthlyBytes, _ := opts.String("--monthly-bytes")
		clientLimit, _ := opts.String("--client-limit")
		months, _ := opts.String("--months")
		stop, _ := opts.Bool("--stop")
		parsed, err := parseNetworkEmbedStarterArgs(networkIdValue, monthlyBytes, clientLimit, months, stop)
		if err != nil {
			t.Fatal(line, err)
		}
		connect.AssertEqual(t, parsed, args)
	}
}

// Pure: the dry run's process is read only.
func TestNetworkEmbedStarterDryRunIsReadOnly(t *testing.T) {
	source, err := os.ReadFile("network_embed_starter.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "if !commit {\n\t\tserver.RequirePgReadOnly()\n\t}") {
		t.Fatal("the dry run does not make its process read only")
	}
}

var networkEmbedStarterCommitLinePattern = regexp.MustCompile(`(?m)^to write exactly this: (bringyourctl network embed-starter [^\n]*) --commit --expect=([0-9a-f]{64})$`)

// The dry run writes nothing and prints the commit line; that commit enables
// Embed, sets the client allowance and the monthly allowance, and grants the
// month, once; a second commit of the same digest writes nothing; a show
// prints the state.
func TestNetworkEmbedStarterCommand(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "embed-starter-command", server.NewId())
		// a fixed time in one month, so the dry run and the commit share it
		now := time.Date(2030, 1, 15, 10, 0, 0, 0, time.UTC)
		restoreNow := networkEmbedStarterNow
		networkEmbedStarterNow = func() time.Time { return now }
		defer func() { networkEmbedStarterNow = restoreNow }()

		var stdout, stderr bytes.Buffer
		exit := runNetworkEmbedStarter(ctx, &stdout, &stderr, networkId.String(), "1tib", "100000", "", false, false, "")
		output := stdout.String()
		if exit != 0 || stderr.Len() != 0 {
			t.Fatal("dry run", exit, output, stderr.String())
		}
		for _, want := range []string{
			"embed-starter: dry run (read only)",
			"embed not enabled, client limit 100 (default)",
			"monthly allowance: none",
			"  country: not given\n",
			"client limit 100000 (the top-level client limit and the concurrent connection limit)",
			"monthly allowance 1099511627776 (1tib) a month, term the commit's time to ",
			"this month's grant: 1099511627776 (1tib), the commit's time to ",
			"state write",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, output)
			}
		}
		match := networkEmbedStarterCommitLinePattern.FindStringSubmatch(output)
		if match == nil {
			t.Fatalf("no commit line:\n%s", output)
		}
		connect.AssertEqual(t, match[1], "bringyourctl network embed-starter --network_id="+networkId.String()+" --monthly-bytes=1099511627776 --client-limit=100000 --months=12")
		connect.AssertEqual(t, model.GetNetworkEmbedGrant(ctx, networkId) == nil, true)
		connect.AssertEqual(t, model.GetNetworkEmbed(ctx, networkId).Enabled, false)

		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedStarter(ctx, &stdout, &stderr, networkId.String(), "1099511627776", "100000", "12", false, true, match[2])
		output = stdout.String()
		if exit != 0 || stderr.Len() != 0 {
			t.Fatal("commit", exit, output, stderr.String())
		}
		for _, want := range []string{"embed-starter: commit", "granted: balance ", "written\n", "audit embed_starter event_id="} {
			if !strings.Contains(output, want) {
				t.Fatalf("the commit did not print %q:\n%s", want, output)
			}
		}
		embed := model.GetNetworkEmbed(ctx, networkId)
		connect.AssertEqual(t, embed.Enabled, true)
		connect.AssertEqual(t, embed.ClientLimit, 100_000)
		grant := model.GetNetworkEmbedGrant(ctx, networkId)
		connect.AssertEqual(t, grant.MonthlyByteCount, model.Tib)
		connect.AssertEqual(t, grant.BalanceId != nil, true)

		// the same digest again writes nothing
		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedStarter(ctx, &stdout, &stderr, networkId.String(), "1099511627776", "100000", "12", false, true, match[2])
		if exit != 1 || !strings.Contains(stdout.String(), "nothing was written") || !strings.Contains(stderr.String(), model.ErrNetworkEmbedStarterDigestMismatch.Error()) {
			t.Fatal("a repeated commit", exit, stdout.String(), stderr.String())
		}
		connect.AssertEqual(t, *model.GetNetworkEmbedGrant(ctx, networkId).BalanceId, *grant.BalanceId)

		// a show prints the state and the month's grant
		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedStarter(ctx, &stdout, &stderr, networkId.String(), "", "", "", false, false, "")
		output = stdout.String()
		if exit != 0 || stderr.Len() != 0 {
			t.Fatal("show", exit, output, stderr.String())
		}
		for _, want := range []string{
			"embed-starter: show (read only)",
			"embed enabled, client limit 100000 (Embed plan)",
			"monthly allowance: 1099511627776 (1tib) a month, term ",
			"(running), last month granted ",
			"last grant: balance " + grant.BalanceId.String(),
			"1099511627776 (1tib) of 1099511627776 (1tib) left",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("the show did not print %q:\n%s", want, output)
			}
		}
		if strings.Contains(output, "digest ") || strings.Contains(output, "to write exactly") {
			t.Fatalf("a show printed a digest:\n%s", output)
		}
	})
}
