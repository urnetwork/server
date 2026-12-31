// The week proof: a week of closed contracts counted twice from one read, once
// as the settlement counts it today, by the contracts' names, and once from the
// usage answers alone (contract_usage_answer.go), and compared to the last unit.
// It shows whether the weekly settlement comes out the same when the closes take
// the users out of the contracts (contract_unlink.go). It writes nothing to the
// database.
//
// What is the settlement's own: the statements, the snapshot and plan of each
// slice, the check of a row and the readers that add it up
// (readStEpochAmendedUsageWindow, readStEpochExtenderRelaySlice,
// stEpochAmendedUsage, stEpochRelayReader). The proof only takes each checked
// row (take) and gives it to two such readers:
//   - the named one gets the row as it was read;
//   - the nameless one gets a new row, made from a list of what a contract
//     without its user still holds. Its usage origin is the zero id, and so is
//     its payer, except where a close itself keeps the payer. A reader that
//     needs a removed name refuses such a row, and the proof counts it.
//
// Both sums come from the same rows of the same snapshot, so a contract that
// closes while the proof runs is in both or in neither.
//
// Where the answers come from (StWeekProofAnswers): derived, made from the
// names by the function the closes use, stored form included, for a week whose
// contracts closed before answers were stored; or stored, as the closes wrote
// them. The first shows that an answer holds everything a real week asks of it,
// the second that the closes write it. Neither shows that the unlink takes the
// names out as the nameless row leaves them out; the tests of the close do.
//
// The proof reads in short slices, rests between them, waits while its brake
// says so, and refuses a plan that reads a contract table whole. After any slice
// it can stop, and a later run goes on from its saved state. The state holds the
// providers' totals and, of the payers it counts, only a hash. No result names a
// contract, a client or a network.
//
// A StWeekProof is not safe for concurrent use.
package model

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/urfoundation/sn/payoutartifact"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// Where the nameless side takes a contract's answer from.
type StWeekProofAnswers string

const (
	// made from the names as a close makes it
	StWeekProofDerivedAnswers StWeekProofAnswers = "derived"
	// as the contract's close stored it
	StWeekProofStoredAnswers StWeekProofAnswers = "stored"
)

// ErrStWeekProofStopped is a proof that ended before its last slice with
// nothing wrong found: its saved state goes on where it stopped.
var ErrStWeekProofStopped = errors.New("the week proof stopped before its end")

// The version of what a saved state holds and of how its rows were counted.
const stWeekProofStateVersion = 1

// What a proof reads: the contracts that closed in [StartTime, EndTime) with an
// outcome that credits, under one epoch's rules. For stored answers the window
// starts no earlier than the first close that had to store one.
type StWeekProofSpec struct {
	Epoch     uint64
	StartTime time.Time
	EndTime   time.Time
	// must cover the epoch: before it, the settlement reads no name
	Amendment StExtenderAmendment
	// the payer networks the settlement leaves out of the pool, taken once
	MeasurementNetworkIds map[server.Id]bool
	Answers               StWeekProofAnswers
}

type StWeekProofSettings struct {
	// Close-time span of one slice of contracts, one snapshot each: short
	// enough that a slice of cold pages ends well inside the statement bound.
	Span time.Duration
	// Create-time span of one slice of the relay read, which reads far fewer
	// rows.
	RelaySpan time.Duration
	// How long before the window the relay read starts, as the settlement's.
	RelayLookback time.Duration
	// The share of its time the proof reads; it rests for the remainder after
	// each slice. 1 never rests.
	ReadShare float64
	// Says why the database should get no optional load now, or "". An error
	// means it can't be told, which waits as well. Nil never waits.
	Brake func(ctx context.Context) (reason string, err error)
	// How often the brake is asked while slices are read, and how long the
	// proof waits before it asks a closed one again.
	BrakeEvery time.Duration
	BrakePause time.Duration
	// Least time between two saves of the state while slices are read. A proof
	// that stops saves what it has.
	SaveEvery time.Duration
	// The planner's cost of the largest whole read of a contract table a plan
	// may hold: an empty or tiny partition, never a filled one.
	MaxScanCost float64
}

// Five-minute slices of contracts and hour slices of the relay read, half the
// time at rest, the brake asked every minute and the state saved every ten.
func DefaultStWeekProofSettings() *StWeekProofSettings {
	relay := DefaultStEpochRelaySettings()
	return &StWeekProofSettings{
		Span:          5 * time.Minute,
		RelaySpan:     relay.Span,
		RelayLookback: relay.Lookback,
		ReadShare:     0.5,
		BrakeEvery:    1 * time.Minute,
		BrakePause:    1 * time.Minute,
		SaveEvery:     10 * time.Minute,
		MaxScanCost:   20_000,
	}
}

// Why a contract is in neither sum. Each is a failure of the proof, since the
// settlement reads such a contract from its names alone.
const (
	// more providers than an answer holds; its close keeps the names
	StWeekProofTooManyProviders = "too_many_providers"
	// its close stored no answer though it could have one
	StWeekProofNoAnswer = "no_answer"
	// the row named nobody any more, so there is nothing to compare it with
	StWeekProofAlreadyNameless = "already_nameless"
)

// How a stored answer differs from the names beside it.
const (
	StWeekProofAnswerDamaged = "damaged"
	// who paid: nobody, a balance, a measurement or test network
	StWeekProofAnswerFunding = "funding"
	// whether the payer is the usage origin
	StWeekProofAnswerPayer = "payer"
	// which shares are on the usage origin's network
	StWeekProofAnswerShares = "shares"
)

// A number of contracts and the bytes they carried.
type StWeekProofContracts struct {
	Contracts uint64 `json:"contracts"`
	Bytes     uint64 `json:"bytes"`
}

func (self *StWeekProofContracts) add(bytes ByteCount) {
	self.Contracts++
	self.Bytes += uint64(max(0, bytes))
}

// What the proof met in the week, whatever the sums say.
type StWeekProofCounts struct {
	// every contract read, and those that carried bytes
	Read    StWeekProofContracts `json:"read"`
	Carried StWeekProofContracts `json:"carried"`
	// carried nothing and had no answer: no reader asks whose they were
	EmptyUnanswered uint64 `json:"empty_unanswered"`
	// in neither sum, by reason
	LeftOut map[string]*StWeekProofContracts `json:"left_out,omitempty"`
	// Contracts whose payer the nameless row still names, as their close keeps
	// it: a payer who is not the user, and a user known only by a platform
	// endpoint's share
	OtherPayers    StWeekProofContracts `json:"other_payers"`
	PlatformPayers StWeekProofContracts `json:"platform_payers"`
	// stored answers beside names: those that say the same, and the others by
	// what differs; one contract can be in several
	AnswersSame   uint64                           `json:"answers_same"`
	AnswersDiffer map[string]*StWeekProofContracts `json:"answers_differ,omitempty"`
}

func (self *StWeekProofCounts) of(counts *map[string]*StWeekProofContracts, name string) *StWeekProofContracts {
	if *counts == nil {
		*counts = map[string]*StWeekProofContracts{}
	}
	if (*counts)[name] == nil {
		(*counts)[name] = &StWeekProofContracts{}
	}
	return (*counts)[name]
}

func (self *StWeekProofCounts) merge(other *StWeekProofCounts) {
	add := func(total *StWeekProofContracts, part StWeekProofContracts) {
		total.Contracts += part.Contracts
		total.Bytes += part.Bytes
	}
	add(&self.Read, other.Read)
	add(&self.Carried, other.Carried)
	add(&self.OtherPayers, other.OtherPayers)
	add(&self.PlatformPayers, other.PlatformPayers)
	self.EmptyUnanswered += other.EmptyUnanswered
	self.AnswersSame += other.AnswersSame
	for name, part := range other.LeftOut {
		add(self.of(&self.LeftOut, name), *part)
	}
	for name, part := range other.AnswersDiffer {
		add(self.of(&self.AnswersDiffer, name), *part)
	}
}

// What the two sums can differ in.
const (
	StWeekProofProviderBytes        = "provider bytes"
	StWeekProofPooledBytes          = "pooled bytes by provider"
	StWeekProofIntraPlatformBytes   = "pool bytes, platform endpoints"
	StWeekProofIntraNetworkBytes    = "pool bytes, own network"
	StWeekProofPoolContracts        = "pool contracts"
	StWeekProofPoolPayers           = "pool payers"
	StWeekProofUnfundedBytes        = "unfunded bytes"
	StWeekProofUnfundedContracts    = "unfunded contracts"
	StWeekProofMeasurementBytes     = "measurement bytes"
	StWeekProofMeasurementContracts = "measurement contracts"
	StWeekProofRelayBytes           = "relayed bytes by extender"
	StWeekProofRelayContracts       = "relayed contracts"
	// contracts the nameless reader refused, as the settlement would the week
	StWeekProofRefused = "contracts refused without names"
)

// One kind of difference between the two sums.
type StWeekProofDifference struct {
	Kind string `json:"kind"`
	// the providers, extenders, contracts or payers that differ, 1 for a total
	Count uint64 `json:"count"`
	// by how many bytes in all, 0 for a kind without bytes
	Bytes uint64 `json:"bytes"`
	// the start of the slice it was met in
	Slice time.Time `json:"slice"`
}

func (self *StWeekProofDifference) String() string {
	return fmt.Sprintf("%s: %d, %d bytes, in the slice from %s", self.Kind, self.Count, self.Bytes, self.Slice.UTC().Format(time.RFC3339))
}

func stWeekProofDistance(a uint64, b uint64) uint64 {
	return max(a, b) - min(a, b)
}

// The entries of two maps of bytes that differ, a missing one included, and by
// how many bytes.
func stWeekProofBytesDiffer[K comparable](named map[K]ByteCount, nameless map[K]ByteCount) (count uint64, bytes uint64) {
	for id, namedBytes := range named {
		if namelessBytes, ok := nameless[id]; !ok || namelessBytes != namedBytes {
			count++
			bytes += stWeekProofDistance(uint64(namedBytes), uint64(namelessBytes))
		}
	}
	for id, namelessBytes := range nameless {
		if _, ok := named[id]; !ok {
			count++
			bytes += uint64(namelessBytes)
		}
	}
	return
}

// Everything the settlement takes from the two readers, compared; nil when they
// are equal. Payers are compared as sets, so two that change places are found.
// Pure.
func stWeekProofUsageDifferences(named *stEpochAmendedUsage, nameless *stEpochAmendedUsage) (differences []*StWeekProofDifference) {
	differ := func(kind string, count uint64, bytes uint64) {
		if 0 < count {
			differences = append(differences, &StWeekProofDifference{Kind: kind, Count: count, Bytes: bytes})
		}
	}
	total := func(kind string, namedBytes ByteCount, namelessBytes ByteCount) {
		if namedBytes != namelessBytes {
			differ(kind, 1, stWeekProofDistance(uint64(namedBytes), uint64(namelessBytes)))
		}
	}
	type providerId struct{ clientId, networkId server.Id }
	providers := func(reader *stEpochAmendedUsage) map[providerId]ByteCount {
		bytes := make(map[providerId]ByteCount, len(reader.clientIdUsages))
		for clientId, usage := range reader.clientIdUsages {
			bytes[providerId{clientId: clientId, networkId: usage.NetworkId}] = ByteCount(usage.PayoutByteCount)
		}
		return bytes
	}
	count, bytes := stWeekProofBytesDiffer(providers(named), providers(nameless))
	differ(StWeekProofProviderBytes, count, bytes)
	count, bytes = stWeekProofBytesDiffer(named.pool.ClientIdPooledBytes, nameless.pool.ClientIdPooledBytes)
	differ(StWeekProofPooledBytes, count, bytes)
	total(StWeekProofIntraPlatformBytes, named.pool.IntraPlatform, nameless.pool.IntraPlatform)
	total(StWeekProofIntraNetworkBytes, named.pool.IntraNetwork, nameless.pool.IntraNetwork)
	differ(StWeekProofPoolContracts, stWeekProofDistance(named.pool.Contracts, nameless.pool.Contracts), 0)
	payers := uint64(0)
	for networkId := range named.payerNetworkIds {
		if !nameless.payerNetworkIds[networkId] {
			payers++
		}
	}
	for networkId := range nameless.payerNetworkIds {
		if !named.payerNetworkIds[networkId] {
			payers++
		}
	}
	differ(StWeekProofPoolPayers, payers, 0)
	total(StWeekProofUnfundedBytes, named.pool.UnfundedBytes, nameless.pool.UnfundedBytes)
	differ(StWeekProofUnfundedContracts, stWeekProofDistance(named.pool.UnfundedContracts, nameless.pool.UnfundedContracts), 0)
	total(StWeekProofMeasurementBytes, named.pool.MeasurementBytes, nameless.pool.MeasurementBytes)
	differ(StWeekProofMeasurementContracts, stWeekProofDistance(named.pool.MeasurementContracts, nameless.pool.MeasurementContracts), 0)
	return
}

// The two relay readers, compared as stWeekProofUsageDifferences does. Pure.
func stWeekProofRelayDifferences(named *stEpochRelayReader, nameless *stEpochRelayReader) (differences []*StWeekProofDifference) {
	if count, bytes := stWeekProofBytesDiffer(named.relay.ClientIdRelayBytes, nameless.relay.ClientIdRelayBytes); 0 < count {
		differences = append(differences, &StWeekProofDifference{Kind: StWeekProofRelayBytes, Count: count, Bytes: bytes})
	}
	if count := stWeekProofDistance(named.relay.Contracts, nameless.relay.Contracts); 0 < count {
		differences = append(differences, &StWeekProofDifference{Kind: StWeekProofRelayContracts, Count: count})
	}
	return
}

// The rows of one slice, given to both sides. It keeps to one goroutine: the
// settlement's read adds its rows one at a time.
type stWeekProofSlice struct {
	spec   *StWeekProofSpec
	counts StWeekProofCounts
	// one of the two pairs
	named, nameless           *stEpochAmendedUsage
	namedRelay, namelessRelay *stEpochRelayReader
	refused                   StWeekProofContracts
}

// A usage reader of the epoch. The settlement's logs its first answer that
// differs from the names, by contract; a proof counts them and logs none.
func (self *StWeekProofSpec) newUsageReader() *stEpochAmendedUsage {
	reader := newStEpochAmendedUsage(self.Epoch, self.Amendment, self.MeasurementNetworkIds)
	reader.answerDiffered = true
	return reader
}

func (self *StWeekProofSpec) newRelayReader() *stEpochRelayReader {
	return newStEpochRelayReader(self.Epoch, self.Amendment, self.MeasurementNetworkIds)
}

// The contract without its user: a new row that holds the times, the usage's
// answer and nothing else, so that no name can be read from it, one added to
// the row later included. The payer stays only where its close leaves it. A
// contract that is in neither sum has leftOut, and no row. Pure but for counts,
// which may be nil.
func (self *StWeekProofSpec) withoutNames(row *stEpochUsageRow, snapshot *contractUsageSnapshot, counts *StWeekProofCounts) (nameless *stEpochUsageRow, leftOut string) {
	if counts == nil {
		counts = &StWeekProofCounts{}
	}
	named := (*contractUsageAnswer)(nil)
	if row.named() {
		named = newContractUsageAnswer(&contractUsageOrigin{networkId: *row.originNetworkId, payerNetworkId: row.payerNetworkId}, snapshot.Providers, self.MeasurementNetworkIds)
	}
	value := row.answer
	if self.Answers == StWeekProofDerivedAnswers {
		value = nil
		if named != nil {
			encoded := named.encode()
			value = &encoded
		}
	}
	carried := snapshot.ByteCount != 0
	switch {
	case !carried:
		if value == nil {
			counts.EmptyUnanswered++
		}
	case row.originNetworkId == nil:
		// no usage origin: the settlement refuses the contract by its names as
		// well, so it goes on to say so
	case !row.named():
		// both sides would read the answer, and agree about nothing
		return nil, StWeekProofAlreadyNameless
	case value == nil && contractUsageAnswerMaxProviders < len(snapshot.Providers):
		return nil, StWeekProofTooManyProviders
	case value == nil:
		return nil, StWeekProofNoAnswer
	}
	answer := (*contractUsageAnswer)(nil)
	if value != nil {
		// one that does not decode is refused by the reader below
		answer, _ = decodeContractUsageAnswer(*value, len(snapshot.Providers))
		if self.Answers == StWeekProofStoredAnswers && named != nil {
			self.compareAnswer(answer, named, snapshot, counts)
		}
	}
	nameless = &stEpochUsageRow{closedAt: row.closedAt, createTime: row.createTime, live: row.live, answer: value, originNetworkId: &server.Id{}}
	if row.payerNetworkId == nil {
		return nameless, ""
	}
	nameless.payerNetworkId = &server.Id{}
	unlink := contractUnlinkOf(snapshot.Providers, answer, func() StPlatformEndpointSet { return self.Amendment.PlatformEndpoints })
	switch {
	case row.originNetworkId == nil || *row.payerNetworkId != *row.originNetworkId:
		// contractUnlinkAssignmentsSql takes only a payer who is the user
		nameless.payerNetworkId = row.payerNetworkId
		counts.OtherPayers.add(snapshot.ByteCount)
	case unlink.keepPayer:
		nameless.payerNetworkId = row.payerNetworkId
		counts.PlatformPayers.add(snapshot.ByteCount)
	}
	return nameless, ""
}

// Counts how a stored answer compares with the one the names give, nil for one
// that does not decode.
func (self *StWeekProofSpec) compareAnswer(stored *contractUsageAnswer, named *contractUsageAnswer, snapshot *contractUsageSnapshot, counts *StWeekProofCounts) {
	differs := func(what string) {
		counts.of(&counts.AnswersDiffer, what).add(snapshot.ByteCount)
	}
	if stored == nil {
		differs(StWeekProofAnswerDamaged)
		return
	}
	same := true
	for _, compared := range []struct {
		what string
		same bool
	}{
		{StWeekProofAnswerFunding, stored.funding == named.funding},
		{StWeekProofAnswerPayer, stored.payerIsOrigin == named.payerIsOrigin},
		{StWeekProofAnswerShares, stored.ownShares == named.ownShares},
	} {
		if !compared.same {
			same = false
			differs(compared.what)
		}
	}
	if same {
		counts.AnswersSame++
	}
}

// Gives one contract to both usage readers. The named reader's refusal is the
// settlement's own of the week, and ends the proof; the nameless one's is a
// difference.
func (self *stWeekProofSlice) takeUsage(row *stEpochUsageRow, snapshot *contractUsageSnapshot) error {
	self.counts.Read.add(snapshot.ByteCount)
	if snapshot.ByteCount != 0 {
		self.counts.Carried.add(snapshot.ByteCount)
	}
	nameless, leftOut := self.spec.withoutNames(row, snapshot, &self.counts)
	if leftOut != "" {
		self.counts.of(&self.counts.LeftOut, leftOut).add(snapshot.ByteCount)
		return nil
	}
	if err := self.named.add(row, snapshot); err != nil {
		return err
	}
	if err := self.nameless.add(nameless, snapshot); err != nil {
		self.refused.add(snapshot.ByteCount)
	}
	return nil
}

// Gives one contract to both relay readers. The usage read has counted it.
func (self *stWeekProofSlice) takeRelay(row *stEpochUsageRow, snapshot *contractUsageSnapshot, partyClientIds []server.Id) error {
	nameless, leftOut := self.spec.withoutNames(row, snapshot, nil)
	if leftOut != "" {
		return nil
	}
	if err := self.namedRelay.add(row, snapshot, partyClientIds); err != nil {
		return err
	}
	if err := self.namelessRelay.add(nameless, snapshot, partyClientIds); err != nil {
		self.refused.add(snapshot.ByteCount)
	}
	return nil
}

// A slice's differences, with its start.
func (self *stWeekProofSlice) differences(start time.Time) (differences []*StWeekProofDifference) {
	if self.named != nil {
		differences = stWeekProofUsageDifferences(self.named, self.nameless)
	} else {
		differences = stWeekProofRelayDifferences(self.namedRelay, self.namelessRelay)
	}
	if 0 < self.refused.Contracts {
		// the cause of the others, so it comes first
		differences = slices.Insert(differences, 0, &StWeekProofDifference{Kind: StWeekProofRefused, Count: self.refused.Contracts, Bytes: self.refused.Bytes})
	}
	for _, difference := range differences {
		difference.Slice = start
	}
	return
}

// The time a proof has spent, over every run of it.
type StWeekProofTimes struct {
	Read  time.Duration `json:"read"`
	Rest  time.Duration `json:"rest"`
	Brake time.Duration `json:"brake"`
	// the longest slice, and how many there were
	Longest time.Duration `json:"longest"`
	Slices  int           `json:"slices"`
}

// When a proof reads and when it leaves the database alone.
type stWeekProofPace struct {
	settings *StWeekProofSettings
	times    StWeekProofTimes
	// when the brake was last asked
	brakeTime time.Time
	// the clock and the wait, a test's own in the tests
	now  func() time.Time
	wait func(ctx context.Context, duration time.Duration) error
}

func newStWeekProofPace(settings *StWeekProofSettings) *stWeekProofPace {
	return &stWeekProofPace{
		settings: settings, now: time.Now,
		wait: func(ctx context.Context, duration time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(duration):
				return nil
			}
		},
	}
}

// Waits while the brake says so, asked at most every BrakeEvery.
func (self *stWeekProofPace) brake(ctx context.Context) error {
	if self.settings.Brake == nil || self.now().Sub(self.brakeTime) < self.settings.BrakeEvery {
		return ctx.Err()
	}
	began := self.now()
	waited := false
	for {
		reason, err := self.settings.Brake(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		self.brakeTime = self.now()
		if err != nil {
			reason = fmt.Sprintf("the load can't be read: %s", err)
		}
		if reason == "" {
			break
		}
		if !waited {
			glog.Infof("[st]week proof waits: %s\n", reason)
		}
		waited = true
		if err := self.wait(ctx, self.settings.BrakePause); err != nil {
			return err
		}
	}
	if waited {
		self.times.Brake += self.now().Sub(began)
		glog.Infof("[st]week proof goes on after %s\n", self.now().Sub(began).Round(time.Second))
	}
	return nil
}

// Counts one read of elapsed that ended at ended, and rests for what its share
// of the time asks; what the proof did since for itself is part of the rest.
func (self *stWeekProofPace) rest(ctx context.Context, elapsed time.Duration, ended time.Time) error {
	defer func() { self.times.Rest += self.now().Sub(ended) }()
	rest := time.Duration(float64(elapsed)*(1/self.settings.ReadShare-1)) - self.now().Sub(ended)
	if rest <= 0 {
		return nil
	}
	return self.wait(ctx, rest)
}

func (self *stWeekProofPace) read(elapsed time.Duration) {
	self.times.Slices++
	self.times.Read += elapsed
	self.times.Longest = max(self.times.Longest, elapsed)
}

// One proof, new or gone on with.
type StWeekProof struct {
	*stWeekProofPace
	spec        *StWeekProofSpec
	fingerprint string

	usageThrough time.Time
	relayThrough time.Time
	// The totals of both sides. A payer network is held as its mark
	// (stWeekProofPayerMark).
	named, nameless           *stEpochAmendedUsage
	namedRelay, namelessRelay *stEpochRelayReader
	counts                    StWeekProofCounts
	// the differences met, by kind in the order first met: the count and bytes
	// of all slices, and the first slice
	differences []*StWeekProofDifference
	// the first one, as its slice had it
	first *StWeekProofDifference

	savedTime  time.Time
	plannedDay time.Time
}

// The payer in a proof's totals and saved state: enough to count distinct ones,
// and no name.
func stWeekProofPayerMark(networkId server.Id) (mark server.Id) {
	if networkId == (server.Id{}) {
		// the one that stands for every payer nobody names
		return
	}
	sum := sha256.Sum256(slices.Concat([]byte("week proof payer\x00"), networkId[:]))
	copy(mark[:], sum[:])
	return
}

// The spec's inputs as a hex sha256: a saved state of any other inputs is
// refused. The slices are no part of it.
func (self *StWeekProofSpec) fingerprint() string {
	return stEpochUsageFingerprint(
		&StEpochUsageSpec{Epoch: self.Epoch, StartTime: self.StartTime, Amendment: self.Amendment, MeasurementNetworkIds: self.MeasurementNetworkIds},
		fmt.Sprintf("week proof %d|%s|%s", stWeekProofStateVersion, self.Answers, self.EndTime.UTC().Format(time.RFC3339Nano)),
		self.StartTime, 0, false)
}

// A short hash of a list of networks, by which two runs can be told to have
// used the same one.
func StWeekProofNetworksHash(networkIds map[server.Id]bool) string {
	hash := sha256.New()
	for _, networkId := range slices.SortedFunc(maps.Keys(networkIds), server.Id.Cmp) {
		if networkIds[networkId] {
			hash.Write(networkId[:])
		}
	}
	return hex.EncodeToString(hash.Sum(nil))[:16]
}

// NewStWeekProof starts a proof, or goes on with the one saved in state.
func NewStWeekProof(spec *StWeekProofSpec, settings *StWeekProofSettings, state []byte) (*StWeekProof, error) {
	switch {
	case !spec.StartTime.Before(spec.EndTime):
		return nil, fmt.Errorf("invalid week proof window")
	case !spec.Amendment.InForce(spec.Epoch):
		return nil, fmt.Errorf("epoch %d is settled without any contract's names: there is nothing to prove", spec.Epoch)
	case spec.Answers != StWeekProofDerivedAnswers && spec.Answers != StWeekProofStoredAnswers:
		return nil, fmt.Errorf("unknown week proof answers %q", spec.Answers)
	case settings.Span <= 0 || settings.RelaySpan <= 0 || settings.RelayLookback < 0:
		return nil, fmt.Errorf("a week proof needs positive slices")
	case !(0 < settings.ReadShare && settings.ReadShare <= 1):
		return nil, fmt.Errorf("a week proof reads a share of its time over 0 and up to 1, not %v", settings.ReadShare)
	case settings.Brake != nil && settings.BrakePause <= 0:
		return nil, fmt.Errorf("a week proof's brake needs a pause")
	}
	proof := &StWeekProof{
		stWeekProofPace: newStWeekProofPace(settings), spec: spec, fingerprint: spec.fingerprint(),
		usageThrough: spec.StartTime, relayThrough: spec.StartTime.Add(-settings.RelayLookback),
		named: spec.newUsageReader(), nameless: spec.newUsageReader(),
		namedRelay: spec.newRelayReader(), namelessRelay: spec.newRelayReader(),
	}
	if state != nil {
		if err := proof.load(state); err != nil {
			return nil, fmt.Errorf("the week proof's saved state: %w", err)
		}
	}
	proof.savedTime = proof.now()
	return proof, nil
}

// A proof's saved state: its totals as usage checkpoints encode them, digest
// included (st_epoch_usage_checkpoint.go), and the rest as it is.
type stWeekProofState struct {
	Version       int                      `json:"version"`
	Fingerprint   string                   `json:"fingerprint"`
	RelayThrough  time.Time                `json:"relay_through"`
	Named         []byte                   `json:"named"`
	Nameless      []byte                   `json:"nameless"`
	NamedRelay    *stWeekProofRelayState   `json:"named_relay"`
	NamelessRelay *stWeekProofRelayState   `json:"nameless_relay"`
	Counts        StWeekProofCounts        `json:"counts"`
	Differences   []*StWeekProofDifference `json:"differences,omitempty"`
	First         *StWeekProofDifference   `json:"first,omitempty"`
	Times         StWeekProofTimes         `json:"times"`
}

type stWeekProofRelayState struct {
	ClientIdBytes map[string]ByteCount `json:"client_id_bytes"`
	Contracts     uint64               `json:"contracts"`
}

// One side's usage totals as a checkpoint of this proof alone.
func (self *StWeekProof) checkpoint(side string, usage *stEpochAmendedUsage) *stEpochUsageCheckpoint {
	return &stEpochUsageCheckpoint{fingerprint: self.fingerprint + " " + side, epoch: self.spec.Epoch, earningStart: self.spec.StartTime.UTC(),
		through: self.usageThrough, rows: self.counts.Read.Contracts, usage: usage}
}

func (self *StWeekProof) save() ([]byte, error) {
	state := &stWeekProofState{Version: stWeekProofStateVersion, Fingerprint: self.fingerprint, RelayThrough: self.relayThrough,
		Counts: self.counts, Differences: self.differences, First: self.first, Times: self.times}
	var err error
	if state.Named, err = encodeStEpochUsageCheckpoint(self.checkpoint("named", self.named)); err != nil {
		return nil, err
	}
	if state.Nameless, err = encodeStEpochUsageCheckpoint(self.checkpoint("nameless", self.nameless)); err != nil {
		return nil, err
	}
	relay := func(reader *stEpochRelayReader) *stWeekProofRelayState {
		saved := &stWeekProofRelayState{ClientIdBytes: map[string]ByteCount{}, Contracts: reader.relay.Contracts}
		for clientId, bytes := range reader.relay.ClientIdRelayBytes {
			saved.ClientIdBytes[clientId.String()] = bytes
		}
		return saved
	}
	state.NamedRelay, state.NamelessRelay = relay(self.namedRelay), relay(self.namelessRelay)
	return json.Marshal(state)
}

func (self *StWeekProof) load(data []byte) error {
	state := &stWeekProofState{}
	if err := json.Unmarshal(data, state); err != nil {
		return err
	}
	if state.Version != stWeekProofStateVersion || state.Fingerprint != self.fingerprint || state.NamedRelay == nil || state.NamelessRelay == nil {
		return errors.New("it belongs to other inputs")
	}
	usage := func(side string, saved []byte) (*stEpochUsageCheckpoint, error) {
		checkpoint, err := decodeStEpochUsageCheckpoint(saved, self.checkpoint(side, nil), self.spec.newUsageReader)
		if err == nil && (checkpoint.through.Before(self.spec.StartTime) || self.spec.EndTime.Before(checkpoint.through)) {
			err = errors.New("it ends outside the window")
		}
		return checkpoint, err
	}
	named, err := usage("named", state.Named)
	if err != nil {
		return err
	}
	nameless, err := usage("nameless", state.Nameless)
	if err != nil {
		return err
	}
	if !named.through.Equal(nameless.through) {
		return errors.New("its two sides end apart")
	}
	relay := func(saved *stWeekProofRelayState) (*stEpochRelayReader, error) {
		reader := self.spec.newRelayReader()
		reader.relay.Contracts = saved.Contracts
		for text, bytes := range saved.ClientIdBytes {
			clientId, err := server.ParseId(text)
			if err != nil {
				return nil, err
			}
			reader.relay.ClientIdRelayBytes[clientId] = bytes
		}
		return reader, nil
	}
	if self.namedRelay, err = relay(state.NamedRelay); err != nil {
		return err
	}
	if self.namelessRelay, err = relay(state.NamelessRelay); err != nil {
		return err
	}
	self.named, self.nameless, self.usageThrough = named.usage, nameless.usage, named.through
	self.relayThrough = state.RelayThrough
	self.counts, self.differences, self.first, self.times = state.Counts, state.Differences, state.First, state.Times
	return nil
}

// Adds what a slice met to the proof's differences, by kind.
func (self *StWeekProof) differ(differences []*StWeekProofDifference) {
	for _, difference := range differences {
		if self.first == nil {
			first := *difference
			self.first = &first
		}
		at := slices.IndexFunc(self.differences, func(held *StWeekProofDifference) bool { return held.Kind == difference.Kind })
		if at < 0 {
			copied := *difference
			self.differences = append(self.differences, &copied)
			continue
		}
		self.differences[at].Count += difference.Count
		self.differences[at].Bytes += difference.Bytes
	}
}

// Run reads the proof's remaining slices, first of the contracts and then of
// the relay read, and gives save its state as it goes and when it stops. It
// returns nil at the end of the week, ErrStWeekProofStopped when ctx ended it,
// and any other error as it met it: a statement past its bound, a plan it
// refuses, a contract the settlement itself refuses. A difference between the
// sums is no error; Result has it.
func (self *StWeekProof) Run(ctx context.Context, save func(state []byte) error) (returnErr error) {
	defer func() {
		// what the slices read so far are worth, whatever ended them
		if err := self.saveTo(save); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	for self.usageThrough.Before(self.spec.EndTime) {
		start := self.usageThrough
		end := self.spec.EndTime
		if sliceEnd := start.Add(self.settings.Span); sliceEnd.Before(end) {
			end = sliceEnd
		}
		if err := self.slice(ctx, save, start, end, self.readUsage); err != nil {
			return err
		}
	}
	for self.relayThrough.Before(self.spec.EndTime) {
		start := self.relayThrough
		end := self.spec.EndTime
		if sliceEnd := start.Add(self.settings.RelaySpan); sliceEnd.Before(end) {
			end = sliceEnd
		}
		if err := self.slice(ctx, save, start, end, self.readRelay); err != nil {
			return err
		}
	}
	return nil
}

func (self *StWeekProof) saveTo(save func(state []byte) error) error {
	if save == nil {
		return nil
	}
	state, err := self.save()
	if err == nil {
		err = save(state)
	}
	self.savedTime = self.now()
	if err != nil {
		return fmt.Errorf("save the week proof's state: %w", err)
	}
	return nil
}

// One slice: the brake, the plan once per day of the week, the read, then a
// save when one is due and the rest the read has earned.
func (self *StWeekProof) slice(ctx context.Context, save func(state []byte) error, start time.Time, end time.Time, read func(ctx context.Context, start time.Time, end time.Time) error) error {
	stopped := func(err error) error {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", ErrStWeekProofStopped, ctx.Err())
		}
		return err
	}
	if err := self.brake(ctx); err != nil {
		return stopped(err)
	}
	if day := start.UTC().Truncate(24 * time.Hour); !day.Equal(self.plannedDay) {
		plans, err := stWeekProofPlansAt(ctx, self.spec, self.settings, start, end)
		if err != nil {
			return stopped(err)
		}
		if err := checkStWeekProofPlans(plans, self.settings.MaxScanCost); err != nil {
			return err
		}
		self.plannedDay = day
	}
	began := self.now()
	if err := read(ctx, start, end); err != nil {
		return stopped(err)
	}
	ended := self.now()
	self.read(ended.Sub(began))
	if self.settings.SaveEvery <= ended.Sub(self.savedTime) {
		if err := self.saveTo(save); err != nil {
			return err
		}
	}
	if err := self.rest(ctx, ended.Sub(began), ended); err != nil {
		return stopped(err)
	}
	return nil
}

// Reads the contracts that closed in [start, end) by the settlement's read.
func (self *StWeekProof) readUsage(ctx context.Context, start time.Time, end time.Time) error {
	slice := &stWeekProofSlice{spec: self.spec, named: self.spec.newUsageReader(), nameless: self.spec.newUsageReader()}
	reader := self.spec.newUsageReader()
	reader.take = slice.takeUsage
	rows, err := readStEpochAmendedUsageWindow(ctx, reader, start, end, false)
	if err != nil {
		return stWeekProofReadError("contracts", start, err)
	}
	if uint64(rows) != slice.counts.Read.Contracts {
		return fmt.Errorf("week proof: the slice from %s read %d contracts and took %d", start.UTC().Format(time.RFC3339), rows, slice.counts.Read.Contracts)
	}
	self.differ(slice.differences(start))
	self.counts.merge(&slice.counts)
	for _, side := range []struct{ total, part *stEpochAmendedUsage }{{self.named, slice.named}, {self.nameless, slice.nameless}} {
		marks := make(map[server.Id]bool, len(side.part.payerNetworkIds))
		for networkId := range side.part.payerNetworkIds {
			marks[stWeekProofPayerMark(networkId)] = true
		}
		side.part.payerNetworkIds = marks
		if err := side.total.merge(side.part); err != nil {
			return stWeekProofReadError("contracts", start, err)
		}
	}
	self.usageThrough = end
	return nil
}

// Reads the extender parties of the contracts created in [start, end) by the
// settlement's read.
func (self *StWeekProof) readRelay(ctx context.Context, start time.Time, end time.Time) error {
	slice := &stWeekProofSlice{spec: self.spec, namedRelay: self.spec.newRelayReader(), namelessRelay: self.spec.newRelayReader()}
	reader := self.spec.newRelayReader()
	reader.take = slice.takeRelay
	if err := readStEpochExtenderRelaySlice(ctx, reader, start, end, self.spec.StartTime, self.spec.EndTime); err != nil {
		return stWeekProofReadError("relay", start, err)
	}
	self.differ(slice.differences(start))
	if err := errors.Join(self.namedRelay.merge(slice.namedRelay), self.namelessRelay.merge(slice.namelessRelay)); err != nil {
		return stWeekProofReadError("relay", start, err)
	}
	self.relayThrough = end
	return nil
}

var stWeekProofIdPattern = regexp.MustCompile(`[0-9a-fA-F]{8}(-?[0-9a-fA-F]{4}){3}-?[0-9a-fA-F]{12}`)

// A slice's error without the ids the settlement's refusals name.
type stWeekProofSliceError struct {
	text string
	err  error
}

func (self *stWeekProofSliceError) Error() string { return self.text }

func (self *stWeekProofSliceError) Unwrap() error { return self.err }

func stWeekProofReadError(what string, start time.Time, err error) error {
	kind := "failed"
	var refusal *stEpochUsageRefusal
	switch {
	case errors.As(err, &refusal):
		kind = "is refused by the settlement's own read"
	case isPgStatementTimeout(err):
		kind = "ran past the statement bound"
	}
	return &stWeekProofSliceError{
		text: fmt.Sprintf("week proof: the %s slice from %s %s: %s", what, start.UTC().Format(time.RFC3339), kind, stWeekProofIdPattern.ReplaceAllString(err.Error(), "(id)")),
		err:  err,
	}
}

// One side's totals, none of them of a single provider, extender or payer.
type StWeekProofSum struct {
	// the providers with bytes, and their bytes
	Providers            uint64 `json:"providers"`
	ProviderBytes        uint64 `json:"provider_bytes"`
	IntraPlatformBytes   uint64 `json:"intra_platform_bytes"`
	IntraNetworkBytes    uint64 `json:"intra_network_bytes"`
	PoolContracts        uint64 `json:"pool_contracts"`
	PoolPayers           uint64 `json:"pool_payers"`
	UnfundedBytes        uint64 `json:"unfunded_bytes"`
	UnfundedContracts    uint64 `json:"unfunded_contracts"`
	MeasurementBytes     uint64 `json:"measurement_bytes"`
	MeasurementContracts uint64 `json:"measurement_contracts"`
	RelayExtenders       uint64 `json:"relay_extenders"`
	RelayBytes           uint64 `json:"relay_bytes"`
	RelayContracts       uint64 `json:"relay_contracts"`
}

func stWeekProofSum(usage *stEpochAmendedUsage, relay *stEpochRelayReader) (sum StWeekProofSum) {
	usages, pool := usage.result()
	for _, provider := range usages {
		if 0 < provider.PayoutByteCount {
			sum.Providers++
			sum.ProviderBytes += uint64(provider.PayoutByteCount)
		}
	}
	sum.IntraPlatformBytes, sum.IntraNetworkBytes = uint64(pool.IntraPlatform), uint64(pool.IntraNetwork)
	sum.PoolContracts, sum.PoolPayers = pool.Contracts, pool.Payers
	sum.UnfundedBytes, sum.UnfundedContracts = uint64(pool.UnfundedBytes), pool.UnfundedContracts
	sum.MeasurementBytes, sum.MeasurementContracts = uint64(pool.MeasurementBytes), pool.MeasurementContracts
	sum.RelayExtenders, sum.RelayBytes, sum.RelayContracts = uint64(len(relay.relay.ClientIdRelayBytes)), uint64(relay.relay.Bytes()), relay.relay.Contracts
	return
}

// What a proof found, so far or at its end.
type StWeekProofResult struct {
	Epoch     uint64             `json:"epoch"`
	Answers   StWeekProofAnswers `json:"answers"`
	StartTime time.Time          `json:"start_time"`
	EndTime   time.Time          `json:"end_time"`
	// every slice of both reads was read
	Complete     bool      `json:"complete"`
	UsageThrough time.Time `json:"usage_through"`
	RelayThrough time.Time `json:"relay_through"`
	// complete, with no difference, nothing left out and no answer that says
	// something else than the names
	Equal bool `json:"equal"`

	Named    StWeekProofSum `json:"named"`
	Nameless StWeekProofSum `json:"nameless"`
	// the first difference, as its slice had it
	First *StWeekProofDifference `json:"first,omitempty"`
	// all of them, by kind; and those of the two totals, which a difference
	// that evens out over the week is not among
	Differences      []*StWeekProofDifference `json:"differences,omitempty"`
	TotalDifferences []*StWeekProofDifference `json:"total_differences,omitempty"`

	Counts StWeekProofCounts `json:"counts"`
	Times  StWeekProofTimes  `json:"times"`
}

func (self *StWeekProof) Result() *StWeekProofResult {
	result := &StWeekProofResult{
		Epoch: self.spec.Epoch, Answers: self.spec.Answers, StartTime: self.spec.StartTime.UTC(), EndTime: self.spec.EndTime.UTC(),
		Complete:     !self.usageThrough.Before(self.spec.EndTime) && !self.relayThrough.Before(self.spec.EndTime),
		UsageThrough: self.usageThrough.UTC(), RelayThrough: self.relayThrough.UTC(),
		Named: stWeekProofSum(self.named, self.namedRelay), Nameless: stWeekProofSum(self.nameless, self.namelessRelay),
		First: self.first, Differences: self.differences,
		TotalDifferences: slices.Concat(stWeekProofUsageDifferences(self.named, self.nameless), stWeekProofRelayDifferences(self.namedRelay, self.namelessRelay)),
		Counts:           self.counts, Times: self.times,
	}
	result.Equal = result.Complete && len(result.Differences) == 0 && len(result.TotalDifferences) == 0 &&
		len(self.counts.LeftOut) == 0 && len(self.counts.AnswersDiffer) == 0
	return result
}

// The named side as the settlement returns it, for a comparison with what was
// recorded for the week. A payer is only counted.
func (self *StWeekProof) Named() ([]*StProviderUsage, *StEpochExtenderPool, *StEpochExtenderRelay) {
	usages, pool := self.named.result()
	return usages, pool, &self.namedRelay.relay
}

// ---------------------------------------------------------------------------
// Plans
// ---------------------------------------------------------------------------

// One statement of the proof as the planner would run it, without running it.
type StWeekProofPlan struct {
	Statement string
	root      *stWeekProofPlanNode
}

// A plan node of EXPLAIN (FORMAT JSON).
type stWeekProofPlanNode struct {
	NodeType  string                 `json:"Node Type"`
	Relation  string                 `json:"Relation Name"`
	IndexName string                 `json:"Index Name"`
	TotalCost float64                `json:"Total Cost"`
	PlanRows  float64                `json:"Plan Rows"`
	Plans     []*stWeekProofPlanNode `json:"Plans"`
}

// The tables a week has too many rows of to read whole, partitions included.
var stWeekProofContractTables = []string{"transfer_contract", "contract_extender", "st_provider_usage_archive"}

// Refuses a plan that reads a contract table whole at more than maxScanCost.
func (self *StWeekProofPlan) check(maxScanCost float64) (returnErr error) {
	self.root.walk(0, func(_ int, node *stWeekProofPlanNode) {
		contracts := slices.ContainsFunc(stWeekProofContractTables, func(table string) bool { return strings.HasPrefix(node.Relation, table) })
		if returnErr == nil && contracts && strings.HasSuffix(node.NodeType, "Seq Scan") && maxScanCost < node.TotalCost {
			returnErr = fmt.Errorf("week proof: the plan of the %s statement reads %s whole, at a cost of %.0f", self.Statement, node.Relation, node.TotalCost)
		}
	})
	return
}

func (self *stWeekProofPlanNode) walk(depth int, visit func(depth int, node *stWeekProofPlanNode)) {
	if self == nil {
		return
	}
	visit(depth, self)
	for _, node := range self.Plans {
		node.walk(depth+1, visit)
	}
}

// The plan as text: nodes, tables, indexes, costs and rows. Partitions of a
// table that are read the same way are one line.
func (self *StWeekProofPlan) String() string {
	lines := []string{self.Statement}
	previous, count := "", 0
	flush := func() {
		if 1 < count {
			lines[len(lines)-1] += fmt.Sprintf(" (and %d more alike)", count-1)
		}
	}
	self.root.walk(0, func(depth int, node *stWeekProofPlanNode) {
		kind := fmt.Sprintf("%d %s", depth, node.NodeType)
		if node.Relation != "" && kind == previous {
			count++
			return
		}
		flush()
		previous, count = "", 1
		if node.Relation != "" {
			previous = kind
		}
		line := strings.Repeat("  ", depth+1) + node.NodeType
		if node.Relation != "" {
			line += " on " + node.Relation
		}
		if node.IndexName != "" {
			line += " by " + node.IndexName
		}
		lines = append(lines, fmt.Sprintf("%s cost %.0f rows %.0f", line, node.TotalCost, node.PlanRows))
	})
	flush()
	return strings.Join(lines, "\n")
}

// StWeekProofPlans plans the statements of the first slice of each day of the
// window without running any, for whoever decides whether the proof may run.
func StWeekProofPlans(ctx context.Context, spec *StWeekProofSpec, settings *StWeekProofSettings) ([]*StWeekProofPlan, error) {
	plans := []*StWeekProofPlan{}
	for start := spec.StartTime; start.Before(spec.EndTime); start = start.Add(24 * time.Hour) {
		planned, err := stWeekProofPlansAt(ctx, spec, settings, start, start.Add(settings.Span))
		if err != nil {
			return nil, err
		}
		plans = append(plans, planned...)
	}
	return plans, nil
}

// One statement to plan, with the planner's settings its read sets.
type stWeekProofStatement struct {
	name     string
	sql      string
	args     []any
	settings []string
}

// Plans the statements of a slice from start, in the sessions and with the
// planner's settings the reads use.
func stWeekProofPlansAt(ctx context.Context, spec *StWeekProofSpec, settings *StWeekProofSettings, start time.Time, end time.Time) ([]*StWeekProofPlan, error) {
	from := " from " + start.UTC().Format(time.RFC3339)
	return stWeekProofExplain(ctx, []*stWeekProofStatement{
		{name: "bound" + from, sql: stEpochProviderUsageBoundSql, args: []any{start, end, payoutartifact.MaxClosedWorkRecords + 1}},
		{name: "contracts" + from, sql: stEpochAmendedUsageSql, args: []any{start, end}, settings: stEpochProviderUsageWholeWindowSettings},
		{name: "relay" + from, sql: stEpochExtenderRelaySql, args: []any{start, start.Add(settings.RelaySpan), spec.StartTime, spec.EndTime}, settings: []string{stEpochExtenderRelaySliceJitSql}},
	})
}

// Asks the planner for each statement's plan, in a read-only transaction of its
// own that runs none of them.
func stWeekProofExplain(ctx context.Context, statements []*stWeekProofStatement) (plans []*StWeekProofPlan, returnErr error) {
	explain := func(conn server.PgConn, statement *stWeekProofStatement) (*StWeekProofPlan, error) {
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		// read only, so a rollback ends it
		defer tx.Rollback(context.WithoutCancel(ctx))
		for _, setting := range statement.settings {
			if _, err := tx.Exec(ctx, setting); err != nil {
				return nil, err
			}
		}
		var raw []byte
		if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+statement.sql, statement.args...).Scan(&raw); err != nil {
			return nil, err
		}
		var explained []struct {
			Plan *stWeekProofPlanNode `json:"Plan"`
		}
		if err := json.Unmarshal(raw, &explained); err != nil {
			return nil, err
		}
		if len(explained) != 1 || explained[0].Plan == nil {
			return nil, errors.New("no plan")
		}
		return &StWeekProofPlan{Statement: statement.name, root: explained[0].Plan}, nil
	}
	server.MaintenanceDb(ctx, func(conn server.PgConn) {
		plans, returnErr = nil, nil
		for _, statement := range statements {
			plan, err := explain(conn, statement)
			if err != nil {
				returnErr = fmt.Errorf("week proof: plan of the %s statement: %w", statement.name, err)
				return
			}
			plans = append(plans, plan)
		}
	}, server.OptReadOnly())
	return
}

// Refuses the first of plans that reads a contract table whole.
func checkStWeekProofPlans(plans []*StWeekProofPlan, maxScanCost float64) error {
	for _, plan := range plans {
		if err := plan.check(maxScanCost); err != nil {
			return err
		}
	}
	return nil
}

// The kinds of a map of counts in name order.
func StWeekProofKinds(counts map[string]*StWeekProofContracts) []string {
	return slices.SortedFunc(maps.Keys(counts), cmp.Compare[string])
}
