// Monitor booked direct-call overruns without exporting network identities.
package monitor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
)

// Thresholds for one provider's settled direct calls. All fields must be positive.
type InferenceOverrunsSettings struct {
	// The sampling interval. Five minutes catches a booked overrun on the next check.
	Cadence time.Duration
	// The trailing number of hours used for both counts and recovery.
	WindowHours int
	// The minimum distinct networks for a provider-wide surge.
	PageNetworkCount int64
	// The exclusive upper bound for a warning alone, in nano-USD.
	PageNanoUsd int64
}

// DESIGN-COMPUTE §44.11 evaluates one provider over one hour.
func DefaultInferenceOverrunsSettings() *InferenceOverrunsSettings {
	return &InferenceOverrunsSettings{
		Cadence:          5 * time.Minute,
		WindowHours:      1,
		PageNetworkCount: 3,
		PageNanoUsd:      50 * 1_000_000_000,
	}
}

// SIGNALS.md §2.33. The ledger books each direct overrun once. Only the
// database counts the distinct networks behind one provider's charges.
func NewInferenceOverrunsSignal() Signal {
	return NewInferenceOverrunsSignalWithSettings(DefaultInferenceOverrunsSettings())
}

// Enable each source only when this binary contains its migration.
func NewInferenceOverrunsSignalWithSettings(settings *InferenceOverrunsSettings) Signal {
	probe := inferenceOverrunsProbe{settings: *settings}
	if server.SidecarMgC1Linked() {
		probe.ledgerVersion = server.CodeMigrationVersion("sidecar_mg_c1")
	}
	if server.SidecarMgC2Linked() {
		probe.catalogVersion = server.CodeMigrationVersion("sidecar_mg_c2")
	}
	return &signalAdapter{
		number: "2.33", key: "inference-overruns", name: "Direct-call inference overruns", probe: probe,
	}
}

// A zero migration version leaves that source disabled.
type inferenceOverrunsProbe struct {
	ledgerVersion  int
	catalogVersion int
	settings       InferenceOverrunsSettings
}

// Provider incidents belong to the PostgreSQL probe.
func (inferenceOverrunsProbe) id() string { return "pg/inference-overruns" }

// The surge reaches the page tier on its first observation.
func (inferenceOverrunsProbe) tier() string { return tierPage }

// Read on the configured schedule, independently of the Mimir dashboard.
func (self inferenceOverrunsProbe) cadence() time.Duration { return self.settings.Cadence }

const inferenceOverrunsSchemaQuery = `
/* monitor-signal-2.33-inference-overruns-schema */
SELECT coalesce(max(end_version_number), 0)::bigint,
       EXISTS (SELECT 1 FROM pg_attribute
               WHERE attrelid = to_regclass('public.compute_charge')
                 AND attname = 'overrun_nano_usd' AND NOT attisdropped)
FROM migration_audit
WHERE status = 'success'
`

// GROUPING distinguishes a provider total from a call with no catalog id.
// Both rollups belong to one snapshot. A model can appear on many networks
// and a network under many models, so their distinct counts cannot be added.
func (self inferenceOverrunsProbe) query() string {
	return fmt.Sprintf(`
/* monitor-signal-2.33-inference-overruns */
SELECT provider, catalog_id, count(*), sum(overrun_nano_usd), count(DISTINCT network_id),
       grouping(catalog_id)
FROM compute_charge
WHERE kind = 1 AND overrun_nano_usd > 0 AND settle_time > now() - interval '%d hour'
GROUP BY GROUPING SETS ((provider, catalog_id), (provider))
`, self.settings.WindowHours)
}

// The latest published catalog is public. Never copy provider-supplied text
// from a charge into the alert, even when it looks like a catalog name.
const inferenceOverrunsCatalogQuery = `
/* monitor-signal-2.33-inference-overruns-catalog */
SELECT version, encode(answer, 'hex'), encode(answer_sha256, 'hex')
FROM compute_catalog_version
ORDER BY version DESC LIMIT 1
`

// Probe the migration head before referring to a table PostgreSQL might not have.
func (self inferenceOverrunsProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	if self.ledgerVersion <= 0 {
		return nil, nil
	}
	if self.settings.Cadence <= 0 || self.settings.WindowHours <= 0 || self.settings.PageNetworkCount <= 0 || self.settings.PageNanoUsd <= 0 {
		return nil, errors.New("invalid inference overrun thresholds")
	}
	rows, err := env.runner.pg(ctx, inferenceOverrunsSchemaQuery)
	if err != nil {
		return nil, errors.New("inference overruns schema query failed")
	}
	if len(rows) != 1 || len(rows[0]) != 2 {
		return nil, errors.New("incomplete inference overruns schema observation")
	}
	head, err := parseStrictInt64(rows[0].str(0))
	if err != nil || head < 0 || (rows[0].str(1) != "t" && rows[0].str(1) != "f") {
		return nil, errors.New("invalid inference overruns schema observation")
	}
	if head < int64(self.ledgerVersion) {
		return nil, nil
	}
	if rows[0].str(1) != "t" {
		return nil, errors.New("compute charge overrun column unavailable after migration")
	}
	rows, err = env.runner.pg(ctx, self.query())
	if err != nil {
		return nil, errors.New("inference overruns query failed")
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var models map[string]computeservice.ComputeProviderId
	if 0 < self.catalogVersion && int64(self.catalogVersion) <= head {
		catalog, err := env.runner.pg(ctx, inferenceOverrunsCatalogQuery)
		if err != nil {
			return nil, errors.New("inference overruns catalog query failed")
		}
		models, err = inferenceOverrunModels(catalog)
		if err != nil {
			return nil, err
		}
	}
	return self.findings(rows, models)
}

// Check the published bytes and use the same entry validator as a device.
func inferenceOverrunModels(rows []pgRow) (map[string]computeservice.ComputeProviderId, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	if len(rows) != 1 || len(rows[0]) != 3 {
		return nil, errors.New("incomplete inference catalog")
	}
	row := rows[0]
	version, err := strconv.ParseUint(row.str(0), 10, 64)
	if err != nil || version == 0 || 2*computeservice.DefaultComputeBrokerSettings().CatalogAnswerMaxByteCount < len(row[1]) {
		return nil, errors.New("invalid inference catalog header")
	}
	data, err := hex.DecodeString(row[1])
	hash := sha256.Sum256(data)
	if err != nil || hex.EncodeToString(hash[:]) != row[2] {
		return nil, errors.New("inference catalog digest mismatch")
	}
	answer := &protocol.InferCatalogAnswer{}
	if proto.Unmarshal(data, answer) != nil || answer.GetVersion() != version {
		return nil, errors.New("invalid inference catalog version")
	}
	entries, faults, err := sidecar.InferCatalogAnswerEntries(answer, sidecar.DefaultInferSettings())
	if err != nil || len(faults) != 0 {
		return nil, errors.New("invalid inference catalog entries")
	}
	models := map[string]computeservice.ComputeProviderId{}
	for _, entry := range entries {
		model := entry.Entry
		if model.Kind == sidecar.InferCatalogKindDirect {
			models[model.Provider+"-"+model.Model] = computeservice.ComputeProviderId(model.Provider)
		}
	}
	return models, nil
}

// One positive rollup, either a model or the whole provider.
type inferenceOverrunCount struct {
	calls    int64
	nanoUsd  int64
	networks int64
}

// Keep both groupings until every count and amount reconciles.
type inferenceProviderOverruns struct {
	total   inferenceOverrunCount
	byModel map[string]inferenceOverrunCount
}

// A malformed group invalidates the observation, including any earlier groups.
func (self inferenceOverrunsProbe) findings(rows []pgRow, models map[string]computeservice.ComputeProviderId) ([]finding, error) {
	providers := map[computeservice.ComputeProviderId]*inferenceProviderOverruns{}
	for _, row := range rows {
		if len(row) != 6 {
			return nil, errors.New("incomplete inference overrun aggregate")
		}
		code, err := strconv.ParseInt(row.str(0), 10, 16)
		provider, known := computeservice.ComputeProviderIdOf(computeservice.ComputeProviderCode(code))
		kind, _ := computeservice.ComputeProviderKindOf(provider)
		if err != nil || !known || kind != computeservice.ComputeProviderKindInference {
			return nil, errors.New("invalid inference provider")
		}
		calls, callErr := parseStrictInt64(row.str(2))
		amount, amountErr := parseStrictInt64(row.str(3))
		networks, networkErr := parseStrictInt64(row.str(4))
		if callErr != nil || amountErr != nil || networkErr != nil || networks <= 0 || calls < networks || amount < calls {
			return nil, errors.New("invalid inference overrun counts")
		}
		counts := inferenceOverrunCount{calls: calls, nanoUsd: amount, networks: networks}
		group := providers[provider]
		if group == nil {
			group = &inferenceProviderOverruns{byModel: map[string]inferenceOverrunCount{}}
			providers[provider] = group
		}
		switch row[5] {
		case "1":
			if row[1] != "" || group.total.calls != 0 {
				return nil, errors.New("invalid inference provider total")
			}
			group.total = counts
		case "0":
			if _, exists := group.byModel[row[1]]; exists {
				return nil, errors.New("duplicate inference model aggregate")
			}
			group.byModel[row[1]] = counts
		default:
			return nil, errors.New("invalid inference overrun grouping")
		}
	}
	window := "hour"
	if self.settings.WindowHours != 1 {
		window = fmt.Sprintf("%d hours", self.settings.WindowHours)
	}
	var findings []finding
	for _, provider := range slices.Sorted(maps.Keys(providers)) {
		group := providers[provider]
		evidence, err := group.evidence(provider, models)
		if err != nil {
			return nil, err
		}
		total := group.total
		target := "inference/" + string(provider)
		name := string(provider)
		if provider == computeservice.ComputeProviderIdSaygm {
			name = "SayGM"
		}
		warn := finding{
			probeId: self.id(), target: target, class: "inference-overrun", tier: tierWarn, sustain: 1,
			symptom:   fmt.Sprintf("%s charged %d direct calls past their budget reservations in the last %s, %s in all", name, total.calls, window, inferenceOverrunDollars(total.nanoUsd)),
			mechanism: "The settled charge exceeded the reservation for the declared model.",
			baseline:  "Direct calls stay within the budget reserved for the model.",
			observed:  fmt.Sprintf("%d calls across %d networks, %d nano-USD over budget", total.calls, total.networks, total.nanoUsd),
			evidence:  evidence,
			context:   "A modified client on one network can cause an overrun. Its admins were asked how to proceed.",
			action:    "Compare the served model with the declared model (§6.6). For a substitution, open the §4.7 review and remove the model or provider from the catalog.",
			verify:    "Check that the provider has no overrun in the last " + window + ".",
			playbook:  "SIGNALS.md §2.33",
		}
		findings = append(findings, warn)
		if self.settings.PageNetworkCount <= total.networks || self.settings.PageNanoUsd < total.nanoUsd {
			surge := warn
			surge.class = "inference-overrun-surge"
			surge.tier = tierPage
			surge.symptom = fmt.Sprintf("%s charged past budgets in %d networks in the last %s, %s in all", name, total.networks, window, inferenceOverrunDollars(total.nanoUsd))
			surge.context = "A provider may be substituting models or the broker may have missed a price or model change (§9.7)."
			surge.action = "Check provider pricing now. " + warn.action
			findings = append(findings, surge)
		} else {
			// A prior surge stays open until this provider has a quiet hour.
			findings = append(findings, finding{probeId: self.id(), class: "inference-overrun-surge", target: target, clearHold: true})
		}
	}
	return findings, nil
}

// Only names verified for this provider reach the operator.
func (self *inferenceProviderOverruns) evidence(provider computeservice.ComputeProviderId, models map[string]computeservice.ComputeProviderId) (string, error) {
	// Subtract from each positive total so a corrupt sum cannot wrap.
	calls, amount, networks := self.total.calls, self.total.nanoUsd, self.total.networks
	visible := map[string]inferenceOverrunCount{}
	for id, part := range self.byModel {
		if calls < part.calls || amount < part.nanoUsd || self.total.networks < part.networks {
			return "", errors.New("inconsistent inference overrun totals")
		}
		calls -= part.calls
		amount -= part.nanoUsd
		networks -= part.networks
		if models[id] != provider {
			id = "other"
		}
		counts := visible[id]
		counts.calls += part.calls
		counts.nanoUsd += part.nanoUsd
		visible[id] = counts
	}
	if calls != 0 || amount != 0 || 0 < networks {
		return "", errors.New("incomplete inference overrun totals")
	}
	evidence := []string{"Networks were counted without naming them."}
	for _, model := range slices.Sorted(maps.Keys(visible)) {
		counts := visible[model]
		evidence = append(evidence, fmt.Sprintf("%s, %d calls, %s over budget", model, counts.calls, inferenceOverrunDollars(counts.nanoUsd)))
	}
	return strings.Join(evidence, "\n"), nil
}

// Round for display only. Thresholds always use the exact amount.
func inferenceOverrunDollars(nanoUsd int64) string {
	cents := nanoUsd / 10_000_000
	if 5_000_000 <= nanoUsd%10_000_000 {
		cents++
	}
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}
