// Synthetic coverage of the PostgreSQL, alert and privacy boundaries of OVR-8.
package monitor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar/protocol"
)

// Keep the synthetic monitor on both sides of the migration even in a build
// whose pending compute groups are not linked into the server's migration list.
func inferenceOverrunTestSignal(ledgerVersion int) Signal {
	adapter := NewInferenceOverrunsSignal().(*signalAdapter)
	probe := adapter.probe.(inferenceOverrunsProbe)
	probe.ledgerVersion = ledgerVersion
	probe.catalogVersion = 21
	adapter.probe = probe
	return adapter
}

// A single published direct model with a distinct upstream spelling.
func inferenceOverrunTestCatalog(t *testing.T) []Row {
	t.Helper()
	answer := &protocol.InferCatalogAnswer{Version: 2, Models: []*protocol.InferCatalogModel{{
		Provider: "saygm", Model: "test-model", Label: "none",
		Kind:    protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT,
		Efforts: []string{"off"}, DefaultEffort: "off", ContextWindow: 128 * 1024, MaxOutput: 8192,
		Modalities: []string{"text"}, ProviderModelId: "upstream-model",
		InputNanoUsdPerMillion: 1000, OutputNanoUsdPerMillion: 5000,
	}}}
	data, err := proto.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	return []Row{{"2", hex.EncodeToString(data), hex.EncodeToString(digest[:])}}
}

// Expected observation for the production defaults.
func inferenceOverrunTestQuery() string {
	return inferenceOverrunsProbe{settings: *DefaultInferenceOverrunsSettings()}.query()
}

// Answer only the three read-only operations the probe owns.
func inferenceOverrunTestSource(t *testing.T, rows []Row) *syntheticSource {
	t.Helper()
	return &syntheticSource{postgresFn: func(query string) ([]Row, error) {
		switch query {
		case inferenceOverrunsSchemaQuery:
			return []Row{{"21", "t"}}, nil
		case inferenceOverrunTestQuery():
			return rows, nil
		case inferenceOverrunsCatalogQuery:
			return inferenceOverrunTestCatalog(t), nil
		default:
			t.Fatalf("unexpected query %s", query)
			return nil, nil
		}
	}}
}

// The migration gate never issues a charge read on an older server.
func TestInferenceOverrunsRegistrationAndGate(t *testing.T) {
	found := 0
	for _, signal := range NewSignals() {
		if signal.Key() != "inference-overruns" {
			continue
		}
		found++
		if signal.ID() != "pg/inference-overruns" || signal.Number() != "2.33" || signal.Cadence() != 5*time.Minute {
			t.Errorf("unexpected metadata %+v", signal)
		}
	}
	if found != 1 {
		t.Fatalf("registered %d times", found)
	}
	for _, class := range []string{"inference-overrun", "inference-overrun-surge"} {
		if kind, ok := alertClassKinds[class]; !ok || kind != incidentAlertClass {
			t.Errorf("missing incident class %s", class)
		}
	}
	if _, ok := pageClassOf("compute-direct-absorbed-high"); ok {
		t.Error("obsolete daily page remains")
	}
	for _, text := range []string{"/* monitor-signal-2.33-inference-overruns */", "FROM compute_charge", "count(DISTINCT network_id)", "kind = 1 AND overrun_nano_usd > 0", "settle_time > now() - interval '1 hour'", "GROUP BY GROUPING SETS ((provider, catalog_id), (provider))"} {
		if !strings.Contains(inferenceOverrunTestQuery(), text) {
			t.Errorf("missing %q", text)
		}
	}
	for _, test := range []struct {
		name    string
		version int
		schema  []Row
		calls   int
		fails   bool
	}{
		{name: "unlinked", version: 0, schema: nil, calls: 0, fails: false},
		{name: "before", version: 20, schema: []Row{{"19", "f"}}, calls: 1, fails: false},
		{name: "missing column", version: 20, schema: []Row{{"20", "f"}}, calls: 1, fails: true},
		{name: "empty", version: 20, schema: nil, calls: 1, fails: true},
		{name: "invalid", version: 20, schema: []Row{{"-1", "t"}}, calls: 1, fails: true},
		{name: "deployed", version: 20, schema: []Row{{"20", "t"}}, calls: 2, fails: false},
	} {
		calls := 0
		source := &syntheticSource{postgresFn: func(query string) ([]Row, error) {
			calls++
			if query == inferenceOverrunsSchemaQuery {
				return test.schema, nil
			}
			if query != inferenceOverrunTestQuery() {
				t.Fatal("unexpected catalog read")
			}
			return nil, nil
		}}
		alerts, err := inferenceOverrunTestSignal(test.version).Run(t.Context(), syntheticSettings(source))
		if (err != nil) != test.fails || len(alerts) != 0 || calls != test.calls {
			t.Errorf("%s got %d calls, alerts %+v, error %v", test.name, calls, alerts, err)
		}
	}
}

// OVR-8. The two providers have independent alerts and recovery holds. A
// provider-wide distinct count cannot be inferred from the per-model counts.
func TestInferenceOverrunsByProviderAndPrivacy(t *testing.T) {
	providerRows := []Row{
		{"3", "saygm-test-model", "2", "2500000000", "2", "0"},
		{"3", "synthetic-network-id", "1", "500000000", "1", "0"},
		{"3", "synthetic-request-id", "1", "100000000", "1", "0"},
		{"3", "", "4", "3100000000", "2", "1"},
		{"2", "saygm-test-model", "1", "39000000000", "1", "0"},
		{"2", "synthetic-member-id", "1", "10000000000", "1", "0"},
		{"2", "", "2", "49000000000", "2", "1"},
	}
	probe := inferenceOverrunTestSignal(20)
	run := func(rows []Row) (Alerts, []SignalClassClearHold) {
		t.Helper()
		observed := &signalClearHoldObservation{}
		ctx := context.WithValue(t.Context(), signalClearHoldContextKey{}, observed)
		alerts, err := probe.Run(ctx, syntheticSettings(inferenceOverrunTestSource(t, rows)))
		if err != nil {
			t.Fatal(err)
		}
		for _, alert := range alerts {
			requireAlertOmits(t, alert, "synthetic-network-id", "synthetic-member-id", "synthetic-request-id", "upstream-model")
			if alert.Sustain != 1 || !strings.Contains(alert.Action, "served model") || !strings.Contains(alert.Action, "§4.7") {
				t.Errorf("missing first-observation guidance %+v", alert)
			}
		}
		return alerts, observed.snapshot(false)
	}
	alerts, holds := run(providerRows)
	if len(alerts) != 2 || len(holds) != 2 {
		t.Fatalf("expected two warnings, got %+v, holds %+v", alerts, holds)
	}
	for _, alert := range alerts {
		if alert.Severity != SeverityWarn || alert.Class != "inference-overrun" {
			t.Errorf("unexpected warning %+v", alert)
		}
		switch alert.Target {
		case "inference/saygm":
			if alert.Symptom != "SayGM charged 4 direct calls past their budget reservations in the last hour, $3.10 in all" ||
				!strings.Contains(alert.Evidence, "saygm-test-model, 2 calls, $2.50") || !strings.Contains(alert.Evidence, "other, 2 calls, $0.60") || !strings.Contains(alert.Evidence, "Networks were counted") {
				t.Errorf("missing model evidence %+v", alert)
			}
		case "inference/engy":
			if !strings.Contains(alert.Evidence, "other, 2 calls, $49.00") || strings.Contains(alert.Evidence, "saygm") {
				t.Errorf("cross-provider model leak %+v", alert)
			}
		default:
			t.Errorf("unexpected target %q", alert.Target)
		}
	}
	providerRows[3][4] = "3"
	alerts, holds = run(providerRows)
	page := requireAlertClass(t, alerts, "inference-overrun-surge")
	if len(alerts) != 3 || page.Target != "inference/saygm" || page.Severity != SeverityPage || !strings.Contains(page.Symptom, "3 networks") || !strings.Contains(page.Action, "pricing now") || len(holds) != 1 || holds[0].Target != "inference/engy" {
		t.Errorf("incorrect surge %+v or holds %+v", page, holds)
	}
	alerts, holds = run(providerRows[4:])
	if len(alerts) != 1 || alerts[0].Target != "inference/engy" || len(holds) != 1 || holds[0].Target != "inference/engy" {
		t.Errorf("quiet SayGM still held %+v %+v", alerts, holds)
	}
	if alerts, holds = run(nil); len(alerts)+len(holds) != 0 {
		t.Fatal("a quiet hour retained an incident")
	}
}

// A single nano-USD over $50 pages before the display rounds to cents.
func TestInferenceOverrunsDollarBoundary(t *testing.T) {
	for _, amount := range []string{"49000000000", "50000000000", "50000000001", "51000000000"} {
		rows := []Row{{"2", "", "1", amount, "1", "0"}, {"2", "", "1", amount, "1", "1"}}
		alerts, err := inferenceOverrunTestSignal(20).Run(t.Context(), syntheticSettings(inferenceOverrunTestSource(t, rows)))
		if err != nil {
			t.Fatal(err)
		}
		wantPage := amount == "50000000001" || amount == "51000000000"
		if !slices.ContainsFunc(alerts, func(alert Alert) bool { return alert.Severity == SeverityWarn }) || slices.ContainsFunc(alerts, func(alert Alert) bool { return alert.Severity == SeverityPage }) != wantPage {
			t.Errorf("wrong threshold for %s, got %+v", amount, alerts)
		}
	}
}

// Duplicate or inconsistent groups invalidate the whole observation.
func TestInferenceOverrunsRejectMalformedAggregates(t *testing.T) {
	model := Row{"3", "saygm-test-model", "2", "5000", "2", "0"}
	total := Row{"3", "", "2", "5000", "2", "1"}
	invalid := [][]Row{{model}, {total}, {model, total, total}, {model, total, model}, {model, {"3"}}, {model, {"3", "", "2", "5001", "2", "1"}}}
	for column, values := range map[int][]string{0: {"0", "65539", "4", "synthetic-network-id"}, 2: {"0", "1", "-5", "1.5"}, 3: {"0", "9223372036854775808", "synthetic-network-id"}, 4: {"0", "3", "-1"}, 5: {"2", ""}} {
		for _, value := range values {
			broken := slices.Clone(model)
			broken[column] = value
			invalid = append(invalid, []Row{total, broken})
		}
	}
	for i, rows := range invalid {
		alerts, err := inferenceOverrunTestSignal(20).Run(t.Context(), syntheticSettings(inferenceOverrunTestSource(t, rows)))
		if err == nil || len(alerts) > 0 || strings.Contains(err.Error(), "synthetic-network-id") {
			t.Errorf("invalid group %d, alerts %+v, error %v", i, alerts, err)
		}
	}
}

// A failed query or unchecked catalog is a visibility incident.
func TestInferenceOverrunsVisibility(t *testing.T) {
	for _, failed := range []string{inferenceOverrunsSchemaQuery, inferenceOverrunTestQuery(), inferenceOverrunsCatalogQuery, "digest", "version"} {
		source := inferenceOverrunTestSource(t, []Row{{"3", "", "1", "51000000000", "1", "0"}, {"3", "", "1", "51000000000", "1", "1"}})
		pg := source.postgresFn
		source.postgresFn = func(query string) ([]Row, error) {
			if query == failed {
				return nil, errors.New("synthetic-network-id")
			}
			rows, err := pg(query)
			if query == inferenceOverrunsCatalogQuery {
				if failed == "digest" {
					rows[0][2] = "bad"
				}
				if failed == "version" {
					rows[0][0] = "3"
				}
			}
			return rows, err
		}
		monitor := NewWithSignals(syntheticSettings(source), inferenceOverrunTestSignal(20))
		alerts, err := monitor.Run(t.Context())
		if err == nil || len(alerts) != 1 {
			t.Fatalf("unexpected visibility failure %+v %v", alerts, err)
		}
		requireAlertOmits(t, requireAlertClass(t, alerts, "cannot-observe"), "synthetic-network-id")
	}
}
