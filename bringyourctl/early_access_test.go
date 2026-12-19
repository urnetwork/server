// Exercise the production CLI grammar, preview output and commit on the
// test database. The test clock fixes the run date.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A bad digest must never change a pause, a run or an account.
func TestEarlyAccessCommands(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
		config, err := model.ParseEarlyAccessConfig([]byte(`programs:
  sidecar: {mode: dry_run, daily_admit: 3, max_members: 2, run_at_utc: "15:00"}`), model.DefaultEarlyAccessSettings())
		if err != nil {
			t.Fatal(err)
		}
		defer model.Testing_SetEarlyAccessConfig(config)()
		run := func(args ...string) (string, error) {
			t.Helper()
			parser := &docopt.Parser{HelpHandler: docopt.NoHelpHandler}
			opts, err := parser.ParseArgs(bringyourctlUsage, append([]string{"early-access"}, args...), "")
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := runEarlyAccessCommand(ctx, opts, &out, now); err != nil {
				return "", err
			}
			var result struct {
				Digest string `json:"digest"`
			}
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			return result.Digest, nil
		}
		check := func(paused bool, args ...string) {
			t.Helper()
			preview := args
			if args[0] == "pause" || args[0] == "resume" {
				preview = append(preview, "--dry-run")
			}
			digest, err := run(preview...)
			if err != nil || digest == "" {
				t.Fatalf("preview %v: %q %v", args, digest, err)
			}
			if _, err := run(append(args, "--commit", "incorrect")...); !errors.Is(err, model.ErrEarlyAccessStaleDigest) {
				t.Fatalf("wrong digest: %v", err)
			}
			before, ok := model.GetEarlyAccessPause(ctx, "sidecar", now)
			if !ok || before.Paused != paused {
				t.Fatalf("preview changed pause: %+v", before)
			}
			if _, err := run(append(args, "--commit", digest)...); err != nil {
				t.Fatalf("commit %v: %v", args, err)
			}
		}
		waiting, review := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, waiting, "waiting", server.NewId())
		model.Testing_CreateNetwork(ctx, review, "review", server.NewId())
		if _, joined, err := model.RequestNetworkEarlyAccess(ctx, waiting, "sidecar", now); err != nil || !joined {
			t.Fatal("waitlist fixture failed")
		}
		check(false, "pause", "--program=sidecar", "--reason=fixing")
		if _, err := run("admit", "--network="+review.String(), "--reason=review"); err == nil {
			t.Fatal("manual admission allowed during pause")
		}
		check(true, "resume", "--program=sidecar")
		check(false, "run", "--date=2026-12-17")
		if _, err := run("run", "--date=2026-12-16"); err == nil {
			t.Fatal("backfill allowed")
		}
		if model.GetNetworkEarlyAccess(ctx, waiting, "sidecar").Admitted() {
			t.Fatal("dry run admitted a network")
		}
		check(false, "admit", "--network="+review.String(), "--reason=review")
		row := model.GetNetworkEarlyAccess(ctx, review, "sidecar")
		if !row.Admitted() || row.AdmitPath != model.EarlyAccessAdmitPathManual || row.AdmitRunDate != nil || row.RequestTime != nil {
			t.Fatalf("manual admission %+v", row)
		}
		place := model.GetEarlyAccessPlace(ctx, waiting, "sidecar", now)
		if place == nil || place.Position != 1 || place.Waiting != 1 {
			t.Fatalf("manual admission changed the list: %+v", place)
		}
		if _, err := run("admit", "--network="+waiting.String(), "--reason=referral"); err == nil {
			t.Fatal("open-ended reason accepted")
		}
		guest := server.NewId()
		model.Testing_CreateLegacyGuestNetwork(ctx, guest, server.NewId())
		if _, err := run("admit", "--network="+guest.String(), "--reason=tester"); err == nil {
			t.Fatal("guest eligible")
		}
		if _, err := run("admit", "--network="+server.NewId().String(), "--reason=staff"); err == nil {
			t.Fatal("deleted network eligible")
		}
		if _, err := run("admit", "--network="+waiting.String(), "--reason=tester"); err == nil {
			t.Fatal("manual admission offered to someone already waiting")
		}
		tester := server.NewId()
		model.Testing_CreateNetwork(ctx, tester, "tester", server.NewId())
		check(false, "admit", "--network="+tester.String(), "--reason=tester")
		// Hand admissions after a completed dry run must preserve its
		// original draw and finish time.
		day, err := model.ReviewEarlyAccessDay(ctx, "sidecar", now, "")
		if err != nil || !day.Finished || day.Manual != 2 || day.Fifo != 1 || day.Random != 0 {
			t.Fatalf("daily counters after hand admissions: %+v %v", day, err)
		}
		another := server.NewId()
		model.Testing_CreateNetwork(ctx, another, "another", server.NewId())
		if _, err := run("admit", "--network="+another.String(), "--reason=review"); err == nil {
			t.Fatal("capacity ignored")
		}
		defer model.Testing_SetEarlyAccessConfig(&model.EarlyAccessConfig{})()
		if _, err := run("admit", "--network="+review.String(), "--reason=review"); !errors.Is(err, model.ErrEarlyAccessProgramClosed) {
			t.Fatalf("absent config: %v", err)
		}
	})
}
