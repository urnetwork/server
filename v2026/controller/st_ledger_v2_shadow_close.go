package controller

// st_ledger_v2_shadow_close.go — a settlement v2 shadow close: the root the
// epoch step would build at its epoch's boundary, built ahead of the boundary
// up to a finalized block, checked with the validators' own audit code, and
// written nowhere.
//
// The incidents. Epoch 7's root (2026-11-27) and epoch 9's (2026-12-11) missed
// their four-hour commit windows on defects that no run before the window
// could show: the epoch step runs the whole build for the first time at the
// boundary. Epoch 7's build ran past its bound; epoch 9's failed on one
// binding row ("binding boundary row %d has divergent active records") whose
// revocation had landed 4.1 days before the window opened, so every build
// after that block would have failed the same way. A missed root zeroes the
// next epoch's pool weight, and on 2026-12-18 epoch 10's root has no
// zero-price bridge behind it.
//
// What it reads, through the epoch step's own code: vault2's latest finalized
// root and fundedThrough, every covered epoch's recorded rows or, for an
// epoch without them, its provider rows from v1's inputs (the usage in the
// precompute's checkpointed slices, the relay bytes, the wallet selection, and
// bindingAt at both boundary blocks), the extender census, the amendments,
// and ledger.Build; then the commitment checks the driver makes before it
// publishes. A running epoch is read to a provisional end at a finalized
// block: its authority ends there, its census is the one a capture would take
// there, and its funding, which vault2 snapshots only at the close, is
// estimated. The build is audited by the validators' ledger.Verify
// (VERSION2-FINAL.md §9.2) with a head oracle of their semantics, and the
// root epoch's draft usage statement is judged by the validators'
// EvaluateDepositUsage.
//
// Nothing is written. The command makes the process read only on PostgreSQL
// (server.RequirePgReadOnly) with bounded statements and installs a read-only
// ledger object store, so a write anywhere fails the shadow. Through the
// context (stLedgerV2ShadowOf), the build retains no wallet resolution, saves
// no usage checkpoint, mirrors no FleetBound log, captures no census and
// stores no amendments file; and nothing here sends a transaction. The draft
// statement is sealed with a key made for the run and never kept, never with
// the artifact key.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/holiman/uint256"

	"github.com/urfoundation/sn/v2026/amendment"
	"github.com/urfoundation/sn/v2026/demand/pricesheet"
	"github.com/urfoundation/sn/v2026/demand/usage"
	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/payoutartifact"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/validator"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The checks a shadow close reports, in the order it runs them. The first
// that fails ends the shadow.
const (
	StLedgerV2ShadowCheckState      = "chain_state"
	StLedgerV2ShadowCheckAdmission  = "admission"
	StLedgerV2ShadowCheckInput      = "input"
	StLedgerV2ShadowCheckBuild      = "build"
	StLedgerV2ShadowCheckCommitment = "commitment"
	StLedgerV2ShadowCheckAudit      = "validator_ledger_audit"
	StLedgerV2ShadowCheckStatement  = "validator_usage_statement"
	StLedgerV2ShadowCheckTime       = "time_budget"
)

// The shadow's outcomes.
const (
	StLedgerV2ShadowPass = "PASS"
	StLedgerV2ShadowFail = "FAIL"
	// the root's epoch is already committed: there is nothing to shadow
	StLedgerV2ShadowSkip = "SKIP"
)

// StLedgerV2ShadowCloseOptions selects what a shadow close builds.
type StLedgerV2ShadowCloseOptions struct {
	// Epoch is the root's epoch. Zero selects the root the epoch step builds
	// next: the latest ended epoch's while its commit window is open with no
	// root, else the running epoch's.
	Epoch uint64
	// Block is the finalized block a running root epoch is read to, its
	// provisional end. Zero reads to the finalized head. An ended epoch is read
	// to its end.
	Block uint64
	// FundingRao is the funding of each covered epoch vault2 has not
	// snapshotted yet. Nil estimates it as the latest funded epoch's funding.
	FundingRao *uint256.Int
	// Budget fails a shadow whose build takes longer: the epoch step's own
	// attempt bound. Zero checks no time.
	Budget time.Duration
}

// StLedgerV2ShadowCheck is one check's result.
type StLedgerV2ShadowCheck struct {
	Name    string  `json:"name"`
	Pass    bool    `json:"pass"`
	Detail  string  `json:"detail"`
	Seconds float64 `json:"seconds"`
}

// StLedgerV2ShadowPhase is how long one part of the build took.
type StLedgerV2ShadowPhase struct {
	Name    string  `json:"name"`
	Seconds float64 `json:"seconds"`
}

// StLedgerV2ShadowEpoch is one covered epoch as the shadow read it.
type StLedgerV2ShadowEpoch struct {
	Epoch      uint64 `json:"epoch"`
	StartBlock uint64 `json:"start_block,omitempty"`
	EndBlock   uint64 `json:"end_block,omitempty"`
	// the epoch is read to the shadow's block, before its end
	Provisional bool `json:"provisional"`
	// its rows were recorded, and reused
	Recorded bool `json:"recorded"`
	// f_k, and whether it is the shadow's estimate
	FundingRao      string `json:"funding_rao"`
	FundingEstimate bool   `json:"funding_estimate"`
	Rows            uint64 `json:"rows"`
	UsageBytes      uint64 `json:"usage_bytes"`
	EligibleBytes   uint64 `json:"eligible_bytes"`
	HeadExcluded    uint64 `json:"head_excluded"`
	ExtenderBytes   uint64 `json:"extender_bytes,omitempty"`
}

// StLedgerV2ShadowStatement is the root epoch's draft usage statement and the
// validators' judgment of it.
type StLedgerV2ShadowStatement struct {
	Epoch      uint64 `json:"epoch"`
	Kind       string `json:"kind"`
	TotalBytes uint64 `json:"total_usage_bytes"`
	Rows       uint64 `json:"provider_rows"`
	Users      uint64 `json:"users"`
	// the users were captured at the epoch's end, not counted by the shadow
	UsersCaptured bool `json:"users_captured"`
	// the deposit the next epoch would need at this usage, and the price
	// entry and conviction it was sized with
	DepositEpoch       uint64 `json:"deposit_epoch"`
	RequiredDepositRao string `json:"required_deposit_rao"`
	PriceNote          string `json:"price_note"`
	AuditStatus        string `json:"audit_status"`
	AuditError         string `json:"audit_error,omitempty"`
}

// StLedgerV2ShadowCloseReport is what a shadow close found.
type StLedgerV2ShadowCloseReport struct {
	Status string `json:"status"`
	// the first check that failed, nil on PASS
	FirstFailure *StLedgerV2ShadowCheck   `json:"first_failure,omitempty"`
	Checks       []*StLedgerV2ShadowCheck `json:"checks"`
	Phases       []*StLedgerV2ShadowPhase `json:"phases"`
	Notes        []string                 `json:"notes,omitempty"`

	DeploymentKey  string `json:"deployment_key"`
	NoId           uint64 `json:"no_id"`
	Epoch          uint64 `json:"epoch"`
	FinalizedBlock uint64 `json:"finalized_block"`
	// the block a running root epoch was read to, 0 for an ended one
	ProvisionalEndBlock uint64 `json:"provisional_end_block,omitempty"`
	ProvisionalEndTime  string `json:"provisional_end_time,omitempty"`
	// the root epoch's boundary and commit window
	EndBlock      uint64 `json:"end_block"`
	WindowBlocks  uint64 `json:"window_blocks"`
	PreviousEpoch uint64 `json:"previous_epoch"`

	Epochs []*StLedgerV2ShadowEpoch `json:"epochs"`

	Root       string `json:"root,omitempty"`
	TotalRao   string `json:"total_rao,omitempty"`
	LeafCount  uint64 `json:"leaf_count,omitempty"`
	LedgerHash string `json:"ledger_hash,omitempty"`
	Chunks     int    `json:"chunks,omitempty"`

	AuditAction string                     `json:"audit_action,omitempty"`
	Statement   *StLedgerV2ShadowStatement `json:"statement,omitempty"`

	// checkpoint saves the read made and the shadow dropped
	SkippedCheckpointSaves int `json:"skipped_checkpoint_saves"`

	StartTime string  `json:"start_time"`
	Seconds   float64 `json:"seconds"`
	// the build's own time: rows, census and ledger, as the epoch step's
	// attempt would spend them
	BuildSeconds float64 `json:"build_seconds"`
}

// ---------------------------------------------------------------------------
// The shadow, carried by the context through the build's own code
// ---------------------------------------------------------------------------

type stLedgerV2ShadowKey struct{}

// A running epoch's provisional end.
type stLedgerV2ShadowEnd struct {
	epoch uint64
	block uint64
	hash  [32]byte
	time  time.Time
}

// stLedgerV2Shadow is one shadow close's state.
type stLedgerV2Shadow struct {
	// the running epoch read to a provisional end; nil when every covered
	// epoch has ended
	provisional *stLedgerV2ShadowEnd

	stateLock    sync.Mutex
	authorities  map[uint64]*StPayoutEpochAuthority
	fleetBound   *stLedgerV2ShadowFleetBound
	phases       []*StLedgerV2ShadowPhase
	skippedSaves int
}

func newStLedgerV2Shadow(provisional *stLedgerV2ShadowEnd) *stLedgerV2Shadow {
	return &stLedgerV2Shadow{provisional: provisional, authorities: map[uint64]*StPayoutEpochAuthority{}}
}

// The shadow a context carries, nil outside a shadow close.
func stLedgerV2ShadowOf(ctx context.Context) *stLedgerV2Shadow {
	shadow, _ := ctx.Value(stLedgerV2ShadowKey{}).(*stLedgerV2Shadow)
	return shadow
}

func withStLedgerV2Shadow(ctx context.Context, shadow *stLedgerV2Shadow) context.Context {
	return context.WithValue(ctx, stLedgerV2ShadowKey{}, shadow)
}

// stLedgerV2ShadowTime starts timing a named part of a shadow close's build
// and returns what ends it. Outside a shadow close it does nothing.
func stLedgerV2ShadowTime(ctx context.Context, format string, args ...any) func() {
	shadow := stLedgerV2ShadowOf(ctx)
	if shadow == nil {
		return func() {}
	}
	name := fmt.Sprintf(format, args...)
	start := time.Now()
	return func() {
		shadow.stateLock.Lock()
		defer shadow.stateLock.Unlock()
		shadow.phases = append(shadow.phases, &StLedgerV2ShadowPhase{Name: name, Seconds: time.Since(start).Seconds()})
	}
}

// stPayoutEpochAuthorityIn is the authority a build reads an epoch's rows
// under: the chain's, or in a shadow close, for its running epoch, the
// provisional one that ends at the shadow's block.
func stPayoutEpochAuthorityIn(ctx context.Context, client StClient, epoch uint64) (*StPayoutEpochAuthority, error) {
	if shadow := stLedgerV2ShadowOf(ctx); shadow != nil {
		return shadow.authority(ctx, client, epoch)
	}
	return client.PayoutEpochAuthority(ctx, epoch)
}

// An epoch's authority in the shadow, read once. The running epoch's starts
// where the epoch before it ended, as the precompute's does, and ends at the
// provisional end's block, hash and time.
func (self *stLedgerV2Shadow) authority(ctx context.Context, client StClient, epoch uint64) (*StPayoutEpochAuthority, error) {
	self.stateLock.Lock()
	cached := self.authorities[epoch]
	self.stateLock.Unlock()
	if cached != nil {
		return cached, nil
	}
	var authority *StPayoutEpochAuthority
	if end := self.provisional; end != nil && end.epoch == epoch {
		if epoch == 0 {
			return nil, errors.New("st ledger v2 shadow: epoch 0 has no epoch before it to start from")
		}
		previous, err := client.PayoutEpochAuthority(ctx, epoch-1)
		if err != nil {
			return nil, err
		}
		if previous == nil || previous.Epoch != epoch-1 {
			return nil, fmt.Errorf("st ledger v2 shadow: the payout authority of epoch %d is absent or differs", epoch-1)
		}
		if end.block <= previous.End.Block || !previous.EndTime.Before(end.time) {
			return nil, fmt.Errorf("st ledger v2 shadow: the provisional end block %d is not after epoch %d's start block %d", end.block, epoch, previous.End.Block)
		}
		authority = &StPayoutEpochAuthority{
			Epoch: epoch, PolicyHash: previous.PolicyHash, Start: previous.End, StartTime: previous.EndTime,
			End:     protocol.ClientKeyEffectiveBoundary{Block: end.block, Hash: end.hash, Epoch: epoch + 1},
			EndTime: end.time,
		}
	} else {
		var err error
		if authority, err = client.PayoutEpochAuthority(ctx, epoch); err != nil {
			return nil, err
		}
		if authority == nil || authority.Epoch != epoch {
			return nil, fmt.Errorf("st ledger v2 shadow: the payout authority of epoch %d is absent or differs", epoch)
		}
	}
	self.stateLock.Lock()
	self.authorities[epoch] = authority
	self.stateLock.Unlock()
	return authority, nil
}

func (self *stLedgerV2Shadow) skippedSave() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.skippedSaves++
}

// The usage checkpoints of a shadow close: it resumes from the precompute's
// checkpoints and saves none, so a read cut at a provisional end is never
// kept, and the precompute's own never move.
type stLedgerV2ShadowCheckpointStore struct {
	inner  model.StEpochUsageCheckpointStore
	shadow *stLedgerV2Shadow
}

func (self stLedgerV2ShadowCheckpointStore) Throughs(ctx context.Context, key string) ([]time.Time, error) {
	return self.inner.Throughs(ctx, key)
}

func (self stLedgerV2ShadowCheckpointStore) Read(ctx context.Context, key string, through time.Time) ([]byte, bool, error) {
	return self.inner.Read(ctx, key, through)
}

func (self stLedgerV2ShadowCheckpointStore) Put(ctx context.Context, key string, through time.Time, data []byte, replace bool) error {
	self.shadow.skippedSave()
	return nil
}

// The checkpoint store a root's build reads its epochs' usage through.
func stLedgerV2BuildCheckpointStore(ctx context.Context) model.StEpochUsageCheckpointStore {
	if shadow := stLedgerV2ShadowOf(ctx); shadow != nil {
		return stLedgerV2ShadowCheckpointStore{inner: stLedgerV2CheckpointStore{}, shadow: shadow}
	}
	return stLedgerV2CheckpointStore{}
}

// The amendments store of a shadow close: it reads the stored copy and never
// stores one.
type stLedgerV2ShadowAmendmentStore struct {
	inner amendment.Store
}

func (self stLedgerV2ShadowAmendmentStore) Load(ctx context.Context) ([]byte, error) {
	return self.inner.Load(ctx)
}

func (self stLedgerV2ShadowAmendmentStore) Save(ctx context.Context, raw []byte) error {
	return nil
}

// The FleetBound logs past the mirror's checkpoint, read into memory.
type stLedgerV2ShadowFleetBound struct {
	// the next block to read
	nextBlock uint64
	events    []*model.StChainEvent
}

// The client ids whose FleetBound validity covers epoch at or before
// closeBlock, as stHeadExcludedClients reads them after its mirror sync: the
// mirrored rows, and the logs past the mirror's checkpoint read from the chain
// into memory, never mirrored.
func (self *stLedgerV2Shadow) fleetBoundClientIds(ctx context.Context, cfg *StConfig, client StClient, epoch uint64, closeBlock uint64) ([][16]byte, error) {
	stored, err := model.GetStFleetBoundClientIds(ctx, cfg.DeploymentKey(), epoch, closeBlock)
	if err != nil {
		return nil, err
	}
	events, err := self.fleetBoundEvents(ctx, cfg, client, closeBlock)
	if err != nil {
		return nil, err
	}
	clientIds := slices.Clone(stored)
	for _, event := range events {
		if closeBlock < event.BlockNumber {
			continue
		}
		clientId, covers, err := model.StFleetBoundEventCovers(cfg.DeploymentKey(), event, epoch)
		if err != nil {
			return nil, err
		}
		if covers {
			clientIds = append(clientIds, clientId)
		}
	}
	slices.SortFunc(clientIds, func(a [16]byte, b [16]byte) int {
		return strings.Compare(string(a[:]), string(b[:]))
	})
	return slices.Compact(clientIds), nil
}

// Reads the FleetBound logs from the mirror's checkpoint through closeBlock as
// stSyncFleetBoundEvents reads them, in bounded ranges, each log inside its
// range and on a canonical block, and keeps them in memory only.
func (self *stLedgerV2Shadow) fleetBoundEvents(ctx context.Context, cfg *StConfig, client StClient, closeBlock uint64) ([]*model.StChainEvent, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if cfg.DeployBlock == 0 {
		return nil, errors.New("st deploy_block must be nonzero before the FleetBound scan")
	}
	fleet := self.fleetBound
	if fleet == nil {
		fleet = &stLedgerV2ShadowFleetBound{nextBlock: max(model.GetStFleetBoundNextBlock(ctx, cfg.DeploymentKey()), cfg.DeployBlock)}
		self.fleetBound = fleet
	}
	if closeBlock < fleet.nextBlock {
		return fleet.events, nil
	}
	finalized, _, _, err := client.FinalizedHead(ctx)
	if err != nil {
		return nil, fmt.Errorf("st finalized head: %w", err)
	}
	if finalized < closeBlock {
		return nil, fmt.Errorf("FleetBound scan close block %d is ahead of finalized head %d", closeBlock, finalized)
	}
	for fromBlock := fleet.nextBlock; fromBlock <= closeBlock; {
		toBlock := closeBlock
		if closeBlock-fromBlock >= stSyncEventsBlockRange {
			toBlock = fromBlock + stSyncEventsBlockRange - 1
		}
		events, err := client.FleetBoundEvents(ctx, fromBlock, toBlock)
		if err != nil {
			return nil, err
		}
		blocks := []uint64{}
		seen := map[uint64]bool{}
		for _, event := range events {
			if event == nil || event.Kind != model.StFleetBoundEventKind || event.BlockNumber < fromBlock || toBlock < event.BlockNumber {
				return nil, fmt.Errorf("FleetBound scan range %d..%d returned an event outside the requested range", fromBlock, toBlock)
			}
			if !seen[event.BlockNumber] {
				seen[event.BlockNumber] = true
				blocks = append(blocks, event.BlockNumber)
			}
		}
		if 0 < len(blocks) {
			hashes, err := client.BlockHashes(ctx, blocks)
			if err != nil {
				return nil, err
			}
			if len(hashes) != len(blocks) {
				return nil, fmt.Errorf("st canonical block batch returned %d hashes, want %d", len(hashes), len(blocks))
			}
			canonical := make(map[uint64]string, len(blocks))
			for index, block := range blocks {
				canonical[block] = common.BytesToHash(hashes[index][:]).Hex()
			}
			for _, event := range events {
				if !strings.EqualFold(event.BlockHash, canonical[event.BlockNumber]) {
					return nil, fmt.Errorf("st FleetBound log block hash mismatch at %d: log %s canonical %s", event.BlockNumber, event.BlockHash, canonical[event.BlockNumber])
				}
			}
			fleet.events = append(fleet.events, events...)
		}
		fleet.nextBlock = toBlock + 1
		if toBlock == closeBlock {
			break
		}
		fromBlock = toBlock + 1
	}
	return fleet.events, nil
}

// The census a build gives an epoch's extender component: the captured one,
// or in a shadow close, for an epoch not captured yet (the running epoch, or
// an ended one before its capture step), the census a capture would take now
// under the shadow's authority (stLedgerV2CaptureExtenderCensus), kept in
// memory.
func stLedgerV2EpochCensus(ctx context.Context, cfg *StConfig, epoch uint64) ([]ledger.CensusRow, error) {
	census, err := stLedgerV2CapturedCensus(ctx, cfg, epoch)
	shadow := stLedgerV2ShadowOf(ctx)
	if shadow == nil || !errors.Is(err, errStLedgerV2ExtenderCensusMissing) {
		return census, err
	}
	defer stLedgerV2ShadowTime(ctx, "epoch %d census", epoch)()
	_, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	authority, err := shadow.authority(ctx, client, epoch)
	if err != nil {
		return nil, err
	}
	if authority.PolicyHash != cfg.PolicyHash {
		return nil, fmt.Errorf("the payout authority of epoch %d is absent or differs", epoch)
	}
	records := model.GetStExtenderCensusRecords(ctx, authority.StartTime, authority.EndTime)
	rules, err := stExtenderEligibilityRules(ctx, cfg, client, authority, records, model.NewCensusUnitLabelKey())
	if err != nil {
		return nil, fmt.Errorf("epoch %d extender census: %w", epoch, err)
	}
	rows, err := model.BuildStExtenderCensus(records, rules)
	if err != nil {
		return nil, fmt.Errorf("epoch %d extender census: %w", epoch, err)
	}
	// the rows as a capture stores them and a build reads them back
	return model.DecodeStExtenderCensus(model.EncodeStExtenderCensus(rows))
}

// ---------------------------------------------------------------------------
// The validators' head oracle
// ---------------------------------------------------------------------------

// stLedgerV2BindingAnswers reads bindingAt as the coordinator answers it at
// one finalized block, before any merge of the epoch's two boundaries;
// CoreStClient implements it.
type stLedgerV2BindingAnswers interface {
	BindingAnswersAt(ctx context.Context, clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error)
}

// BindingAnswersAt reads bindingAt(clientId, epoch) of every client at one
// finalized block in bounded batches, with the epoch 8 late-binding window
// applied as BindingsAt applies it, and no boundary merge. An endpoint without
// the block's history falls back to the Finney archive, as BindingsAt does.
func (self *CoreStClient) BindingAnswersAt(ctx context.Context, clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	finalized, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, fmt.Errorf("finalized binding head: %w", err)
	}
	if finalized.Number < block {
		return nil, fmt.Errorf("binding block %d is ahead of finalized head %d", block, finalized.Number)
	}
	if len(clientIds) == 0 {
		return []*StFleetBindingState{}, nil
	}
	if self.coordinator == nil {
		answers := make([]*StFleetBindingState, len(clientIds))
		for index := range answers {
			answers[index] = &StFleetBindingState{}
		}
		return answers, nil
	}
	var answers []*StFleetBindingState
	read := func(ctx context.Context, client *ethclient.Client) error {
		states, err := stReadBindingsAt(ctx, client, self.coordinator, self.cfg.ContractAddress, block, clientIds, epoch)
		if err != nil {
			return err
		}
		answers, err = self.stEpoch8BindingsAt(ctx, client, block, clientIds, epoch, states)
		return err
	}
	err = self.eachRpc(ctx, read)
	if stIsHistoricalChainReadMissing(err) {
		configured := err
		if err = stReadFromArchive(ctx, read); err != nil {
			return nil, errors.Join(configured, err)
		}
		stLogArchiveRead("epoch %d bindingAt of %d clients at block %d", epoch, len(clientIds), block)
	}
	return answers, err
}

// The validators' head oracle for check 6 of a shadow root (sn validator
// settlement_v2_audit_chain.go, settlementV2HeadOracle.HeadBindings): an
// epoch's candidates, the clients whose FleetBound validity covers it in the
// logs through the shadow's block, each mapped to whether bindingAt answers
// active at the epoch's start or end boundary, ORed as the validator ORs them,
// without the operator's boundary merge. A running epoch's end is the shadow's
// provisional end. It is not a ledger.ProviderHeadOracle, which matters only
// for epoch 8.
type stLedgerV2ShadowHeads struct {
	cfg     *StConfig
	client  StClient
	answers stLedgerV2BindingAnswers
	shadow  *stLedgerV2Shadow
	// the block the candidates' logs are read through
	block uint64

	stateLock  sync.Mutex
	epochHeads map[uint64]map[[16]byte]bool
}

func (self *stLedgerV2ShadowHeads) HeadBindings(ctx context.Context, epoch uint64) (map[[16]byte]bool, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if heads, ok := self.epochHeads[epoch]; ok {
		return heads, nil
	}
	authority, err := self.shadow.authority(ctx, self.client, epoch)
	if err != nil {
		return nil, err
	}
	candidates, err := self.shadow.fleetBoundClientIds(ctx, self.cfg, self.client, epoch, max(self.block, authority.End.Block))
	if err != nil {
		return nil, err
	}
	heads := make(map[[16]byte]bool, len(candidates))
	for _, clientId := range candidates {
		heads[clientId] = false
	}
	for _, block := range []uint64{authority.Start.Block, authority.End.Block} {
		answers, err := self.answers.BindingAnswersAt(ctx, candidates, epoch, block)
		if err != nil {
			return nil, err
		}
		if len(answers) != len(candidates) {
			return nil, fmt.Errorf("bindingAt batch returned %d rows for %d clients", len(answers), len(candidates))
		}
		for index, clientId := range candidates {
			heads[clientId] = heads[clientId] || (answers[index] != nil && answers[index].Active)
		}
	}
	if self.epochHeads == nil {
		self.epochHeads = map[uint64]map[[16]byte]bool{}
	}
	self.epochHeads[epoch] = heads
	return heads, nil
}

// The objects a shadow root's audit reads: the ones the build made, which are
// published nowhere, then the published ones from the ledger object store.
type stLedgerV2ShadowFetcher struct {
	built ledger.Objects
}

func (self stLedgerV2ShadowFetcher) Fetch(ctx context.Context, ref ledger.Ref) (io.ReadCloser, error) {
	if data, ok := self.built[ref]; ok {
		return io.NopCloser(strings.NewReader(string(data))), nil
	}
	data, err := GetStLedgerV2Object(ctx, ref.String())
	if err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader(string(data))), nil
}

func (self stLedgerV2ShadowFetcher) read(ctx context.Context, ref ledger.Ref) ([]byte, error) {
	reader, err := self.Fetch(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

// ---------------------------------------------------------------------------
// The shadow close
// ---------------------------------------------------------------------------

// A shadow's run: its report, and the checks as they pass or fail.
type stLedgerV2ShadowRun struct {
	report *StLedgerV2ShadowCloseReport
	start  time.Time
}

// Records a check and reports whether it passed; the first failure is the
// report's.
func (self *stLedgerV2ShadowRun) check(name string, started time.Time, err error, format string, args ...any) bool {
	check := &StLedgerV2ShadowCheck{Name: name, Pass: err == nil, Seconds: time.Since(started).Seconds()}
	if err != nil {
		check.Detail = stScrubEndpoints(err.Error())
	} else {
		check.Detail = fmt.Sprintf(format, args...)
	}
	self.report.Checks = append(self.report.Checks, check)
	if err != nil && self.report.FirstFailure == nil {
		self.report.FirstFailure = check
		self.report.Status = StLedgerV2ShadowFail
	}
	return err == nil
}

func (self *stLedgerV2ShadowRun) note(format string, args ...any) {
	self.report.Notes = append(self.report.Notes, fmt.Sprintf(format, args...))
}

// StLedgerV2ShadowClose builds the root the epoch step would build for
// options' epoch, to a finalized block, and checks it; it writes nothing and
// sends nothing (see the file's comment). The report says PASS, FAIL with the
// first failing check, or SKIP when the epoch's root is already committed. An
// error is returned only for a shadow that cannot start: settlement v2 not
// configured.
func StLedgerV2ShadowClose(ctx context.Context, options *StLedgerV2ShadowCloseOptions) (*StLedgerV2ShadowCloseReport, error) {
	cfg, v2, err := stLedgerV2Require()
	if err != nil {
		return nil, err
	}
	_, chain, err := stRequire()
	if err != nil {
		return nil, err
	}
	return stLedgerV2ShadowClose(ctx, cfg, chain, v2, stLedgerV2Builder{}, options)
}

func stLedgerV2ShadowClose(ctx context.Context, cfg *StConfig, chain StClient, v2 StLedgerV2Client, builder LedgerBuilder, options *StLedgerV2ShadowCloseOptions) (*StLedgerV2ShadowCloseReport, error) {
	if options == nil {
		options = &StLedgerV2ShadowCloseOptions{}
	}
	run := &stLedgerV2ShadowRun{
		report: &StLedgerV2ShadowCloseReport{Status: StLedgerV2ShadowPass, DeploymentKey: string(cfg.DeploymentKey()), NoId: cfg.NoId, StartTime: server.NowUtc().Format(time.RFC3339)},
		start:  time.Now(),
	}
	report := run.report
	defer func() {
		report.Seconds = time.Since(run.start).Seconds()
	}()

	// 1. Chain state at the finalized head: the epoch clock, vault2, the
	// root's epoch and its window.
	started := time.Now()
	epochState, state, err := stLedgerV2ShadowState(ctx, cfg, chain, v2)
	if !run.check(StLedgerV2ShadowCheckState, started, err, "read") {
		return report, nil
	}
	report.FinalizedBlock = epochState.HeadBlock
	previousEpoch := state.FirstEpoch - 1
	if state.Latest != nil {
		previousEpoch = state.Latest.Epoch
	}
	report.PreviousEpoch = previousEpoch
	epoch, err := stLedgerV2ShadowEpoch(ctx, cfg, v2, epochState, state, options.Epoch)
	latest := fmt.Sprintf("no root is finalized yet; the pool's first epoch is %d", state.FirstEpoch)
	if state.Latest != nil {
		latest = fmt.Sprintf("the latest finalized root is epoch %d's (root %d)", state.Latest.Epoch, state.Latest.Index)
	}
	if !run.check(StLedgerV2ShadowCheckState, started, err, "running epoch %d; %s", epochState.Epoch, latest) {
		return report, nil
	}
	report.Epoch = epoch
	if (state.Pending != nil && epoch <= state.Pending.Epoch) || (state.Latest != nil && epoch <= state.Latest.Epoch) {
		report.Status = StLedgerV2ShadowSkip
		run.note("a root for epoch %d is already committed; the epoch step concludes it skipped", epoch)
		return report, nil
	}
	if state.Pending != nil {
		run.note("pending root of epoch %d (seq %d): if the epoch step finalizes it first, the real root is built on it; this shadow builds on the latest finalized root", state.Pending.Epoch, state.Pending.Seq)
	}
	end, window, err := stLedgerV2Window(ctx, cfg, v2, epoch)
	if !run.check(StLedgerV2ShadowCheckState, started, err, "epoch %d ends at block %d; its commit window is %d blocks", epoch, end, window) {
		return report, nil
	}
	report.EndBlock, report.WindowBlocks = end, window
	provisional, err := stLedgerV2ShadowProvisionalEnd(ctx, chain, epochState, epoch, end, options.Block)
	if !run.check(StLedgerV2ShadowCheckState, started, err, "provisional end: %s", stLedgerV2ShadowEndText(provisional)) {
		return report, nil
	}
	if provisional != nil {
		report.ProvisionalEndBlock, report.ProvisionalEndTime = provisional.block, provisional.time.UTC().Format(time.RFC3339)
	}
	shadow := newStLedgerV2Shadow(provisional)
	ctx = withStLedgerV2Shadow(ctx, shadow)
	defer func() {
		shadow.stateLock.Lock()
		defer shadow.stateLock.Unlock()
		report.Phases = shadow.phases
		report.SkippedCheckpointSaves = shadow.skippedSaves
	}()

	// 2. What the epoch step admits before any step.
	started = time.Now()
	if !run.check(StLedgerV2ShadowCheckAdmission, started, stPayoutAdmission(ctx, cfg), "payout admission and the v2 activation latch admit st.yml") {
		return report, nil
	}

	// 3. The root's inputs, as stLedgerV2Input reads them, with the funding
	// vault2 has not snapshotted yet estimated.
	started = time.Now()
	input, epochs, err := stLedgerV2ShadowInput(ctx, cfg, v2, state, epoch, provisional, options.FundingRao)
	report.Epochs = epochs
	if !run.check(StLedgerV2ShadowCheckInput, started, err, "covers epochs %d to %d", previousEpoch+1, epoch) {
		return report, nil
	}
	stLedgerV2Rebuilds(state, input.input)
	funded := input.fundedTotal()
	var finalizedTotal uint256.Int
	if state.Latest != nil {
		finalizedTotal = state.Latest.Total
	}
	if !funded.Gt(&finalizedTotal) {
		run.check(StLedgerV2ShadowCheckInput, started, fmt.Errorf("the total %s does not exceed the finalized total %s, so the epoch step concludes the commit skipped", funded.Dec(), finalizedTotal.Dec()), "")
		return report, nil
	}

	// 4. The build, by the epoch step's own builder.
	started = time.Now()
	stopBuild := stLedgerV2ShadowTime(ctx, "build")
	build, err := builder.Build(ctx, input.input)
	stopBuild()
	report.BuildSeconds = time.Since(started).Seconds()
	if !run.check(StLedgerV2ShadowCheckBuild, started, err, "built in %s", time.Since(started).Round(time.Second)) {
		return report, nil
	}
	report.Chunks = len(build.Chunks)

	// 5. The checks the driver makes before it publishes.
	started = time.Now()
	_, commitment, err := stLedgerV2Commitment(ctx, input.input, build, &funded)
	if !run.check(StLedgerV2ShadowCheckCommitment, started, err, "the root totals fundedThrough and lists the covered epochs") {
		return report, nil
	}
	report.Root = fmt.Sprintf("0x%x", commitment.Root)
	report.TotalRao = commitment.Total.Dec()
	report.LeafCount = commitment.LeafCount
	report.LedgerHash = fmt.Sprintf("0x%x", commitment.LedgerHash)
	built := ledger.Objects{ledger.RefOf(build.Header): build.Header}
	for _, chunk := range build.Chunks {
		built[ledger.RefOf(chunk)] = chunk
	}
	fetcher := stLedgerV2ShadowFetcher{built: built}
	header, err := ledger.DecodeHeader(build.Header)
	if err == nil {
		err = stLedgerV2ShadowEpochTotals(ctx, fetcher, header, report.Epochs)
	}
	if !run.check(StLedgerV2ShadowCheckCommitment, started, err, "root 0x%x, %d accounts", commitment.Root, commitment.LeafCount) {
		return report, nil
	}

	// 6. The validators' ledger audit (sn ledger.Verify, §9.2).
	started = time.Now()
	stopAudit := stLedgerV2ShadowTime(ctx, "validator ledger audit")
	result, err := stLedgerV2ShadowAudit(ctx, cfg, chain, shadow, state, input, commitment, fetcher, epochState.HeadBlock)
	stopAudit()
	if err == nil {
		report.AuditAction = result.Action().String()
		if result.Action() != ledger.ActionApprove {
			err = fmt.Errorf("the validators' audit would %s: check %s: %v", result.Action(), result.Check, result.Err)
		}
	}
	if !run.check(StLedgerV2ShadowCheckAudit, started, err, "approve") {
		return report, nil
	}

	// 7. The root epoch's draft usage statement, as the usage step would seal
	// it, judged by the validators' deposit audit.
	started = time.Now()
	statement, err := stLedgerV2ShadowStatement(ctx, cfg, chain, shadow, header, build, input, commitment, fetcher, epochState.HeadBlock)
	report.Statement = statement
	if err == nil && statement != nil && statement.AuditError != "" {
		err = fmt.Errorf("the validators' deposit audit says %s: %s", statement.AuditStatus, statement.AuditError)
	}
	if !run.check(StLedgerV2ShadowCheckStatement, started, err, "%s", stLedgerV2ShadowStatementText(statement)) {
		return report, nil
	}

	// 8. The build's time against the epoch step attempt's bound.
	started = time.Now()
	if options.Budget <= 0 {
		run.check(StLedgerV2ShadowCheckTime, started, nil, "not checked")
	} else {
		var tooSlow error
		if buildTime := time.Duration(report.BuildSeconds * float64(time.Second)); options.Budget < buildTime {
			tooSlow = fmt.Errorf("the build took %s, past the epoch step attempt's %s bound", buildTime.Round(time.Second), options.Budget)
		}
		run.check(StLedgerV2ShadowCheckTime, started, tooSlow, "the build took %s of %s", time.Duration(report.BuildSeconds*float64(time.Second)).Round(time.Second), options.Budget)
	}
	return report, nil
}

// The epoch clock and the pool's vault2 state at the finalized head.
func stLedgerV2ShadowState(ctx context.Context, cfg *StConfig, chain StClient, v2 StLedgerV2Client) (*StEpochState, *StLedgerV2State, error) {
	epochState, err := chain.Epoch(ctx)
	if err != nil {
		return nil, nil, err
	}
	state, err := v2.LedgerV2State(ctx, cfg.NoId)
	if err != nil {
		return nil, nil, err
	}
	if !state.Registered {
		return nil, nil, fmt.Errorf("vault2 has not registered pool %d", cfg.NoId)
	}
	return epochState, state, nil
}

// The root's epoch: the option's, or the one the epoch step builds next, the
// latest ended epoch's while its commit window is open with no root for it, as
// StLedgerV2Sync plans, else the running epoch's.
func stLedgerV2ShadowEpoch(ctx context.Context, cfg *StConfig, v2 StLedgerV2Client, epochState *StEpochState, state *StLedgerV2State, epoch uint64) (uint64, error) {
	covered := state.FirstEpoch - 1
	if state.Latest != nil {
		covered = state.Latest.Epoch
	}
	if epoch == 0 {
		epoch = epochState.Epoch
		if state.FirstEpoch < epochState.Epoch {
			ended := epochState.Epoch - 1
			end, window, err := stLedgerV2Window(ctx, cfg, v2, ended)
			if err != nil {
				return 0, err
			}
			committed := (state.Pending != nil && ended <= state.Pending.Epoch) || (state.Latest != nil && ended <= state.Latest.Epoch)
			if end <= epochState.HeadBlock && epochState.HeadBlock <= end+window && !committed {
				epoch = ended
			}
		}
	}
	switch {
	case epoch < state.FirstEpoch:
		return 0, fmt.Errorf("epoch %d is not a v2 epoch of pool %d (its first is %d)", epoch, cfg.NoId, state.FirstEpoch)
	case epochState.Epoch < epoch:
		return 0, fmt.Errorf("epoch %d has not started; the running epoch is %d", epoch, epochState.Epoch)
	case epoch <= covered:
		return epoch, nil
	case stLedgerV2MaxCoveredEpochs < epoch-covered:
		return 0, fmt.Errorf("a root for epoch %d cannot cover epochs %d to %d", epoch, covered+1, epoch)
	}
	return epoch, nil
}

// The running root epoch's provisional end: block, or the finalized head, its
// hash and its time; nil for an epoch that ended by the finalized head, which
// is read to its end.
func stLedgerV2ShadowProvisionalEnd(ctx context.Context, chain StClient, epochState *StEpochState, epoch uint64, end uint64, block uint64) (*stLedgerV2ShadowEnd, error) {
	head := epochState.HeadBlock
	if end <= head {
		if block != 0 && block != end {
			return nil, fmt.Errorf("epoch %d ended at block %d; it is read to its end, not to block %d", epoch, end, block)
		}
		return nil, nil
	}
	if block == 0 {
		block = head
	}
	if head < block {
		return nil, fmt.Errorf("block %d is ahead of the finalized head %d", block, head)
	}
	hash, err := chain.BlockHash(ctx, block)
	if err != nil {
		return nil, err
	}
	at, err := chain.BlockTime(ctx, block)
	if err != nil {
		return nil, err
	}
	return &stLedgerV2ShadowEnd{epoch: epoch, block: block, hash: hash, time: at.UTC()}, nil
}

func stLedgerV2ShadowEndText(end *stLedgerV2ShadowEnd) string {
	if end == nil {
		return "none, the epoch has ended"
	}
	return fmt.Sprintf("epoch %d to block %d (%s)", end.epoch, end.block, end.time.Format(time.RFC3339))
}

// A shadow root's inputs.
type stLedgerV2ShadowRootInput struct {
	input *StLedgerV2BuildInput
	// fundedThrough[k] of every covered epoch, estimated where vault2 has not
	// snapshotted it, and fundedThrough[p] before them
	fundedThrough map[uint64]uint256.Int
	before        uint256.Int
}

func (self *stLedgerV2ShadowRootInput) fundedTotal() uint256.Int {
	if count := len(self.input.Epochs); 0 < count {
		return self.fundedThrough[self.input.Epochs[count-1].Epoch]
	}
	return self.before
}

// The root's inputs as stLedgerV2Input reads them: the covered epochs p+1 … e
// with their recorded rows, and each one's funding from vault2, or for an
// epoch vault2 has not snapshotted yet (not closed), funding's estimate: the
// given amount, or the latest funded epoch's funding.
func stLedgerV2ShadowInput(ctx context.Context, cfg *StConfig, v2 StLedgerV2Client, state *StLedgerV2State, epoch uint64, provisional *stLedgerV2ShadowEnd, funding *uint256.Int) (*stLedgerV2ShadowRootInput, []*StLedgerV2ShadowEpoch, error) {
	var previous *StLedgerV2FinalizedRoot
	covered := state.FirstEpoch - 1
	if state.Latest != nil {
		previous, covered = state.Latest, state.Latest.Epoch
	}
	if epoch <= covered || stLedgerV2MaxCoveredEpochs < epoch-covered {
		return nil, nil, fmt.Errorf("st ledger v2: a root for epoch %d cannot cover epochs %d to %d", epoch, covered+1, epoch)
	}
	records := model.GetStLedgerV2EpochRows(ctx, cfg.DeploymentKey(), cfg.NoId, covered+1, epoch)
	shadowInput := &stLedgerV2ShadowRootInput{
		input:         &StLedgerV2BuildInput{NoId: cfg.NoId, Epoch: epoch, Previous: previous, FirstEpoch: state.FirstEpoch},
		fundedThrough: map[uint64]uint256.Int{},
	}
	if state.FirstEpoch <= covered {
		before, err := v2.LedgerV2FundedThrough(ctx, cfg.NoId, covered)
		if err != nil {
			return nil, nil, err
		}
		shadowInput.before = before
	}
	// the estimate for an epoch not yet funded: the latest funded epoch's
	// funding, or the given amount
	var estimate uint256.Int
	estimated := false
	if state.LastFundedEpoch < epoch {
		if funding != nil {
			estimate = *funding
		} else {
			latest, err := stLedgerV2ShadowLatestFunding(ctx, cfg, v2, state)
			if err != nil {
				return nil, nil, err
			}
			estimate = latest
		}
		estimated = true
	}
	epochs := []*StLedgerV2ShadowEpoch{}
	before := shadowInput.before
	for k := covered + 1; k <= epoch; k++ {
		var through uint256.Int
		shadowEpoch := &StLedgerV2ShadowEpoch{Epoch: k, Recorded: records[k] != nil, Provisional: provisional != nil && provisional.epoch == k}
		if k <= state.LastFundedEpoch {
			read, err := v2.LedgerV2FundedThrough(ctx, cfg.NoId, k)
			if err != nil {
				return nil, epochs, err
			}
			if read.Lt(&before) {
				return nil, epochs, fmt.Errorf("st ledger v2: fundedThrough decreases at epoch %d", k)
			}
			through = read
		} else {
			through.Add(&before, &estimate)
			shadowEpoch.FundingEstimate = estimated
		}
		coveredEpoch := &StLedgerV2CoveredEpoch{Epoch: k, Rows: records[k]}
		coveredEpoch.Funding.Sub(&through, &before)
		shadowEpoch.FundingRao = coveredEpoch.Funding.Dec()
		shadowInput.input.Epochs = append(shadowInput.input.Epochs, coveredEpoch)
		shadowInput.fundedThrough[k] = through
		epochs = append(epochs, shadowEpoch)
		before = through
	}
	return shadowInput, epochs, nil
}

// The latest funded epoch's funding with any, for the estimate of an epoch
// vault2 has not snapshotted yet.
func stLedgerV2ShadowLatestFunding(ctx context.Context, cfg *StConfig, v2 StLedgerV2Client, state *StLedgerV2State) (uint256.Int, error) {
	for k := state.LastFundedEpoch; state.FirstEpoch <= k && 0 < k; k-- {
		through, err := v2.LedgerV2FundedThrough(ctx, cfg.NoId, k)
		if err != nil {
			return uint256.Int{}, err
		}
		var previous uint256.Int
		if state.FirstEpoch < k {
			if previous, err = v2.LedgerV2FundedThrough(ctx, cfg.NoId, k-1); err != nil {
				return uint256.Int{}, err
			}
		}
		if through.Gt(&previous) {
			var funding uint256.Int
			funding.Sub(&through, &previous)
			return funding, nil
		}
	}
	return uint256.Int{}, errors.New("no funded epoch to estimate the next epoch's funding from; give the funding")
}

// Each covered epoch's rows as the header lists them: count, usage, eligible
// usage, head flags and extender bytes.
func stLedgerV2ShadowEpochTotals(ctx context.Context, fetcher stLedgerV2ShadowFetcher, header *ledger.Header, epochs []*StLedgerV2ShadowEpoch) error {
	for i := range header.Epochs {
		listed := &header.Epochs[i]
		var shadowEpoch *StLedgerV2ShadowEpoch
		for _, candidate := range epochs {
			if candidate.Epoch == listed.Epoch {
				shadowEpoch = candidate
			}
		}
		if shadowEpoch == nil || listed.Null {
			continue
		}
		chunks := make([][]byte, len(listed.Providers))
		for j, ref := range listed.Providers {
			chunk, err := fetcher.read(ctx, ref)
			if err != nil {
				return fmt.Errorf("epoch %d provider chunk %d: %w", listed.Epoch, j, err)
			}
			chunks[j] = chunk
		}
		rows, err := ledger.DecodeProviderChunks(chunks)
		if err != nil {
			return fmt.Errorf("epoch %d provider rows: %w", listed.Epoch, err)
		}
		shadowEpoch.Rows = uint64(len(rows))
		for _, row := range rows {
			shadowEpoch.UsageBytes += row.UsageBytes
			if row.HeadExcluded {
				shadowEpoch.HeadExcluded++
			}
		}
		shadowEpoch.EligibleBytes = ledger.EligibleUsage(rows)
		if listed.Extenders != nil {
			shadowEpoch.ExtenderBytes = listed.Extenders.Bytes
		}
	}
	return nil
}

// The validators' audit of the shadow root (sn ledger.Verify, §9.2), with the
// inputs a validator reads from chain for a pending root: the pool's first
// epoch, the latest finalized root, fundedThrough for the covered epochs (here
// with the shadow's estimate), E_x from the amendments in force, the recovery
// components the chain calls for, and its head oracle; the objects are the
// build's own and the published ones, in a custody of the audit's own.
func stLedgerV2ShadowAudit(ctx context.Context, cfg *StConfig, chain StClient, shadow *stLedgerV2Shadow, state *StLedgerV2State, input *stLedgerV2ShadowRootInput, commitment *StLedgerV2Commitment, fetcher stLedgerV2ShadowFetcher, block uint64) (*ledger.Result, error) {
	in := ledger.VerifyInput{
		NoID: cfg.NoId, FirstEpoch: state.FirstEpoch,
		Pending: ledger.Root{Epoch: input.input.Epoch, Root: commitment.Root, Total: commitment.Total, LeafCount: commitment.LeafCount, LedgerHash: commitment.LedgerHash},
		// nominal: the seq vault2 would give the commit is known only when it lands
		Seq:           state.RootCount + 1,
		FundedThrough: input.fundedThrough, Fetcher: fetcher, Custody: ledger.NewMemoryCustody(),
		MaxFetchBytes: ledger.DefaultMaxFetchBytes,
	}
	covered := state.FirstEpoch - 1
	if previous := input.input.Previous; previous != nil {
		in.Previous = &ledger.Root{Epoch: previous.Epoch, Root: previous.Root, Total: previous.Total, LeafCount: previous.LeafCount, LedgerHash: previous.LedgerHash}
		covered = previous.Epoch
	}
	if answers, ok := chain.(stLedgerV2BindingAnswers); ok {
		in.Heads = &stLedgerV2ShadowHeads{cfg: cfg, client: chain, answers: answers, shadow: shadow, block: block}
	} else {
		return nil, errors.New("the chain client reads no bindingAt answers, so the validators' check 6 cannot run")
	}
	amendments, err := stLedgerV2ReadAmendments(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if in.ExtendersFrom, err = stLedgerV2ShadowExtendersFrom(amendments, cfg.NoId, covered+1, input.input.Epoch); err != nil {
		return nil, err
	}
	plan, err := stLedgerV2RecoveryPlan(ctx, cfg, state.FirstEpoch, covered, input.input.Epoch)
	if err != nil {
		return nil, err
	}
	if 0 < len(plan) {
		in.Recoveries = plan
	}
	return ledger.Verify(ctx, in)
}

// E_x for the pool over a root's covered epochs first … last, as the
// validators' ledger audit reads it (sn validator settlement_v2_amendments.go,
// settlementV2ExtendersFrom): the first of them the extender pool amendment
// covers by the verified file, or the configured lines where no signed entry
// is in force, 0 for none; refused unless the covered ones run to last.
func stLedgerV2ShadowExtendersFrom(amendments *stLedgerV2Amendments, noId uint64, first uint64, last uint64) (uint64, error) {
	if amendments == nil || amendments.file == nil {
		return 0, amendment.ErrUnknown
	}
	var from uint64
	for epoch := first; epoch <= last; epoch++ {
		in, err := amendments.file.At(noId, epoch, amendments.fallback)
		if err != nil {
			return 0, err
		}
		switch covered := in.Extenders != nil; {
		case covered && from == 0:
			from = epoch
		case !covered && from != 0:
			return 0, fmt.Errorf("the extender pool amendment covers epoch %d of pool %d and not epoch %d", from, noId, epoch)
		}
	}
	return from, nil
}

// The root epoch's draft usage statement, sealed as stLedgerV2PublishStatement
// seals it from the root's header, rows and extender component, the captured
// users (or, before their capture, the count a capture would take now), and
// the epoch's authority, with a key made for this run; then judged by the
// validators' EvaluateDepositUsage as the deposit of the next epoch would be,
// with the deposit the price entry in force asks for at that usage.
func stLedgerV2ShadowStatement(ctx context.Context, cfg *StConfig, chain StClient, shadow *stLedgerV2Shadow, header *ledger.Header, build *StLedgerV2Build, input *stLedgerV2ShadowRootInput, commitment *StLedgerV2Commitment, fetcher stLedgerV2ShadowFetcher, block uint64) (*StLedgerV2ShadowStatement, error) {
	epoch := input.input.Epoch
	var listed *ledger.HeaderEpoch
	var parts *model.StLedgerV2EpochExtenders
	for i := range header.Epochs {
		if header.Epochs[i].Epoch == epoch {
			listed = &header.Epochs[i]
		}
	}
	for _, providers := range build.Epochs {
		if providers.Epoch == epoch {
			parts = providers.Extenders
		}
	}
	if listed == nil || listed.Null {
		return nil, fmt.Errorf("the root's header does not attest epoch %d's usage", epoch)
	}
	read := func(refs []ledger.Ref) ([][]byte, error) {
		chunks := make([][]byte, len(refs))
		for i, ref := range refs {
			chunk, err := fetcher.read(ctx, ref)
			if err != nil {
				return nil, err
			}
			chunks[i] = chunk
		}
		return chunks, nil
	}
	chunks, err := read(listed.Providers)
	if err != nil {
		return nil, err
	}
	rows, err := ledger.DecodeProviderChunks(chunks)
	if err != nil {
		return nil, err
	}
	providerBytes, count, err := usage.SumRows(rows)
	if err != nil {
		return nil, err
	}
	refs := make([]string, len(listed.Providers))
	for i, ref := range listed.Providers {
		refs[i] = ref.String()
	}
	// an epoch with an extender component has a version 2 statement: its
	// extender pool, and all of Z in its total (stLedgerV2StatementExtenderPool)
	totalBytes := providerBytes
	var pool *usage.ExtenderPool
	var committed *usage.Extenders
	if component := listed.Extenders; component != nil {
		if parts == nil {
			return nil, fmt.Errorf("epoch %d's extender component is built without its pool's parts", epoch)
		}
		censusChunks, err := read(component.Census)
		if err != nil {
			return nil, fmt.Errorf("census chunk: %w", err)
		}
		census, err := ledger.DecodeCensusChunks(censusChunks)
		if err == nil {
			err = ledger.CheckCensusRows(census)
		}
		if err != nil {
			return nil, fmt.Errorf("epoch %d census: %w", epoch, err)
		}
		shareChunks, err := read(component.Rows)
		if err != nil {
			return nil, fmt.Errorf("share-row chunk: %w", err)
		}
		shares, err := ledger.DecodeProviderChunks(shareChunks)
		if err != nil {
			return nil, fmt.Errorf("epoch %d share rows: %w", epoch, err)
		}
		if committed, err = usage.CommittedExtenders(component, census, shares); err != nil {
			return nil, fmt.Errorf("epoch %d: %w", epoch, err)
		}
		if pool, err = usage.NewExtenderPool(parts.IntraPlatform, parts.IntraNetwork, parts.Contracts, parts.Payers, committed); err != nil {
			return nil, fmt.Errorf("epoch %d: %w", epoch, err)
		}
		if totalBytes, err = usage.TotalUsage(providerBytes, pool.ExtenderPoolBytes); err != nil {
			return nil, fmt.Errorf("epoch %d: %w", epoch, err)
		}
	}
	authority, err := shadow.authority(ctx, chain, epoch)
	if err != nil {
		return nil, err
	}
	report := &StLedgerV2ShadowStatement{Epoch: epoch, Rows: count, DepositEpoch: epoch + 1}
	if record := model.GetStLedgerV2EpochUsage(ctx, cfg.DeploymentKey(), cfg.NoId, epoch); record != nil {
		report.Users, report.UsersCaptured = record.TotalUsers, true
	} else {
		counted := model.CountTopLevelClientsWithContractInEpoch(ctx, authority.StartTime, authority.EndTime)
		if counted < 0 {
			return nil, fmt.Errorf("epoch %d user count is negative", epoch)
		}
		report.Users = uint64(counted)
	}
	// a key of this run's own, never kept: the artifact key signs nothing here
	key, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	sealer := *cfg
	sealer.ArtifactKey = key
	statement, _, _, err := stLedgerV2SealStatement(&sealer, &stLedgerV2StatementInput{Epoch: epoch, Authority: authority, Chunks: refs, TotalBytes: totalBytes, Rows: count, Users: report.Users, Extenders: pool})
	if err != nil {
		return nil, err
	}
	report.Kind, report.TotalBytes = statement.Kind(), statement.TotalUsageBytes
	// what the usage step checks before it publishes
	if err := errors.Join(statement.CheckSums(providerBytes, count), statement.CheckExtenders(committed)); err != nil {
		return report, err
	}
	// the price the next epoch's deposit is sized from: the last verified
	// sheet held, without fetching
	policy := stDepositPolicy(cfg)
	report.PriceNote = "the configured policy baseline"
	sheet, err := stDemandStoredSheet(ctx, cfg)
	switch {
	case err != nil:
		report.PriceNote = fmt.Sprintf("the stored price sheet is unreadable (%s); the configured policy baseline", stScrubEndpoints(err.Error()))
	case sheet != nil:
		policy = pricesheet.Effective(sheet, epoch+1, policy)
		report.PriceNote = fmt.Sprintf("the verified price sheet's entry for epoch %d", epoch+1)
	}
	// a zero price judges no statement: a nominal one judges this one
	nominal := func(why string) {
		policy.Tiers = []protocol.DepositTier{{MinConvictionRao: 0, RateNumeratorRaoPerGiB: 1, RateDenominator: 1}}
		if policy.EpochCapRaoPerOperator == 0 {
			policy.EpochCapRaoPerOperator = math.MaxUint64
		}
		report.PriceNote += fmt.Sprintf(" %s, so validators would judge no statement for epoch %d's deposit; a nominal price of 1 rao per GiB judges this one", why, epoch+1)
	}
	switch zeroPrice, tiersErr := protocol.ValidateDepositTiers(policy.Tiers); {
	case len(policy.Tiers) == 0:
		nominal("holds no price")
	case tiersErr != nil:
		return report, fmt.Errorf("the price in force for epoch %d cannot size a deposit: %w", epoch+1, tiersErr)
	case zeroPrice:
		nominal("is zero")
	}
	conviction, err := chain.ConvictionBeforeEpoch(ctx, epoch+1, cfg.NoId)
	if err != nil || conviction == nil {
		conviction = new(big.Int)
		report.PriceNote += "; conviction before the epoch is not readable yet, so 0, the first tier"
	}
	required, _, err := protocol.RequiredDepositRao(statement.TotalUsageBytes, statement.TotalUsers, conviction, policy)
	if err != nil {
		return report, fmt.Errorf("canonical deposit formula: %w", err)
	}
	report.RequiredDepositRao = required.String()
	expectation := &validator.DepositUsageExpectation{
		DeploymentID: cfg.DeploymentId, ChainID: cfg.ChainId, GenesisHash: fmt.Sprintf("0x%x", cfg.GenesisHash), Netuid: uint16(cfg.Netuid),
		Coordinator: cfg.ContractAddress, VaultV2: cfg.VaultV2, PolicyHash: fmt.Sprintf("0x%x", authority.PolicyHash), Epoch: epoch, NoID: cfg.NoId,
		Signer:         crypto.PubkeyToAddress(key.PublicKey),
		Start:          payoutartifact.Boundary{Number: authority.Start.Block, Hash: strings.ToLower(common.Hash(authority.Start.Hash).Hex())},
		End:            payoutartifact.Boundary{Number: authority.End.Block, Hash: strings.ToLower(common.Hash(authority.End.Hash).Hex())},
		ProviderChunks: refs, Extenders: committed,
		Root: commitment.Root, LedgerHash: commitment.LedgerHash, RootSigner: crypto.PubkeyToAddress(cfg.RootKey.PublicKey),
		// nominal: the block the commit lands in is known only once it does
		CommitBlock: block + 1,
	}
	audit := validator.EvaluateDepositUsage(statement, validator.DepositUsageRows{Count: count, UsageBytes: providerBytes}, expectation, epoch+1, required, conviction, policy)
	report.AuditStatus, report.AuditError = audit.Status, audit.Error
	if audit.Error == "" && !audit.Compliant {
		report.AuditError = fmt.Sprintf("status %s, not compliant", audit.Status)
	}
	return report, nil
}

func stLedgerV2ShadowStatementText(statement *StLedgerV2ShadowStatement) string {
	if statement == nil {
		return "no statement"
	}
	return fmt.Sprintf("epoch %d %s: %d bytes in %d rows, %d users; validators: %s; epoch %d deposit at this usage %s rao (%s)",
		statement.Epoch, statement.Kind, statement.TotalBytes, statement.Rows, statement.Users, statement.AuditStatus, statement.DepositEpoch, statement.RequiredDepositRao, statement.PriceNote)
}

// StLedgerV2ShadowSummary is a report's one-paragraph summary for operators.
func StLedgerV2ShadowSummary(report *StLedgerV2ShadowCloseReport) string {
	lines := []string{}
	covers := ""
	if 0 < len(report.Epochs) {
		covers = fmt.Sprintf(" (covers %d-%d)", report.Epochs[0].Epoch, report.Epochs[len(report.Epochs)-1].Epoch)
	}
	to := fmt.Sprintf("to its end, block %d", report.EndBlock)
	if report.ProvisionalEndBlock != 0 {
		to = fmt.Sprintf("to block %d (%s, provisional end; the epoch ends at block %d)", report.ProvisionalEndBlock, report.ProvisionalEndTime, report.EndBlock)
	}
	lines = append(lines, fmt.Sprintf("SHADOW-CLOSE %s epoch %d%s %s in %s (build %s)", report.Status, report.Epoch, covers, to,
		time.Duration(report.Seconds*float64(time.Second)).Round(time.Second), time.Duration(report.BuildSeconds*float64(time.Second)).Round(time.Second)))
	if failure := report.FirstFailure; failure != nil {
		lines = append(lines, fmt.Sprintf("  first failing check: %s: %s", failure.Name, failure.Detail))
	} else {
		lines = append(lines, "  first failing check: none")
	}
	for _, check := range report.Checks {
		mark := "ok  "
		if !check.Pass {
			mark = "FAIL"
		}
		lines = append(lines, fmt.Sprintf("  %s %-26s %8.1fs  %s", mark, check.Name, check.Seconds, check.Detail))
	}
	for _, phase := range report.Phases {
		lines = append(lines, fmt.Sprintf("  time %-34s %8.1fs", phase.Name, phase.Seconds))
	}
	for _, epoch := range report.Epochs {
		estimate := ""
		if epoch.FundingEstimate {
			estimate = " (estimate)"
		}
		lines = append(lines, fmt.Sprintf("  epoch %d: %d rows, %d bytes (%d eligible), %d head-excluded, extender pool %d bytes; funding %s rao%s; recorded %t, provisional %t",
			epoch.Epoch, epoch.Rows, epoch.UsageBytes, epoch.EligibleBytes, epoch.HeadExcluded, epoch.ExtenderBytes, epoch.FundingRao, estimate, epoch.Recorded, epoch.Provisional))
	}
	if report.Root != "" {
		lines = append(lines, fmt.Sprintf("  root %s, total %s rao, %d accounts, ledger %s, %d new chunks; validators' ledger audit: %s", report.Root, report.TotalRao, report.LeafCount, report.LedgerHash, report.Chunks, report.AuditAction))
	}
	for _, note := range report.Notes {
		lines = append(lines, "  note: "+note)
	}
	return strings.Join(lines, "\n")
}

// ---------------------------------------------------------------------------
// A read-only ledger object store
// ---------------------------------------------------------------------------

// errStLedgerV2ReadOnlyStore refuses a write to the ledger object store of a
// read-only process.
var errStLedgerV2ReadOnlyStore = errors.New("st ledger v2: the ledger object store is read only in this process")

// The configured ledger object store with every write refused.
type stLedgerV2ReadOnlyStore struct {
	server.BlobStore
}

func (self stLedgerV2ReadOnlyStore) Put(ctx context.Context, key string, localPath string, contentType string) error {
	return errStLedgerV2ReadOnlyStore
}

func (self stLedgerV2ReadOnlyStore) PutIfAbsent(ctx context.Context, key string, localPath string, contentType string) (bool, error) {
	return false, errStLedgerV2ReadOnlyStore
}

func (self stLedgerV2ReadOnlyStore) SetLifecycle(ctx context.Context, rules []server.BlobLifecycleRule) error {
	return errStLedgerV2ReadOnlyStore
}

// UseStLedgerV2ReadOnlyObjectStore installs the configured ledger object store
// for this process with every write refused, as a shadow close needs: a build
// path that writes an object fails the shadow instead of writing.
func UseStLedgerV2ReadOnlyObjectStore() error {
	store, ok := server.LoadBlobStore()
	if !ok {
		return errors.New("st ledger v2: the ledger object store is unavailable")
	}
	SetStLedgerV2ObjectStore(stLedgerV2ReadOnlyStore{BlobStore: store})
	return nil
}
