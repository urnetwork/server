package controller

// st_ledger_v2_build.go — the operator server's ledger builder
// (VERSION2-FINAL.md §6, §8.2) on the ledger package. A covered epoch already
// recorded reuses its published chunks or null declaration (§6.4 fixed
// inputs); any other covered epoch's provider rows come from v1's inputs
// (st_ledger_v2_rows.go). The previous finalized root's accounts are read
// back from its published objects. ledger.Build then runs the allocation walk
// over the funding vault2 snapshotted, and builds the accounts, the sum tree
// and the objects.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"

	"github.com/holiman/uint256"

	"github.com/urnetwork/glog/v2026"

	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/merkle"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// ErrStLedgerV2RebuildRefused refuses the operator's rebuild of an epoch
// whose provider rows cannot be built again.
var ErrStLedgerV2RebuildRefused = errors.New("st ledger v2: the epoch's provider rows cannot be rebuilt")

// ErrStLedgerV2RebuildWithdrawRefused refuses the operator's withdrawal of an
// epoch's rebuild request that is not pending.
var ErrStLedgerV2RebuildWithdrawRefused = errors.New("st ledger v2: the epoch's rebuild request cannot be withdrawn")

// stLedgerV2Builder is the server's LedgerBuilder.
type stLedgerV2Builder struct{}

// InstallStLedgerBuilder installs the server's ledger builder when settlement
// v2 is configured, and reports whether it did. The task worker, whose v2
// driver steps build ledgers, and the API router, whose ledger routes read
// them, install it when they are built at start. It also logs st.yml's payout
// holds, or their refusal, and exports their count.
func InstallStLedgerBuilder() bool {
	cfg := stConfig()
	if cfg == nil || !cfg.Enabled || !cfg.LedgerV2Enabled() {
		return false
	}
	SetStLedgerBuilder(stLedgerV2Builder{})
	stLedgerV2ObservePayoutHolds(cfg)
	return true
}

// Build builds the configured pool's root for input.Epoch. fundedThrough[k]
// is the previous root's total, which vault2 committed as fundedThrough[p],
// plus the funding of the covered epochs through k.
func (self stLedgerV2Builder) Build(ctx context.Context, input *StLedgerV2BuildInput) (*StLedgerV2Build, error) {
	cfg, _, err := stRequire()
	if err != nil {
		return nil, err
	}
	// Which covered epochs the extender pool amendment covers, read once for
	// the root. Unknown amendments build nothing.
	amendments, err := stLedgerV2ReadAmendments(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: the amendments in force for the root of epoch %d: %w", input.Epoch, err)
	}
	// the owner's payout holds, for the held amounts' log; a refused block
	// refuses each epoch built from v1's inputs (stLedgerV2EpochInput)
	holds, holdsErr := stLedgerV2PayoutHolds(cfg)
	in := ledger.BuildInput{NoID: input.NoId, Epoch: input.Epoch, FundedThrough: map[uint64]uint256.Int{}}
	var funded uint256.Int
	if previous := input.Previous; previous != nil {
		accounts, err := self.Accounts(ctx, previous.LedgerHash)
		if err != nil {
			return nil, err
		}
		in.Previous = &ledger.Previous{
			Root:     ledger.Root{Epoch: previous.Epoch, Root: previous.Root, Total: previous.Total, LeafCount: previous.LeafCount, LedgerHash: previous.LedgerHash},
			Accounts: accounts,
		}
		funded = previous.Total
	} else if 0 < len(input.Epochs) {
		// the pool's first root covers firstEpoch … e
		in.FirstEpoch = input.Epochs[0].Epoch
	}
	// each covered epoch's extender pool, nil without a component
	pools := make([]*stLedgerV2EpochPool, 0, len(input.Epochs))
	for _, covered := range input.Epochs {
		epoch, pool, err := stLedgerV2EpochInput(ctx, cfg, covered, amendments)
		if err != nil {
			return nil, err
		}
		in.Epochs = append(in.Epochs, epoch)
		pools = append(pools, pool)
		funded.Add(&funded, &covered.Funding)
		in.FundedThrough[covered.Epoch] = funded
	}
	// the recovery components the chain calls for, with their source epochs'
	// rows (st_ledger_v2_recovery.go)
	firstEpoch, p := input.FirstEpoch, uint64(0)
	if input.Previous != nil {
		p = input.Previous.Epoch
	} else if 0 < len(input.Epochs) {
		firstEpoch = input.Epochs[0].Epoch
		p = firstEpoch - 1
	}
	recoveries, err := stLedgerV2RecoveryInputs(ctx, cfg, amendments, input, firstEpoch, p)
	if err != nil {
		return nil, err
	}
	for i := range in.Epochs {
		in.Epochs[i].Recovery = recoveries[in.Epochs[i].Epoch]
	}
	built, err := ledger.Build(ctx, in)
	if errors.Is(err, ledger.ErrEpochNotAllocated) {
		return nil, fmt.Errorf("%w: epoch %d", ErrStLedgerV2NoRoot, input.Epoch)
	}
	if err != nil {
		return nil, err
	}

	build := &StLedgerV2Build{Header: built.Header, Accounts: built.Accounts}
	// every object but the header and the recorded epochs' published chunks
	published := map[ledger.Ref]bool{sha256.Sum256(built.Header): true}
	for i, epoch := range built.Epochs {
		var parts *model.StLedgerV2EpochExtenders
		if pools[i] != nil {
			parts = pools[i].parts
		}
		extenders, err := stLedgerV2EpochExtenders(&built.Epochs[i], parts)
		if err != nil {
			return nil, err
		}
		// an epoch first built here: its pool as the reader counted it
		if pool := pools[i]; pool != nil && pool.read != nil {
			split := &epoch.Extenders.ExtenderSplit
			stExtenderPoolMetrics("build", epoch.Epoch, pool.read, split, ledger.EligibleUsage(in.Epochs[i].Rows), amendments.platformEndpoints.InForce(server.NowUtc()))
			glog.Infof("[st]v2 epoch %d extender component: Z = %d bytes (%d intra-platform, %d intra-network), Z' = %d: %d by unit over N = %d in M = %d units, %d by relay bytes over R = %d from %d relaying\n",
				epoch.Epoch, pool.read.Bytes(), pool.read.IntraPlatform, pool.read.IntraNetwork, split.Weight, split.UnitWeight, split.Eligible, split.Units, split.RelayWeight, split.RelayBytes, split.Relaying)
		}
		providers := &StLedgerV2EpochProviders{Epoch: epoch.Epoch, Null: epoch.Null, Extenders: extenders}
		if !epoch.Null {
			providers.ProviderChunks = make([]string, len(epoch.Providers))
			for j, ref := range epoch.Providers {
				providers.ProviderChunks[j] = ref.String()
				published[ref] = published[ref] || input.Epochs[i].Rows != nil
			}
		}
		if extenders := epoch.Extenders; extenders != nil {
			for _, ref := range slices.Concat(extenders.Census, extenders.Relay, extenders.Chunks) {
				published[ref] = published[ref] || input.Epochs[i].Rows != nil
			}
		}
		build.Epochs = append(build.Epochs, providers)
		// a recovery component's source rows: recorded ones are published, and
		// rows first built here are recorded by the publish
		for j := range epoch.Recovery {
			component := &epoch.Recovery[j]
			if component.Null {
				continue
			}
			recorded := in.Epochs[i].Recovery[j].Chunks != nil
			for _, ref := range component.Providers {
				published[ref] = published[ref] || recorded
			}
			if !recorded && !slices.ContainsFunc(build.Recoveries, func(source *StLedgerV2EpochProviders) bool { return source.Epoch == component.Epoch }) {
				chunks := make([]string, len(component.Providers))
				for k, ref := range component.Providers {
					chunks[k] = ref.String()
				}
				build.Recoveries = append(build.Recoveries, &StLedgerV2EpochProviders{Epoch: component.Epoch, ProviderChunks: chunks})
			}
		}
		amounts := stLedgerV2EpochAmounts(input.NoId, &built.Epochs[i])
		if holdsErr == nil {
			stLedgerV2ReportHeldAmounts(holds, input.Epoch, epoch.Epoch, amounts)
		}
		build.Amounts = append(build.Amounts, amounts...)
	}
	refs := []ledger.Ref{}
	for ref := range built.Objects {
		if !published[ref] {
			refs = append(refs, ref)
		}
	}
	slices.SortFunc(refs, func(a ledger.Ref, b ledger.Ref) int {
		return bytes.Compare(a[:], b[:])
	})
	for _, ref := range refs {
		build.Chunks = append(build.Chunks, built.Objects[ref])
	}
	return build, nil
}

// A covered epoch's extender pool beside its ledger input: the parts the record
// keeps with the component (stLedgerV2EpochExtenders), recorded or new, and,
// for an epoch first built now, the epoch reader's pool.
type stLedgerV2EpochPool struct {
	parts *model.StLedgerV2EpochExtenders
	read  *model.StEpochExtenderPool
}

// stLedgerV2EpochInput is one covered epoch's ledger input: its recorded null
// declaration, or its recorded rows read back from their published chunks,
// or, when nothing is recorded, rows built from v1's inputs. For an epoch the
// extender pool amendment covers it also holds the epoch's extender pool: the
// recorded one, or Z from the new rows, the census captured at the epoch's end
// and the census clients' relay bytes, and returns the pool beside it; nil
// without a component.
func stLedgerV2EpochInput(ctx context.Context, cfg *StConfig, covered *StLedgerV2CoveredEpoch, amendments *stLedgerV2Amendments) (ledger.EpochInput, *stLedgerV2EpochPool, error) {
	defer stLedgerV2ShadowTime(ctx, "epoch %d input", covered.Epoch)()
	input := ledger.EpochInput{Epoch: covered.Epoch}
	amendment, err := amendments.extenders(ctx, covered.Epoch)
	if err != nil {
		return input, nil, err
	}
	if covered.Rows == nil {
		rows, pool, relay, err := stLedgerV2NewAmendedEpochRows(ctx, covered.Epoch, amendment, amendments.pool)
		if err != nil {
			return input, nil, err
		}
		input.Rows = rows
		if pool == nil {
			return input, nil, nil
		}
		// the captured census, or in a shadow close one taken now
		census, err := stLedgerV2EpochCensus(ctx, cfg, covered.Epoch)
		if err != nil {
			return input, nil, err
		}
		// a held network's census rows pay the hold's coldkey, as its rows do
		if census, err = stLedgerV2HoldCensus(ctx, cfg, covered.Epoch, census); err != nil {
			return input, nil, err
		}
		input.Extenders = &ledger.ExtenderInput{Bytes: pool.Bytes(), Census: census, Relay: stLedgerV2RelayRows(relay, census)}
		return input, &stLedgerV2EpochPool{parts: stLedgerV2ExtenderParts(pool), read: pool}, nil
	}
	if input.Extenders, err = stLedgerV2RecordedExtenders(ctx, covered, amendment); err != nil {
		return input, nil, err
	}
	var parts *stLedgerV2EpochPool
	if recorded := covered.Rows.Extenders; recorded != nil && input.Extenders != nil {
		copied := *recorded
		parts = &stLedgerV2EpochPool{parts: &copied}
	}
	if covered.Rows.Null() {
		input.Null = true
		return input, nil, nil
	}
	chunks := make([][]byte, len(covered.Rows.ProviderChunks))
	input.Chunks = make([]ledger.Ref, len(chunks))
	for i, ref := range covered.Rows.ProviderChunks {
		chunk, err := GetStLedgerV2Object(ctx, ref)
		if err != nil {
			return input, nil, fmt.Errorf("st ledger v2: epoch %d: %w", covered.Epoch, err)
		}
		// the object store returns only bytes that hash to the reference
		chunks[i], input.Chunks[i] = chunk, ledger.RefOf(chunk)
	}
	rows, err := ledger.DecodeProviderChunks(chunks)
	if err != nil {
		return input, nil, fmt.Errorf("st ledger v2: epoch %d: %w", covered.Epoch, err)
	}
	input.Rows = rows
	return input, parts, nil
}

// Accounts reads a published ledger's account rows in position order: its
// header, then the account chunks the header lists.
func (stLedgerV2Builder) Accounts(ctx context.Context, ledgerHash [32]byte) ([]merkle.LedgerAccount, error) {
	data, err := GetStLedgerV2Object(ctx, ledger.Ref(ledgerHash).String())
	if err != nil {
		return nil, err
	}
	header, err := ledger.DecodeHeader(data)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: ledger 0x%x: %w", ledgerHash, err)
	}
	chunks := make([][]byte, len(header.Accounts))
	for i, ref := range header.Accounts {
		if chunks[i], err = GetStLedgerV2Object(ctx, ref.String()); err != nil {
			return nil, err
		}
	}
	accounts, err := ledger.DecodeAccountChunks(chunks)
	if err != nil {
		return nil, fmt.Errorf("st ledger v2: ledger 0x%x: %w", ledgerHash, err)
	}
	return accounts, nil
}

// StLedgerV2RebuildEpoch is the operator's explicit command naming an epoch
// whose recorded provider rows, or null declaration, are to be built again
// from v1's inputs (§6.4 fixed inputs). It records the request with who made
// it; the next root built while no pending root that can still finalize lists
// the epoch's recorded rows builds them again (stLedgerV2CommitEpoch). It is
// refused for an epoch the latest finalized root covers, whose rows are final,
// for an epoch without a record, which the next root builds anyway, and under
// a v2 pair other than the recorded activation's (SV-9).
func StLedgerV2RebuildEpoch(ctx context.Context, epoch uint64, requestedBy string) error {
	cfg, client, err := stLedgerV2Require()
	if err != nil {
		return err
	}
	if err := stLedgerV2ActivationAdmission(ctx, cfg); err != nil {
		return err
	}
	state, err := client.LedgerV2State(ctx, cfg.NoId)
	if err != nil {
		return err
	}
	if state.Latest != nil && epoch <= state.Latest.Epoch {
		return fmt.Errorf("%w: epoch %d is covered by finalized root %d", ErrStLedgerV2RebuildRefused, epoch, state.Latest.Index)
	}
	requested, err := model.RequestStLedgerV2EpochRebuild(ctx, cfg.DeploymentKey(), cfg.NoId, epoch, requestedBy)
	if err != nil {
		return err
	}
	if !requested {
		return fmt.Errorf("%w: epoch %d has no recorded provider rows", ErrStLedgerV2RebuildRefused, epoch)
	}
	glog.Infof("[st]v2 epoch %d provider rows to be rebuilt as requested by %s\n", epoch, requestedBy)
	return nil
}

// StLedgerV2WithdrawRebuild is the operator's explicit command withdrawing an
// epoch's pending rebuild request (StLedgerV2RebuildEpoch), so the driver
// treats the epoch as if the request had never been made (§6.4 fixed inputs,
// §8.6). Like the request, it names who makes it and is logged; any operator
// may withdraw any request. It returns who made the request. It is refused for
// an epoch without a record in this deployment's pool, for one without a
// pending request, as when its rows were already rebuilt for the request,
// when its rows are rebuilt, or its request changes, between reading the
// request and withdrawing it, and under a v2 pair other than the recorded
// activation's (SV-9).
func StLedgerV2WithdrawRebuild(ctx context.Context, epoch uint64, withdrawnBy string) (string, error) {
	cfg := stConfig()
	if !cfg.LedgerV2Enabled() {
		return "", errStLedgerV2NotConfigured
	}
	if withdrawnBy == "" {
		return "", errors.New("st ledger v2: a rebuild withdrawal must name who makes it")
	}
	if err := stLedgerV2ActivationAdmission(ctx, cfg); err != nil {
		return "", err
	}
	key := cfg.DeploymentKey()
	record := model.GetStLedgerV2EpochRows(ctx, key, cfg.NoId, epoch, epoch)[epoch]
	switch {
	case record == nil:
		return "", fmt.Errorf("%w: epoch %d has no recorded provider rows in pool %d of deployment %s", ErrStLedgerV2RebuildWithdrawRefused, epoch, cfg.NoId, key)
	case record.RebuildRequestedBy == "":
		return "", fmt.Errorf("%w: epoch %d has no pending rebuild request", ErrStLedgerV2RebuildWithdrawRefused, epoch)
	}
	if !model.WithdrawStLedgerV2EpochRebuild(ctx, key, cfg.NoId, record) {
		return "", fmt.Errorf("%w: epoch %d's rows were rebuilt, or its request changed, while it was being withdrawn", ErrStLedgerV2RebuildWithdrawRefused, epoch)
	}
	glog.Infof("[st]v2 epoch %d rebuild request by %s withdrawn by %s\n", epoch, record.RebuildRequestedBy, withdrawnBy)
	return record.RebuildRequestedBy, nil
}
