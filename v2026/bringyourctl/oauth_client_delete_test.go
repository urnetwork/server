package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
)

func parseOauthClientDeleteArgs(args []string) (docopt.Opts, error) {
	return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
}

// The command is a dry run unless --commit is given, and --commit needs the
// dry run's digest. The commands that share --client_id are unchanged.
func TestOauthClientDeleteCommandLine(t *testing.T) {
	networkId := server.NewId().String()
	base := []string{"oauth", "client-delete", "--client_ids_file=/tmp/ids.txt"}
	for _, args := range [][]string{
		base,
		append(slices.Clone(base), "--allow_network_ids="+networkId),
		append(slices.Clone(base), "--allow_network_ids="+networkId, "--commit", "--expect=digest"),
	} {
		opts, err := parseOauthClientDeleteArgs(args)
		if err != nil {
			t.Fatal(args, err)
		}
		oauthCommand, _ := opts.Bool("oauth")
		clientDelete, _ := opts.Bool("client-delete")
		path, _ := opts.String("--client_ids_file")
		allow, _ := opts.String("--allow_network_ids")
		commit, _ := opts.Bool("--commit")
		expect, _ := opts.String("--expect")
		if !oauthCommand || !clientDelete || path != "/tmp/ids.txt" || (allow == networkId) != (3 < len(args)) ||
			commit != (len(args) == 6) || (expect == "digest") != commit {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"oauth", "client-delete"},
		{"oauth", "client-delete", "--client_id=urn_client_x"},
		append(slices.Clone(base), "--commit"),
		append(slices.Clone(base), "--expect=digest"),
		append(slices.Clone(base), "--dry-run"),
	} {
		if _, err := parseOauthClientDeleteArgs(args); err == nil {
			t.Fatal("an invalid command line was accepted", args)
		}
	}
	opts, err := parseOauthClientDeleteArgs([]string{"provider", "inspect", "--client_id=" + networkId})
	if err != nil {
		t.Fatal(err)
	}
	if clientId, _ := opts.String("--client_id"); clientId != networkId {
		t.Fatal("provider inspect --client_id", clientId)
	}
}

func writeOauthClientIdsFile(t *testing.T, content string) string {
	path := filepath.Join(t.TempDir(), "client-ids.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// One id a line: blank lines and comments skipped, urls kept whole (commas and
// queries included); a repeated or malformed id, or an empty list, refused.
func TestOauthClientDeleteReadsClientIdsFile(t *testing.T) {
	path := writeOauthClientIdsFile(t, strings.Join([]string{
		"# today's tester clients",
		"",
		"  urn_client_00000000-0000-0000-0000-00000000000b  ",
		"https://webhook.example/00000000-0000-0000-0000-00000000000a/mdoc.json?m=",
		"https://kvdb.example/a,b?x=1,2",
		"",
	}, "\n"))
	clientIds, err := readOauthClientIdsFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"urn_client_00000000-0000-0000-0000-00000000000b",
		"https://webhook.example/00000000-0000-0000-0000-00000000000a/mdoc.json?m=",
		"https://kvdb.example/a,b?x=1,2",
	}
	if !slices.Equal(clientIds, want) {
		t.Fatal("client ids", clientIds)
	}
	for _, content := range []string{
		"",
		"# only a comment\n\n",
		"urn_client_a\nurn_client_a\n",
		"urn_client a\n",
		"urn_client_a\turn_client_b\n",
	} {
		if _, err := readOauthClientIdsFile(writeOauthClientIdsFile(t, content)); err == nil {
			t.Fatalf("accepted %q", content)
		}
	}
	if _, err := readOauthClientIdsFile(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("accepted a missing file")
	}
}

// An argument that does not parse runs nothing and exits 2.
func TestOauthClientDeleteRefusesUnparsedArguments(t *testing.T) {
	good := writeOauthClientIdsFile(t, "urn_client_a\n")
	for _, c := range []struct {
		path   string
		allow  string
		option string
	}{
		{path: writeOauthClientIdsFile(t, ""), allow: "", option: "--client_ids_file"},
		{path: good, allow: "not-an-id", option: "--allow_network_ids"},
		{path: good, allow: server.NewId().String() + ",", option: "--allow_network_ids"},
	} {
		var stdout, stderr bytes.Buffer
		exit := runOauthClientDelete(context.Background(), &stdout, &stderr, c.path, c.allow, false, "")
		if exit != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), c.option) {
			t.Fatal("an unparsed argument", c, exit, stdout.String(), stderr.String())
		}
	}
}

// Against the database, end to end: the dry run prints the exact commit
// command with its digest; the commit deletes and prints the audit line; the
// client's markup name is printed quoted.
func TestOauthClientDeleteDryRunThenCommit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId := "urn_client_testing_cli_" + server.NewId().String()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO oauth_client (client_id, client_type, client_name, application_type, redirect_uris_json)
				VALUES ($1, 'dynamic', $2, 'web', '["https://client.example/callback"]')
				`,
				clientId,
				"<img src=x onerror=alert(1)>",
			))
		})
		dir, err := os.MkdirTemp("", "oauth-client-delete")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		path := filepath.Join(dir, "ids.txt")
		if err := os.WriteFile(path, []byte(clientId+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		if exit := runOauthClientDelete(ctx, &stdout, &stderr, path, "", false, ""); exit != 0 {
			t.Fatal("dry run", exit, stdout.String(), stderr.String())
		}
		match := regexp.MustCompile(`(?m)^to commit exactly this: bringyourctl oauth client-delete --client_ids_file=` + regexp.QuoteMeta(path) + ` --commit --expect=([0-9a-f]{64})$`).FindStringSubmatch(stdout.String())
		if match == nil || !strings.Contains(stdout.String(), `"<img src=x onerror=alert(1)>"`) {
			t.Fatal("dry run output", stdout.String())
		}

		stdout.Reset()
		stderr.Reset()
		if exit := runOauthClientDelete(ctx, &stdout, &stderr, path, "", true, match[1]); exit != 0 {
			t.Fatal("commit", exit, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "clients deleted: 1\n") ||
			!strings.Contains(stdout.String(), "[audit]oauth client-delete digest="+match[1]+" ") {
			t.Fatal("commit output", stdout.String())
		}
		registered := true
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM oauth_client WHERE client_id = $1)`, clientId).Scan(&registered))
		})
		if registered {
			t.Fatal("the client is still registered")
		}
	})
}
