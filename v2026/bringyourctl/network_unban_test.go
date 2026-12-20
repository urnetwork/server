package main

// `bringyourctl network unban` (network_unban.go): the dry run, the
// digest-bound commit that lifts a network's ban by its reason and records it,
// and its refusals. Every network is synthetic.

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

var networkUnbanCommitLine = regexp.MustCompile(`--commit --expect=([0-9a-f]{16})\n`)

func networkUnbanTestRun(t testing.TB, args []string) (exit int, stdout string, stderr string) {
	opts, err := parseUpgradePlanArgs(args)
	if err != nil {
		t.Fatal(args, err)
	}
	t.Cleanup(server.Testing_ReleasePgReadOnly)
	var out, errOut bytes.Buffer
	exit = networkUnbanCommand(opts, &out, &errOut)
	server.Testing_ReleasePgReadOnly()
	return exit, out.String(), errOut.String()
}

// A new network and its admin user, banned for reason when reason is not
// empty.
func networkUnbanTestNetwork(t testing.TB, ctx context.Context, name string, reason string) (networkId server.Id, userId server.Id) {
	networkId = server.NewId()
	userId = server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name+"-"+networkId.String()[24:], userId)
	if reason != "" && !model.BanNetwork(ctx, networkId, reason) {
		t.Fatal("the test ban was not recorded", networkId)
	}
	return
}

func networkUnbanTestSignIn(ctx context.Context, networkId server.Id, userId server.Id) error {
	_, err := session.MintNetworkSession(ctx, session.NewByJwt(networkId, userId, "network-unban", false, false), "password")
	return err
}

func networkUnbanTestBanCount(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_ban WHERE network_id = $1`, networkId).Scan(&count))
	})
	return
}

func networkUnbanTestAuditCount(ctx context.Context, networkId server.Id) (count int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT count(*) FROM audit_network_event WHERE network_id = $1 AND event_type = $2`,
			networkId,
			model.AuditEventTypeNetworkUnbanned,
		).Scan(&count))
	})
	return
}

// The unban parses as a dry run and with a commit; it needs the network and
// the reason, and --commit needs --expect.
func TestNetworkUnbanCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	for _, args := range [][]string{
		{"network", "unban", "--network_id=" + networkId, "--reason=hosted_proxy_smtp"},
		{"network", "unban", "--reason=hosted_proxy_smtp", "--network_id=" + networkId, "--commit", "--expect=0123456789abcdef"},
	} {
		opts, err := parseUpgradePlanArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		network, _ := opts.Bool("network")
		unban, _ := opts.Bool("unban")
		parsedNetworkId, _ := opts.String("--network_id")
		reason, _ := opts.String("--reason")
		if !network || !unban || parsedNetworkId != networkId || reason != "hosted_proxy_smtp" {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"network", "unban", "--network_id=" + networkId},
		{"network", "unban", "--reason=hosted_proxy_smtp"},
		{"network", "unban", "--network_id=" + networkId, "--reason=hosted_proxy_smtp", "--commit"},
		{"network", "unban", "--network_id=" + networkId, "--reason=hosted_proxy_smtp", "--expect=0123456789abcdef"},
	} {
		if _, err := parseUpgradePlanArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
}

// A network banned for hosted_proxy_smtp: the dry run prints the ban, no
// active hosted proxy and the row to remove, and writes nothing, so the
// network still cannot sign in; the commit removes exactly that row, records
// one network_unbanned audit event and prints the audit line, and the network
// signs in again. Another banned network keeps its ban, and the same commit
// again is refused, the ban being gone.
func TestNetworkUnbanLiftsTheBanItsDryRunPrinted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, userId := networkUnbanTestNetwork(t, ctx, "network-unban", model.NetworkBanReasonHostedProxySmtp)
		otherId, otherUserId := networkUnbanTestNetwork(t, ctx, "network-unban-other", model.NetworkBanReasonHostedProxySmtp)
		for _, ids := range [][2]server.Id{{networkId, userId}, {otherId, otherUserId}} {
			var refusal *session.SessionError
			if err := networkUnbanTestSignIn(ctx, ids[0], ids[1]); !errors.As(err, &refusal) || refusal.Code != "network_banned" {
				t.Fatal("a banned network's sign-in", ids[0], err)
			}
		}
		args := []string{"network", "unban", "--network_id=" + networkId.String(), "--reason=" + model.NetworkBanReasonHostedProxySmtp}

		exit, stdout, stderr := networkUnbanTestRun(t, args)
		match := networkUnbanCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || stderr != "" || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		for _, want := range []string{
			"network unban: dry run (read only) at ",
			"network " + networkId.String() + " (network-unban-",
			"ban: reason hosted_proxy_smtp, at ",
			"active hosted proxies: 0 ",
			"remove the network_ban row (network " + networkId.String() + ", reason hosted_proxy_smtp, at ",
			"state unban\n",
			"to lift exactly this ban: bringyourctl network unban --network_id=" + networkId.String() + " --reason=hosted_proxy_smtp --commit --expect=",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the dry run did not print %q:\n%s", want, stdout)
			}
		}
		if networkUnbanTestBanCount(ctx, networkId) != 1 || networkUnbanTestAuditCount(ctx, networkId) != 0 || !model.NetworkBanned(ctx, networkId) {
			t.Fatal("the dry run wrote")
		}

		commitArgs := append(append([]string{}, args...), "--commit", "--expect="+match[1])
		exit, stdout, stderr = networkUnbanTestRun(t, commitArgs)
		if exit != 0 || stderr != "" {
			t.Fatal("commit", exit, stdout, stderr)
		}
		for _, want := range []string{
			"network unban: commit at ",
			"removed: network_ban network " + networkId.String() + " reason hosted_proxy_smtp ban_time ",
			"audit network_unbanned event_id=",
			" network_id=" + networkId.String() + " reason=hosted_proxy_smtp ban_time=",
			" digest=" + match[1] + "\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("the commit did not print %q:\n%s", want, stdout)
			}
		}
		if networkUnbanTestBanCount(ctx, networkId) != 0 || model.NetworkBanned(ctx, networkId) {
			t.Fatal("the commit left the ban")
		}
		if count := networkUnbanTestAuditCount(ctx, networkId); count != 1 {
			t.Fatal("audit events", count)
		}
		// the network_banned check passes
		if err := networkUnbanTestSignIn(ctx, networkId, userId); err != nil {
			t.Fatal("the unbanned network's sign-in", err)
		}

		// another network's ban is untouched
		var refusal *session.SessionError
		if err := networkUnbanTestSignIn(ctx, otherId, otherUserId); !errors.As(err, &refusal) || refusal.Code != "network_banned" {
			t.Fatal("the other network's sign-in", err)
		}
		if networkUnbanTestBanCount(ctx, otherId) != 1 || networkUnbanTestAuditCount(ctx, otherId) != 0 {
			t.Fatal("the commit changed another network's ban")
		}

		// the same commit again: the ban is gone
		exit, stdout, stderr = networkUnbanTestRun(t, commitArgs)
		if exit != 1 || !strings.Contains(stdout, "refused: the network has no ban\n") || !strings.Contains(stderr, errNetworkUnbanRefused.Error()) || networkUnbanTestAuditCount(ctx, networkId) != 1 {
			t.Fatal("a repeated commit", exit, stdout, stderr)
		}
	})
}

// Refused, writing nothing: a reason that is not the ban's, in the dry run
// and in a commit; a network with no ban; and a commit whose digest is not
// the ban's now. An empty reason does not parse.
func TestNetworkUnbanRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		bannedId, bannedUserId := networkUnbanTestNetwork(t, ctx, "network-unban-refused", model.NetworkBanReasonHostedProxySmtp)
		unbannedId, _ := networkUnbanTestNetwork(t, ctx, "network-unban-none", "")

		for _, c := range []struct {
			name      string
			networkId server.Id
			reason    string
			refusal   string
		}{
			{"another reason", bannedId, "another_reason", "refused: the network's ban has reason hosted_proxy_smtp, not another_reason\n"},
			{"no ban", unbannedId, model.NetworkBanReasonHostedProxySmtp, "refused: the network has no ban\n"},
		} {
			args := []string{"network", "unban", "--network_id=" + c.networkId.String(), "--reason=" + c.reason}
			exit, stdout, stderr := networkUnbanTestRun(t, args)
			if exit != 1 || !strings.Contains(stdout, c.refusal) || strings.Contains(stdout, "digest ") || !strings.Contains(stderr, errNetworkUnbanRefused.Error()) {
				t.Fatalf("%s: exit %d, want the refusal %q\n%s\n%s", c.name, exit, c.refusal, stdout, stderr)
			}
			exit, _, stderr = networkUnbanTestRun(t, append(args, "--commit", "--expect=0123456789abcdef"))
			if exit != 1 || !strings.Contains(stderr, errNetworkUnbanRefused.Error()) {
				t.Fatalf("%s: a commit was not refused: exit %d\n%s", c.name, exit, stderr)
			}
		}

		// a commit whose digest is not the ban's now
		args := []string{"network", "unban", "--network_id=" + bannedId.String(), "--reason=" + model.NetworkBanReasonHostedProxySmtp}
		exit, stdout, stderr := networkUnbanTestRun(t, args)
		match := networkUnbanCommitLine.FindStringSubmatch(stdout)
		if exit != 0 || match == nil {
			t.Fatal("dry run", exit, stdout, stderr)
		}
		stale := "0123456789abcdef"
		if stale == match[1] {
			stale = "fedcba9876543210"
		}
		exit, stdout, stderr = networkUnbanTestRun(t, append(args, "--commit", "--expect="+stale))
		if exit != 1 || !strings.Contains(stderr, errNetworkUnbanDigestMismatch.Error()) || !strings.Contains(stdout, "nothing was written\n") {
			t.Fatal("a stale digest", exit, stdout, stderr)
		}

		// an empty reason
		exit, _, stderr = networkUnbanTestRun(t, []string{"network", "unban", "--network_id=" + bannedId.String(), "--reason= "})
		if exit != 2 || !strings.Contains(stderr, "--reason is empty") {
			t.Fatal("an empty reason", exit, stderr)
		}

		if networkUnbanTestBanCount(ctx, bannedId) != 1 || networkUnbanTestAuditCount(ctx, bannedId) != 0 || networkUnbanTestAuditCount(ctx, unbannedId) != 0 {
			t.Fatal("a refused run wrote")
		}
		var refusal *session.SessionError
		if err := networkUnbanTestSignIn(ctx, bannedId, bannedUserId); !errors.As(err, &refusal) || refusal.Code != "network_banned" {
			t.Fatal("a refused run lifted the ban", err)
		}
	})
}
