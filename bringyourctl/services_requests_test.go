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

// Pure: an address always, and a dry run unless --commit.
func TestServicesRemoveRequestsCommandLine(t *testing.T) {
	parse := func(args []string) (docopt.Opts, error) {
		return (&docopt.Parser{HelpHandler: docopt.NoHelpHandler}).ParseArgs(bringyourctlUsage, args, "test")
	}
	for _, commit := range []bool{false, true} {
		args := []string{"services", "remove-requests", "--email=ada@example.com"}
		if commit {
			args = append(args, "--commit")
		}
		opts, err := parse(args)
		if err != nil {
			t.Fatal(args, err)
		}
		services, _ := opts.Bool("services")
		removeRequests, _ := opts.Bool("remove-requests")
		email, _ := opts.String("--email")
		committed, _ := opts.Bool("--commit")
		if !services || !removeRequests || email != "ada@example.com" || committed != commit {
			t.Fatal("command line", args, opts)
		}
	}
	if _, err := parse([]string{"services", "remove-requests"}); err == nil {
		t.Fatal("no address was accepted")
	}
}

// Pure: what the command prints names no address, and says what is left in Slack
// only where something was posted there.
func TestServicesRequestsText(t *testing.T) {
	sent := time.Date(2026, 12, 23, 17, 20, 0, 0, time.UTC)
	posted := sent.Add(2 * time.Second)
	requests := []*model.ServicesRequest{
		{LeadId: server.NewId(), InquiryType: "embed", CreateTime: sent, NotifyTime: &posted},
		{LeadId: server.NewId(), InquiryType: "team_network", CreateTime: sent},
	}
	dry := servicesRequestsText(requests, false)
	for _, want := range []string{
		"DRY RUN: nothing was changed. Requests of this address: 2\n",
		"embed sent 2026-12-23T17:20:00Z, posted to Slack 2026-12-23T17:20:02Z\n",
		"team_network sent 2026-12-23T17:20:00Z, not posted to Slack\n",
		"Delete those messages there by hand.",
		"--commit",
	} {
		if !strings.Contains(dry, want) {
			t.Errorf("the dry run does not say %q:\n%s", want, dry)
		}
	}
	removed := servicesRequestsText(requests, true)
	if !strings.Contains(removed, "removed 2 request(s)") || strings.Contains(removed, "--commit") || !strings.Contains(removed, "by hand") {
		t.Errorf("the removal:\n%s", removed)
	}
	if text := servicesRequestsText(requests[1:], true); strings.Contains(text, "by hand") {
		t.Errorf("nothing was posted:\n%s", text)
	}
	if text := servicesRequestsText(nil, false); strings.Contains(text, "--commit") || !strings.Contains(text, "Requests of this address: 0") {
		t.Errorf("nothing found:\n%s", text)
	}
}

// DB-backed: the dry run removes nothing, --commit removes the address's requests,
// and something that isn't an address is refused.
func TestServicesRemoveRequests(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO services_lead (lead_id, create_time, name, email, company, monthly_active_users, monthly_data_budget_byte_count, message)
				VALUES ($1, $3, 'Ada Lovelace', 'ada@example.com', 'Analytical Engines', 1, 0, ''), ($2, $3, 'Grace Hopper', 'grace@example.com', 'Compilers', 1, 0, '')
			`, server.NewId(), server.NewId(), server.NowUtc()))
		})
		left := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM services_lead`).Scan(&count))
			})
			return
		}
		for _, run := range []struct {
			email  string
			commit bool
			code   int
			left   int
		}{
			{"ada@example.com", false, 0, 2},
			{"ada", true, 2, 2},
			{"ada@example.com", true, 0, 1},
			{"ada@example.com", true, 0, 1},
		} {
			var stdout, stderr bytes.Buffer
			if code := runServicesRemoveRequests(ctx, &stdout, &stderr, run.email, run.commit); code != run.code || left() != run.left {
				t.Fatalf("%+v exited %d and left %d:\n%s%s", run, code, left(), &stdout, &stderr)
			}
			if strings.Contains(stdout.String(), "ada@") || strings.Contains(stderr.String(), "ada@") {
				t.Fatalf("%+v printed the address", run)
			}
		}
	})
}
