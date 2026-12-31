package main

// The owner's self-serve Embed commands (EMBED1.md §7): the command lines,
// the arguments and the offer's defaults, the dry run's commit line, and
// against the database a dry run that writes nothing, a commit that writes
// the decision once, and the list.

import (
	"bytes"
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func parseNetworkEmbedRequestCommandLine(args ...string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, append([]string{"network"}, args...), "test")
}

// Pure: the list (with and without a status), an approval (with the default
// offer, with an offer, and committed) and a decline (and committed) parse to
// their commands; a commit needs its digest.
func TestNetworkEmbedRequestCommandLines(t *testing.T) {
	networkId := server.NewId().String()
	for _, c := range []struct {
		args    []string
		command string
	}{
		{args: []string{"embed-requests"}, command: "embed-requests"},
		{args: []string{"embed-requests", "--status=pending"}, command: "embed-requests"},
		{args: []string{"embed-approve", "--network_id=" + networkId}, command: "embed-approve"},
		{args: []string{"embed-approve", "--network_id=" + networkId, "--client-limit=50000", "--monthly-bytes=5tb", "--months=6"}, command: "embed-approve"},
		{args: []string{"embed-approve", "--network_id=" + networkId, "--commit", "--expect=digest"}, command: "embed-approve"},
		{args: []string{"embed-decline", "--network_id=" + networkId}, command: "embed-decline"},
		{args: []string{"embed-decline", "--network_id=" + networkId, "--commit", "--expect=digest"}, command: "embed-decline"},
	} {
		opts, err := parseNetworkEmbedRequestCommandLine(c.args...)
		if err != nil {
			t.Fatal(c.args, err)
		}
		for _, command := range []string{"embed-requests", "embed-approve", "embed-decline", "embed", "embed-starter"} {
			value, _ := opts.Bool(command)
			if value != (command == c.command) {
				t.Fatal("command line", c.args, command, value)
			}
		}
	}
	if _, err := parseNetworkEmbedRequestCommandLine("embed-approve", "--network_id="+networkId, "--commit"); err == nil {
		t.Fatal("a commit without its digest parsed")
	}
	if _, err := parseNetworkEmbedRequestCommandLine("embed-decline", "--network_id="+networkId, "--months=3"); err == nil {
		t.Fatal("a decline with an offer parsed")
	}
}

// Pure: an approval's offer defaults to 100,000 clients, 10 TB a month and 3
// months; a decline takes only the network.
func TestNetworkEmbedDecisionArguments(t *testing.T) {
	networkId := server.NewId()
	args, err := parseNetworkEmbedDecisionArgs(model.NetworkEmbedDecisionApprove, networkId.String(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args, model.NetworkEmbedDecisionArgs{
		NetworkId:        networkId,
		Action:           model.NetworkEmbedDecisionApprove,
		ClientLimit:      100_000,
		MonthlyByteCount: 10_000_000_000_000,
		Months:           3,
	})
	args, err = parseNetworkEmbedDecisionArgs(model.NetworkEmbedDecisionApprove, networkId.String(), "50000", "5tb", "6")
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args.ClientLimit, 50_000)
	connect.AssertEqual(t, args.MonthlyByteCount, model.ByteCount(5_000_000_000_000))
	connect.AssertEqual(t, args.Months, 6)
	args, err = parseNetworkEmbedDecisionArgs(model.NetworkEmbedDecisionDecline, networkId.String(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, args, model.NetworkEmbedDecisionArgs{NetworkId: networkId, Action: model.NetworkEmbedDecisionDecline})
	for _, bad := range [][]string{
		{"not-an-id", "", "", ""},
		{networkId.String(), "many", "", ""},
		{networkId.String(), "", "lots", ""},
		{networkId.String(), "", "", "three"},
	} {
		if _, err := parseNetworkEmbedDecisionArgs(model.NetworkEmbedDecisionApprove, bad[0], bad[1], bad[2], bad[3]); err == nil {
			t.Fatal("arguments parsed", bad)
		}
	}
}

// Pure: an offer's monthly data is a byte count or a decimal amount; binary
// units are refused.
func TestNetworkEmbedOfferByteCount(t *testing.T) {
	for value, want := range map[string]model.ByteCount{
		"10000000000000": 10_000_000_000_000,
		"10tb":           10_000_000_000_000,
		"10TB":           10_000_000_000_000,
		"1.5tb":          1_500_000_000_000,
		"500gb":          500_000_000_000,
	} {
		byteCount, err := parseNetworkEmbedOfferByteCount(value)
		if err != nil || byteCount != want {
			t.Errorf("%q = %d %v, want %d", value, byteCount, err, want)
		}
	}
	for _, value := range []string{"1tib", "500gib", "ten", ""} {
		if _, err := parseNetworkEmbedOfferByteCount(value); err == nil {
			t.Errorf("%q parsed", value)
		}
	}
}

// Pure: the dry run's commit line parses back to the same arguments.
func TestNetworkEmbedDecisionCommitLineRoundTrips(t *testing.T) {
	networkId := server.NewId()
	for _, args := range []model.NetworkEmbedDecisionArgs{
		{NetworkId: networkId, Action: model.NetworkEmbedDecisionApprove, ClientLimit: 100_000, MonthlyByteCount: 10_000_000_000_000, Months: 3},
		{NetworkId: networkId, Action: model.NetworkEmbedDecisionDecline},
	} {
		line := networkEmbedDecisionCommandLine(args) + " --commit --expect=digest"
		fields := strings.Fields(line)
		if fields[0] != "bringyourctl" || fields[1] != "network" {
			t.Fatal("commit line", line)
		}
		opts, err := parseNetworkEmbedRequestCommandLine(fields[2:]...)
		if err != nil {
			t.Fatal(line, err)
		}
		networkIdValue, _ := opts.String("--network_id")
		clientLimit, _ := opts.String("--client-limit")
		monthlyBytes, _ := opts.String("--monthly-bytes")
		months, _ := opts.String("--months")
		parsed, err := parseNetworkEmbedDecisionArgs(args.Action, networkIdValue, clientLimit, monthlyBytes, months)
		if err != nil {
			t.Fatal(line, err)
		}
		connect.AssertEqual(t, parsed, args)
	}
}

// Pure: the list's and the dry run's processes are read only.
func TestNetworkEmbedDecisionDryRunIsReadOnly(t *testing.T) {
	source, err := os.ReadFile("network_embed_request.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(source), "if !commit {\n\t\tserver.RequirePgReadOnly()\n\t}") {
		t.Fatal("the dry run does not make its process read only")
	}
	if !strings.Contains(string(source), "// a list writes nothing: its process is read only\n\tserver.RequirePgReadOnly()") {
		t.Fatal("the list does not make its process read only")
	}
}

var networkEmbedDecisionCommitLinePattern = regexp.MustCompile(`(?m)^to write exactly this: (bringyourctl network embed-[a-z]+ [^\n]*) --commit --expect=([0-9a-f]{64})$`)

// The approval's dry run writes nothing and prints its commit line; that
// commit stores the default offer once, a second commit of the same digest
// writes nothing, and the list shows the offer. A decline then clears it.
func TestNetworkEmbedDecisionCommands(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "embed-decision-command", userId)
		signin := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "embed-decision-command", false, false))
		if result, err := model.RequestNetworkEmbed(&model.NetworkEmbedRequestArgs{
			AppName:              "Synthetic App",
			Website:              "https://app.synthetic.example",
			UseCase:              "Private browsing for the app's users.",
			ExpectedMonthlyUsers: 40_000,
			ExpectedMonthlyBytes: 2_000_000_000_000,
			CountryCode:          "de",
			ContactEmail:         "owner@app.synthetic.example",
		}, signin); err != nil || result.Error != nil {
			t.Fatal("request", result, err)
		}
		now := server.NowUtc()
		restoreNow := networkEmbedDecisionNow
		networkEmbedDecisionNow = func() time.Time { return now }
		defer func() { networkEmbedDecisionNow = restoreNow }()

		var stdout, stderr bytes.Buffer
		exit := runNetworkEmbedDecision(ctx, &stdout, &stderr, model.NetworkEmbedDecisionApprove, networkId.String(), "", "", "", false, "")
		output := stdout.String()
		if exit != 0 || stderr.Len() != 0 {
			t.Fatal("dry run", exit, output, stderr.String())
		}
		for _, want := range []string{
			"embed-approve: dry run (read only)",
			`app "Synthetic App", website https://app.synthetic.example`,
			"expected 40000 monthly users and 2000000000000 (2 TB) a month",
			"  country: Germany (DE), contact email: owner@app.synthetic.example",
			"status requested",
			"a commit approves the request with the offer: client limit 100000, 10000000000000 (10 TB) a month, 3 months from acceptance, terms v1",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, output)
			}
		}
		match := networkEmbedDecisionCommitLinePattern.FindStringSubmatch(output)
		if match == nil {
			t.Fatalf("no commit line:\n%s", output)
		}
		connect.AssertEqual(t, match[1], "bringyourctl network embed-approve --network_id="+networkId.String()+" --client-limit=100000 --monthly-bytes=10000000000000 --months=3")
		connect.AssertEqual(t, model.GetNetworkEmbed(ctx, networkId).Status, model.NetworkEmbedStatusRequested)

		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedDecision(ctx, &stdout, &stderr, model.NetworkEmbedDecisionApprove, networkId.String(), "100000", "10000000000000", "3", true, match[2])
		output = stdout.String()
		if exit != 0 || stderr.Len() != 0 {
			t.Fatal("commit", exit, output, stderr.String())
		}
		for _, want := range []string{"embed-approve: commit", "written\n", "audit embed_approve event_id=", "offer=100000/10000000000000/3/v1"} {
			if !strings.Contains(output, want) {
				t.Fatalf("the commit did not print %q:\n%s", want, output)
			}
		}
		embed := model.GetNetworkEmbed(ctx, networkId)
		connect.AssertEqual(t, embed.Status, model.NetworkEmbedStatusApproved)
		connect.AssertEqual(t, embed.Offer.MonthlyBytes, model.ByteCount(10_000_000_000_000))

		// the same digest again writes nothing
		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedDecision(ctx, &stdout, &stderr, model.NetworkEmbedDecisionApprove, networkId.String(), "100000", "10000000000000", "3", true, match[2])
		if exit != 1 || !strings.Contains(stdout.String(), "nothing was written") || !strings.Contains(stderr.String(), model.ErrNetworkEmbedDecisionDigestMismatch.Error()) {
			t.Fatal("a repeated commit", exit, stdout.String(), stderr.String())
		}

		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedRequests(ctx, &stdout, &stderr, model.EmbedRequestApproved)
		output = stdout.String()
		if exit != 0 || stderr.Len() != 0 {
			t.Fatal("list", exit, output, stderr.String())
		}
		for _, want := range []string{
			"embed-requests: ",
			"network " + networkId.String() + ` "embed-decision-command"`,
			": approved, requested ",
			"offer: client limit 100000, 10000000000000 (10 TB) a month, 3 months from acceptance, terms v1",
		} {
			if !strings.Contains(output, want) {
				t.Fatalf("the list did not print %q:\n%s", want, output)
			}
		}
		if exit := runNetworkEmbedRequests(ctx, &stdout, &stderr, "unknown"); exit != 2 {
			t.Fatal("an unknown status listed", exit)
		}

		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedDecision(ctx, &stdout, &stderr, model.NetworkEmbedDecisionDecline, networkId.String(), "", "", "", false, "")
		match = networkEmbedDecisionCommitLinePattern.FindStringSubmatch(stdout.String())
		if exit != 0 || match == nil {
			t.Fatal("decline dry run", exit, stdout.String(), stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		exit = runNetworkEmbedDecision(ctx, &stdout, &stderr, model.NetworkEmbedDecisionDecline, networkId.String(), "", "", "", true, match[2])
		if exit != 0 || !strings.Contains(stdout.String(), "audit embed_decline event_id=") {
			t.Fatal("decline commit", exit, stdout.String(), stderr.String())
		}
		embed = model.GetNetworkEmbed(ctx, networkId)
		connect.AssertEqual(t, embed.Status, model.NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, embed.Offer == nil, true)
	})
}
