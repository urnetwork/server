package work

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// A site is judged on one comparison for its whole window. A trial that began
// under an older one begins again, so a site whose only evidence is the drawn
// sites' tally, however much and however old its probation, is not judged on it;
// a scored site keeps its state. The restart happens once.
func TestEgressCountrySiteTrialBeginsAgainUnderANewComparison(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, egressCountrySiteRefreshTestCatalog))
		sites, err := controller.LoadProviderEgressSites()
		if err != nil {
			t.Fatal(err)
		}
		sites.Settings.CountrySitesMayGraduate = true
		now := server.NowUtc().Truncate(time.Microsecond)
		equal := model.ProviderEgressCountrySiteKey{Name: "de-equal", CountryCode: "de"}
		worse := model.ProviderEgressCountrySiteKey{Name: "de-worse", CountryCode: "de"}
		listed, urls := model.ProviderEgressCountrySitesListed(sites.Countries)
		since := now.Add(-30 * 24 * time.Hour)
		states := []*model.ProviderEgressCountrySite{}
		for _, key := range listed {
			states = append(states, &model.ProviderEgressCountrySite{ProviderEgressCountrySiteKey: key, Url: urls[key], ProbationSince: since,
				Scored: key == worse, DemoteCount: 2, DemoteReason: "synthetic"})
		}
		model.SetProviderEgressCountrySites(ctx, states, listed)

		// twelve networks a month old, whose loads would graduate the site
		clientIds := []server.Id{}
		for range 12 {
			networkId := server.NewId()
			for range 2 {
				clientId := server.NewId()
				model.Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
				clientIds = append(clientIds, clientId)
			}
		}
		testingEgressCountrySiteNetworks(ctx, now.Add(-30*24*time.Hour), clientIds...)
		tally := func(table string, day time.Time) {
			for _, family := range server.PartitionFamilies() {
				if family.Name == table {
					if _, err := family.EnsureRangeFor(ctx, day); err != nil {
						t.Fatal(err)
					}
				}
			}
			server.Tx(ctx, func(tx server.PgTx) {
				for i, clientId := range clientIds {
					// a success more in every other network, so the networks differ
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO `+table+`
						(tally_day, name, country_code, client_id, network_id, load_count, ok_count, paired_load_count, paired_ok_count, expected_ok_sum, update_time)
						SELECT $1::date, 'de-equal', 'de', client.client_id, client.network_id, 60, $4::integer, 60, $4::integer, 57, $3::timestamp
						FROM network_client AS client WHERE client.client_id = $2`, day, clientId, now, 57+(i/2)%2))
				}
			})
		}
		tally("provider_egress_country_site_tally", now.UTC().Truncate(24*time.Hour))

		if result := refreshEgressCountrySites(ctx, now, sites, false); result.graduated != 0 {
			t.Fatalf("a site graduated on the older comparison: %+v", result)
		}
		stored := model.GetProviderEgressCountrySites(ctx)
		if state := stored[equal]; state == nil || state.Scored || !state.ProbationSince.Equal(now) || state.PairedLoadCount != 0 ||
			state.TrialVersion != model.ProviderEgressCountryTrialVersion || state.DemoteCount != 2 {
			t.Fatalf("the trial did not begin again, or lost its past: %s", describeEgressCountrySiteTestState(state))
		}
		if state := stored[worse]; state == nil || !state.ProbationSince.Equal(since) {
			t.Fatalf("a scored site began a trial: %s", describeEgressCountrySiteTestState(state))
		}

		// a week later its own evidence, a full window of it, graduates it
		later := now.Add(model.ProviderEgressCountrySiteWindow + time.Minute)
		tally("provider_egress_country_trial_tally", later.UTC().Truncate(24*time.Hour))
		almost := now.Add(model.ProviderEgressCountrySiteWindow - time.Hour)
		if result := refreshEgressCountrySites(ctx, almost, sites, false); result.graduated != 0 {
			t.Fatalf("graduated an hour before its week was over: %+v", result)
		}
		if state := model.GetProviderEgressCountrySites(ctx)[equal]; !state.ProbationSince.Equal(now) || !strings.HasPrefix(state.Judgement, "on probation for") {
			t.Fatalf("the trial began a second time: %s", describeEgressCountrySiteTestState(state))
		}
		if result := refreshEgressCountrySites(ctx, later, sites, false); result.graduated != 1 {
			t.Fatalf("not graduated on its own week: %+v %s", result, describeEgressCountrySiteTestState(model.GetProviderEgressCountrySites(ctx)[equal]))
		}
	})
}

// A tally that cannot be read ends the judgement of every site: no state changes,
// not even of the sites kept in the tally that can be read.
func TestEgressCountrySitesKeepTheirStatesWhenATallyCannotBeRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Cleanup(server.Config.PushSimpleResource(model.ProviderEgressSitesResourceName, egressCountrySiteRefreshTestCatalog))
		sites, err := controller.LoadProviderEgressSites()
		if err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc().Truncate(time.Microsecond)
		listed, urls := model.ProviderEgressCountrySitesListed(sites.Countries)
		states := []*model.ProviderEgressCountrySite{}
		for i, key := range listed {
			states = append(states, &model.ProviderEgressCountrySite{ProviderEgressCountrySiteKey: key, Url: urls[key],
				ProbationSince: now.Add(-9 * 24 * time.Hour), Scored: i == 0, TrialVersion: model.ProviderEgressCountryTrialVersion})
		}
		model.SetProviderEgressCountrySites(ctx, states, listed)
		refreshEgressCountrySites(ctx, now.Add(-time.Hour), sites, false)
		describe := func() string {
			lines := []string{}
			for _, key := range listed {
				state := model.GetProviderEgressCountrySites(ctx)[key]
				lines = append(lines, describeEgressCountrySiteTestState(state)+" "+state.JudgedTime.String()+" "+state.ProbationSince.String())
			}
			return strings.Join(lines, "\n")
		}
		before := describe()
		rename := func(from string, to string) {
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+from+` RENAME TO `+to)) })
		}
		rename("provider_egress_country_trial_tally", "country_trial_tally_test_gone")
		raised := func() (raised any) {
			defer func() { raised = recover() }()
			refreshEgressCountrySites(ctx, now, sites, false)
			return nil
		}()
		rename("country_trial_tally_test_gone", "provider_egress_country_trial_tally")
		if raised == nil {
			t.Error("the refresh went on without the tally")
		}
		if after := describe(); after != before {
			t.Errorf("the states changed:\n%s\nwere\n%s", after, before)
		}
		// with the tally back they are judged again
		if result := refreshEgressCountrySites(ctx, now, sites, false); result.judged != len(listed) || describe() == before {
			t.Errorf("not judged again: %+v", result)
		}
	})
}
