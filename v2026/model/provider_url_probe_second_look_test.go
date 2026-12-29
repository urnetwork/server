package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The deployment's rules with this wait before a second look.
func testingSecondLookRules(t testing.TB, seconds string) {
	pop := server.Config.PushSimpleResource(ProviderEgressProbeResourceName, []byte("url_second_look_seconds: "+seconds+"\n"))
	currentProviderEgressRules.Store(nil)
	t.Cleanup(func() {
		pop()
		currentProviderEgressRules.Store(nil)
	})
}

// One accepted run through the real claim, accepted-history writer and
// completion, claimed exactly at the provider's stored deadline, which has to
// admit it and nothing earlier.
func testingSecondLookTurn(t testing.TB, client server.Id, ok int) time.Time {
	t.Helper()
	ctx := t.Context()
	at := testingReadUrlCompletionCycle(t, ctx, client).next
	if early := ClaimProviderUrlProbeDue(ctx, at.Add(-time.Microsecond), 1, 0, 1); len(early) != 0 {
		t.Fatalf("a turn was admitted before the stored deadline %s: %+v", at, early)
	}
	claimed := ClaimProviderUrlProbeDue(ctx, at, 1, 0, 1)
	if len(claimed) != 1 || claimed[0].ClientId != client {
		t.Fatalf("no turn at the stored deadline %s: %+v", at, claimed)
	}
	measuredAt := at.Add(time.Second)
	testingSetUrlProbeHealth(ctx, &ProviderEgressHealth{RunId: server.NewId(), ClientId: client,
		CycleStartedAt: claimed[0].CycleStartedAt, MeasuredAt: measuredAt, OKCount: ok, Total: 1})
	testingCompleteUrlClaim(t, ctx, claimed[0], measuredAt.Add(time.Second), "")
	return measuredAt
}

// The latest ten runs of a provider, oldest first, one letter each: '1'
// carried, '0' carried nothing, 'h' failed on its HTTP/3 leg alone, 'p' failed
// on probation, 'c' failed on a country site. They end at latest, spacing apart.
func testingSecondLookRuns(t testing.TB, client server.Id, latest time.Time, spacing time.Duration, runs string) {
	t.Helper()
	ctx := t.Context()
	server.Tx(ctx, func(tx server.PgTx) {
		for i, run := range runs {
			ok, laterLegs, probation, source := 0, 0, false, ProviderEgressUrlSourceGeneral
			switch run {
			case '1':
				ok = 1
			case 'h':
				laterLegs = 1
			case 'p':
				probation = true
			case 'c':
				source = ProviderEgressUrlSourceCountry
			}
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_health_history
				(run_id,client_id,measured_at,ok_count,total_count,class_results,tls_authentication_failure,url_probe,url_probe_policy_version,failed_later_legs,url_probation,url_source)
				VALUES($1,$2,$3,$4,1,'{}',false,true,$5,$6,$7,$8)`, server.NewId(), client,
				latest.Add(-time.Duration(len(runs)-1-i)*spacing), ok, SelectedProviderUrlProbePolicyVersion(), laterLegs, probation, int16(source)))
		}
		server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_egress_probe_cycle SET latest_result_at=$2, next_attempt_at=$2 WHERE client_id=$1`, client, latest))
	})
}

// A provider that stops carrying after a good record is looked at again 90
// seconds after its first failure and after its second; the third is the
// answer, and the ordinary spacing returns. A look that carries ends it too.
func TestUrlProbeSecondLookFollowsAFailureAfterAGoodRecord(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testingSecondLookRules(t, "90")
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		client := testingUrlCompletionClients(t, now.Add(-5*time.Hour), 1)[0]
		testingSecondLookRuns(t, client, now.Add(-4*time.Hour), ProviderUrlProbeRenewalSpacing, "1111111111")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_egress_probe_cycle SET next_attempt_at=$2 WHERE client_id=$1`,
				client, now.Add(-4*time.Hour).Add(18*time.Minute)))
		})
		for turn, want := range []struct {
			ok   int
			next time.Duration
		}{
			{0, 90 * time.Second},
			{1, ProviderUrlProbeRenewalSpacing},
			{0, 90 * time.Second},
			{0, 90 * time.Second},
			{0, ProviderUrlProbeRenewalSpacing},
			{0, ProviderUrlProbeRenewalSpacing},
		} {
			measuredAt := testingSecondLookTurn(t, client, want.ok)
			if next := testingReadUrlCompletionCycle(t, ctx, client).next; next.Sub(measuredAt) != want.next {
				t.Fatalf("turn %d (ok=%d): the next run is due %s after it, want %s", turn, want.ok, next.Sub(measuredAt), want.next)
			}
		}
	})
}

// Which records call for a second look. Admission reads each one itself: found
// before its deadline, the provider is parked at it.
func TestUrlProbeSecondLookRecords(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testingSecondLookRules(t, "90")
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		client := testingUrlCompletionClients(t, now.Add(-5*time.Hour), 1)[0]
		for _, c := range []struct {
			name string
			runs string
			look bool
		}{
			{"the newest run failed", "1111111110", true},
			{"the newest two failed", "1111111100", true},
			{"seven of ten carried", "0011111110", true},
			{"a later leg alone failed before", "1h1111h110", true},
			{"an older run than the ten does not count", "01111111110", true},
			{"three failures in a row", "1111111000", false},
			{"six of ten carried", "0001111110", false},
			{"the newest run carried", "1111111101", false},
			{"only a later leg of the newest run failed", "111111111h", false},
			{"the newest run failed on probation", "111111111p", false},
			{"the newest run failed on a country site", "111111111c", false},
		} {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM provider_egress_health_history WHERE client_id=$1`, client))
			})
			latest := now.Add(-time.Minute)
			testingSecondLookRuns(t, client, latest, 10*time.Minute, c.runs)
			if due := ClaimProviderUrlProbeDue(ctx, now, 1, 0, 1); len(due) != 0 {
				t.Errorf("%s: a quota-full provider was admitted a minute after its latest result: %+v", c.name, due)
			}
			want := latest.Add(ProviderUrlProbeRenewalSpacing)
			if c.look {
				want = latest.Add(90 * time.Second)
			}
			if cycle := testingReadUrlCompletionCycle(t, ctx, client); !cycle.next.Equal(want) {
				t.Errorf("%s: parked %s after the latest result, want %s", c.name, cycle.next.Sub(latest), want.Sub(latest))
			}
		}
	})
}

// A provider with a TLS finding open keeps the capped pace: a failure after a
// good record brings none of its rechecks forward.
func TestUrlProbeSecondLookKeepsTheSecurityPace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		testingSecondLookRules(t, "90")
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		client := testingUrlCompletionClients(t, now.Add(-5*time.Hour), 1)[0]
		testingSecondLookRuns(t, client, now.Add(-4*time.Hour), ProviderUrlProbeRenewalSpacing, "1111111111")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_url_security(client_id,url_key,destination,measured_at,tls_failure)
				VALUES($1,'second-look',$2::jsonb,$3,true)`, client, `{"name":"second-look"}`, now.Add(-4*time.Hour)))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE provider_egress_probe_cycle SET next_attempt_at=$2 WHERE client_id=$1`,
				client, now.Add(-4*time.Hour).Add(18*time.Minute)))
		})
		measuredAt := testingSecondLookTurn(t, client, 0)
		if next := testingReadUrlCompletionCycle(t, ctx, client).next; next.Sub(measuredAt) < ProviderUrlProbeRenewalSpacing*9/10 {
			t.Fatalf("a provider with an open finding is due %s after a failure, faster than its capped pace", next.Sub(measuredAt))
		}
	})
}

// Without a wait there is no second look: the deadline is the renewal's own
// expression, in the default and for a value the rules refuse.
func TestUrlProbeSecondLookIsOffWithoutAWait(t *testing.T) {
	renewal := providerUrlProbeRenewalAtSql("r.oldest", "c.latest")
	for _, seconds := range []string{"", "0", "-1", "1440"} {
		t.Run("wait "+seconds, func(t *testing.T) {
			if seconds != "" {
				testingSecondLookRules(t, seconds)
			}
			if got := providerUrlProbeQuotaFullDueAtSql("c.client_id", "r.oldest", "c.latest", "$1"); got != renewal {
				t.Fatalf("due at %s, want the renewal's %s", got, renewal)
			}
		})
	}
	testingSecondLookRules(t, "90")
	if got := providerUrlProbeQuotaFullDueAtSql("c.client_id", "r.oldest", "c.latest", "$1"); got == renewal {
		t.Fatal("a wait of 90 seconds brings no second look")
	}
}
