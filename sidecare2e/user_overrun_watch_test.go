//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How URnetwork's operators see overruns in OVR-7 and OVR-8: the services' metrics as a collector keeps them, the
// inference dashboard's panels over them, and the monitor, which reads the charge rows as a role of its own and posts
// to a Slack of the test's.
package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/grafana"
	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/monitort3"
	"github.com/urnetwork/server/sidecart3"
)

const (
	// What the five counters' names begin with.
	userOvrMetrics = "urnetwork_compute_direct_"
	// A model neither seller lists, which a receipt names.
	userOvrUnlisted = "synthetic-unlisted-70b"
)

// A counter of the services' in a panel's expression.
var userOvrCounterNames = regexp.MustCompile("urnetwork_[a-z0-9_]+")

// Engy's answer of a model outside the catalog. Its receipt's own charge is $1.05, and the network's $1.26.
func userOvrUnlistedPast(answer string) *computetest.FakeInferenceTurn {
	turn := userOvrServed(answer, userOvrUnlisted, 60_000, 20_000)
	turn.ReceiptChargeMicro = 1_050_000
	return turn
}

// Stores the hour's read of engy's prices, as compute_provider_prices does. Its value of gamma is what a charge the
// catalog has no price for is counted in.
func (self *userOvrWorld) readPrices(ctx context.Context) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	gammaNanoUsd, model := sidecar.DefaultInferEngySettings().GammaNanoUsd, userOvrModels()[0]
	if err := computeservice.NewComputeProviderStore(db, self.directComputeWorld.settings.Providers).WritePriceReads(ctx, []*computeservice.ComputeProviderPriceRead{{
		Provider: computeservice.ComputeProviderIdEngy, Item: computeservice.ComputeProviderPriceItemModel, ItemId: model.ModelId,
		ReadTime: self.clock.Now(), GammaNanoUsd: gammaNanoUsd,
		InputNanoGammaPerMillion:  model.InputMicroUsdPerMillion * 1_000 * computeLedgerCredit / gammaNanoUsd,
		OutputNanoGammaPerMillion: model.OutputMicroUsdPerMillion * 1_000 * computeLedgerCredit / gammaNanoUsd,
	}}); err != nil {
		t.Fatalf("read engy's prices: %v", err)
	}
}

// What a collector reads of the services now.
func (self *userOvrWorld) scrape() *sidecartest.MetricsScrape {
	self.t.Helper()
	scrape, err := sidecart3.ScrapeT3Metrics()
	if err != nil {
		self.t.Fatal(err)
	}
	return scrape
}

// One served model as the counters name it.
type userOvrModel struct {
	provider, model string
}

// The direct calls the rows hold of one served model.
type userOvrTally struct {
	settled, mismatches, overruns int
	past                          int64
}

// Counts the rows by the model that served, as the charge rows name it.
func userOvrTallies(t testing.TB, rows []*userOvrRow) map[userOvrModel]*userOvrTally {
	t.Helper()
	tallies := map[userOvrModel]*userOvrTally{}
	for _, row := range rows {
		provider, ok := computemodel.ComputeDirectProviderSlug(row.provider)
		if !ok {
			t.Fatalf("a direct charge names the provider %d", row.provider)
		}
		served := userOvrModel{provider: provider, model: row.catalogId}
		tally := tallies[served]
		if tally == nil {
			tally = &userOvrTally{}
			tallies[served] = tally
		}
		tally.settled++
		if row.declaredId != "" {
			tally.mismatches++
		}
		if 0 < row.overrun {
			tally.overruns++
			tally.past += row.overrun
		}
	}
	return tallies
}

// What the four counters of calls rose by if they counted the rows, each series as an exposition names it.
func userOvrCounters(tallies map[userOvrModel]*userOvrTally) map[string]float64 {
	counters := map[string]float64{}
	for served, tally := range tallies {
		for family, value := range map[string]float64{"settled_total": float64(tally.settled), "mismatches_total": float64(tally.mismatches),
			"overruns_total": float64(tally.overruns), "overrun_nano_usd_total": float64(tally.past)} {
			if 0 < value {
				counters[fmt.Sprintf("%s%s{model=%q,provider=%q}", userOvrMetrics, family, served.model, served.provider)] = value
			}
		}
	}
	return counters
}

// One look at the dashboard, a time past the history's start.
type userOvrReading struct {
	at time.Duration
	// the calls of the hour before, and those of the hours before that whose series still stand in the hour
	rows, older []*userOvrRow
	// The settled calls as Prometheus counts them. A series older than the hour gives its increase, which is stretched
	// from the time sampled to the hour's edge; every other counts whole.
	settled float64
	// The answers and pauses, by provider and answer.
	answers map[[2]string]float64
}

// What each of the nine panels shows, worked out from the rows. A series that stood before the hour and did not move in it
// shows as zero.
func (self *userOvrReading) panels(t testing.TB) map[int][]*sidecartest.PromtoolSample {
	t.Helper()
	tallies, older := userOvrTallies(t, self.rows), userOvrTallies(t, self.older)
	overruns, past := 0, int64(0)
	providers := map[string]*userOvrTally{}
	want := map[int][]*sidecartest.PromtoolSample{}
	show := func(panel int, value float64, labels string, args ...any) {
		want[panel] = append(want[panel], &sidecartest.PromtoolSample{Labels: "{" + fmt.Sprintf(labels, args...) + "}", Value: value})
	}
	served := slices.SortedFunc(maps.Keys(tallies), func(a, b userOvrModel) int {
		return cmp.Or(strings.Compare(a.provider, b.provider), strings.Compare(a.model, b.model))
	})
	for model := range older {
		if tallies[model] == nil {
			served = append(served, model)
		}
	}
	for _, model := range served {
		now, before := tallies[model], older[model]
		if now == nil {
			now = &userOvrTally{}
		}
		if before == nil {
			before = &userOvrTally{}
		}
		if providers[model.provider] == nil {
			providers[model.provider] = &userOvrTally{}
		}
		provider := providers[model.provider]
		provider.mismatches += now.mismatches
		provider.overruns += now.overruns
		provider.past += now.past
		overruns, past = overruns+now.overruns, past+now.past
		if 0 < now.overruns+before.overruns {
			show(6, float64(now.overruns), "model=%q,provider=%q", model.model, model.provider)
			show(7, float64(now.past)/1e9, "model=%q,provider=%q", model.model, model.provider)
		}
	}
	show(1, float64(overruns), "")
	show(2, float64(past)/1e9, "")
	show(3, float64(overruns)/self.settled, "")
	for _, provider := range slices.Sorted(maps.Keys(providers)) {
		show(4, float64(providers[provider].overruns), "provider=%q", provider)
		show(5, float64(providers[provider].past)/1e9, "provider=%q", provider)
		show(8, float64(providers[provider].mismatches), "provider=%q", provider)
	}
	for answer, count := range self.answers {
		show(9, count, "answer=%q,provider=%q", answer[1], answer[0])
	}
	return want
}

// The inference dashboard over what a collector scraped of a case, looked at more than once.
type userOvrPanels struct {
	series    []*sidecartest.PromtoolSeries
	readings  []*userOvrReading
	forbidden []string
}

func (self *userOvrPanels) dashboard(t testing.TB) *monitort3.T3Dashboard {
	t.Helper()
	dashboard, err := monitort3.NewT3Dashboard("inference.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	return dashboard
}

// The dashboard has nine panels over the five counters, and neither they nor the series they read hold anything
// forbidden.
func (self *userOvrPanels) check(t testing.TB) {
	t.Helper()
	dashboard := self.dashboard(t)
	for _, reading := range self.readings {
		file, err := dashboard.TestFile(self.series, time.Minute, reading.at, reading.panels(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, form := range self.forbidden {
			if strings.Contains(string(file), form) {
				t.Errorf("the panels or their series hold %q", form)
			}
		}
	}
	read := map[string]bool{}
	for _, panel := range dashboard.Panels() {
		for _, form := range self.forbidden {
			if strings.Contains(panel.Title+panel.Legend+panel.Expr, form) {
				t.Errorf("panel %d holds %q", panel.Id, form)
			}
		}
		for _, name := range userOvrCounterNames.FindAllString(panel.Expr, -1) {
			read[name] = true
		}
	}
	counters := []string{}
	for _, family := range []string{"mismatches_total", "overrun_answers_total", "overrun_nano_usd_total", "overruns_total", "settled_total"} {
		counters = append(counters, userOvrMetrics+family)
	}
	if names := slices.Sorted(maps.Keys(read)); !slices.Equal(names, counters) || len(dashboard.Panels()) != 9 {
		t.Errorf("the dashboard's %d panels read %q, want nine over the five counters %q", len(dashboard.Panels()), names, counters)
	}
}

// The pinned promtool works out what each panel shows at each look. Without it the files it would check are logged, and
// the test is not run.
func (self *userOvrPanels) evaluate(t testing.TB) {
	t.Helper()
	dashboard := self.dashboard(t)
	evaluated := monitort3.DefaultT3DashboardSettings().Promtool != ""
	for _, reading := range self.readings {
		want := reading.panels(t)
		if !evaluated {
			file, err := dashboard.TestFile(self.series, time.Minute, reading.at, want)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("the panels after %s, for promtool test rules: %s", reading.at, file)
			continue
		}
		if err := dashboard.Check(t.Context(), self.series, time.Minute, reading.at, want); err != nil {
			t.Errorf("the panels after %s: %v", reading.at, err)
		}
	}
	if !evaluated {
		t.Skip("not run: step 3 alone, the nine panels evaluated by promtool. " + monitort3.T3PromtoolVariable +
			" names no pinned promtool 3.5.0 for Linux in the test image. The files it would check are in this log.")
	}
}

// The person's app lists the direct charges the rows hold of their network, and what ran past.
func (self *userOvrPerson) checkCharges(ctx context.Context, rows []*userOvrRow) {
	t := self.world.t
	t.Helper()
	type direct struct {
		amount, overrun int64
		catalogId       string
	}
	want, got := map[sidecar.Id]direct{}, map[sidecar.Id]direct{}
	for _, row := range rows {
		if row.networkId == self.networkId() {
			want[row.chargeId] = direct{amount: row.amount, overrun: row.overrun, catalogId: row.catalogId}
		}
	}
	for _, row := range self.charges(ctx) {
		if _, ok := computemodel.ComputeDirectProviderSlug(row.Charge.Provider); ok {
			got[row.Charge.ChargeId] = direct{amount: row.Charge.AmountNanoUsd, overrun: row.Charge.OverrunNanoUsd, catalogId: row.Charge.CatalogId}
		}
	}
	if len(want) == 0 || !reflect.DeepEqual(got, want) {
		t.Errorf("%s's app lists the direct charges %+v, want %+v", self.name, got, want)
	}
}

// The monitor over the world's database, with a role of its own that only reads, and the Slack it posts to.
type userOvrWatch struct {
	world *userOvrWorld
	// what the monitor's loop reads through, and what the test's own runs of the signal read through
	source, reader *monitort3.T3MonitorSource
	signal         monitor.Signal
	slack          *sidecartest.FakeSlack
	// nil once it has ended
	loop *monitort3.T3Monitor
}

// Starts the monitor's loop over the overruns' signal, its five minutes cut to milliseconds. The migrations' version
// reads as before the ledger's until the fault it answers is cleared. The case ends it before its database goes.
func (self *userOvrWorld) openWatch(ctx context.Context) (*userOvrWatch, *monitort3.T3MonitorFault) {
	t := self.t
	t.Helper()
	open := func() *monitort3.T3MonitorSource {
		source, err := monitort3.NewT3MonitorSource(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	slack, err := sidecartest.NewFakeSlack(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	signalSettings := monitor.DefaultInferenceOverrunsSettings()
	signalSettings.Cadence = 50 * time.Millisecond
	watch := &userOvrWatch{world: self, source: open(), reader: open(), signal: monitor.NewInferenceOverrunsSignalWithSettings(signalSettings), slack: slack}
	if !watch.source.HasRole() {
		t.Fatal("the monitor has no role of its own")
	}
	if _, err := watch.source.PostgreSQL(ctx, "DELETE FROM compute_charge"); err == nil {
		t.Error("the monitor's role may write")
	}
	unmigrated := watch.source.AddFault(monitort3.T3MonitorFaultArgs{Part: "inference-overruns-schema */", Change: func([]monitor.Row) []monitor.Row {
		return []monitor.Row{{"0", "f"}}
	}})
	slackSettings := monitor.DefaultSlackAlertNotifierSettings()
	slackSettings.WebhookUrl, slackSettings.Environment = slack.WebhookUrl(), "synthetic"
	slackSettings.StartDigestHold, slackSettings.StartWindow = 100*time.Millisecond, 100*time.Millisecond
	slackSettings.PostInterval, slackSettings.SummaryInterval = 10*time.Millisecond, 50*time.Millisecond
	// the case's hours pass within a minute, which holds more than the ten messages the monitor posts of one
	slackSettings.MaxMessagesPerMinute = 100
	watch.loop = monitort3.StartT3Monitor(ctx, &monitort3.T3MonitorArgs{Source: watch.source, Signals: []monitor.Signal{watch.signal}, Slack: slackSettings})
	return watch, unmigrated
}

// Ends the loop after it has posted what it holds.
func (self *userOvrWatch) stop(ctx context.Context) {
	if self.loop == nil {
		return
	}
	if err := self.loop.Close(context.WithoutCancel(ctx)); err != nil {
		self.world.t.Errorf("the monitor's loop: %v", err)
	}
	self.loop = nil
}

// Ends the monitor, its roles and its Slack.
func (self *userOvrWatch) close(ctx context.Context) {
	t := self.world.t
	self.stop(ctx)
	for _, source := range []*monitort3.T3MonitorSource{self.source, self.reader} {
		if err := source.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	}
	self.slack.Close()
	if t.Failed() {
		for _, message := range self.slack.Messages() {
			t.Logf("slack: %s", strings.ReplaceAll(message.Text, "\n", " | "))
		}
	}
}

// The queries whose tag is part, of those the monitor's loop has asked.
func (self *userOvrWatch) asked(part string) int {
	count := 0
	for _, query := range self.source.Queries() {
		if strings.Contains(query, part) {
			count++
		}
	}
	return count
}

// Waits until the loop has looked count times more.
func (self *userOvrWatch) passes(ctx context.Context, count int) {
	t := self.world.t
	t.Helper()
	const part = "monitor-signal-2.33-inference-overruns-schema */"
	seen := self.asked(part)
	awaitPassiveVaultT3(t, ctx, "the monitor's passes", func(context.Context) (bool, error) { return seen+count <= self.asked(part), nil })
}

// Waits for a message that holds every one of parts, after the first count that do.
func (self *userOvrWatch) says(ctx context.Context, count int, parts ...string) {
	t := self.world.t
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := self.slack.Party().Await(wait, func() bool { return count < len(self.slack.Matching(parts...)) }); err != nil {
		t.Fatalf("the monitor never said %q: %v", parts, err)
	}
}

// The deployed monitor runs the overruns' signal once, every five minutes, at the page tier, and URnetwork's dashboard of
// these counters carries no alert of its own: whatever Grafana's rules and contact points are, overruns add nothing.
func userOvrMonitorDeployed(t testing.TB) {
	t.Helper()
	signals := slices.DeleteFunc(monitor.NewSignals(), func(signal monitor.Signal) bool { return signal.Key() != "inference-overruns" })
	if len(signals) != 1 || signals[0].Number() != "2.33" || signals[0].Cadence() != 5*time.Minute {
		t.Errorf("the monitor runs %d signals of overruns, want one numbered 2.33 every five minutes: %+v", len(signals), signals)
	}
	encoded, err := grafana.DefaultDashboard("inference.json")
	if err != nil {
		t.Fatal(err)
	}
	dashboard := struct {
		Panels []map[string]json.RawMessage `json:"panels"`
	}{}
	if err := json.Unmarshal(encoded, &dashboard); err != nil || len(dashboard.Panels) == 0 {
		t.Fatalf("read the inference dashboard's %d panels: %v", len(dashboard.Panels), err)
	}
	for _, panel := range dashboard.Panels {
		if alert, ok := panel["alert"]; ok {
			t.Errorf("a panel of the inference dashboard raises an alert in Grafana: %s", alert)
		}
	}
}

// How an alert is known in Slack.
func userOvrAlert(class, provider string) string {
	return " · " + class + " · inference/" + provider
}

// One run of the signal answers exactly want, by class and target, each naming what the loop's message leaves out. The
// run asks the ledger once.
func (self *userOvrWatch) check(ctx context.Context, label string, want ...*monitor.Alert) monitor.Alerts {
	t := self.world.t
	t.Helper()
	asked := len(self.reader.Queries())
	alerts, err := self.signal.Run(ctx, monitor.SignalSettings{Environment: "synthetic", Source: self.reader})
	if err != nil {
		t.Fatalf("%s: the signal: %v", label, err)
	}
	reads := 0
	for _, query := range self.reader.Queries()[asked:] {
		if strings.Contains(query, "/* monitor-signal-2.33-inference-overruns */") {
			reads++
		}
		if !strings.Contains(query, "/* monitor-signal-2.33-inference-overruns") {
			t.Errorf("%s: the probe asks without its tag: %s", label, query)
		}
	}
	if reads != 1 {
		t.Errorf("%s: the probe reads the charges %d times", label, reads)
	}
	if len(alerts) != len(want) {
		t.Errorf("%s: the signal raises %d alerts, want %d: %+v", label, len(alerts), len(want), alerts)
	}
	for _, expected := range want {
		index := slices.IndexFunc(alerts, func(alert monitor.Alert) bool {
			return alert.Class == expected.Class && alert.Target == expected.Target
		})
		if index < 0 {
			t.Errorf("%s: the signal raises no %s of %s", label, expected.Class, expected.Target)
			continue
		}
		if got := alerts[index]; got.Severity != expected.Severity || got.Symptom != expected.Symptom || got.Evidence != expected.Evidence {
			t.Errorf("%s: the signal raises %s, %q with %q, want %s, %q with %q", label, got.Severity, got.Symptom, got.Evidence, expected.Severity, expected.Symptom, expected.Evidence)
		}
	}
	return alerts
}

// Neither what the monitor posted nor what its own query and its alerts hold is any of forbidden.
func (self *userOvrWatch) checkNames(ctx context.Context, alerts monitor.Alerts, forbidden []string) {
	t := self.world.t
	t.Helper()
	if err := self.slack.CheckNone(forbidden...); err != nil {
		t.Error(err)
	}
	encoded, err := json.Marshal(alerts)
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]string{"the alerts": string(encoded), "the alerts' text": alerts.Markdown()}
	queries := self.reader.Queries()
	index := slices.IndexFunc(queries, func(query string) bool {
		return strings.Contains(query, "/* monitor-signal-2.33-inference-overruns */")
	})
	if index < 0 {
		t.Fatal("the probe never read the charges")
	}
	rows, err := self.reader.PostgreSQL(ctx, queries[index])
	if err != nil {
		t.Fatal(err)
	}
	held["what leaves PostgreSQL"] = fmt.Sprint(rows)
	for where, text := range held {
		for _, form := range forbidden {
			if strings.Contains(text, form) {
				t.Errorf("%s hold %q", where, form)
			}
		}
	}
}

// Moves the settled direct charges of a provider an hour and a minute back. The probe asks PostgreSQL for the last hour
// by PostgreSQL's own clock, which no schedule of the world moves.
func (self *userOvrWorld) hourPasses(ctx context.Context, provider int16) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		moved, err := tx.Exec(ctx, `UPDATE compute_charge SET settle_time = settle_time - interval '61 minutes' WHERE provider = $1`, provider)
		if err == nil && moved.RowsAffected == 0 {
			err = fmt.Errorf("provider %d has no charge", provider)
		}
		return err
	}, operator.DbIsolationReadCommitted); err != nil {
		t.Fatalf("an hour passes: %v", err)
	}
}

// The ids of everyone at the desks, and of every row, in each form an id is written in.
func userOvrIdForms(rows []*userOvrRow, people ...*userOvrPerson) []string {
	ids := userOvrRowIds(rows)
	for _, person := range people {
		for _, device := range person.devices() {
			identity := device.Sidecar().Identity()
			ids = append(ids, identity.NetworkId, identity.SidecarId, identity.ClientId)
		}
	}
	return sidecartest.IdentityForms(ids...)
}

// Brings the schedule to at, a later day. URnetwork's sitting has filed that day's policy tickets, each caller fetches
// them, and the broker starts again, since its own hourly reads follow the wall clock.
func (self *userOvrWorld) advanceDay(ctx context.Context, at time.Time, callers ...*directComputeCaller) {
	t := self.t
	t.Helper()
	self.advanceTo(at)
	batch, err := self.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: self.policy.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.tickets.Sit(batch)
	self.restartBroker(ctx)
	for _, caller := range callers {
		if err := caller.policyDevice.Fetcher.Fetch(ctx); err != nil {
			t.Fatalf("%s reads the day's policy ticket: %v", caller.device.Name, err)
		}
		self.awaitCaller(ctx, caller.device)
	}
}
