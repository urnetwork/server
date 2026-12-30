// sn_earnings_controller implements the points-first earnings surface:
//
//   - `GET /sn/wallet` — the caller's attached coldkeys (network + per client)
//   - `POST /sn/wallet/validate` — address checks before a wallet is attached
//   - `GET /account/epochs` — points and pool share per finalized epoch
//   - `GET /sn/head` — the server-side head-tier (Top 200) estimate
//   - `POST /sn/head/binding` — store a device's fleet-binding consent and
//     hand back the calldata the operator submits from their own key
//
// Claiming SN25α is deliberately absent: the SDK talks to the settlement
// vault directly (published artifact + on-chain proof). Nothing here signs,
// relays or enqueues a chain transaction.
package controller

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/urfoundation/sn/v2026/miner/onchain"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// 1 point = 1_000_000 nano points (model.PointsToNanoPoints)
const snNanoPointsPerPoint = 1_000_000

// -----------------------------------------------------------------------------
// Wallet: read + validate
// -----------------------------------------------------------------------------

// The consent kinds a wallet entry can come from. An entry without a scope
// is an account projection of a wallet login proof or the network side copy,
// which release settlement never pays.
const (
	SnWalletConsentScopeProvider = protocol.EarningWalletModeProvider
	SnWalletConsentScopeNetwork  = protocol.EarningWalletModeNetwork
	SnWalletConsentScopeHotkey   = protocol.EarningWalletModeHotkey
)

// SnWallet is one attached coldkey. ClientId is nil for the network-level
// wallet and set for a provider client's wallet.
type SnWallet struct {
	ColdkeySs58 string     `json:"coldkey_ss58"`
	ClientId    *server.Id `json:"client_id,omitempty"`
	SetAtMillis int64      `json:"set_at_millis"`
	// SnWalletConsentScope*, or absent when the entry is not a consent
	ConsentScope string `json:"consent_scope,omitempty"`
	// for a consent: its first and last earning epochs
	FromEpoch    uint64 `json:"from_epoch,omitempty"`
	ThroughEpoch uint64 `json:"through_epoch,omitempty"`
	// hotkey scope only: the delegated hotkey, the global consent head the
	// delegation pins and the delegation chain head, hashes as 0x hex
	HotkeySs58        string `json:"hotkey_ss58,omitempty"`
	ConsentHeadHash   string `json:"consent_head_hash,omitempty"`
	ConsentGeneration uint64 `json:"consent_generation,omitempty"`
	MappingHash       string `json:"mapping_hash,omitempty"`
	MappingGeneration uint64 `json:"mapping_generation,omitempty"`
}

type SnGetWalletError struct {
	Message string `json:"message"`
}

// SnGetWalletResult lists every wallet attached inside the network. `Wallet`
// is the effective one for the session, in settlement's precedence: a client
// session's own provider consent, else the network consent, else the hotkey
// delegation, else the client's own wallet without a consent, else the network
// side copy. A network session: the network consent, else the hotkey
// delegation, else the side copy. Nil when none.
type SnGetWalletResult struct {
	Wallet  *SnWallet         `json:"wallet,omitempty"`
	Wallets []SnWallet        `json:"wallets"`
	Error   *SnGetWalletError `json:"error,omitempty"`
}

func SnGetWallet(clientSession *session.ClientSession) (getResult *SnGetWalletResult, resultErr error) {
	defer func() { resultErr = snWalletMappingAnswer(resultErr) }()
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	result := &SnGetWalletResult{Wallets: []SnWallet{}}
	// the effective candidates in precedence order
	var ownConsent, networkConsent, hotkeyDelegation, ownProjection, sideCopy *SnWallet
	// the network consent and then the hotkey delegation are listed before the
	// side copy, so a client that takes the first network-level entry follows
	// settlement's order
	if domain, ok := stClientKeyHistoryDomain(); ok {
		consent, err := model.GetNetworkWalletMappingConsent(ctx, domain, networkId)
		if err != nil {
			return nil, err
		}
		if consent != nil {
			wallet := SnWallet{
				ColdkeySs58:  consent.ColdkeySs58,
				SetAtMillis:  consent.AcceptedAt.UnixMilli(),
				ConsentScope: SnWalletConsentScopeNetwork,
				FromEpoch:    consent.FromEpoch,
				ThroughEpoch: consent.ThroughEpoch,
			}
			result.Wallets = append(result.Wallets, wallet)
			networkConsent = &wallet
		}
		hotkeyDelegation, err = snHotkeyWallet(ctx, domain, networkId)
		if err != nil {
			return nil, err
		}
		if hotkeyDelegation != nil {
			result.Wallets = append(result.Wallets, *hotkeyDelegation)
		}
	}
	if wallet := model.GetStWallet(ctx, networkId); wallet != nil {
		networkWallet := snNetworkStWallet(wallet)
		result.Wallets = append(result.Wallets, networkWallet)
		sideCopy = &networkWallet
	}
	for _, providerWallet := range model.GetStProviderWalletsForNetwork(ctx, networkId) {
		wallet := snProviderStWallet(providerWallet)
		result.Wallets = append(result.Wallets, wallet)
		if clientSession.ByJwt.ClientId != nil && *clientSession.ByJwt.ClientId == providerWallet.ClientId {
			if wallet.ConsentScope == SnWalletConsentScopeProvider {
				ownConsent = &wallet
			} else {
				ownProjection = &wallet
			}
		}
	}
	for _, effective := range []*SnWallet{ownConsent, networkConsent, hotkeyDelegation, ownProjection, sideCopy} {
		if effective != nil {
			wallet := *effective
			result.Wallet = &wallet
			break
		}
	}
	return result, nil
}

// The entry of a network's side copy.
func snNetworkStWallet(wallet *model.StWallet) SnWallet {
	return SnWallet{
		ColdkeySs58: snStWalletColdkeySs58(wallet.ColdkeySs58, wallet.ColdkeyPubkey),
		SetAtMillis: wallet.SetTime.UnixMilli(),
	}
}

// The entry of a provider's newest wallet, a consent when its original message
// is the provider's own.
func snProviderStWallet(providerWallet *model.StProviderWallet) SnWallet {
	clientId := providerWallet.ClientId
	wallet := SnWallet{
		ColdkeySs58: snStWalletColdkeySs58(providerWallet.ColdkeySs58, providerWallet.ColdkeyPubkey),
		ClientId:    &clientId,
		SetAtMillis: providerWallet.SetTime.UnixMilli(),
	}
	if providerWallet.OriginalMessage != nil {
		if statement, err := protocol.DecodeWalletMappingStatement(*providerWallet.OriginalMessage); err == nil && statement.ClientId == [16]byte(clientId) {
			wallet.ConsentScope = SnWalletConsentScopeProvider
			wallet.FromEpoch, wallet.ThroughEpoch = statement.FromEpoch, statement.ThroughEpoch
		}
	}
	return wallet
}

// The address of a stored wallet: its key's one valid spelling, not the stored
// text. Both were written from one decode, and settlement pays the key. But
// sn/ss58 once took several spellings of a key, and an unsigned set
// (wallet_allow_unsigned) could store any of them: the apps show the text and
// Claim now reads it back, and the decoder now refuses it. The stored text
// stays for the zero key, which is no wallet's.
func snStWalletColdkeySs58(stored string, coldkey [32]byte) string {
	if coldkey == ([32]byte{}) {
		return stored
	}
	address, err := ss58.Encode(coldkey, ss58.BittensorPrefix)
	if err != nil {
		return stored
	}
	return address
}

// snBannedColdkeys is the operator's wallet ban list keyed by the decoded
// 32-byte public key. It is empty; populate it here (or load it into this map
// from config) to block addresses at validation and attachment time.
var snBannedColdkeys = map[[32]byte]bool{}

// SnWalletBanned reports whether a coldkey is on the operator ban list.
func SnWalletBanned(pubkey [32]byte) bool {
	return snBannedColdkeys[pubkey]
}

type SnValidateWalletArgs struct {
	Address string `json:"address"`
}

type SnValidateWalletResult struct {
	ValidSyntax   bool   `json:"valid_syntax"`
	ExistsOnChain bool   `json:"exists_on_chain"`
	Banned        bool   `json:"banned"`
	Message       string `json:"message,omitempty"`
}

// SnValidateWallet checks an address a user is about to attach: ss58 syntax
// with the Bittensor prefix, the operator ban list, and whether the account
// exists on the subtensor chain. The chain check fails open (`true` plus a
// message) so an outage never blocks a user. Unauthenticated.
func SnValidateWallet(
	args *SnValidateWalletArgs,
	clientSession *session.ClientSession,
) (*SnValidateWalletResult, error) {
	address := strings.TrimSpace(args.Address)
	pubkey, err := ss58.DecodeWithPrefix(address, ss58.BittensorPrefix)
	if err != nil {
		return &SnValidateWalletResult{
			ValidSyntax: false,
			Message:     "Not a Bittensor ss58 address.",
		}, nil
	}
	if SnWalletBanned(pubkey) {
		return &SnValidateWalletResult{
			ValidSyntax:   true,
			ExistsOnChain: true,
			Banned:        true,
			Message:       "This wallet address cannot be used.",
		}, nil
	}
	if !snWalletValidateAllow(clientSession) {
		return &SnValidateWalletResult{
			ValidSyntax:   true,
			ExistsOnChain: true,
			Message:       "Chain check skipped: too many checks from this address. Try again in a minute.",
		}, nil
	}
	exists, err := SnWalletExistsOnChain(clientSession.Ctx, pubkey)
	if err != nil {
		return &SnValidateWalletResult{
			ValidSyntax:   true,
			ExistsOnChain: true,
			Message:       "Could not reach the Bittensor chain to confirm this address; continuing without the check.",
		}, nil
	}
	result := &SnValidateWalletResult{ValidSyntax: true, ExistsOnChain: exists}
	if !exists {
		result.Message = "This address has no activity on the Bittensor chain yet."
	}
	return result, nil
}

// snUnsignedWalletSetAllowed is the CLI compatibility gate for an unsigned
// `POST /sn/wallet`: only when the selected st.yml profile enables its
// wallet_allow_unsigned policy.
func snUnsignedWalletSetAllowed() bool {
	cfg := stConfig()
	return cfg != nil && cfg.WalletAllowUnsigned
}

// snNetworkHasWallet reports whether any coldkey is attached inside the
// network (network-level or any provider client).
func snNetworkHasWallet(ctx context.Context, networkId server.Id) bool {
	if model.GetStWallet(ctx, networkId) != nil {
		return true
	}
	return 0 < len(model.GetStProviderWalletsForNetwork(ctx, networkId))
}

// -----------------------------------------------------------------------------
// Chain state helpers shared by the epoch and head reads
// -----------------------------------------------------------------------------

const snChainStateTtl = 60 * time.Second
const snChainCallTimeout = 8 * time.Second

var snChainStateCache = struct {
	lock   sync.Mutex
	state  *StEpochState
	expiry time.Time
}{}

// snChainState returns the st config, client and a recent epoch state. Any of
// them is nil when the subsystem is not configured or the chain is
// unreachable; callers degrade to estimates instead of failing.
func snChainState(ctx context.Context) (*StConfig, StClient, *StEpochState) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, nil, nil
	}
	now := server.NowUtc()
	snChainStateCache.lock.Lock()
	if snChainStateCache.state != nil && now.Before(snChainStateCache.expiry) {
		state := snChainStateCache.state
		snChainStateCache.lock.Unlock()
		return cfg, client, state
	}
	snChainStateCache.lock.Unlock()
	callCtx, cancel := context.WithTimeout(ctx, snChainCallTimeout)
	defer cancel()
	state, err := client.Epoch(callCtx)
	if err != nil {
		return cfg, client, nil
	}
	snChainStateCache.lock.Lock()
	snChainStateCache.state = state
	snChainStateCache.expiry = now.Add(snChainStateTtl)
	snChainStateCache.lock.Unlock()
	return cfg, client, state
}

// snEpochSummaryWithChainSettings overlays the release chain settings that
// direct claims need onto the epoch summary: settlement vault, no_id
// (decimal), netuid and the selected profile's public rpc url. It also states
// the genesis hash, which with chain_id and netuid names the subnet a miner's
// hotkey wallet consent is signed for, so a miner learns the subnet without
// requesting a challenge. Unset values stay empty so the SDK/web defaults win.
func snEpochSummaryWithChainSettings(cfg *StConfig, summary *model.StEpochSummary) *model.StEpochSummary {
	if cfg == nil || summary == nil {
		return summary
	}
	// the epoch-row fallback carries no chain identity of its own; the cached
	// summary already states the same configured values
	if summary.ChainId == 0 {
		summary.ChainId = cfg.ChainId
	}
	if summary.ContractAddress == "" && cfg.ContractAddress != (common.Address{}) {
		summary.ContractAddress = cfg.ContractAddress.Hex()
	}
	if cfg.GenesisHash != ([32]byte{}) {
		summary.GenesisHash = "0x" + hex.EncodeToString(cfg.GenesisHash[:])
	}
	if cfg.SettlementVault != (common.Address{}) {
		summary.SettlementVaultAddress = cfg.SettlementVault.Hex()
	}
	summary.NoId = strconv.FormatUint(cfg.NoId, 10)
	summary.Netuid = cfg.Netuid
	summary.RpcUrl = cfg.PublicRpcUrl
	return summary
}

// snCurrentEpoch is the contract epoch as mirrored by the sync task, else the
// newest mirrored epoch row, else 0.
func snCurrentEpoch(ctx context.Context) uint64 {
	cfg := stConfig()
	if cfg == nil || cfg.DeploymentKey() == "" {
		return 0
	}
	deploymentKey := cfg.DeploymentKey()
	if summary := model.GetStEpochSummaryCache(ctx, deploymentKey); summary != nil {
		return summary.Epoch
	}
	if latest := model.GetLatestStEpoch(ctx, deploymentKey); latest != nil {
		return latest.Epoch
	}
	return 0
}

type snEpochWindowCacheKey struct {
	deploymentKey model.StDeploymentKey
	epoch         uint64
}

var snEpochWindowCache = struct {
	lock    sync.Mutex
	windows map[snEpochWindowCacheKey][2]time.Time
}{windows: map[snEpochWindowCacheKey][2]time.Time{}}

// snEpochWindow resolves an epoch's wall-clock [start, end) window: from block
// times when the chain is reachable (cached — a closed epoch's window never
// changes), else estimated from the mirrored row's finalized time and the
// block period.
func snEpochWindow(ctx context.Context, row *model.StEpoch) (time.Time, time.Time) {
	cfg := stConfig()
	deploymentKey := model.StDeploymentKey("")
	if cfg != nil {
		deploymentKey = cfg.DeploymentKey()
	}
	cacheKey := snEpochWindowCacheKey{deploymentKey: deploymentKey, epoch: row.Epoch}
	snEpochWindowCache.lock.Lock()
	window, ok := snEpochWindowCache.windows[cacheKey]
	snEpochWindowCache.lock.Unlock()
	if ok {
		return window[0], window[1]
	}
	chainCfg, client, state := snChainState(ctx)
	if chainCfg != nil {
		cfg = chainCfg
	}
	if deploymentKey != "" && client != nil && state != nil {
		callCtx, cancel := context.WithTimeout(ctx, snChainCallTimeout)
		start, end, _, _, err := stEpochWindow(callCtx, deploymentKey, client, state, row.Epoch, cfg.BlockSeconds)
		cancel()
		if err == nil {
			snEpochWindowCache.lock.Lock()
			snEpochWindowCache.windows[cacheKey] = [2]time.Time{start, end}
			snEpochWindowCache.lock.Unlock()
			return start, end
		}
	}
	return snEstimateEpochWindow(ctx, cfg, row)
}

// snEstimateEpochWindow anchors block times on the row's finalized time (the
// finalize tx lands at or just after finalize_block) and the configured block
// period. The close block is start + tEpoch when the epoch clock is mirrored,
// else the commit deadline (an upper bound).
func snEstimateEpochWindow(ctx context.Context, cfg *StConfig, row *model.StEpoch) (time.Time, time.Time) {
	blockSeconds := int64(stDefaultBlockSeconds)
	if cfg != nil && 0 < cfg.BlockSeconds {
		blockSeconds = cfg.BlockSeconds
	}
	anchorTime := server.NowUtc()
	if row.FinalizedTime != nil {
		anchorTime = *row.FinalizedTime
	}
	anchorBlock := row.FinalizeBlock
	closeBlock := row.CommitDeadlineBlock
	if cfg != nil && cfg.DeploymentKey() != "" {
		if summary := model.GetStEpochSummaryCache(ctx, cfg.DeploymentKey()); summary != nil && 0 < summary.TEpochBlocks {
			closeBlock = row.StartBlock + summary.TEpochBlocks
		}
	}
	blockTime := func(block uint64) time.Time {
		if block <= anchorBlock {
			return anchorTime.Add(-time.Duration(anchorBlock-block) * time.Duration(blockSeconds) * time.Second)
		}
		return anchorTime.Add(time.Duration(block-anchorBlock) * time.Duration(blockSeconds) * time.Second)
	}
	return blockTime(row.StartBlock), blockTime(closeBlock)
}

// -----------------------------------------------------------------------------
// Account epochs
// -----------------------------------------------------------------------------

const accountEpochsDefaultLimit = 26
const accountEpochsMaxLimit = 104

// AccountEpochsArgs comes from the `limit` query parameter; 0 means default.
type AccountEpochsArgs struct {
	Limit int
}

// AccountEpoch is one finalized epoch as the app shows it: the points the
// network earned inside the epoch window and its share of the operator pool
// in basis points (0 when no coldkey was attached, i.e. points only). A
// settlement v2 epoch also carries its amount in rao from the ledger, and its
// share is that amount's share of the epoch's amounts.
//
// The points count each weekly operator block's award in the epoch that
// contains the block's end, and the bytes served count the same blocks: the
// bytes each block's award shared its payout points by, or the bytes so far
// of a block whose award has not committed, and none of a block that expired
// without its points (model.GetAccountServedBytes).
type AccountEpoch struct {
	Epoch           uint64          `json:"epoch"`
	StartMillis     int64           `json:"start_millis"`
	EndMillis       int64           `json:"end_millis"`
	Points          float64         `json:"points"`
	ShareBps        int             `json:"share_bps"`
	AmountRao       string          `json:"amount_rao,omitempty"`
	ServedByteCount model.ByteCount `json:"served_byte_count"`
}

// AccountCurrentEpoch is the open epoch, not yet finalized: the bytes served
// so far that count toward it, by the rule of the finalized epochs, so when
// the epoch finalizes its served_byte_count continues this figure. Those are
// the bytes of the operator blocks that end in its window; traffic in a block
// that ends after the window counts toward the next epoch, and shows in
// AccountCurrentBlock until then.
type AccountCurrentEpoch struct {
	Epoch       uint64 `json:"epoch"`
	StartMillis int64  `json:"start_millis"`
	// projected at the block period: the epoch is still open
	EndMillis       int64           `json:"end_millis"`
	ServedByteCount model.ByteCount `json:"served_byte_count"`
	// the traffic is counted through this time
	AsOfMillis int64 `json:"as_of_millis"`
}

// AccountCurrentBlock is the open weekly operator block, Sunday 00:00 UTC to
// the next Sunday 00:00 UTC: the bytes served in it so far, a running figure
// that follows live traffic at the rollup's settle time and cadence. The
// block counts in the epoch whose window holds its end (Epoch): when that is
// the open epoch, these bytes are part of AccountCurrentEpoch's figure; else
// they count toward a later epoch, once it opens.
type AccountCurrentBlock struct {
	BlockNumber     int64           `json:"block_number"`
	StartMillis     int64           `json:"start_millis"`
	EndMillis       int64           `json:"end_millis"`
	ServedByteCount model.ByteCount `json:"served_byte_count"`
	// the traffic is counted through this time
	AsOfMillis int64 `json:"as_of_millis"`
	// the epoch the block counts in, projected from the open epoch's window
	Epoch uint64 `json:"epoch"`
}

type AccountEpochsError struct {
	Message string `json:"message"`
}

type AccountEpochsResult struct {
	Epochs []AccountEpoch `json:"epochs"`
	// absent while the open epoch's window is unknown
	CurrentEpoch *AccountCurrentEpoch `json:"current_epoch,omitempty"`
	// absent while the open epoch's window is unknown, which places the block
	CurrentBlock *AccountCurrentBlock `json:"current_block,omitempty"`
	Error        *AccountEpochsError  `json:"error,omitempty"`
}

// snEpochOfBlockEnd is the epoch whose window holds a block's end: the open
// epoch, or one after it, each the open epoch's length. ok is false for an
// end before the open epoch's start, which no open block has.
func snEpochOfBlockEnd(openWindow model.PointsEpochWindow, blockEnd time.Time) (epoch uint64, ok bool) {
	length := openWindow.End.Sub(openWindow.Start)
	if length <= 0 || blockEnd.Before(openWindow.Start) {
		return 0, false
	}
	return openWindow.Epoch + uint64(blockEnd.Sub(openWindow.Start)/length), true
}

// snOpenEpochWindow is the epoch the contract is in when it is newer than the
// newest finalized epoch, and its window. Epochs are consecutive blocks of the
// chain, so it starts where the newest finalized epoch ends, after any
// epochs between them that closed and are not finalized yet, each the
// contract's epoch length (tEpoch at the configured block period, else the
// newest epoch's own length). The epoch number and length come from the
// mirrored epoch summary, else the newest epoch row; nothing here calls the
// chain. ok is false when there is no newer epoch or no length.
func snOpenEpochWindow(ctx context.Context, cfg *StConfig, newest *model.StEpoch, newestStart time.Time, newestEnd time.Time) (epoch uint64, start time.Time, end time.Time, ok bool) {
	deploymentKey := cfg.DeploymentKey()
	length := newestEnd.Sub(newestStart)
	if summary := model.GetStEpochSummaryCache(ctx, deploymentKey); summary != nil {
		epoch = summary.Epoch
		if 0 < summary.TEpochBlocks {
			blockSeconds := int64(stDefaultBlockSeconds)
			if 0 < cfg.BlockSeconds {
				blockSeconds = cfg.BlockSeconds
			}
			length = time.Duration(summary.TEpochBlocks) * time.Duration(blockSeconds) * time.Second
		}
	} else if latest := model.GetLatestStEpoch(ctx, deploymentKey); latest != nil {
		epoch = latest.Epoch
	}
	if epoch <= newest.Epoch || length <= 0 {
		return 0, time.Time{}, time.Time{}, false
	}
	start = newestEnd.Add(time.Duration(epoch-newest.Epoch-1) * length)
	return epoch, start, start.Add(length), true
}

// AccountEpochs lists the caller network's finalized epochs, newest first,
// and the running bytes served of the open epoch and of the open block.
func AccountEpochs(
	args *AccountEpochsArgs,
	clientSession *session.ClientSession,
) (*AccountEpochsResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	cfg := stConfig()
	if cfg == nil || cfg.DeploymentKey() == "" {
		return &AccountEpochsResult{Epochs: []AccountEpoch{}}, nil
	}
	deploymentKey := cfg.DeploymentKey()
	limit := args.Limit
	if limit <= 0 {
		limit = accountEpochsDefaultLimit
	}
	if accountEpochsMaxLimit < limit {
		limit = accountEpochsMaxLimit
	}
	rows, ledgerV2 := stLedgerV2AccountEpochs(ctx, cfg, networkId, model.GetFinalizedStEpochs(ctx, deploymentKey, limit), limit)
	epochs := make([]uint64, len(rows))
	for i, row := range rows {
		epochs[i] = row.Epoch
	}
	shares := model.GetStPayoutShareBpsForNetwork(ctx, deploymentKey, networkId, cfg.NoId, epochs)

	// the listed epochs' windows, then the open epoch's
	windows := make([]model.PointsEpochWindow, 0, len(rows)+1)
	for _, row := range rows {
		start, end := snEpochWindow(ctx, row)
		windows = append(windows, model.PointsEpochWindow{Epoch: row.Epoch, Start: start, End: end})
	}
	open := false
	var openWindow model.PointsEpochWindow
	if 0 < len(rows) {
		openWindow.Epoch, openWindow.Start, openWindow.End, open = snOpenEpochWindow(ctx, cfg, rows[0], windows[0].Start, windows[0].End)
	}
	now := server.NowUtc()
	// the open block, which only the open epoch's window places
	currentBlock := int64(model.SubnetBlockNumber(now))
	currentBlockStart := model.SubnetBlockStart(now)
	currentBlockEnd := currentBlockStart.Add(model.SubnetBlockDuration)
	blocks := []int64{}
	if open {
		windows = append(windows, openWindow)
		blocks = append(blocks, currentBlock)
	}
	servedBytes, blockBytes := model.GetAccountServedBytes(ctx, networkId, windows, blocks, now)

	result := &AccountEpochsResult{Epochs: []AccountEpoch{}}
	for i, row := range rows {
		window := windows[i]
		nanoPoints := model.GetAccountNanoPointsInWindow(ctx, networkId, window.Start, window.End)
		accountEpoch := AccountEpoch{
			Epoch:           row.Epoch,
			StartMillis:     window.Start.UnixMilli(),
			EndMillis:       window.End.UnixMilli(),
			Points:          float64(nanoPoints) / snNanoPointsPerPoint,
			ShareBps:        shares[row.Epoch],
			ServedByteCount: servedBytes[i].ByteCount,
		}
		if amount, ok := ledgerV2[row.Epoch]; ok {
			accountEpoch.ShareBps, accountEpoch.AmountRao = stLedgerV2ShareBps(&amount.Amount, &amount.Total), amount.Amount.Dec()
		}
		result.Epochs = append(result.Epochs, accountEpoch)
	}
	if open {
		served := servedBytes[len(rows)]
		// no block ends in the window yet: nothing counts toward it as of now
		asOf := now
		if served.AsOf != nil {
			asOf = *served.AsOf
		}
		result.CurrentEpoch = &AccountCurrentEpoch{
			Epoch:           openWindow.Epoch,
			StartMillis:     openWindow.Start.UnixMilli(),
			EndMillis:       openWindow.End.UnixMilli(),
			ServedByteCount: served.ByteCount,
			AsOfMillis:      asOf.UnixMilli(),
		}
		if countEpoch, ok := snEpochOfBlockEnd(openWindow, currentBlockEnd); ok {
			served := blockBytes[0]
			// the block has started, so this is always set
			asOf := currentBlockStart
			if served.AsOf != nil {
				asOf = *served.AsOf
			}
			result.CurrentBlock = &AccountCurrentBlock{
				BlockNumber:     currentBlock,
				StartMillis:     currentBlockStart.UnixMilli(),
				EndMillis:       currentBlockEnd.UnixMilli(),
				ServedByteCount: served.ByteCount,
				AsOfMillis:      asOf.UnixMilli(),
				Epoch:           countEpoch,
			}
		}
	}
	return result, nil
}

// -----------------------------------------------------------------------------
// Head tier (Top 200) estimate
// -----------------------------------------------------------------------------

// SnHeadCutoff is the head-tier size (WHITEPAPER §8.4: the top ~200 fleets).
const SnHeadCutoff = 200

const snHeadRankingTtl = 10 * time.Minute

type SnHeadError struct {
	Message string `json:"message"`
}

// SnHeadResult is the caller network's standing for a head mining spot.
// `Score` is the server's estimate of split-adjusted distinct routable
// egress-IP breadth from the live trail egress index; `Floor` is the score of
// the last network inside the cutoff (0 while fewer than `Cutoff` fleets
// score); `RankEstimate` is 1-based (0 when the network has no score).
// `Bound`/`Hotkey`/`Uid` reflect an active head binding; `Rank` is the bound
// network's estimated rank. `Source` is "server" until validators publish
// consensus scores on chain.
//
// A network qualifies for a spot only while the validator can measure it
// (owner decision 2026-11-17, matching the published claim guide): `InHead`
// is the rank alone (a score, inside the cutoff), and `Eligible` is `InHead`
// and `Measurable`. Until 2026-11-17 `Eligible` meant the rank alone. The
// apps that read it (2026-09 to 2026-10 builds) show their "You qualify"
// claim tile only while it is true and nothing otherwise, so the stricter
// meaning makes them follow the guide too. `NotMeasurableReason` says why a
// network is not measurable, as GET /sn/top/me does: "not_in_cohort",
// "shared_egress", "not_providing", or "" when it is measurable or the
// board has no snapshot to say. `ClaimPrompt` is the board's claim prompt
// (measurable, inside the cutoff, not claimed yet), the one the Earnings
// tile shows "Claim your spot" on.
//
// `BoundFromEpoch` is the first epoch of a binding on record that hasn't
// started, while none counts yet. The network has registered already, and a
// registration isn't refunded, so it is neither prompted nor eligible.
// `BoundFromTime` is when that epoch starts, as snBoundFromTime estimates it.
//
// `BindFromEpochs` is the first epochs POST /sn/head/binding takes for a new
// binding: the next epoch, and the one after each binding of the network.
type SnHeadResult struct {
	Eligible            bool         `json:"eligible"`
	Score               float64      `json:"score"`
	Floor               float64      `json:"floor"`
	RankEstimate        int          `json:"rank_estimate"`
	Cutoff              int          `json:"cutoff"`
	InHead              bool         `json:"in_head"`
	Measurable          bool         `json:"measurable"`
	NotMeasurableReason string       `json:"not_measurable_reason"`
	ClaimPrompt         bool         `json:"claim_prompt"`
	Bound               bool         `json:"bound"`
	BoundFromEpoch      uint64       `json:"bound_from_epoch,omitempty"`
	BoundFromTime       *time.Time   `json:"bound_from_time,omitempty"`
	BindFromEpochs      []uint64     `json:"bind_from_epochs,omitempty"`
	Hotkey              string       `json:"hotkey,omitempty"`
	Uid                 uint64       `json:"uid"`
	Rank                int          `json:"rank"`
	Epoch               uint64       `json:"epoch"`
	Netuid              uint64       `json:"netuid"`
	ChainId             uint64       `json:"chain_id"`
	Coordinator         string       `json:"coordinator,omitempty"`
	Source              string       `json:"source"`
	Error               *SnHeadError `json:"error,omitempty"`
}

// snHeadRanking is the fleet-wide score table. Scores split each live egress
// hash evenly between the networks currently backing it, so a prefix shared
// by k fleets is worth 1/k to each (split-adjusted breadth).
type snHeadRanking struct {
	scores   map[server.Id]float64
	sorted   []float64 // descending
	computed time.Time
}

func (self *snHeadRanking) rankOf(score float64) int {
	if score <= 0 {
		return 0
	}
	// number of networks strictly ahead
	ahead := sort.Search(len(self.sorted), func(i int) bool {
		return self.sorted[i] <= score
	})
	return ahead + 1
}

func (self *snHeadRanking) floor() float64 {
	if SnHeadCutoff <= len(self.sorted) {
		return self.sorted[SnHeadCutoff-1]
	}
	return 0
}

var snHeadRankingCache = struct {
	lock        sync.Mutex
	computeLock sync.Mutex
	ranking     *snHeadRanking
}{}

func snHeadRankingGet(ctx context.Context) *snHeadRanking {
	fresh := func() *snHeadRanking {
		snHeadRankingCache.lock.Lock()
		defer snHeadRankingCache.lock.Unlock()
		if snHeadRankingCache.ranking != nil && server.NowUtc().Sub(snHeadRankingCache.ranking.computed) < snHeadRankingTtl {
			return snHeadRankingCache.ranking
		}
		return nil
	}
	if ranking := fresh(); ranking != nil {
		return ranking
	}
	// one computation at a time; late arrivals reuse it
	snHeadRankingCache.computeLock.Lock()
	defer snHeadRankingCache.computeLock.Unlock()
	if ranking := fresh(); ranking != nil {
		return ranking
	}
	ranking := snComputeHeadRanking(ctx)
	snHeadRankingCache.lock.Lock()
	snHeadRankingCache.ranking = ranking
	snHeadRankingCache.lock.Unlock()
	return ranking
}

// snHeadRankingSafe is snHeadRankingGet with the index failures (redis, db)
// turned into a nil ranking, so a head read never becomes an error page.
func snHeadRankingSafe(ctx context.Context) (ranking *snHeadRanking) {
	defer func() {
		if r := recover(); r != nil {
			ranking = nil
		}
	}()
	return snHeadRankingGet(ctx)
}

func snComputeHeadRanking(ctx context.Context) *snHeadRanking {
	clientIds := model.GetVerifyEligibleClientIds(ctx)
	// every client's hash under one key: the egress index attribution reads
	var settings *model.VerifySettings
	if StEnabled() {
		settings = VerifySettings()
	}
	hashesByClient := model.GetVerifyLiveEgressHashes(ctx, clientIds, settings)
	networkByClient := model.GetNetworkIdsForClientIds(ctx, clientIds)
	return snScoreHeadRanking(hashesByClient, networkByClient)
}

// snScoreHeadRanking is the pure scoring step: each live egress hash is
// worth 1/(number of networks currently backing it) to every one of them.
func snScoreHeadRanking(hashesByClient map[server.Id][]string, networkByClient map[server.Id]server.Id) *snHeadRanking {
	claimants := map[string]map[server.Id]bool{}
	networkHashes := map[server.Id]map[string]bool{}
	for clientId, hashes := range hashesByClient {
		networkId, ok := networkByClient[clientId]
		if !ok || len(hashes) == 0 {
			continue
		}
		for _, egressHashHex := range hashes {
			if claimants[egressHashHex] == nil {
				claimants[egressHashHex] = map[server.Id]bool{}
			}
			claimants[egressHashHex][networkId] = true
			if networkHashes[networkId] == nil {
				networkHashes[networkId] = map[string]bool{}
			}
			networkHashes[networkId][egressHashHex] = true
		}
	}
	scores := map[server.Id]float64{}
	sorted := make([]float64, 0, len(networkHashes))
	for networkId, hashes := range networkHashes {
		score := 0.0
		for egressHashHex := range hashes {
			score += 1.0 / float64(len(claimants[egressHashHex]))
		}
		scores[networkId] = score
		sorted = append(sorted, score)
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(sorted)))
	return &snHeadRanking{
		scores:   scores,
		sorted:   sorted,
		computed: server.NowUtc(),
	}
}

type snHeadBound struct {
	bound  bool
	hotkey [32]byte
	uid    uint64
	// the first epoch of a binding on record that hasn't started, 0 without
	// one and while the network is bound
	fromEpoch uint64
}

// Whether the network claimed a spot, now or from a later epoch.
func (self snHeadBound) claimed() bool {
	return self.bound || self.fromEpoch != 0
}

// snBoundFromEpoch is the first epoch of a binding that hasn't started, as an
// answer names it. The contract counts epochs in an unsigned 64-bit number, the
// answer's integers are signed ones: past those it is 0, which leaves the field
// out.
func snBoundFromEpoch(fromEpoch uint64) uint64 {
	if math.MaxInt64 < fromEpoch {
		return 0
	}
	return fromEpoch
}

// snBoundFromTime is when the first epoch of a binding that hasn't started
// begins, from the anchor the board's task shares, so an answer never waits for
// the chain. Nil without such a binding, before the task first ran, and for an
// epoch too far away to name.
func snBoundFromTime(ctx context.Context, fromEpoch uint64) *time.Time {
	if fromEpoch == 0 {
		return nil
	}
	anchor := model.GetSnTopTempoAnchor(ctx)
	if anchor == nil {
		return nil
	}
	return anchor.EpochStartTime(fromEpoch)
}

// snHeadBoundState is the first claimed fleet, by UID as on the board, that a
// client of the network is a member of at the epoch, from the census of fleet
// bindings; without one, the first later epoch it is a member of one at. The
// read starts at the bindings, so the number of the network's clients doesn't
// matter. A fleet whose UID the metagraph census has not read yet counts, as
// on the claim card (snFleetAutoUidLost).
func snHeadBoundState(ctx context.Context, networkId server.Id, epoch uint64) snHeadBound {
	cfg := stConfig()
	if cfg == nil || cfg.DeploymentKey() == "" {
		return snHeadBound{}
	}
	deploymentKey := cfg.DeploymentKey()
	versions := model.GetSnFleetBindingVersionsForNetwork(ctx, deploymentKey, networkId)
	if len(versions) == 0 {
		return snHeadBound{}
	}
	holders := snFleetAutoHoldersFn(ctx, deploymentKey)
	fleetAt := func(epoch uint64) *model.SnClaimedFleet {
		for _, fleet := range model.SnClaimedFleetsAt(versions, epoch, holders, nil).Fleets {
			if fleet.UidHeld != model.SnUidHeldNo {
				return fleet
			}
		}
		return nil
	}
	if fleet := fleetAt(epoch); fleet != nil {
		return snHeadBound{bound: true, hotkey: fleet.Key.Hotkey, uid: uint64(fleet.Key.Uid)}
	}
	for _, start := range model.SnFleetBindingStarts(versions, epoch) {
		if fleetAt(start) != nil {
			return snHeadBound{fromEpoch: start}
		}
	}
	return snHeadBound{}
}

func snHotkeySs58(hotkey [32]byte) string {
	address, err := ss58.Encode(hotkey, ss58.BittensorPrefix)
	if err != nil {
		return ""
	}
	return address
}

// snHeadWithChainSettings states the deployment a fleet manifest must name:
// the netuid, EVM chain id and coordinator (lowercase 0x hex, as protocol
// fleet manifests require; omitted while unset). SnHeadBinding refuses any
// binding for another chain id or coordinator.
func snHeadWithChainSettings(result *SnHeadResult, cfg *StConfig) {
	if cfg == nil {
		return
	}
	result.Netuid = cfg.Netuid
	result.ChainId = cfg.ChainId
	if cfg.ContractAddress != (common.Address{}) {
		result.Coordinator = strings.ToLower(cfg.ContractAddress.Hex())
	}
}

// SnHead reports the caller network's Top 200 standing. It reads the SN Top
// board's newest snapshot (LEADERTOP.md §7, Q15), so this route, the Top 200
// page and the Protocol tab agree: the score is the network's projected
// score, the floor the projected 200th score, the rank its position in the
// board's total order, and measurability the board's. Before the board's
// first snapshot it falls back to the live estimate, which knows nothing of
// measurability, so it never qualifies a network.
func SnHead(clientSession *session.ClientSession) (*SnHeadResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	result := &SnHeadResult{
		Cutoff:         SnHeadCutoff,
		Epoch:          snCurrentEpoch(ctx),
		BindFromEpochs: snNetworkBindingStarts(ctx, networkId),
		Source:         "server",
	}
	snHeadWithChainSettings(result, stConfig())
	bound, fromSnapshot := snTopSafe(func() (snHeadBound, bool) {
		return snTopHeadFromSnapshot(ctx, networkId, result)
	})
	if !fromSnapshot {
		ranking := snHeadRankingSafe(ctx)
		if ranking == nil {
			result.Error = &SnHeadError{Message: "Head estimate unavailable right now."}
		} else {
			result.Score = ranking.scores[networkId]
			result.Floor = ranking.floor()
			result.RankEstimate = ranking.rankOf(result.Score)
			// measurability unknown: in the head, never eligible
			result.InHead = 0 < result.Score && result.RankEstimate <= SnHeadCutoff
		}
	}
	if !bound.bound {
		bound = snHeadBoundState(ctx, networkId, result.Epoch)
	}
	if bound.claimed() {
		// the board's snapshot can be older than the binding
		result.ClaimPrompt = false
	}
	if bound.bound {
		result.Bound = true
		result.Hotkey = snHotkeySs58(bound.hotkey)
		result.Uid = bound.uid
		result.Rank = result.RankEstimate
	} else if bound.claimed() {
		result.BoundFromEpoch = snBoundFromEpoch(bound.fromEpoch)
		result.BoundFromTime = snBoundFromTime(ctx, bound.fromEpoch)
		result.Eligible = false
	}
	return result, nil
}

// -----------------------------------------------------------------------------
// Fleet binding consent
// -----------------------------------------------------------------------------

// SnFleetBinding is the JSON form of protocol.FleetBinding (WHITEPAPER
// §11.4): 32-byte values as 0x-hex, the hotkey as ss58 or 0x-hex, the
// client id as its uuid.
type SnFleetBinding struct {
	ChainId        uint64    `json:"chain_id"`
	Netuid         uint16    `json:"netuid"`
	Coordinator    string    `json:"coordinator"`
	FleetId        string    `json:"fleet_id"`
	Hotkey         string    `json:"hotkey"`
	ClientId       server.Id `json:"client_id"`
	ClientKey      string    `json:"client_key"`
	Generation     uint64    `json:"generation"`
	ValidFromEpoch uint64    `json:"valid_from_epoch"`
	ValidToEpoch   uint64    `json:"valid_to_epoch"`
	CommitmentHash string    `json:"commitment_hash"`
}

type SnHeadBindingArgs struct {
	Binding SnFleetBinding `json:"binding"`
	// ClientSignature is the device's Ed25519 signature (hex) over the
	// binding digest, produced by the SDK with the client key.
	ClientSignature string `json:"client_signature"`
	// Signature is an accepted alias of ClientSignature.
	Signature string `json:"signature,omitempty"`
	// HotkeySignature is the head hotkey's sr25519 signature (hex) over the
	// same digest; optional, needed for the calldata.
	HotkeySignature string `json:"hotkey_signature,omitempty"`
	// Hotkey optionally overrides the binding's hotkey (ss58 or 0x-hex), for
	// callers that paste the device payload and pick the hotkey separately.
	Hotkey string `json:"hotkey,omitempty"`
}

type SnHeadBindingError struct {
	Message string `json:"message"`
}

// SnHeadBindingResult echoes the digest and which signatures verified. The
// calldata for `bindFleetMember` is present only when both signatures verify;
// the operator submits it from their own EVM key.
type SnHeadBindingResult struct {
	Digest               string `json:"digest"`
	ClientSignatureValid bool   `json:"client_signature_valid"`
	HotkeySignatureValid bool   `json:"hotkey_signature_valid"`
	// Ready mirrors "calldata is present": both signatures verified.
	Ready    bool   `json:"ready"`
	Calldata string `json:"calldata,omitempty"`
	// To/Data duplicate ContractAddress/Calldata as a ready-to-send tx.
	To              string              `json:"to"`
	Data            string              `json:"data,omitempty"`
	ContractAddress string              `json:"contract_address"`
	ChainId         uint64              `json:"chain_id"`
	Error           *SnHeadBindingError `json:"error,omitempty"`
}

func snParseHexBytes(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(strings.TrimPrefix(value, "0x"), "0X")
	if value == "" {
		return nil, fmt.Errorf("empty")
	}
	return hex.DecodeString(value)
}

func snParseHex32(value string) ([32]byte, error) {
	var out [32]byte
	b, err := snParseHexBytes(value)
	if err != nil {
		return out, err
	}
	if len(b) != 32 {
		return out, fmt.Errorf("expected 32 bytes, got %d", len(b))
	}
	copy(out[:], b)
	return out, nil
}

// snParseHotkey accepts an ss58 address (any prefix) or 0x-hex public key.
func snParseHotkey(value string) ([32]byte, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "0x") || strings.HasPrefix(value, "0X") {
		return snParseHex32(value)
	}
	pubkey, _, err := ss58.Decode(value)
	if err != nil {
		if hexKey, hexErr := snParseHex32(value); hexErr == nil {
			return hexKey, nil
		}
		return [32]byte{}, err
	}
	return pubkey, nil
}

// SnFleetBindingFromJson converts the wire form to the protocol struct.
func SnFleetBindingFromJson(b *SnFleetBinding) (protocol.FleetBinding, error) {
	var binding protocol.FleetBinding
	coordinator, err := snParseHexBytes(b.Coordinator)
	if err != nil || len(coordinator) != 20 {
		return binding, fmt.Errorf("coordinator must be a 20-byte 0x address")
	}
	fleetId, err := snParseHex32(b.FleetId)
	if err != nil {
		return binding, fmt.Errorf("fleet_id: %s", err)
	}
	hotkey, err := snParseHotkey(b.Hotkey)
	if err != nil {
		return binding, fmt.Errorf("hotkey: %s", err)
	}
	clientKey, err := snParseHex32(b.ClientKey)
	if err != nil {
		return binding, fmt.Errorf("client_key: %s", err)
	}
	commitmentHash, err := snParseHex32(b.CommitmentHash)
	if err != nil {
		return binding, fmt.Errorf("commitment_hash: %s", err)
	}
	binding = protocol.FleetBinding{
		ChainID:        b.ChainId,
		Netuid:         b.Netuid,
		FleetID:        fleetId,
		Hotkey:         hotkey,
		ClientID:       [16]byte(b.ClientId),
		ClientKey:      clientKey,
		Generation:     b.Generation,
		ValidFromEpoch: b.ValidFromEpoch,
		ValidToEpoch:   b.ValidToEpoch,
		CommitmentHash: commitmentHash,
	}
	copy(binding.Coordinator[:], coordinator)
	return binding, binding.Validate()
}

// snFleetBindingStart is the epoch one client's next binding starts with: the
// next epoch, or the one after the bindings the client has from there on
// without a gap.
func snFleetBindingStart(versions []*model.SnFleetBindingVersion, next uint64) uint64 {
	versions = slices.SortedFunc(slices.Values(versions), func(a *model.SnFleetBindingVersion, b *model.SnFleetBindingVersion) int {
		return cmp.Compare(a.ValidFromEpoch, b.ValidFromEpoch)
	})
	start := next
	for _, version := range versions {
		if !version.Cleaned && version.ValidFromEpoch <= start && start <= version.ValidToEpoch {
			start = version.ValidToEpoch + 1
		}
	}
	return start
}

// snFleetBindingStarts is the epochs one client's new binding may start with,
// ascending: the next, the one after it once the next is too close to reach,
// and the client's own snFleetBindingStart. The next stays among them while the
// client has a binding, which may have been revoked a moment ago.
func snFleetBindingStarts(state *StEpochState, versions []*model.SnFleetBindingVersion) []uint64 {
	next := state.Epoch + 1
	starts := []uint64{next, snFleetBindingStart(versions, next)}
	if state.EpochStartBlock+state.TEpochBlocks < state.HeadBlock+snFleetAutoConfig.BindRunwayBlocks {
		starts = append(starts, next+1)
	}
	slices.Sort(starts)
	return slices.Compact(starts)
}

// snNetworkBindingStarts is the snFleetBindingStarts of the network's clients
// together, nil while the current epoch isn't known.
func snNetworkBindingStarts(ctx context.Context, networkId server.Id) []uint64 {
	cfg, state := stConfig(), snFleetAutoEpochFn(ctx)
	if cfg == nil || cfg.DeploymentKey() == "" || state == nil {
		return nil
	}
	starts := snFleetBindingStarts(state, nil)
	clientVersions := map[server.Id][]*model.SnFleetBindingVersion{}
	for _, version := range model.GetSnFleetBindingVersionsForNetwork(ctx, cfg.DeploymentKey(), networkId) {
		clientVersions[version.ClientId] = append(clientVersions[version.ClientId], version)
	}
	for _, versions := range clientVersions {
		starts = append(starts, snFleetBindingStart(versions, state.Epoch+1))
	}
	slices.Sort(starts)
	return slices.Compact(starts)
}

// snFleetFarBinding is the client's last binding when it begins later than the
// epoch start, its snFleetBindingStart, nil when there is none. The coordinator
// takes no other binding of the client before it is revoked.
func snFleetFarBinding(versions []*model.SnFleetBindingVersion, start uint64) *model.SnFleetBindingVersion {
	var far *model.SnFleetBindingVersion
	for _, version := range versions {
		if !version.Cleaned && start < version.ValidFromEpoch && version.ValidFromEpoch <= version.ValidToEpoch && (far == nil || far.ValidFromEpoch < version.ValidFromEpoch) {
			far = version
		}
	}
	return far
}

// snFleetBindingStartRefusal says why a client's binding can't start with the
// epoch from, "" when it can. The coordinator takes any epoch after the current
// one. An epoch number of another count, such as the chain's own, then makes a
// binding that never counts, and no other can replace it before it is revoked.
// Without a state the current epoch isn't known, and nothing is refused.
func snFleetBindingStartRefusal(cfg *StConfig, state *StEpochState, versions []*model.SnFleetBindingVersion, from uint64, now time.Time) string {
	if state == nil {
		return ""
	}
	start := snFleetBindingStart(versions, state.Epoch+1)
	if far := snFleetFarBinding(versions, start); far != nil {
		advice := "Revoke it first"
		if far.ValidFromEpoch == state.Epoch+2 {
			// made when the next epoch was too close
			advice = "There is nothing more to do. To replace it, revoke it first"
		}
		return fmt.Sprintf(
			"This device already has a binding, which starts with epoch %d. %s: run provider fleet revoke with the manifest it was made with, of generation %d, and --effective_epoch=%d. Then publish a manifest of a higher generation and sign this device again with %d as its first epoch.",
			far.ValidFromEpoch, advice, far.Generation, state.Epoch+1, start,
		)
	}
	if slices.Contains(snFleetBindingStarts(state, versions), from) {
		return ""
	}
	startBlock := state.EpochStartBlock + (start-state.Epoch)*state.TEpochBlocks
	startTime := now.Add(time.Duration(startBlock-min(startBlock, state.HeadBlock)) * snFleetAutoBlockTime(cfg))
	return fmt.Sprintf(
		"This binding starts with epoch %d. It has to start with epoch %d, which begins around %s UTC. Sign it again with %d as its first epoch.",
		from, start, startTime.UTC().Format("Jan 2, 2006 15:04"), start,
	)
}

// SnHeadBinding verifies and stores a device's consent for a fleet binding
// and returns the calldata to submit. The server submits nothing on chain.
func SnHeadBinding(
	args *SnHeadBindingArgs,
	clientSession *session.ClientSession,
) (*SnHeadBindingResult, error) {
	ctx := clientSession.Ctx
	fail := func(message string) (*SnHeadBindingResult, error) {
		return &SnHeadBindingResult{Error: &SnHeadBindingError{Message: message}}, nil
	}
	if strings.TrimSpace(args.Hotkey) != "" {
		args.Binding.Hotkey = args.Hotkey
	}
	if strings.TrimSpace(args.ClientSignature) == "" {
		args.ClientSignature = args.Signature
	}
	binding, err := SnFleetBindingFromJson(&args.Binding)
	if err != nil {
		return fail(fmt.Sprintf("Invalid binding: %s", err))
	}
	clientId := args.Binding.ClientId
	networkId, findErr := model.FindClientNetwork(ctx, clientId)
	if findErr != nil || networkId != clientSession.ByJwt.NetworkId {
		return fail("Client does not belong to this network.")
	}
	if clientSession.ByJwt.ClientId != nil && *clientSession.ByJwt.ClientId != clientId {
		return fail("A client session can only bind its own client id.")
	}
	// the binding's client key must be the key this client actually holds
	if ckeys := model.GetStContributingClientCkeys(ctx, []server.Id{clientId}); !snBindingClientKeyMatches(ckeys, clientId, binding.ClientKey) {
		return fail("client_key does not match this client's registered key.")
	}
	clientSignature, err := snParseHexBytes(args.ClientSignature)
	if err != nil {
		return fail("client_signature must be hex.")
	}
	digest, err := binding.Digest()
	if err != nil {
		return fail(fmt.Sprintf("Invalid binding: %s", err))
	}
	result := &SnHeadBindingResult{
		Digest:               "0x" + hex.EncodeToString(digest[:]),
		ClientSignatureValid: binding.VerifyClient(clientSignature),
		ContractAddress:      common.Address(binding.Coordinator).Hex(),
		ChainId:              binding.ChainID,
	}
	cfg := stConfig()
	if cfg != nil && cfg.ContractAddress != (common.Address{}) {
		result.ContractAddress = cfg.ContractAddress.Hex()
		result.ChainId = cfg.ChainId
	}
	result.To = result.ContractAddress
	if !result.ClientSignatureValid {
		result.Error = &SnHeadBindingError{Message: "client_signature does not verify for this binding."}
		return result, nil
	}
	if cfg == nil || cfg.DeploymentKey() == "" || binding.ChainID != cfg.ChainId || common.Address(binding.Coordinator) != cfg.ContractAddress {
		return fail("Binding chain or coordinator does not match the active subnet deployment.")
	}
	versions := model.GetSnFleetBindingVersionsForClients(ctx, cfg.DeploymentKey(), []server.Id{clientId})
	if refusal := snFleetBindingStartRefusal(cfg, snFleetAutoEpochFn(ctx), versions, binding.ValidFromEpoch, server.NowUtc()); refusal != "" {
		return fail(refusal)
	}
	var hotkeySignature []byte
	if strings.TrimSpace(args.HotkeySignature) != "" {
		hotkeySignature, err = snParseHexBytes(args.HotkeySignature)
		if err != nil {
			return fail("hotkey_signature must be hex.")
		}
		result.HotkeySignatureValid = binding.VerifyHotkey(hotkeySignature)
		if !result.HotkeySignatureValid {
			hotkeySignature = nil
		}
	}
	bindingJson, err := json.Marshal(&args.Binding)
	if err != nil {
		return nil, err
	}
	model.SetStFleetBindingSignature(ctx, &model.StFleetBindingSignature{
		DeploymentKey:   cfg.DeploymentKey(),
		ClientId:        clientId,
		NetworkId:       networkId,
		Generation:      binding.Generation,
		Hotkey:          binding.Hotkey,
		Digest:          digest,
		BindingJson:     string(bindingJson),
		ClientSignature: clientSignature,
		HotkeySignature: hotkeySignature,
		CreateTime:      server.NowUtc(),
	})
	if result.HotkeySignatureValid {
		calldata, err := onchain.BuildFleetBindingCalldata(binding, clientSignature, hotkeySignature)
		if err != nil {
			result.Error = &SnHeadBindingError{Message: fmt.Sprintf("Could not pack calldata: %s", err)}
			return result, nil
		}
		result.Calldata = "0x" + hex.EncodeToString(calldata)
		result.Data = result.Calldata
		result.Ready = true
	}
	return result, nil
}
