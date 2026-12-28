package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// `bringyourctl db scrub-sign-in-tokens` (model/auth_sso_stored.go).

// Pure: it only counts unless --apply, and takes the shared pace flags.
func TestDbScrubSignInTokensCommandLine(t *testing.T) {
	parse := func(args ...string) (docopt.Opts, error) {
		return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
	}
	for _, args := range [][]string{
		{"db", "scrub-sign-in-tokens"},
		{"db", "scrub-sign-in-tokens", "--batch=100", "--batch-pause=1s"},
		{"db", "scrub-sign-in-tokens", "--batch=100", "--batch-pause=1s", "--apply"},
	} {
		opts, err := parse(args...)
		if err != nil {
			t.Fatal(args, err)
		}
		scrub, _ := opts.Bool("scrub-sign-in-tokens")
		apply, _ := opts.Bool("--apply")
		if !scrub || apply != (args[len(args)-1] == "--apply") {
			t.Fatal("command line", args, opts)
		}
	}
	for _, args := range [][]string{
		{"db", "scrub-sign-in-tokens", "--expect=digest"},
		{"db", "scrub-sign-in-tokens", "--dry-run"},
	} {
		if _, err := parse(args...); err == nil {
			t.Fatal("accepted", args)
		}
	}

	settings, err := parseDbScrubSignInTokensSettings("", "")
	if err != nil || *settings != *model.DefaultStoredSsoTokenScrubSettings() || dbScrubSignInTokensFlags(settings) != "" {
		t.Fatal("defaults", settings, err)
	}
	settings, err = parseDbScrubSignInTokensSettings("100", "1s")
	if err != nil || settings.BatchSize != 100 || settings.BatchPause != time.Second || dbScrubSignInTokensFlags(settings) != " --batch=100 --batch-pause=1s" {
		t.Fatal("parsed", settings, err)
	}
	for _, bad := range [][2]string{{"0", ""}, {"5001", ""}, {"many", ""}, {"", "-1s"}, {"", "soon"}} {
		if _, err := parseDbScrubSignInTokensSettings(bad[0], bad[1]); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// The count, the rewrite and the count after it, as an operator reads them: by
// table and provider, and nothing of a row.
func TestRunDbScrubSignInTokens(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		userId := server.NewId()
		authJwt, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{
			"sub":     "synthetic-scrub-subject",
			"email":   "scrub-sign-in@example.com",
			"name":    "Synthetic Person",
			"picture": "https://example.com/synthetic.png",
		}).SignedString([]byte("synthetic-scrub-signing-key"))
		if err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_user (user_id, user_name, auth_type, user_auth, auth_jwt) VALUES ($1, 'Synthetic Person', 'google', 'scrub-sign-in@example.com', $2)`,
				userId, authJwt,
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_user_auth_sso (user_id, auth_type, user_auth, auth_jwt) VALUES ($1, 'google', 'scrub-sign-in@example.com', $2), ($1, 'x', 'scrub-sign-in@example.com', 'synthetic')`,
				userId, authJwt,
			))
		})

		settings := model.DefaultStoredSsoTokenScrubSettings()
		settings.BatchPause = 0
		run := func(apply bool) string {
			t.Helper()
			var stdout, stderr bytes.Buffer
			if code := runDbScrubSignInTokens(ctx, &stdout, &stderr, settings, apply); code != 0 {
				t.Fatalf("apply %t exits %d: %s", apply, code, stderr.String())
			}
			output := stdout.String() + stderr.String()
			for _, value := range []string{userId.String(), "Synthetic Person", "example.com", "synthetic", authJwt} {
				if strings.Contains(output, value) {
					t.Errorf("apply %t prints something of a row (%d bytes)", apply, len(value))
				}
			}
			return output
		}
		requireLines := func(output string, lines ...string) {
			t.Helper()
			for _, line := range lines {
				if !strings.Contains(output, line+"\n") {
					t.Errorf("no line %q in\n%s", line, output)
				}
			}
		}
		requireLines(run(false),
			"db scrub-sign-in-tokens DRY RUN: nothing was changed",
			"  network_user_auth_sso google: 1 to rewrite, 0 hold only the subject and email already, 0 under a legal hold, 0 unreadable",
			"  network_user_auth_sso x: 0 to rewrite, 0 hold only the subject and email already, 0 under a legal hold, 1 unreadable",
			"  network_user google: 1 to rewrite, 0 hold only the subject and email already, 0 under a legal hold, 0 unreadable",
			"tokens to rewrite: 2",
			"left as they are, not readable as a token of their provider: 1",
			"names to empty in network_user.user_name, the same as in the account's token: 1",
			"to rewrite them: bringyourctl db scrub-sign-in-tokens --batch-pause=0s --apply",
		)
		requireLines(run(true),
			"tokens rewritten: 2",
			"names emptied in network_user.user_name, the same as in the account's token: 1",
			"[audit]db scrub-sign-in-tokens rewritten=2 names_emptied=1 held=0 unreadable=1 changed=0",
		)
		requireLines(run(false),
			"  network_user google: 0 to rewrite, 1 hold only the subject and email already, 0 under a legal hold, 0 unreadable",
			"tokens to rewrite: 0",
			"names to empty in network_user.user_name, the same as in the account's token: 0",
		)
	})
}
