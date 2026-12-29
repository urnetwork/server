package model

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// standing providers of us at 19 of 20 runs, the first stopped of them with
// their newest failedInARow runs without traffic.
func failedInARowTestFilter(standing int, stopped int, failedInARow int, settings *EgressIndexSettings) (providerCountFilter, []server.Id) {
	clientIds := []server.Id{}
	counts := map[server.Id]ProviderEgressHealthCounts{}
	countryCodes := map[server.Id]string{}
	for i := range standing {
		clientId := server.NewId()
		clientIds = append(clientIds, clientId)
		clientCounts := onlineSuccessTestCounts(19, 20)
		if i < stopped {
			clientCounts = onlineSuccessTestCounts(17, 20)
			clientCounts.FailedInARow = failedInARow
		}
		counts[clientId] = clientCounts
		countryCodes[clientId] = "us"
	}
	return onlineSuccessTestFilter(counts, countryCodes, settings), clientIds
}

// A provider at 17 of 20 stands above the 0.8 ratio. With its newest three
// runs without traffic it leaves every bucket, by no hard exclusion, and with
// two it stays. In the default, off by its setting, or without the ratio it
// goes with, three take nobody out. The count is the same either way, and while
// the rule is off no pass makes it for its decisions.
func TestOnlineTakesOutAProviderThatFailedThreeInARow(t *testing.T) {
	for _, c := range []struct {
		name         string
		config       string
		failedInARow int
		out          bool
	}{
		{"three in a row", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 3\n", 3, true},
		{"two in a row", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 3\n", 2, false},
		{"two in a row, set to two", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 2\n", 2, true},
		{"the default", "online_url_success_ratio: 0.8\n", 3, false},
		{"off", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 0\n", 3, false},
		{"one is out of range", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 1\n", 3, false},
		{"four is out of range", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 4\n", 3, false},
		{"unreadable", "online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: many\n", 3, false},
		{"without the ratio", "online_url_success_ratio: 0\nonline_max_failed_in_a_row: 3\n", 3, false},
	} {
		settings := onlineUrlRatioTestSettings(c.config)
		filter, clientIds := failedInARowTestFilter(20, 1, c.failedInARow, settings)
		decision := onlineSuccessTestDecide(filter, clientIds[0], "us", settings)
		if out := decision.reason == ProviderExcludedLowSuccess && !decision.online && !decision.quality && !decision.speed; out != c.out || decision.hardExcluded {
			t.Errorf("%s: decision %+v, want out=%t and no hard exclusion", c.name, decision, c.out)
		}
		if other := onlineSuccessTestDecide(filter, clientIds[1], "us", settings); !other.online {
			t.Errorf("%s: a provider that carries left Online: %+v", c.name, other)
		}
		if off := settings.OnlineMaxFailedInARow == 0; off != (filter.onlineSuccessBaseline.failedInARowCounts == nil) {
			t.Errorf("%s: the pass counted by the runs in a row: %t", c.name, !off)
		}
		filter.onlineSuccessBaseline.countFailedInARow(filter, map[server.Id]string{clientIds[0]: "us"}, settings)
		if counted := filter.onlineSuccessBaseline.failedInARowCounts[providerFailedInARowCount{"us", c.failedInARow}]; counted != 1 {
			t.Errorf("%s: %d providers counted with %d in a row, want 1", c.name, counted, c.failedInARow)
		}
	}
}

// Providers of the whole fleet that stop at the same time are a disturbance of
// our own: at one in ten the rule holds for each, above it for none, in the
// pass and in the guard its readers decode.
func TestOnlineKeepsProvidersThatStoppedTogether(t *testing.T) {
	settings := onlineUrlRatioTestSettings("online_url_success_ratio: 0.8\nonline_max_failed_in_a_row: 3\n")
	for _, c := range []struct {
		stopped int
		out     bool
	}{{2, true}, {3, false}} {
		filter, clientIds := failedInARowTestFilter(20, c.stopped, 3, settings)
		encoded, err := encodeProviderOnlineSuccessBaseline(filter.onlineSuccessBaseline, onlineSuccessTestNow)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeProviderOnlineSuccessBaseline(encoded, onlineSuccessTestNow)
		if err != nil {
			t.Fatal(err)
		}
		reader := filter
		reader.onlineSuccessBaseline = decoded
		for name, by := range map[string]providerCountFilter{"pass": filter, "reader": reader} {
			if online := onlineSuccessTestDecide(by, clientIds[0], "us", settings).online; online == c.out {
				t.Errorf("%d of 20 stopped: the %s has the provider online=%t", c.stopped, name, online)
			}
		}
		if held := strings.Contains(filter.onlineSuccessBaseline.logSummary(), "too many at once"); held == c.out {
			t.Errorf("%d of 20 stopped: the pass logs held=%t", c.stopped, held)
		}
	}
}

// The runs in a row are the newest general ones up to the first that carried,
// at most three, over every row the window holds and no other.
func TestProviderEgressFailedInARowCountsTheNewestRuns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Microsecond)
		wants := map[server.Id]int{}
		names := map[server.Id]string{}
		// one letter a run, oldest first: '1' carried, '0' carried nothing, 'h'
		// failed on its HTTP/3 leg alone, 'p' failed on probation, 'C' and 'c'
		// passed and failed on a country site
		for runs, want := range map[string]int{
			"1111": 0, "1110": 1, "1100": 2, "1000": 3, "0000": 3, "100000": 3,
			"0001": 0, "1001h": 0, "10h0": 1, "100p": 2, "10p0": 2, "100C0": 3, "100c": 2,
		} {
			clientId := server.NewId()
			wants[clientId], names[clientId] = want, runs
			server.Tx(ctx, func(tx server.PgTx) {
				for i, run := range runs {
					ok, laterLegs, probation, source := 0, 0, run == 'p', ProviderEgressUrlSourceGeneral
					if run == '1' || run == 'C' {
						ok = 1
					}
					if run == 'h' {
						laterLegs = 1
					}
					if run == 'C' || run == 'c' {
						source = ProviderEgressUrlSourceCountry
					}
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_egress_health_history
						(run_id,client_id,measured_at,ok_count,total_count,class_results,tls_authentication_failure,url_probe,url_probe_policy_version,failed_later_legs,url_probation,url_source)
						VALUES($1,$2,$3,$4,1,'{}',false,true,$5,$6,$7,$8)`, server.NewId(), clientId,
						now.Add(-time.Duration(len(runs)-i)*time.Minute), ok, SelectedProviderUrlProbePolicyVersion(), laterLegs, probation, int16(source)))
				}
			})
		}
		check := func(name string, all map[server.Id]ProviderEgressHealthCounts, asked bool) {
			for clientId, want := range wants {
				if !asked {
					want = 0
				}
				counts := all[clientId]
				if counts.FailedInARow != want || counts.onlineCounts().FailedInARow != want {
					t.Errorf("%s, %s: %d in a row, %d on the general half, want %d", name, names[clientId], counts.FailedInARow, counts.onlineCounts().FailedInARow, want)
				}
			}
		}
		// a reader asks for them only while the rule is on
		all, windowEnd := getAllProviderEgressHealthCountsSnapshot(ctx)
		check("off", all, false)
		server.Raise(readProviderEgressFailedInARow(ctx, all, windowEnd))
		check("the count's own read", all, true)
		defer server.Config.PushSimpleResource(providerConfigResourceName, []byte("online_max_failed_in_a_row: 3\n"))()
		check("on", GetAllProviderEgressHealthCounts(ctx), true)
	})
}

// While the rule is off, the count has no hold on the lists it follows: its read
// ends by a deadline of its own, and whatever goes wrong in it leaves the export
// standing and no figure of an earlier one.
func TestUpdateClientScoresCountsTheRunsInARowBehindItsLists(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		now := server.NowUtc()
		for range 3 {
			provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
			egressTestHealth(ctx, provider.clientId, now.Add(-time.Minute), 60, 0)
			for lookbackIndex := range ClientLookbacks {
				egressTestReliability(ctx, provider.clientId, lookbackIndex, 1, 0.5)
			}
		}
		reads := func(outcome string) float64 {
			return testutil.ToFloat64(clientScoreFailedInARowReads.WithLabelValues(outcome))
		}
		carrying := func() (providers float64) {
			for _, exempt := range []string{"true", "false"} {
				providers += testutil.ToFloat64(clientScoreFailedInARowProviders.WithLabelValues("us", "0", exempt))
			}
			return
		}
		completeReads := reads("complete")
		egressTestPasses(ctx, t)
		connect.AssertEqual(t, len(egressTestCachedScores(ctx, t, city, RankModeQuality, false)), 3)
		connect.AssertEqual(t, reads("complete"), completeReads+1)
		connect.AssertEqual(t, carrying(), float64(3))

		// the count alone, over the providers of a pass
		settings := egressIndexSettings()
		filter := newProviderCountFilter(ctx, true)
		countryCodes := map[server.Id]string{}
		for clientId, counts := range filter.healthCounts {
			counts.stoppedCarrying = true
			filter.healthCounts[clientId] = counts
			countryCodes[clientId] = "us"
		}
		connect.AssertEqual(t, len(countryCodes), 3)
		filter.onlineSuccessBaseline = newProviderOnlineSuccessBaseline(filter, countryCodes, map[server.Id]server.Id{}, settings, nil)
		count := func(outcome string) time.Duration {
			before := reads(outcome)
			startTime := time.Now()
			runProviderFailedInARowCount(ctx, filter, countryCodes, settings)
			connect.AssertEqual(t, reads(outcome), before+1)
			return time.Since(startTime)
		}
		count("complete")
		connect.AssertEqual(t, carrying(), float64(3))
		// a table that nobody can read for longer than the count waits
		locked, release, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go server.HandleError(func() {
			defer close(released)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE provider_egress_health_history IN ACCESS EXCLUSIVE MODE`))
				close(locked)
				select {
				case <-release:
				case <-time.After(4 * providerFailedInARowReadTimeout):
				}
			})
		})
		<-locked
		elapsed := count("failed")
		close(release)
		<-released
		if 3*providerFailedInARowReadTimeout < elapsed {
			t.Errorf("the count waited %s", elapsed)
		}
		connect.AssertEqual(t, carrying(), float64(0))
		// as a lost connection does
		filter.onlineSuccessBaseline = nil
		count("failed")
	})
}
