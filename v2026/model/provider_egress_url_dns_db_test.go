package model

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// The stored evidence of one run, as the history holds it.
func urlDnsTestStored(t testing.TB, runId server.Id) (*egresshealth.UrlProbeEvidence, string) {
	t.Helper()
	ctx := t.Context()
	var stored string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT url_probe_evidence::text FROM provider_egress_health_history WHERE run_id = $1`, runId).Scan(&stored))
	})
	var evidence egresshealth.UrlProbeEvidence
	if err := json.Unmarshal([]byte(stored), &evidence); err != nil {
		t.Fatal(err)
	}
	return &evidence, stored
}

// The history keeps the DNS phase of every leg in the evidence column it
// always had, as it was sent, and reads by resolver server in SQL: the servers
// tried through the exits of one place, how each attempt ended and how far it
// got. A run without one is stored as it was before, and a replay of a stored
// run without its phases, as a prober sends a server that refused them,
// changes nothing.
func TestProviderEgressHistoryKeepsTheDnsPhasesOfEveryLeg(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Microsecond)
		run := func(i int) *ProviderEgressHealth {
			return testingIpv6UrlResult(server.NewId(), testingTlsSite("dns-site", "https://dns.example/"), now.Add(time.Duration(i)*time.Second),
				egresshealth.UrlProbeH3UdpPassed, egresshealth.UrlProbeIpv6TcpPassed, egresshealth.UrlProbeH3UdpPassed)
		}
		dns := func(resolver string) *egresshealth.UrlProbeDnsEvidence {
			return &egresshealth.UrlProbeDnsEvidence{
				Outcome: qualityprobe.UrlDnsOutcomeAnswer, Resolver: resolver, StartMillis: 2600, Millis: 40, Waves: 2, Tried: 5,
				Attempts: []egresshealth.UrlProbeDnsAttempts{
					{Servers: []string{"192.0.2.53", "192.0.2.54"}, Outcome: qualityprobe.UrlDnsAttemptTimeout, Stage: qualityprobe.UrlDnsStageConnect, StartMillis: 250, Millis: 2250},
					{Servers: []string{"198.51.100.53"}, Plain: true, Wave: 1, Outcome: qualityprobe.UrlDnsAttemptReset, Stage: qualityprobe.UrlDnsStageResponse, StartMillis: 2600, Millis: 30},
				},
			}
		}

		health := run(0)
		evidence := health.UrlProbeEvidence
		evidence.Dns, evidence.H3.Dns, evidence.Ipv6.Dns, evidence.Ipv6.H3.Dns = dns("203.0.113.1"), dns("203.0.113.2"), dns("203.0.113.3"), dns("203.0.113.4")
		if err := evidence.ValidateOutcome(health.OKCount, health.Total, false); err != nil {
			t.Fatal(err)
		}
		if stored := StoreProviderEgressHealth(ctx, health); !stored.Stored {
			t.Fatalf("the run was not stored: %+v", stored)
		}
		stored, _ := urlDnsTestStored(t, health.RunId)
		for i, leg := range []struct {
			got, want *egresshealth.UrlProbeDnsEvidence
		}{
			{stored.Dns, evidence.Dns}, {stored.H3.Dns, evidence.H3.Dns}, {stored.Ipv6.Dns, evidence.Ipv6.Dns}, {stored.Ipv6.H3.Dns, evidence.Ipv6.H3.Dns},
		} {
			if !reflect.DeepEqual(leg.got, leg.want) {
				t.Errorf("leg %d holds %+v, want %+v", i, leg.got, leg.want)
			}
		}

		type attempt struct {
			server  string
			plain   bool
			wave    int
			outcome string
			stage   string
			ms      int64
		}
		attempts := []attempt{}
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
				SELECT server, COALESCE((attempts ->> 'plain')::boolean, false), COALESCE((attempts ->> 'wave')::integer, 0),
					attempts ->> 'outcome', COALESCE(attempts ->> 'stage', ''), (attempts ->> 'ms')::bigint
				FROM provider_egress_health_history,
					jsonb_array_elements(url_probe_evidence -> 'dns' -> 'attempts') AS attempts,
					jsonb_array_elements_text(attempts -> 'servers') AS server
				WHERE run_id = $1 AND url_probe_evidence -> 'dns' ->> 'resolver' = '203.0.113.1' AND (url_probe_evidence -> 'dns' ->> 'ms')::bigint = 40
				ORDER BY server`, health.RunId)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var read attempt
					server.Raise(rows.Scan(&read.server, &read.plain, &read.wave, &read.outcome, &read.stage, &read.ms))
					attempts = append(attempts, read)
				}
			})
		})
		if want := []attempt{
			{server: "192.0.2.53", outcome: "timeout", stage: "connect", ms: 2250},
			{server: "192.0.2.54", outcome: "timeout", stage: "connect", ms: 2250},
			{server: "198.51.100.53", plain: true, wave: 1, outcome: "reset", stage: "response", ms: 30},
		}; !reflect.DeepEqual(attempts, want) {
			t.Errorf("the history reads %+v, want %+v", attempts, want)
		}

		replay := *health
		replay.UrlProbeEvidence = evidence.WithoutDns()
		if stored := StoreProviderEgressHealth(ctx, &replay); stored.Stored {
			t.Fatalf("a replay was stored again: %+v", stored)
		}
		if replayed, _ := urlDnsTestStored(t, health.RunId); !reflect.DeepEqual(replayed, stored) {
			t.Error("a replay changed the stored run")
		}

		unrecorded := run(1)
		if stored := StoreProviderEgressHealth(ctx, unrecorded); !stored.Stored {
			t.Fatalf("the run was not stored: %+v", stored)
		}
		if stored, text := urlDnsTestStored(t, unrecorded.RunId); stored.HasDns() {
			t.Errorf("a run without DNS phases holds %s", text)
		}
	})
}
