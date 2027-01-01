package controller

// st_week_proof.go — the week proof on a deployment's own data (model
// st_week_proof.go): one settlement epoch counted twice from one read, by the
// contracts' names and by their usage answers alone, compared to the last unit
// and, for an epoch whose rows a root recorded, with that record.
//
// The epoch's window, amendment, platform endpoints and measurement networks are
// the ones its root's build reads (stLedgerV2AmendedEpochRowsAt), taken once
// before the first slice. What a build does with the two readers' totals
// afterwards, wallets, head flags, census and ledger, reads no contract, so
// equal totals settle equally.
//
// A difference from the record alone is none between the two sums. It says that
// the settlement would read the week otherwise today, with the names as well: the
// measurement networks or the platform endpoints changed after it was recorded,
// or contracts are gone.
//
// Nothing is written: the inputs are read under a shadow close's context
// (st_ledger_v2_shadow_close.go), which stores no amendments file, and the
// command makes the process read only.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/urfoundation/sn/ledger"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// StWeekProofOptions selects what a week proof reads.
type StWeekProofOptions struct {
	Answers model.StWeekProofAnswers
	// Epoch is the settlement epoch. Zero is the latest ended one for derived
	// answers and the running one for stored answers.
	Epoch uint64
	// From and To cut the window inside the epoch. Derived answers read a whole
	// ended epoch without them. Stored answers need both: from the first close
	// that every process had to store an answer for, and to a time that stays
	// the same when the proof goes on.
	From time.Time
	To   time.Time
}

// What the epoch's record holds beside the proof's named sum.
const (
	StWeekProofRecordProviders = "recorded provider rows"
	StWeekProofRecordPool      = "recorded extender pool"
	StWeekProofRecordContracts = "recorded pool contracts"
	StWeekProofRecordPayers    = "recorded pool payers"
	StWeekProofRecordRelay     = "recorded relay rows"
)

// One kind of difference between the named sum and the epoch's record.
type StWeekProofRecordDifference struct {
	Kind string `json:"kind"`
	// the rows, parts, contracts or payers that differ
	Count uint64 `json:"count"`
	// by how many bytes in all, 0 for a kind without bytes
	Bytes uint64 `json:"bytes"`
}

// The named sum compared with what the epoch's root recorded.
type StWeekProofRecord struct {
	Compared bool `json:"compared"`
	// why not, when it was not
	Reason      string                         `json:"reason,omitempty"`
	Providers   uint64                         `json:"providers"`
	Relays      uint64                         `json:"relays"`
	Differences []*StWeekProofRecordDifference `json:"differences,omitempty"`
}

// StWeekProofReport is a proof's result with the inputs it was read under.
type StWeekProofReport struct {
	*model.StWeekProofResult
	DeploymentKey string `json:"deployment_key"`
	NoId          uint64 `json:"no_id"`
	// the whole epoch was read, not a part of it
	WholeEpoch bool `json:"whole_epoch"`
	// the measurement networks: how many, and a hash of the list
	MeasurementNetworks     int    `json:"measurement_networks"`
	MeasurementNetworksHash string `json:"measurement_networks_hash"`
	PlatformEndpoints       int    `json:"platform_endpoints"`
	// nil while the proof is not complete, or reads only a part of the epoch
	Record *StWeekProofRecord `json:"record,omitempty"`
}

// Proven reports that the two sums are equal and nothing else speaks against
// it: a whole epoch was compared with its record too, and does not differ from
// it.
func (self *StWeekProofReport) Proven() bool {
	return self.Equal && (!self.WholeEpoch || (self.Record != nil && self.Record.Compared && len(self.Record.Differences) == 0))
}

// One proof with the epoch it is about.
type StWeekProof struct {
	cfg       *StConfig
	authority *StPayoutEpochAuthority
	spec      *model.StWeekProofSpec
	settings  *model.StWeekProofSettings
	proof     *model.StWeekProof
	whole     bool
}

// NewStWeekProof reads the proof's inputs and starts it, or goes on with the
// one saved in state, which must have been read under the same inputs.
func NewStWeekProof(ctx context.Context, options *StWeekProofOptions, settings *model.StWeekProofSettings, state []byte) (*StWeekProof, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	ctx = withStLedgerV2Shadow(ctx, newStLedgerV2Shadow(nil))
	self := &StWeekProof{cfg: cfg, settings: settings}
	if self.spec, err = self.readSpec(ctx, client, options); err != nil {
		return nil, err
	}
	if self.proof, err = model.NewStWeekProof(self.spec, settings, state); err != nil {
		return nil, err
	}
	return self, nil
}

func (self *StWeekProof) readSpec(ctx context.Context, client StClient, options *StWeekProofOptions) (*model.StWeekProofSpec, error) {
	clock, err := client.Epoch(ctx)
	if err != nil {
		return nil, err
	}
	stored := options.Answers == model.StWeekProofStoredAnswers
	epoch := options.Epoch
	if epoch == 0 {
		epoch = clock.Epoch
		if !stored {
			epoch -= min(epoch, 1)
		}
	}
	switch {
	case epoch == 0 || clock.Epoch < epoch:
		return nil, fmt.Errorf("st week proof: epoch %d can't be read at epoch %d", epoch, clock.Epoch)
	case stored && (options.From.IsZero() || options.To.IsZero()):
		return nil, errors.New("st week proof: stored answers need the time from which every close stores one, and an end")
	}
	// the epoch's start, and its end once it has one
	var start, end time.Time
	if epoch < clock.Epoch {
		if self.authority, err = client.PayoutEpochAuthority(ctx, epoch); err != nil {
			return nil, err
		}
		if self.authority == nil || self.authority.Epoch != epoch || self.authority.PolicyHash != self.cfg.PolicyHash {
			return nil, fmt.Errorf("st week proof: the payout authority of epoch %d is absent or differs", epoch)
		}
		start, end = self.authority.StartTime, self.authority.EndTime
	} else {
		previous, err := client.PayoutEpochAuthority(ctx, epoch-1)
		if err != nil {
			return nil, err
		}
		if previous == nil || previous.Epoch != epoch-1 {
			return nil, fmt.Errorf("st week proof: the payout authority of epoch %d is absent or differs", epoch-1)
		}
		start = previous.EndTime
		if options.To.IsZero() {
			return nil, fmt.Errorf("st week proof: epoch %d still runs, so the proof needs an end", epoch)
		}
	}
	from, to := start, end
	if !options.From.IsZero() {
		from = options.From
	}
	if !options.To.IsZero() {
		to = options.To
	}
	if from.Before(start) || (!end.IsZero() && end.Before(to)) || !from.Before(to) {
		return nil, fmt.Errorf("st week proof: %s to %s is not inside epoch %d", from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), epoch)
	}
	// a close time inside the window can still be written until the lag of the
	// usage precompute is over
	if lag := stLedgerV2EpochReadSettings().PrecomputeLag; stLedgerV2EpochReadNow().Add(-lag).Before(to) {
		return nil, fmt.Errorf("st week proof: contracts can still close before %s; the end must lie %s back", to.UTC().Format(time.RFC3339), lag)
	}
	self.whole = !end.IsZero() && from.Equal(start) && to.Equal(end)
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if earningStart, earningEnd := transition.SnWindow(from, to); !earningStart.Equal(from) || !earningEnd.Equal(to) {
		return nil, fmt.Errorf("st week proof: %w", ErrStLedgerV2WindowClipped)
	}
	amendments, err := stLedgerV2ReadAmendments(ctx, self.cfg)
	if err != nil {
		return nil, err
	}
	amendment, err := amendments.extenders(ctx, epoch)
	if err != nil {
		return nil, err
	}
	if !amendment.InForce(epoch) || amendments.pool == nil {
		return nil, fmt.Errorf("st week proof: epoch %d is settled without any contract's names: there is nothing to prove", epoch)
	}
	return &model.StWeekProofSpec{Epoch: epoch, StartTime: from, EndTime: to, Amendment: amendment,
		MeasurementNetworkIds: stExtenderPoolMeasurementNetworks(ctx, amendments.pool), Answers: options.Answers}, nil
}

// Plans the proof's statements without running any.
func (self *StWeekProof) Plans(ctx context.Context) ([]*model.StWeekProofPlan, error) {
	return model.StWeekProofPlans(ctx, self.spec, self.settings)
}

// Run reads what is left of the proof (model.StWeekProof.Run).
func (self *StWeekProof) Run(ctx context.Context, save func(state []byte) error) error {
	return self.proof.Run(ctx, save)
}

// Report is what the proof found so far. A complete proof of a whole epoch is
// compared with the epoch's record here.
func (self *StWeekProof) Report(ctx context.Context) (*StWeekProofReport, error) {
	report := &StWeekProofReport{
		StWeekProofResult: self.proof.Result(), DeploymentKey: string(self.cfg.DeploymentKey()), NoId: self.cfg.NoId, WholeEpoch: self.whole,
		MeasurementNetworks: len(self.spec.MeasurementNetworkIds), MeasurementNetworksHash: model.StWeekProofNetworksHash(self.spec.MeasurementNetworkIds),
		PlatformEndpoints: self.spec.Amendment.PlatformEndpoints.Count(),
	}
	if !report.Complete || !self.whole {
		return report, nil
	}
	var err error
	report.Record, err = self.record(ctx)
	return report, err
}

// Compares the named sum with the epoch's recorded rows and extender component,
// read back from their published chunks.
func (self *StWeekProof) record(ctx context.Context) (*StWeekProofRecord, error) {
	epoch := self.spec.Epoch
	recorded := model.GetStLedgerV2EpochRows(ctx, self.cfg.DeploymentKey(), self.cfg.NoId, epoch, epoch)[epoch]
	switch {
	case recorded == nil:
		return &StWeekProofRecord{Reason: fmt.Sprintf("no root has recorded epoch %d yet", epoch)}, nil
	case recorded.Null():
		return &StWeekProofRecord{Reason: fmt.Sprintf("epoch %d is declared unrecoverable", epoch)}, nil
	}
	rows, err := stLedgerV2RecordedRows(ctx, epoch, recorded.ProviderChunks)
	if err != nil {
		return nil, err
	}
	extenders, err := stLedgerV2RecordedExtenders(ctx, &StLedgerV2CoveredEpoch{Epoch: epoch, Rows: recorded}, self.spec.Amendment)
	if err != nil {
		return nil, err
	}
	usages, pool, relay := self.proof.Named()
	// a signed roster, when one is configured, fixes the provider universe
	work, _, err := stLoadProviderWorkAuthority(ctx, self.cfg, self.authority)
	if err == nil {
		usages, err = stProviderWorkUsages(ctx, work, usages)
	}
	if err != nil {
		return nil, err
	}
	recordedBytes, namedBytes := map[[16]byte]uint64{}, map[[16]byte]uint64{}
	for _, row := range rows {
		recordedBytes[row.ClientID] = row.UsageBytes
	}
	for _, usage := range usages {
		// a row has settled bytes
		if 0 < usage.PayoutByteCount {
			namedBytes[stId16(usage.ClientId)] = uint64(usage.PayoutByteCount)
		}
	}
	record := &StWeekProofRecord{Compared: true, Providers: uint64(len(rows)), Relays: uint64(len(extenders.Relay))}
	differ := func(kind string, count uint64, bytes uint64) {
		if 0 < count {
			record.Differences = append(record.Differences, &StWeekProofRecordDifference{Kind: kind, Count: count, Bytes: bytes})
		}
	}
	count, bytes := stWeekProofRowsDiffer(recordedBytes, namedBytes)
	differ(StWeekProofRecordProviders, count, bytes)
	parts, component := stLedgerV2ExtenderParts(pool), recorded.Extenders
	differ(StWeekProofRecordPool,
		min(1, stWeekProofApart(parts.IntraPlatform, component.IntraPlatform))+min(1, stWeekProofApart(parts.IntraNetwork, component.IntraNetwork)),
		stWeekProofApart(parts.IntraPlatform, component.IntraPlatform)+stWeekProofApart(parts.IntraNetwork, component.IntraNetwork))
	differ(StWeekProofRecordContracts, stWeekProofApart(parts.Contracts, component.Contracts), 0)
	differ(StWeekProofRecordPayers, stWeekProofApart(parts.Payers, component.Payers), 0)
	relayBytes := func(rows []ledger.RelayRow) map[[16]byte]uint64 {
		clientIdBytes := map[[16]byte]uint64{}
		for _, row := range rows {
			clientIdBytes[row.ClientID] = row.RelayBytes
		}
		return clientIdBytes
	}
	count, bytes = stWeekProofRowsDiffer(relayBytes(extenders.Relay), relayBytes(stLedgerV2RelayRows(relay, extenders.Census)))
	differ(StWeekProofRecordRelay, count, bytes)
	return record, nil
}

func stWeekProofApart(a uint64, b uint64) uint64 {
	return max(a, b) - min(a, b)
}

// The rows of two sets that differ, a missing one included, and by how many
// bytes.
func stWeekProofRowsDiffer(a map[[16]byte]uint64, b map[[16]byte]uint64) (count uint64, bytes uint64) {
	for clientId, aBytes := range a {
		if bBytes, ok := b[clientId]; !ok || aBytes != bBytes {
			count++
			bytes += stWeekProofApart(aBytes, bBytes)
		}
	}
	for clientId, bBytes := range b {
		if _, ok := a[clientId]; !ok {
			count++
			bytes += bBytes
		}
	}
	return
}

// StWeekProofSummary is a report for an operator: totals, counts, differences
// and times, and no contract, client or network.
func StWeekProofSummary(report *StWeekProofReport) string {
	verdict := "NOT EQUAL"
	switch {
	case !report.Complete:
		verdict = "NOT COMPLETE"
		if report.First != nil {
			verdict = "NOT EQUAL SO FAR"
		}
	case report.Proven():
		verdict = "EQUAL"
	case report.Equal:
		verdict = "EQUAL WITH AND WITHOUT NAMES, BUT NOT TO THE RECORD"
	}
	at := func(moment time.Time) string { return moment.UTC().Format(time.RFC3339) }
	part := ""
	if !report.WholeEpoch {
		part = ", a part of the epoch"
	}
	lines := []string{
		fmt.Sprintf("WEEK PROOF %s: epoch %d, %s answers, contracts closed from %s to %s%s", verdict, report.Epoch, report.Answers, at(report.StartTime), at(report.EndTime), part),
		fmt.Sprintf("  read under %d measurement networks (list %s) and %d platform endpoint registrations", report.MeasurementNetworks, report.MeasurementNetworksHash, report.PlatformEndpoints),
	}
	if !report.Complete {
		lines = append(lines, fmt.Sprintf("  read so far: contracts to %s, relay to %s", at(report.UsageThrough), at(report.RelayThrough)))
	}
	named, nameless := report.Named, report.Nameless
	lines = append(lines, fmt.Sprintf("  %-34s %24s %24s", "", "with names", "without names"))
	for _, row := range []struct {
		name            string
		named, nameless uint64
	}{
		{"providers with bytes", named.Providers, nameless.Providers},
		{"provider bytes", named.ProviderBytes, nameless.ProviderBytes},
		{"pool bytes, platform endpoints", named.IntraPlatformBytes, nameless.IntraPlatformBytes},
		{"pool bytes, own network", named.IntraNetworkBytes, nameless.IntraNetworkBytes},
		{"pool contracts", named.PoolContracts, nameless.PoolContracts},
		{"pool payers", named.PoolPayers, nameless.PoolPayers},
		{"unfunded bytes", named.UnfundedBytes, nameless.UnfundedBytes},
		{"unfunded contracts", named.UnfundedContracts, nameless.UnfundedContracts},
		{"measurement bytes", named.MeasurementBytes, nameless.MeasurementBytes},
		{"measurement contracts", named.MeasurementContracts, nameless.MeasurementContracts},
		{"relaying extenders", named.RelayExtenders, nameless.RelayExtenders},
		{"relayed bytes", named.RelayBytes, nameless.RelayBytes},
		{"relayed contracts", named.RelayContracts, nameless.RelayContracts},
	} {
		mark := ""
		if row.named != row.nameless {
			mark = "  differs"
		}
		lines = append(lines, fmt.Sprintf("  %-34s %24d %24d%s", row.name, row.named, row.nameless, mark))
	}
	if report.First == nil {
		lines = append(lines, "  first difference: none")
	} else {
		lines = append(lines, "  first difference: "+report.First.String())
		for _, difference := range report.Differences {
			lines = append(lines, fmt.Sprintf("    in all: %s: %d, %d bytes", difference.Kind, difference.Count, difference.Bytes))
		}
	}
	counts := &report.Counts
	share := func(contracts *model.StWeekProofContracts) string {
		return fmt.Sprintf("%d contracts, %d bytes, %.6f %% of the bytes", contracts.Contracts, contracts.Bytes, 100*float64(contracts.Bytes)/math.Max(1, float64(counts.Read.Bytes)))
	}
	lines = append(lines,
		fmt.Sprintf("  contracts read: %d, with bytes: %d, without bytes and answer: %d", counts.Read.Contracts, counts.Carried.Contracts, counts.EmptyUnanswered),
		"  in neither sum: "+stWeekProofKindsText(counts.LeftOut, share),
		"  payer still named without the user: somebody else pays: "+share(&counts.OtherPayers)+"; only a platform endpoint's share: "+share(&counts.PlatformPayers))
	if report.Answers == model.StWeekProofStoredAnswers {
		lines = append(lines, fmt.Sprintf("  stored answers that say what the names say: %d; that don't: %s", counts.AnswersSame, stWeekProofKindsText(counts.AnswersDiffer, share)))
	}
	switch record := report.Record; {
	case record == nil:
		lines = append(lines, "  record of the epoch: not compared, only a whole epoch read to its end is")
	case !record.Compared:
		lines = append(lines, "  record of the epoch: not compared: "+record.Reason)
	case len(record.Differences) == 0:
		lines = append(lines, fmt.Sprintf("  record of the epoch: equal, %d provider rows and %d relay rows", record.Providers, record.Relays))
	default:
		for _, difference := range record.Differences {
			lines = append(lines, fmt.Sprintf("  record of the epoch differs: %s: %d, %d bytes", difference.Kind, difference.Count, difference.Bytes))
		}
	}
	times := &report.Times
	perSecond := float64(counts.Read.Contracts) / math.Max(0.001, times.Read.Seconds())
	lines = append(lines, fmt.Sprintf("  %d slices, %s reading (%.0f contracts a second), %s at rest, %s waiting for the database; the longest slice took %s",
		times.Slices, times.Read.Round(time.Second), perSecond, times.Rest.Round(time.Second), times.Brake.Round(time.Second), times.Longest.Round(time.Millisecond)))
	return strings.Join(lines, "\n")
}

func stWeekProofKindsText(counts map[string]*model.StWeekProofContracts, share func(*model.StWeekProofContracts) string) string {
	if len(counts) == 0 {
		return "none"
	}
	texts := []string{}
	for _, kind := range model.StWeekProofKinds(counts) {
		texts = append(texts, kind+": "+share(counts[kind]))
	}
	return strings.Join(slices.Clip(texts), "; ")
}
