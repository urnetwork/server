package controller

// st_controller.go — all subtensor (st) chain coordination for the UR subnet
// (sn/PLAN.md §6): the swappable `StClient` chain client (ethclient +
// sn/stabi bindings with ordered rpc failover), the epoch payout-share
// computation (usage × reliability → per-coldkey shareBps leaves → merkle
// root), the idempotent release-1.0 flows (isolated deposit intent/credit,
// boundary capture, root commit, immutable entitlement finalization), the
// finalized chain event sync, and the `/sn/*`
// control-plane implementations (wallet set, pool-claim proofs, epoch
// mirror).
//
// Conventions:
//   - The contract clock is authoritative. Block numbers are never mapped to
//     wall-clock except to (a) pick the usage/reliability SQL window for a
//     closed epoch (header timestamps, ~12s/block estimate fallback) and
//     (b) derive task RunAt hints. Every deadline decision is made in blocks.
//   - All α amounts are rao. Config caps/rates are uint64 rao; chain values
//     are *big.Int rao (the contract is uint256 — stctl precedent).
//   - Idempotency before EVERY send: each publish flow reads the on-chain
//     state first (root already committed? entitlement finalized? native
//     staging transfer or EVM nonce already confirmed?) and records a
//     model.StPublishStatusSkipped row instead of sending. Every attempt is
//     recorded via AddStPublish/UpdateStPublish.
//   - `st.yml` is loaded lazily (sync.OnceValue) and a missing/broken vault
//     resource never crashes non-st code paths: stConfig() returns nil and
//     every entry point checks it.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	bind "github.com/ethereum/go-ethereum/accounts/abi/bind/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog/v2026"

	"github.com/urfoundation/sn/v2026/merkle"
	"github.com/urfoundation/sn/v2026/payoutartifact"
	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/ss58"
	"github.com/urfoundation/sn/v2026/stabi"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	stconn "github.com/urnetwork/server/v2026/st"
	"github.com/urnetwork/server/v2026/startifact"
)

const (
	// stDialTimeout bounds each per-endpoint dial + chain id probe.
	stDialTimeout = 60 * time.Second
	// stCallTimeout bounds each view call.
	stCallTimeout = 300 * time.Second
	// stSendTimeout bounds building + broadcasting one transaction.
	stSendTimeout = 60 * time.Second
	// stWaitFinalizedTimeout bounds one synchronous transaction lifecycle.
	// A timeout is uncertain (never failed): a later invocation reconciles the
	// stored signed attempts before it considers a same-nonce replacement.
	stWaitFinalizedTimeout = 8 * time.Minute
	stTxReplacementDelay   = 2 * time.Minute
	stTxPollInterval       = 2 * time.Second
	stTxMaxAttempts        = 3
	// stMaximumEVMRPCBatchCalls matches the official public testnet endpoint's
	// enforced JSON-RPC batch ceiling.
	stMaximumEVMRPCBatchCalls = 50

	// stDefaultBlockSeconds is the subtensor block cadence used for
	// block <-> wall-clock estimates when st.yml does not override it.
	stDefaultBlockSeconds = 12
	// stDefaultReliabilityAMin is the default assignments floor `a_min` in
	// the v1 reliability signal (VALIDATOR.md §7): a provider network
	// observed fewer than a_min times has its reliability computed against
	// a_min, damping low-sample estimates toward zero.
	stDefaultReliabilityAMin = 8

	// stCommitAlertLead is the D-11 T-2h ops alert: an unconfirmed commit
	// within this much (estimated) time of the commit deadline logs at
	// error level on every attempt.
	stCommitAlertLead = 2 * time.Hour
)

// ---------------------------------------------------------------------------
// st.yml config
// ---------------------------------------------------------------------------

// StConfig is the parsed operator-local `st.yml` secrets-vault resource.
// Each operator supplies its own deposit/root/artifact keys; the immutable
// settlement vault holds claims custody and never supplies these secrets.
//
//	enabled: true
//	rpc_urls:                      # ordered failover list (§11.1)
//	  - https://test.chain.opentensor.ai
//	client_key_rpc_urls: []        # endpoints on other sites that only client-key
//	                               # registration and observation, and wallet
//	                               # consents, fail over to, after rpc_urls. With
//	                               # any, an answer must be fresh and uncontested
//	                               # (st_client_key_endpoints.go); with none,
//	                               # those reads are rpc_urls in order
//	chain_id: 945
//	coordinator_address: "0x..."   # release-1.0 UUPS policy proxy
//	settlement_vault_address: "0x..." # immutable custody/claims vault
//	reserve_sink_address: "0x..."  # immutable one-way reserve
//	netuid: 350
//	no_id: 1                       # this operator's noId in the contract
//	deposit_hotkey: "0x<64 hex>"   # isolated per-NO staging hotkey
//	deposit_key: "<hex privkey>"   # scoped coordinator deposit signer
//	root_key: "<hex privkey>"      # scoped root signer / keeper
//	artifact_key: "<hex privkey>"  # distinct public artifact signer
//	deposit_alpha_rao_per_gib: 0   # α (rao) deposited per GiB of settled
//	                               # epoch payout usage; 0 disables sizing
//	deposit_epoch_cap_rao: 0       # hard per-epoch deposit cap in rao
//	                               # (D-3 custody blast radius); 0 disables
//	                               # automated deposits entirely
//	reliability_a_min: 8           # assignments floor in the v1 signal
//	block_seconds: 12              # block cadence for time estimates
//	deploy_block: 0                # nonzero coordinator deployment block;
//	                               # first finalized event-sync block
//
// Deposit sizing (PLAN.md §6 deposit policy): the automated per-epoch
// deposit is `min(deposit_epoch_cap_rao, usage_gib × deposit_alpha_rao_per_gib)`
// where usage is the previous epoch window's total settled payout bytes
// (immutable completed-contract snapshots). The rate is the off-chain reference rate of
// WHITEPAPER §7.1 expressed directly in rao per GiB — config, not oracle.
type StConfig struct {
	Profile                string
	Enabled                bool
	AttemptUploadBudget    model.StAttemptUploadBudget
	ReservedAttemptUpload  *StReservedAttemptUploadConfig
	OperatorGasPolicy      *server.StOperatorGasPolicy
	WalletAllowUnsigned    bool
	PublicRpcUrl           string
	RpcUrls                []string
	ClientKeyRpcUrls       []string
	ChainId                uint64
	GenesisHash            [32]byte
	DeploymentId           string
	PolicyHash             [32]byte
	LaunchReadinessSha256  string
	ContractAddress        common.Address
	SettlementVault        common.Address
	ReserveSink            common.Address
	SettlementV2           common.Address
	VaultV2                common.Address
	Netuid                 uint64
	NoId                   uint64
	TreasuryHotkey         [32]byte
	DepositHotkey          [32]byte
	DepositKey             *ecdsa.PrivateKey
	OpsKey                 *ecdsa.PrivateKey
	RootKey                *ecdsa.PrivateKey
	ArtifactKey            *ecdsa.PrivateKey
	DepositAlphaRaoPerGib  uint64
	DepositRateNumerator   uint64
	DepositRateDenominator uint64
	DepositTiers           []StDepositTier
	DepositEpochCapRao     uint64
	// DepositZeroRateAction mirrors the signed policy's zero_rate_action: an
	// all-zero tier schedule (the zero-price launch mode, under which no
	// deposit is sent) is accepted only with equal_demand, never by accident.
	DepositZeroRateAction string
	ReliabilityAMin       int64
	BlockSeconds          int64
	DeployBlock           uint64
	// PruneAlertPositions is how many of the lowest-priced non-immune subnets
	// raise the v2 prune-risk alert when the pool's subnet is among them;
	// 0 reads as stLedgerV2DefaultPruneAlertPositions.
	PruneAlertPositions uint64
	// ValidatorHotkeys are the sr25519 hotkeys of the validators whose signed
	// head summaries the operator accepts (POST /sn/head-summary) and whose
	// row is the incentive reader's reference. Empty means the validator that
	// holds UID 1 with a validator permit (LEADERTOP.md §3.6).
	ValidatorHotkeys [][32]byte
	// V1SweepEpoch is the one v1 epoch at or after the pool's first v2 epoch
	// whose windows carry the phase C sweep (VERSION2-FINAL.md §16): its v1
	// close, a single-leaf root paying vault2 and that root's finalization,
	// claim and absorption (st_v1_sweep.go). 0 means no sweep. Only the
	// sweep chain acts on it; ordinary v1 admission keeps refusing it.
	V1SweepEpoch uint64
	// V1SweepRecoveryEpochs are the v1 source epochs whose root-missed
	// funding the sweep record assigns to recovery by the source epoch's own
	// rows; the rest of the sweep is ordinary funding (owner, 2026-10-31).
	V1SweepRecoveryEpochs []uint64
	// V1SweepConfigError says why st.yml's sweep keys were refused. A refused
	// sweep configuration disables only the sweep, never the st subsystem.
	V1SweepConfigError string
	// Amendments and ExtenderPool are st.yml's amendments and extender_pool
	// blocks, raw: st_ledger_v2_amendments.go reads them, so a malformed one
	// refuses only the epochs whose rows need it.
	Amendments   yaml.Node
	ExtenderPool yaml.Node
	// PayoutHolds is st.yml's payout_holds block, raw: the owner's holds on
	// settlement v2 provider rows (st_ledger_v2_payout_hold.go), read there so
	// a malformed one refuses only the epochs' new rows.
	PayoutHolds yaml.Node
	// Ctf is the capture the flag driver's configuration (st_ctf_config.go),
	// off unless st.yml's ctf block turns it on.
	Ctf StCtfConfig
	// CtfConfigError says why st.yml's ctf block was refused. A refused block
	// turns capture the flag off, never the st subsystem.
	CtfConfigError string
	// AttemptArtifactReadsSignIn says GET and HEAD /sn/attempt-artifact answer
	// only the operator's monitor and admitted validators (st.yml
	// attempt_artifact_reads: sign-in). Open, the default, serves everyone
	// until validators run the reader that signs in (owner decision 51,
	// 2026-12-12). Any value but open signs in.
	AttemptArtifactReadsSignIn bool
	// AttemptObjectsExpire turns on the attempt objects' deletion
	// (st_attempt_object_retention.go; st.yml attempt_object_expiry: on). Off,
	// the default, keeps them: the validators re-read every closed epoch's
	// objects at each restart until their release stops doing so.
	AttemptObjectsExpire bool

	// Registration v2 (st_client_key_registration_v2.go): a registration whose
	// effective boundary's epoch is at least this is v2, the re-issue steps
	// every live v1 head to v2, and the history route serves v2 from each
	// step. 0 is off. A client already on v2 stays on v2 either way.
	ClientKeyRegistrationV2FromEpoch uint64
	// The v1 purge deletes the v1 generations of histories stepped to v2 at
	// least 22 days earlier. Off unless set, and only with the epoch above.
	ClientKeyRegistrationV1Purge bool
	// ClientKeyRegistrationV2ConfigError says why st.yml's registration v2 keys
	// were refused. Refused keys turn registration v2 off, never the st
	// subsystem.
	ClientKeyRegistrationV2ConfigError string
}

// DeploymentKey is the exact chain/coordinator identity used to namespace
// every durable mirror and payout row. DeploymentId is intentionally absent:
// operators may reuse that human label while replacing a failed testnet
// deployment, but two coordinator addresses can never share chain state.
func (self *StConfig) DeploymentKey() model.StDeploymentKey {
	if self == nil || self.ChainId == 0 || self.ContractAddress == (common.Address{}) {
		return ""
	}
	return model.StDeploymentKey(fmt.Sprintf("%d:%s", self.ChainId, strings.ToLower(self.ContractAddress.Hex())))
}

// StDeploymentKey exposes the active configured identity to task scheduling
// and CLI/API surfaces without exposing private ST configuration.
func StDeploymentKey() (model.StDeploymentKey, bool) {
	cfg := stConfig()
	if cfg == nil {
		return "", false
	}
	key := cfg.DeploymentKey()
	return key, key != ""
}

// StDepositTier is one tier of the signed policy's schedule, copied verbatim
// into st.yml: rate_numerator_rao_per_gib per GiB of usage and the optional
// rate_numerator_rao_per_user (absent reads as 0) per distinct user, both over
// rate_denominator.
type StDepositTier struct {
	MinConvictionRao  uint64 `yaml:"min_conviction_rao" json:"min_conviction_rao"`
	RateNumerator     uint64 `yaml:"rate_numerator_rao_per_gib" json:"rate_numerator_rao_per_gib"`
	UserRateNumerator uint64 `yaml:"rate_numerator_rao_per_user" json:"rate_numerator_rao_per_user"`
	RateDenominator   uint64 `yaml:"rate_denominator" json:"rate_denominator"`
}

// stVaultFile deliberately spells out both namespaces. The selected profile
// is copied into StConfig without any fallback between namespaces.
type stVaultFile struct {
	Profile string `yaml:"profile"`
	// wallet_allow_unsigned (or testnet-wallet-allow-unsigned) keeps the
	// pre-signature `POST /sn/wallet` path open for CLIs that set a coldkey
	// without a challenge signature. Off by default; apps always sign.
	WalletAllowUnsigned bool `yaml:"wallet_allow_unsigned"`
	// public_rpc_url (or testnet-public-rpc-url) is the subtensor EVM JSON-RPC
	// url clients (SDK claims, web) should use; gateway rpc_urls may be LAN-only.
	// Published through GET /sn/epoch as rpc_url when set.
	PublicRpcUrl string `yaml:"public_rpc_url"`

	Enabled                bool                           `yaml:"enabled"`
	AttemptUploadBudget    model.StAttemptUploadBudget    `yaml:"attempt_upload"`
	ReservedAttemptUpload  *StReservedAttemptUploadConfig `yaml:"reserved_attempt_upload"`
	OperatorGasPolicy      *server.StOperatorGasPolicy    `yaml:"operator_gas_policy"`
	RpcUrls                []string                       `yaml:"rpc_urls"`
	ChainId                uint64                         `yaml:"chain_id"`
	GenesisHash            string                         `yaml:"genesis_hash"`
	DeploymentId           string                         `yaml:"deployment_id"`
	PolicyHash             string                         `yaml:"policy_hash"`
	LaunchReadinessSha256  string                         `yaml:"launch_readiness_sha256"`
	ContractAddress        string                         `yaml:"coordinator_address"`
	LegacyContractAddress  string                         `yaml:"contract_address"`
	SettlementVault        string                         `yaml:"settlement_vault_address"`
	ReserveSink            string                         `yaml:"reserve_sink_address"`
	SettlementV2           string                         `yaml:"settlement_v2_address"`
	VaultV2                string                         `yaml:"vault_v2_address"`
	Netuid                 uint64                         `yaml:"netuid"`
	NoId                   uint64                         `yaml:"no_id"`
	TreasuryHotkey         string                         `yaml:"treasury_hotkey"`
	DepositHotkey          string                         `yaml:"deposit_hotkey"`
	DepositKey             string                         `yaml:"deposit_key"`
	OpsKey                 string                         `yaml:"ops_key"`
	RootKey                string                         `yaml:"root_key"`
	ArtifactKey            string                         `yaml:"artifact_key"`
	DepositAlphaRaoPerGib  uint64                         `yaml:"deposit_alpha_rao_per_gib"`
	DepositRateNumerator   uint64                         `yaml:"deposit_rate_numerator_rao_per_gib"`
	DepositRateDenominator uint64                         `yaml:"deposit_rate_denominator"`
	DepositTiers           []StDepositTier                `yaml:"deposit_tiers"`
	DepositEpochCapRao     uint64                         `yaml:"deposit_epoch_cap_rao"`
	DepositZeroRateAction  string                         `yaml:"deposit_zero_rate_action"`
	ReliabilityAMin        int64                          `yaml:"reliability_a_min"`
	BlockSeconds           int64                          `yaml:"block_seconds"`
	DeployBlock            uint64                         `yaml:"deploy_block"`
	PruneAlertPositions    uint64                         `yaml:"v2_prune_alert_positions"`
	ValidatorHotkeys       []string                       `yaml:"validator_hotkeys"`
	// The sweep keys stay raw, so a malformed value refuses only the sweep
	// (stV1SweepSelect) instead of failing the whole st.yml decode.
	V1SweepEpoch          yaml.Node `yaml:"v1_sweep_epoch"`
	V1SweepRecoveryEpochs yaml.Node `yaml:"v1_sweep_recovery_epochs"`
	// The amendment fallback lines and the extender pool's networks stay raw
	// too (st_ledger_v2_amendments.go).
	Amendments   yaml.Node `yaml:"amendments"`
	ExtenderPool yaml.Node `yaml:"extender_pool"`
	// The owner's payout holds stay raw too (st_ledger_v2_payout_hold.go).
	PayoutHolds yaml.Node `yaml:"payout_holds"`
	// The capture the flag block stays raw for the same reason (stCtfSelect).
	Ctf yaml.Node `yaml:"ctf"`
	// open (the default) or sign-in: StConfig.AttemptArtifactReadsSignIn
	AttemptArtifactReads string `yaml:"attempt_artifact_reads"`
	// off (the default) or on: StConfig.AttemptObjectsExpire
	AttemptObjectExpiry string `yaml:"attempt_object_expiry"`

	// Registration v2's keys stay raw too (stClientKeyRegistrationV2Select).
	ClientKeyRegistrationV2FromEpoch yaml.Node `yaml:"client_key_registration_v2_from_epoch"`
	ClientKeyRegistrationV1Purge     yaml.Node `yaml:"client_key_registration_v1_purge"`

	TestnetEnabled                bool                           `yaml:"testnet-enabled"`
	TestnetAttemptUploadBudget    model.StAttemptUploadBudget    `yaml:"testnet-attempt-upload"`
	TestnetReservedAttemptUpload  *StReservedAttemptUploadConfig `yaml:"testnet-reserved-attempt-upload"`
	TestnetOperatorGasPolicy      *server.StOperatorGasPolicy    `yaml:"testnet-operator-gas-policy"`
	TestnetWalletAllowUnsigned    bool                           `yaml:"testnet-wallet-allow-unsigned"`
	TestnetPublicRpcUrl           string                         `yaml:"testnet-public-rpc-url"`
	TestnetRpcUrls                []string                       `yaml:"testnet-rpc-urls"`
	TestnetChainId                uint64                         `yaml:"testnet-chain-id"`
	TestnetGenesisHash            string                         `yaml:"testnet-genesis-hash"`
	TestnetDeploymentId           string                         `yaml:"testnet-deployment-id"`
	TestnetPolicyHash             string                         `yaml:"testnet-policy-hash"`
	TestnetContractAddress        string                         `yaml:"testnet-coordinator-address"`
	TestnetSettlementVault        string                         `yaml:"testnet-settlement-vault-address"`
	TestnetReserveSink            string                         `yaml:"testnet-reserve-sink-address"`
	TestnetSettlementV2           string                         `yaml:"testnet-settlement-v2-address"`
	TestnetVaultV2                string                         `yaml:"testnet-vault-v2-address"`
	TestnetNetuid                 uint64                         `yaml:"testnet-netuid"`
	TestnetNoId                   uint64                         `yaml:"testnet-no-id"`
	TestnetTreasuryHotkey         string                         `yaml:"testnet-treasury-hotkey"`
	TestnetDepositHotkey          string                         `yaml:"testnet-deposit-hotkey"`
	TestnetDepositKey             string                         `yaml:"testnet-deposit-key"`
	TestnetRootKey                string                         `yaml:"testnet-root-key"`
	TestnetArtifactKey            string                         `yaml:"testnet-artifact-key"`
	TestnetDepositAlphaRaoPerGib  uint64                         `yaml:"testnet-deposit-alpha-rao-per-gib"`
	TestnetDepositRateNumerator   uint64                         `yaml:"testnet-deposit-rate-numerator-rao-per-gib"`
	TestnetDepositRateDenominator uint64                         `yaml:"testnet-deposit-rate-denominator"`
	TestnetDepositTiers           []StDepositTier                `yaml:"testnet-deposit-tiers"`
	TestnetDepositEpochCapRao     uint64                         `yaml:"testnet-deposit-epoch-cap-rao"`
	TestnetDepositZeroRateAction  string                         `yaml:"testnet-deposit-zero-rate-action"`
	TestnetReliabilityAMin        int64                          `yaml:"testnet-reliability-a-min"`
	TestnetBlockSeconds           int64                          `yaml:"testnet-block-seconds"`
	TestnetDeployBlock            uint64                         `yaml:"testnet-deploy-block"`
	TestnetPruneAlertPositions    uint64                         `yaml:"testnet-v2-prune-alert-positions"`
	TestnetValidatorHotkeys       []string                       `yaml:"testnet-validator-hotkeys"`
	TestnetV1SweepEpoch           yaml.Node                      `yaml:"testnet-v1-sweep-epoch"`
	TestnetV1SweepRecoveryEpochs  yaml.Node                      `yaml:"testnet-v1-sweep-recovery-epochs"`
	TestnetAmendments             yaml.Node                      `yaml:"testnet-amendments"`
	TestnetExtenderPool           yaml.Node                      `yaml:"testnet-extender-pool"`
	TestnetPayoutHolds            yaml.Node                      `yaml:"testnet-payout-holds"`
	TestnetCtf                    yaml.Node                      `yaml:"testnet-ctf"`
	TestnetAttemptArtifactReads   string                         `yaml:"testnet-attempt-artifact-reads"`
	TestnetAttemptObjectExpiry    string                         `yaml:"testnet-attempt-object-expiry"`

	// registration v2's keys (stClientKeyRegistrationV2Select)
	TestnetClientKeyRegistrationV2FromEpoch yaml.Node `yaml:"testnet-client-key-registration-v2-from-epoch"`
	TestnetClientKeyRegistrationV1Purge     yaml.Node `yaml:"testnet-client-key-registration-v1-purge"`
}

// stConfigFromVault lazily loads `st.yml`. Unlike verify.yml the resource is
// optional: a missing or malformed file logs once and yields nil, so the
// taskworker and api keep running with the st subsystem disabled.
var stConfigFromVault = sync.OnceValue(func() (cfg *StConfig) {
	defer func() {
		if r := recover(); r != nil {
			glog.Infof("[st]st.yml unavailable (st subsystem disabled): %v\n", r)
			cfg = nil
		}
	}()

	res, err := server.Vault.SimpleResource("st.yml")
	if err != nil {
		glog.Infof("[st]st.yml unavailable (st subsystem disabled): %s\n", err)
		return nil
	}
	var file stVaultFile
	// UnmarshalYaml panics when the file is missing; the recover above turns
	// that into a disabled subsystem.
	res.UnmarshalYaml(&file)
	profile, profileErr := stconn.ActiveProfile()
	if profileErr != nil {
		panic(profileErr)
	}
	if file.Profile != "" && file.Profile != profile {
		panic(fmt.Errorf("st.yml profile %q does not match %s=%q", file.Profile, stconn.ProfileEnvironment, profile))
	}

	// The subtensor connection is resolved by server/st — the one place the
	// endpoints live — which threads BRINGYOUR_SUBTENSOR_HOSTNAME through
	// st.yml's `authority` (and honors an explicit rpc_urls override). Any
	// failure (missing host / authority) panics into the recover above and
	// leaves the st subsystem disabled.
	conn, connErr := stconn.GetConnection()
	if connErr != nil {
		panic(fmt.Errorf("st.yml subtensor connection: %w", connErr))
	}
	if len(conn.RpcUrls) == 0 {
		panic(fmt.Errorf("st.yml must define authority or rpc_urls"))
	}
	cfg, err = stConfigForProfile(profile, file, conn.RpcUrls)
	if err != nil {
		panic(err)
	}
	cfg.ClientKeyRpcUrls = conn.ClientKeyRpcUrls
	if cfg.ReliabilityAMin <= 0 {
		cfg.ReliabilityAMin = stDefaultReliabilityAMin
	}
	if cfg.BlockSeconds <= 0 {
		cfg.BlockSeconds = stDefaultBlockSeconds
	}
	// An enabled operator requires all three distinct local role keys.
	// Independent monitoring uses public inputs without this secrets resource.
	return cfg
})

type stSelectedConfig struct {
	AttemptUploadBudget                                                                                            model.StAttemptUploadBudget
	ReservedAttemptUpload                                                                                          *StReservedAttemptUploadConfig
	OperatorGasPolicy                                                                                              *server.StOperatorGasPolicy
	WalletAllowUnsigned                                                                                            bool
	Enabled                                                                                                        bool
	ChainId, Netuid, NoId, DepositAlphaRaoPerGib, DepositRateNumerator, DepositRateDenominator, DepositEpochCapRao uint64
	ReliabilityAMin, BlockSeconds                                                                                  int64
	DeployBlock, PruneAlertPositions                                                                               uint64
	PublicRpcUrl, GenesisHash, DeploymentId, PolicyHash                                                            string
	ContractAddress, SettlementVault, ReserveSink                                                                  string
	SettlementV2, VaultV2                                                                                          string
	TreasuryHotkey, DepositHotkey                                                                                  string
	DepositKey, RootKey, ArtifactKey                                                                               string
	DepositTiers                                                                                                   []StDepositTier
	DepositZeroRateAction, AttemptArtifactReads, AttemptObjectExpiry                                               string
	ValidatorHotkeys                                                                                               []string
	V1SweepEpoch, V1SweepRecoveryEpochs                                                                            yaml.Node
	Amendments, ExtenderPool, PayoutHolds                                                                          yaml.Node
	Ctf                                                                                                            yaml.Node
	ClientKeyRegistrationV2FromEpoch, ClientKeyRegistrationV1Purge                                                 yaml.Node
}

func selectStConfig(profile string, f stVaultFile) (stSelectedConfig, error) {
	switch profile {
	case stconn.ProfileTestnet:
		return stSelectedConfig{
			Enabled: f.TestnetEnabled, WalletAllowUnsigned: f.TestnetWalletAllowUnsigned,
			AttemptUploadBudget:   f.TestnetAttemptUploadBudget,
			ReservedAttemptUpload: f.TestnetReservedAttemptUpload.clone(),
			OperatorGasPolicy:     f.TestnetOperatorGasPolicy.Clone(),
			PublicRpcUrl:          f.TestnetPublicRpcUrl, ChainId: f.TestnetChainId, GenesisHash: f.TestnetGenesisHash,
			DeploymentId: f.TestnetDeploymentId, PolicyHash: f.TestnetPolicyHash,
			ContractAddress: f.TestnetContractAddress, SettlementVault: f.TestnetSettlementVault,
			ReserveSink: f.TestnetReserveSink, Netuid: f.TestnetNetuid, NoId: f.TestnetNoId,
			SettlementV2: f.TestnetSettlementV2, VaultV2: f.TestnetVaultV2,
			TreasuryHotkey: f.TestnetTreasuryHotkey, DepositHotkey: f.TestnetDepositHotkey,
			DepositKey: f.TestnetDepositKey, RootKey: f.TestnetRootKey, ArtifactKey: f.TestnetArtifactKey,
			DepositAlphaRaoPerGib:  f.TestnetDepositAlphaRaoPerGib,
			DepositRateNumerator:   f.TestnetDepositRateNumerator,
			DepositRateDenominator: f.TestnetDepositRateDenominator,
			DepositTiers:           append([]StDepositTier(nil), f.TestnetDepositTiers...),
			DepositEpochCapRao:     f.TestnetDepositEpochCapRao, ReliabilityAMin: f.TestnetReliabilityAMin,
			DepositZeroRateAction: f.TestnetDepositZeroRateAction,
			AttemptArtifactReads:  f.TestnetAttemptArtifactReads,
			AttemptObjectExpiry:   f.TestnetAttemptObjectExpiry,
			BlockSeconds:          f.TestnetBlockSeconds, DeployBlock: f.TestnetDeployBlock,
			PruneAlertPositions:   f.TestnetPruneAlertPositions,
			ValidatorHotkeys:      append([]string(nil), f.TestnetValidatorHotkeys...),
			V1SweepEpoch:          f.TestnetV1SweepEpoch,
			V1SweepRecoveryEpochs: f.TestnetV1SweepRecoveryEpochs,
			Amendments:            f.TestnetAmendments,
			ExtenderPool:          f.TestnetExtenderPool,
			PayoutHolds:           f.TestnetPayoutHolds,
			Ctf:                   f.TestnetCtf,

			ClientKeyRegistrationV2FromEpoch: f.TestnetClientKeyRegistrationV2FromEpoch,
			ClientKeyRegistrationV1Purge:     f.TestnetClientKeyRegistrationV1Purge,
		}, nil
	case stconn.ProfileMainnet:
		return stSelectedConfig{
			Enabled: f.Enabled, WalletAllowUnsigned: f.WalletAllowUnsigned,
			AttemptUploadBudget:   f.AttemptUploadBudget,
			ReservedAttemptUpload: f.ReservedAttemptUpload.clone(),
			OperatorGasPolicy:     f.OperatorGasPolicy.Clone(),
			PublicRpcUrl:          f.PublicRpcUrl, ChainId: f.ChainId, GenesisHash: f.GenesisHash,
			DeploymentId: f.DeploymentId, PolicyHash: f.PolicyHash,
			ContractAddress: f.ContractAddress, SettlementVault: f.SettlementVault, ReserveSink: f.ReserveSink,
			SettlementV2: f.SettlementV2, VaultV2: f.VaultV2,
			Netuid: f.Netuid, NoId: f.NoId, TreasuryHotkey: f.TreasuryHotkey,
			DepositHotkey: f.DepositHotkey, DepositKey: f.DepositKey, RootKey: f.RootKey,
			ArtifactKey: f.ArtifactKey, DepositAlphaRaoPerGib: f.DepositAlphaRaoPerGib,
			DepositRateNumerator: f.DepositRateNumerator, DepositRateDenominator: f.DepositRateDenominator,
			DepositTiers:       append([]StDepositTier(nil), f.DepositTiers...),
			DepositEpochCapRao: f.DepositEpochCapRao, ReliabilityAMin: f.ReliabilityAMin,
			DepositZeroRateAction: f.DepositZeroRateAction,
			AttemptArtifactReads:  f.AttemptArtifactReads,
			AttemptObjectExpiry:   f.AttemptObjectExpiry,
			BlockSeconds:          f.BlockSeconds, DeployBlock: f.DeployBlock,
			PruneAlertPositions:   f.PruneAlertPositions,
			ValidatorHotkeys:      append([]string(nil), f.ValidatorHotkeys...),
			V1SweepEpoch:          f.V1SweepEpoch,
			V1SweepRecoveryEpochs: f.V1SweepRecoveryEpochs,
			Amendments:            f.Amendments,
			ExtenderPool:          f.ExtenderPool,
			PayoutHolds:           f.PayoutHolds,
			Ctf:                   f.Ctf,

			ClientKeyRegistrationV2FromEpoch: f.ClientKeyRegistrationV2FromEpoch,
			ClientKeyRegistrationV1Purge:     f.ClientKeyRegistrationV1Purge,
		}, nil
	default:
		return stSelectedConfig{}, fmt.Errorf("st.yml unknown profile %q", profile)
	}
}

func stConfigForProfile(profile string, file stVaultFile, rpcUrls []string) (*StConfig, error) {
	s, err := selectStConfig(profile, file)
	if err != nil {
		return nil, err
	}
	cfg := &StConfig{Profile: profile, Enabled: s.Enabled, WalletAllowUnsigned: s.WalletAllowUnsigned, PublicRpcUrl: s.PublicRpcUrl, RpcUrls: append([]string(nil), rpcUrls...), ChainId: s.ChainId,
		DeploymentId: s.DeploymentId, Netuid: s.Netuid, NoId: s.NoId, AttemptUploadBudget: s.AttemptUploadBudget,
		ReservedAttemptUpload: s.ReservedAttemptUpload.clone(),
		OperatorGasPolicy:     s.OperatorGasPolicy.Clone(),
		DepositAlphaRaoPerGib: s.DepositAlphaRaoPerGib, DepositRateNumerator: s.DepositRateNumerator,
		DepositRateDenominator: s.DepositRateDenominator, DepositEpochCapRao: s.DepositEpochCapRao,
		DepositTiers:          append([]StDepositTier(nil), s.DepositTiers...),
		DepositZeroRateAction: s.DepositZeroRateAction,
		ReliabilityAMin:       s.ReliabilityAMin, BlockSeconds: s.BlockSeconds, DeployBlock: s.DeployBlock,
		PruneAlertPositions: s.PruneAlertPositions, Amendments: s.Amendments, ExtenderPool: s.ExtenderPool,
		PayoutHolds: s.PayoutHolds}
	if profile == "mainnet" {
		cfg.LaunchReadinessSha256 = file.LaunchReadinessSha256
	}
	// a value other than open or sign-in closes the reads rather than
	// refusing the st subsystem
	switch s.AttemptArtifactReads {
	case "", "open":
	case "sign-in":
		cfg.AttemptArtifactReadsSignIn = true
	default:
		glog.Infof("[st]st.yml %s attempt_artifact_reads %q is not open or sign-in; reads sign in\n", profile, s.AttemptArtifactReads)
		cfg.AttemptArtifactReadsSignIn = true
	}
	// only on deletes: a validator that cannot read an old epoch's objects
	// stalls at its restart
	switch s.AttemptObjectExpiry {
	case "", "off":
	case "on":
		cfg.AttemptObjectsExpire = true
	default:
		glog.Infof("[st]st.yml %s attempt_object_expiry %q is not off or on; attempt objects are kept\n", profile, s.AttemptObjectExpiry)
	}
	if cfg.ReliabilityAMin <= 0 {
		cfg.ReliabilityAMin = stDefaultReliabilityAMin
	}
	if cfg.BlockSeconds <= 0 {
		cfg.BlockSeconds = stDefaultBlockSeconds
	}
	if cfg.ValidatorHotkeys, err = stParseValidatorHotkeys(s.ValidatorHotkeys); err != nil {
		return nil, fmt.Errorf("st.yml %s validator_hotkeys: %w", profile, err)
	}
	if !cfg.Enabled {
		return cfg, nil
	}
	// The legacy integer field is accepted only as a unit-denominator
	// migration. Release configurations preserve the policy rational exactly.
	if cfg.DepositRateNumerator == 0 && cfg.DepositAlphaRaoPerGib != 0 {
		cfg.DepositRateNumerator = cfg.DepositAlphaRaoPerGib
		cfg.DepositRateDenominator = 1
	}
	if len(cfg.DepositTiers) == 0 {
		// Without a tier table the scalar rate is the whole (priced) schedule.
		if cfg.DepositRateNumerator == 0 || cfg.DepositRateDenominator == 0 {
			return nil, fmt.Errorf("st.yml deposit rate numerator and denominator must be nonzero unless deposit_tiers is set")
		}
		cfg.DepositTiers = []StDepositTier{{RateNumerator: cfg.DepositRateNumerator, RateDenominator: cfg.DepositRateDenominator}}
	}
	// The tier table is the signed policy's schedule verbatim, so it is
	// validated by the same shared rule validators apply, including the
	// zero-price mode, which must be declared exactly as in the policy.
	zeroPrice, err := protocol.ValidateDepositTiers(stDepositPolicy(cfg).Tiers)
	if err != nil {
		return nil, fmt.Errorf("st.yml deposit_tiers: %w", err)
	}
	switch cfg.DepositZeroRateAction {
	case "", protocol.DepositZeroRateHalt:
		if zeroPrice {
			return nil, fmt.Errorf("st.yml deposit_tiers has a zero rate in every tier; set deposit_zero_rate_action: equal_demand to run the zero-price mode (no deposits are sent)")
		}
	case protocol.DepositZeroRateEqualDemand:
	default:
		return nil, fmt.Errorf("st.yml deposit_zero_rate_action %q is not halt or equal_demand", cfg.DepositZeroRateAction)
	}
	expectedChain := uint64(964)
	if profile == stconn.ProfileTestnet {
		expectedChain = 945
	}
	if cfg.ChainId != expectedChain {
		return nil, fmt.Errorf("st.yml %s chain id is %d, require %d", profile, cfg.ChainId, expectedChain)
	}
	if len(cfg.RpcUrls) == 0 || cfg.Netuid == 0 || cfg.NoId == 0 || cfg.DeployBlock == 0 || cfg.DeploymentId == "" {
		return nil, fmt.Errorf("st.yml %s enabled profile is missing rpc, netuid, no_id, deploy_block, or deployment_id", profile)
	}
	if cfg.Netuid > uint64(^uint16(0)) {
		return nil, fmt.Errorf("st.yml %s netuid %d exceeds uint16", profile, cfg.Netuid)
	}
	for label, raw := range map[string]string{"coordinator": s.ContractAddress, "settlement vault": s.SettlementVault, "reserve sink": s.ReserveSink} {
		if !common.IsHexAddress(raw) || common.HexToAddress(raw) == (common.Address{}) {
			return nil, fmt.Errorf("st.yml %s %s address is invalid/zero", profile, label)
		}
	}
	cfg.ContractAddress = common.HexToAddress(s.ContractAddress)
	cfg.SettlementVault = common.HexToAddress(s.SettlementVault)
	cfg.ReserveSink = common.HexToAddress(s.ReserveSink)
	if cfg.ContractAddress == cfg.SettlementVault || cfg.ContractAddress == cfg.ReserveSink || cfg.SettlementVault == cfg.ReserveSink {
		return nil, fmt.Errorf("st.yml coordinator, settlement vault, and reserve sink must be distinct")
	}
	if err := stLedgerV2ConfigAddresses(cfg, s.SettlementV2, s.VaultV2); err != nil {
		return nil, fmt.Errorf("st.yml %s %w", profile, err)
	}
	// A refused sweep configuration disables only the sweep; settlement,
	// v2 included, keeps running.
	stV1SweepSelect(cfg, profile, &s.V1SweepEpoch, &s.V1SweepRecoveryEpochs)
	// Likewise a refused capture the flag block turns only capture the flag off,
	// and refused registration v2 keys only registration v2.
	stCtfSelect(cfg, profile, &s.Ctf)
	stClientKeyRegistrationV2Select(cfg, profile, &s.ClientKeyRegistrationV2FromEpoch, &s.ClientKeyRegistrationV1Purge)
	if cfg.GenesisHash, err = stParseHex32(s.GenesisHash); err != nil {
		return nil, fmt.Errorf("st.yml genesis_hash: %w", err)
	}
	if cfg.PolicyHash, err = stParseHex32(s.PolicyHash); err != nil {
		return nil, fmt.Errorf("st.yml policy_hash: %w", err)
	}
	if cfg.ReservedAttemptUpload != nil {
		if err := cfg.ReservedAttemptUpload.Validate(cfg); err != nil {
			return nil, fmt.Errorf("st.yml reserved staging: %w", err)
		}
	}
	if s.TreasuryHotkey != "" {
		if cfg.TreasuryHotkey, err = stParseHex32(s.TreasuryHotkey); err != nil {
			return nil, fmt.Errorf("st.yml treasury_hotkey: %w", err)
		}
	}
	if cfg.DepositHotkey, err = stParseHex32(s.DepositHotkey); err != nil {
		return nil, fmt.Errorf("st.yml deposit_hotkey: %w", err)
	}
	keys := []struct {
		label string
		raw   string
		dest  **ecdsa.PrivateKey
	}{{"deposit_key", s.DepositKey, &cfg.DepositKey}, {"root_key", s.RootKey, &cfg.RootKey}, {"artifact_key", s.ArtifactKey, &cfg.ArtifactKey}}
	addresses := map[common.Address]string{}
	for _, item := range keys {
		if item.raw == "" {
			return nil, fmt.Errorf("st.yml %s is required when enabled", item.label)
		}
		key, parseErr := stParsePrivateKey(item.raw)
		if parseErr != nil {
			return nil, fmt.Errorf("st.yml %s: %w", item.label, parseErr)
		}
		addr := crypto.PubkeyToAddress(key.PublicKey)
		if prior, found := addresses[addr]; found {
			return nil, fmt.Errorf("st.yml %s reuses the %s role key", item.label, prior)
		}
		addresses[addr] = item.label
		*item.dest = key
	}
	cfg.OpsKey = cfg.RootKey
	return cfg, nil
}

// stConfigInstance, when set, overrides the vault config (the swappable
// instance pattern of `SetCoinbaseClient`, for tests).
var stConfigInstance *StConfig

func SetStConfig(cfg *StConfig) {
	stConfigInstance = cfg
}

func stConfig() *StConfig {
	if stConfigInstance != nil {
		return stConfigInstance
	}
	return stConfigFromVault()
}

// Whether GET and HEAD /sn/attempt-artifact answer only the operator's
// monitor and admitted validators (StConfig.AttemptArtifactReadsSignIn). Open
// without st.yml, where the route has no store to read anyway.
func StAttemptArtifactReadsSignIn() bool {
	cfg := stConfig()
	return cfg != nil && cfg.AttemptArtifactReadsSignIn
}

// StEnabled reports whether the st subsystem is configured and enabled.
// Every st task checks this so a missing `st.yml` never crashes the worker.
func StEnabled() bool {
	cfg := stConfig()
	return cfg != nil && cfg.Enabled
}

// StPublishEvidence verifies and stores a signed release evidence envelope.
// Upload is permissionless at the HTTP layer because possession of the
// configured per-operator artifact key is the authorization. Chain,
// deployment, policy namespace and signer are all checked before MinIO sees
// any bytes. Kinds without a history index are published only by their own
// operator paths (client-key registration and observation), so an upload's
// receipt always names both of its routes.
func StPublishEvidence(ctx context.Context, encoded []byte) (*startifact.Published, error) {
	cfg := stConfig()
	if cfg == nil || !cfg.Enabled || cfg.ArtifactKey == nil {
		return nil, fmt.Errorf("st release evidence is unavailable")
	}
	var envelope startifact.EvidenceEnvelope
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		return nil, fmt.Errorf("invalid evidence JSON: %w", err)
	}
	if !startifact.EvidenceHistoryIndexed(envelope.Kind) {
		return nil, fmt.Errorf("evidence kind %q is published only by its operator path", envelope.Kind)
	}
	if err := startifact.VerifyEvidence(&envelope); err != nil {
		return nil, err
	}
	wantSigner := crypto.PubkeyToAddress(cfg.ArtifactKey.PublicKey)
	if envelope.Signer != wantSigner || envelope.ChainID != cfg.ChainId || envelope.Netuid != uint16(cfg.Netuid) || envelope.DeploymentID != cfg.DeploymentId || !strings.EqualFold(envelope.GenesisHash, fmt.Sprintf("0x%x", cfg.GenesisHash)) {
		return nil, fmt.Errorf("evidence identity or signer does not match this operator")
	}
	store, ok := server.LoadBlobStore()
	if !ok {
		return nil, fmt.Errorf("st release evidence store is unavailable")
	}
	return startifact.PublishEvidence(ctx, store, &envelope)
}

func stParseHex32(value string) ([32]byte, error) {
	var out [32]byte
	cleaned := strings.TrimPrefix(strings.TrimSpace(value), "0x")
	raw, err := hex.DecodeString(cleaned)
	if err != nil {
		return out, err
	}
	if len(raw) != 32 {
		return out, fmt.Errorf("expected 32 bytes, got %d", len(raw))
	}
	copy(out[:], raw)
	return out, nil
}

// Each validator hotkey is a distinct nonzero 32-byte sr25519 public key in
// 0x-hex.
func stParseValidatorHotkeys(values []string) ([][32]byte, error) {
	hotkeys := [][32]byte{}
	for _, value := range values {
		hotkey, err := stParseHex32(value)
		if err != nil {
			return nil, err
		}
		if hotkey == ([32]byte{}) || slices.Contains(hotkeys, hotkey) {
			return nil, fmt.Errorf("hotkey %s is zero or repeated", value)
		}
		hotkeys = append(hotkeys, hotkey)
	}
	return hotkeys, nil
}

func stParsePrivateKey(value string) (*ecdsa.PrivateKey, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(value), "0x")
	key, err := crypto.HexToECDSA(cleaned)
	if err != nil {
		return nil, errors.New("not a private key in hex")
	}
	return key, nil
}

// ---------------------------------------------------------------------------
// StClient — the swappable chain client
// ---------------------------------------------------------------------------

// StEpochState is the contract epoch machine plus the chain head, read in
// one pass. Deadline blocks for the open epoch derive from
// `EpochStartBlock + TEpochBlocks + <window>`.
type StEpochState struct {
	Epoch                uint64
	PendingEpoch         uint64
	EpochStartBlock      uint64
	TEpochBlocks         uint64
	CommitWindowBlocks   uint64
	TrailsWindowBlocks   uint64
	FinalizeOffsetBlocks uint64
	CloseGraceBlocks     uint64
	HeadBlock            uint64
	HeadBlockTime        time.Time
}

// StPoolState is the per-(epoch, noId) contract state used for publish
// idempotency and reconciliation.
type StPoolState struct {
	// CommittedRoot is noCommit[e][noId].payoutRoot (zero when uncommitted).
	CommittedRoot [32]byte
	// Finalized is finalized[e].
	Finalized bool
	// PoolTotalRao is poolTotal[e][noId] (zero until finalized).
	PoolTotalRao *big.Int
	// ClaimedRao is claimedMiner[e][noId].
	ClaimedRao   *big.Int
	ArtifactHash [32]byte
	Status       uint8
	// v0.4 (D25): the contract keeps no per-NO deposit ledger (DT/totalDT
	// dropped) — per-epoch deposits are read off the mirrored Deposited event
	// log via model.SumStDepositedRao, never from contract state here.
}

type StFleetBindingState struct {
	Active         bool
	FleetId        [32]byte
	Hotkey         [32]byte
	ClientKey      [32]byte
	CommitmentHash [32]byte
	Generation     uint64
	ValidFrom      uint64
	ValidTo        uint64
	CleanedAtEpoch uint64
	Uid            uint16
	Cleaned        bool
	// Epoch8Window: the coordinator answered the client unbound for epoch 8,
	// and the binding is its epoch 8 late-binding window binding
	// (stEpoch8BindingsAt), which epoch 8's provider rows treat apart
	// (st_late_binding_epoch8.go).
	Epoch8Window bool
}

// StClient is the single swappable interface behind which all subtensor
// coordination happens (PLAN.md §6). The core implementation is ethclient +
// sn/stabi with ordered rpc failover; tests stub it via SetStClient.
type StClient interface {
	// Epoch reads the contract epoch machine + chain head.
	Epoch(ctx context.Context) (*StEpochState, error)
	// PendingEpoch reads pendingEpoch() — the epoch the chain is actually
	// in, ignoring unrolled lazy state.
	PendingEpoch(ctx context.Context) (uint64, error)
	// EpochCloseBlock reads epochCloseBlock(e) — the intended boundary of a
	// rolled (closed) epoch; 0 when the roll has not reached e yet.
	EpochCloseBlock(ctx context.Context, epoch uint64) (uint64, error)
	// PayoutEpochAuthority authenticates the closed epoch's retained policy
	// and exact canonical window independently of current local policy files.
	PayoutEpochAuthority(ctx context.Context, epoch uint64) (*StPayoutEpochAuthority, error)
	// BlockTime reads a mined block header's timestamp.
	BlockTime(ctx context.Context, block uint64) (time.Time, error)
	// FinalizedHead is the only head accepted by the event index and epoch
	// scheduler. The hash is persisted with the next-block checkpoint.
	FinalizedHead(ctx context.Context) (number uint64, hash [32]byte, blockTime time.Time, err error)
	BlockHash(ctx context.Context, block uint64) ([32]byte, error)
	// BlockHashes reads exact EVM-RPC block identities in bounded batches and
	// preserves input order. Local Ethereum header recomputation is not an
	// accepted substitute on Subtensor's synthetic EVM.
	BlockHashes(ctx context.Context, blocks []uint64) ([][32]byte, error)
	// RollEpochs pokes the permissionless rollEpochs() (ops key).
	RollEpochs(ctx context.Context) (txHash string, err error)
	CloseOperatorEpoch(ctx context.Context, epoch uint64, noId uint64) (txHash string, err error)
	DeferMissedEmission(ctx context.Context, epoch uint64, noId uint64) (txHash string, err error)
	// DepositPush stages alphaRao from this NO's scoped deposit signer mirror
	// into its unique coordinator-owned deposit-hotkey position. No other NO
	// can consume that position.
	DepositPush(ctx context.Context, epoch uint64, alphaRao *big.Int) (txHash string, err error)
	// DepositCredit atomically moves exactly alphaRao from that isolated
	// position into the immutable reserve and attributes it to noId.
	DepositCredit(ctx context.Context, epoch uint64, noId uint64, alphaRao *big.Int) (txHash string, err error)
	// UnaccountedStakeRao reads alpha staged on the configured deposit hotkey
	// but not yet moved into the immutable reserve.
	UnaccountedStakeRao(ctx context.Context) (*big.Int, error)
	// BuybackTotal reads buybackTotal() — the cumulative α (rao) ever
	// deposited into the contract, monotone across sweeps and claims.
	BuybackTotal(ctx context.Context) (*big.Int, error)
	// CommitPayoutRoot calls commitOperator(e, noId, root, off) (ops key).
	CommitPayoutRoot(ctx context.Context, epoch uint64, noId uint64, root [32]byte, off []byte) (txHash string, err error)
	// FinalizeEpoch calls the permissionless finalizeEpoch(e) (ops key).
	FinalizeEpoch(ctx context.Context, epoch uint64) (txHash string, err error)
	// NextFinalizeEpoch reads nextFinalizeEpoch (finalize is in-order).
	NextFinalizeEpoch(ctx context.Context) (uint64, error)
	// SyncEvents reads + decodes the contract logs in [fromBlock, toBlock]
	// (bounded ranges — SP-4) and returns the next high-water block.
	SyncEvents(ctx context.Context, fromBlock uint64, toBlock uint64) ([]*model.StChainEvent, uint64, error)
	// PoolState reads the per-(epoch, noId) settlement state.
	PoolState(ctx context.Context, epoch uint64, noId uint64) (*StPoolState, error)
	BindingAt(ctx context.Context, clientId [16]byte, epoch uint64) (*StFleetBindingState, error)
	// Reads every client at both finalized epoch boundaries in bounded JSON-RPC
	// batches. A binding active at either boundary is active for payout
	// exclusion across the complete closed epoch.
	BindingsAt(ctx context.Context, clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error)
	// FleetBoundEvents reads the coordinator's FleetBound logs in one inclusive
	// block range as mirror rows (st_head_exclusion.go).
	FleetBoundEvents(ctx context.Context, fromBlock uint64, toBlock uint64) ([]*model.StChainEvent, error)
	EpochDeposit(ctx context.Context, epoch uint64, noId uint64) (*big.Int, error)
	ConvictionBeforeEpoch(ctx context.Context, epoch uint64, noId uint64) (*big.Int, error)
}

// stClientInstance, when set, overrides the core client (for tests).
var stClientInstance StClient

// Only tests call this. It first waits for a close horizon report that is still
// reading: the report outlives the sync turn that started it, and it reads the
// client and the test's database (stCloseHorizonMetrics).
func SetStClient(client StClient) {
	Testing_WaitStCloseHorizonReport()
	stClientInstance = client
}

// Installs the release client the API builds from st.yml, for cfg, so a test
// in another package reaches actual chain reads against its own synthetic
// endpoint. The returned function closes its dialed clients and removes it.
func Testing_SetCoreStClient(cfg *StConfig) func() {
	client := &CoreStClient{cfg: cfg, coordinator: stabi.NewSTCoordinator(), clients: map[string]*ethclient.Client{}, clientKeyRegistrations: newStClientKeyRegistrationCohorts(0)}
	SetStClient(client)
	return func() {
		SetStClient(nil)
		client.stateLock.Lock()
		defer client.stateLock.Unlock()
		for _, rpcClient := range client.clients {
			rpcClient.Close()
		}
	}
}

var coreStClientFromConfig = sync.OnceValue(func() StClient {
	cfg := stConfig()
	if cfg == nil {
		return nil
	}
	return &CoreStClient{
		cfg:         cfg,
		st:          stabi.NewSTSubnet(), // legacy decoder only; never selected for release writes
		coordinator: stabi.NewSTCoordinator(),
		vault:       stabi.NewSTSettlementVault(),
		reserve:     stabi.NewSTReserveSink(),
		clients:     map[string]*ethclient.Client{},
	}
})

// stClient returns the active StClient, or nil when the subsystem is not
// configured.
func stClient() StClient {
	if stClientInstance != nil {
		return stClientInstance
	}
	return coreStClientFromConfig()
}

// CoreStClient implements StClient over ethclient + sn/stabi, trying the
// configured rpc urls in order per call (§11.1 ordered failover).
type CoreStClient struct {
	cfg         *StConfig
	st          *stabi.STSubnet
	coordinator *stabi.STCoordinator
	vault       *stabi.STSettlementVault
	reserve     *stabi.STReserveSink

	stateLock sync.Mutex
	// clients caches one dialed (chain-id-verified) client per rpc url
	clients   map[string]*ethclient.Client
	readHooks stRpcReadHooks
	// Zero selects stClientKeyAuthorityAttemptBudget. Tests shorten the bound
	// on one endpoint's client-key read; it never changes what is verified.
	clientKeyAttemptBudget time.Duration
	// With client_key_rpc_urls: which endpoint answers client-key authority
	// reads, and what it must show. Created on first use with the defaults
	// (clientKeyEndpoints).
	clientKeyChain *stClientKeyEndpoints
	// Tests replace what pays for a demand deposit (st_demand.go), so a funding
	// decision is exercised without its chains, the two steps before it that
	// reach the database, settling the deposit key's earlier transactions and
	// reading a retained staging intent, and the sweep's hold on a conversion.
	demandPayer    stDemandPayer
	demandSettle   func(context.Context) error
	demandRetained func(context.Context, uint64, *big.Int) (bool, error)
	demandHold     func(context.Context) (string, error)
	// Tests inject only the independent public authority bytes and the actual
	// signer boundary; neither hook skips policy or durable reservation checks.
	gasAuthority      func(context.Context) ([]byte, error)
	gasNow            func() time.Time
	transactionSigner func(context.Context, *types.Transaction, types.Signer, *ecdsa.PrivateKey) (*types.Transaction, error)
	// One bounded registration owner is reused by every authenticated dispatch.
	clientKeyRegistrations *stClientKeyRegistrationCohorts
	// Only the claim relay's own client has this (sn_claim_relay_chain.go).
	claimRelay *stClaimRelayEngine
}

// client returns a dialed, chain-id-verified client for one rpc url.
func (self *CoreStClient) client(ctx context.Context, url string) (*ethclient.Client, error) {
	self.stateLock.Lock()
	client, ok := self.clients[url]
	self.stateLock.Unlock()
	if ok {
		return client, nil
	}

	dialCtx, cancel := context.WithTimeout(ctx, stDialTimeout)
	defer cancel()
	client, err := ethclient.DialContext(dialCtx, url)
	if err != nil {
		return nil, err
	}
	chainId, err := client.ChainID(dialCtx)
	if err != nil {
		client.Close()
		return nil, err
	}
	if chainId.Cmp(new(big.Int).SetUint64(self.cfg.ChainId)) != 0 {
		client.Close()
		return nil, fmt.Errorf("rpc %s reports chain id %s, st.yml expects %d", url, chainId, self.cfg.ChainId)
	}

	self.stateLock.Lock()
	if existing, ok := self.clients[url]; ok {
		// another goroutine won the dial race
		client.Close()
		client = existing
	} else {
		self.clients[url] = client
	}
	self.stateLock.Unlock()
	return client, nil
}

// dropClient forgets a cached client after a transport-level failure so the
// next call re-dials.
func (self *CoreStClient) dropClient(url string, client *ethclient.Client) {
	self.stateLock.Lock()
	if self.clients[url] == client {
		delete(self.clients, url)
	}
	self.stateLock.Unlock()
	client.Close()
}

// eachRpc runs op against each rpc url in order until one succeeds. Safe
// for reads and idempotent probes; sends acquire a single endpoint instead
// (see send) so a transaction is never broadcast twice.
func (self *CoreStClient) eachRpc(ctx context.Context, op func(context.Context, *ethclient.Client) error) error {
	if self == nil || self.cfg == nil {
		return errors.New("st: RPC read owner is absent")
	}
	return self.eachRpcUrls(ctx, self.cfg.RpcUrls, op)
}

// Performs one contract read at a caller-selected canonical block with RPC
// failover. Callers assembling a snapshot reuse one block across every field.
func stViewAtBlock[T any](self *CoreStClient, ctx context.Context, address common.Address, block uint64, calldata []byte, unpack func([]byte) (T, error)) (T, error) {
	var out T
	err := self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		defer cancel()
		bound := bind.NewBoundContract(address, abi.ABI{}, client, client, client)
		value, err := bind.Call(bound, &bind.CallOpts{Context: callCtx, BlockNumber: new(big.Int).SetUint64(block)}, calldata, unpack)
		if err != nil {
			return err
		}
		out = value
		return nil
	})
	return out, err
}

// Performs one contract read at a freshly selected finalized block.
func stView[T any](self *CoreStClient, ctx context.Context, calldata []byte, unpack func([]byte) (T, error)) (T, error) {
	return stViewAt(self, ctx, self.cfg.ContractAddress, calldata, unpack)
}

// Selects one finalized block before delegating the actual contract read.
func stViewAt[T any](self *CoreStClient, ctx context.Context, address common.Address, calldata []byte, unpack func([]byte) (T, error)) (T, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		var out T
		return out, err
	}
	defer stopRead()
	finalized, err := self.finalizedBlock(ctx)
	if err != nil {
		var out T
		return out, fmt.Errorf("finalized read head: %w", err)
	}
	return stViewAtBlock(self, ctx, address, finalized.Number, calldata, unpack)
}

// stRPCBlockIdentity is the explicit identity domain returned by
// eth_getBlockByNumber. go-ethereum's Header.Hash recomputes a different hash
// on Subtensor's synthetic EVM and therefore must not be used for canonical
// receipt, log, or checkpoint comparisons.
type stRPCBlockIdentity struct {
	Number    string `json:"number"`
	Hash      string `json:"hash"`
	Timestamp string `json:"timestamp"`
}

// stBlockIdentity is one decoded EVM-RPC block number/hash/time tuple.
type stBlockIdentity struct {
	Number uint64
	Hash   [32]byte
	Time   time.Time
}

// decodeStRPCBlockIdentity validates an explicit RPC block and, when given,
// its requested numbered selector.
func decodeStRPCBlockIdentity(block *stRPCBlockIdentity, requested *uint64) (*stBlockIdentity, error) {
	if block == nil {
		return nil, errors.New("empty EVM RPC block")
	}
	number, err := hexutil.DecodeUint64(block.Number)
	if err != nil {
		return nil, fmt.Errorf("invalid EVM RPC block number %q: %w", block.Number, err)
	}
	if requested != nil && number != *requested {
		return nil, fmt.Errorf("EVM RPC block number %d does not match requested %d", number, *requested)
	}
	hashBytes, err := hexutil.Decode(block.Hash)
	if err != nil || len(hashBytes) != 32 {
		return nil, fmt.Errorf("invalid EVM RPC block hash %q", block.Hash)
	}
	var hash [32]byte
	copy(hash[:], hashBytes)
	if hash == ([32]byte{}) {
		return nil, errors.New("EVM RPC block hash is zero")
	}
	timestamp, err := hexutil.DecodeUint64(block.Timestamp)
	if err != nil || timestamp > math.MaxInt64 {
		return nil, fmt.Errorf("invalid EVM RPC block timestamp %q", block.Timestamp)
	}
	return &stBlockIdentity{Number: number, Hash: hash, Time: time.Unix(int64(timestamp), 0).UTC()}, nil
}

// readStRPCBlockIdentity reads one explicit block identity from an already
// selected endpoint.
func readStRPCBlockIdentity(ctx context.Context, client *ethclient.Client, selector string, requested *uint64) (*stBlockIdentity, error) {
	if client == nil || strings.TrimSpace(selector) == "" {
		return nil, errors.New("EVM RPC block reader is unavailable")
	}
	var block *stRPCBlockIdentity
	if err := client.Client().CallContext(ctx, &block, "eth_getBlockByNumber", selector, false); err != nil {
		return nil, err
	}
	return decodeStRPCBlockIdentity(block, requested)
}

// Reads the latest finalized block identity with RPC failover.
func (self *CoreStClient) finalizedBlock(ctx context.Context) (*stBlockIdentity, error) {
	var block *stBlockIdentity
	err := self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		defer cancel()
		value, err := readStRPCBlockIdentity(callCtx, client, rpc.FinalizedBlockNumber.String(), nil)
		if err != nil {
			return err
		}
		block = value
		return nil
	})
	return block, err
}

var errStReplaceTransaction = errors.New("st: replace transaction")
var errStTransactionAttemptLimit = errors.New("st: durable transaction attempt allowance exhausted; original attempts retained")

func stBigIntString(v *big.Int) *string {
	if v == nil {
		return nil
	}
	s := v.String()
	return &s
}

func stStoredBigInt(v *string) *big.Int {
	if v == nil {
		return nil
	}
	n, ok := new(big.Int).SetString(*v, 10)
	if !ok || n.Sign() < 0 {
		return nil
	}
	return n
}

// stReplacementFee returns max(suggested, ceil(previous*9/8)).  Ethereum
// clients normally require at least a 10% bump; 12.5% is deterministic and
// leaves a small margin while remaining bounded by stTxMaxAttempts.
func stReplacementFee(previous *string, suggested *big.Int) *big.Int {
	result := new(big.Int)
	if suggested != nil {
		result.Set(suggested)
	}
	if old := stStoredBigInt(previous); old != nil {
		bumped := new(big.Int).Mul(old, big.NewInt(9))
		bumped.Add(bumped, big.NewInt(7))
		bumped.Div(bumped, big.NewInt(8))
		if result.Cmp(bumped) < 0 {
			result.Set(bumped)
		}
	}
	return result
}

// Selects immutable execution calldata or the zero-value self-transaction used
// to retire an obsolete deployment nonce. A cancellation never targets the old
// coordinator and needs exactly the intrinsic transfer gas.
func stTransactionAttemptPayload(intent *model.StTransactionIntent, from common.Address, kind string) (common.Address, []byte, uint64, error) {
	if intent == nil {
		return common.Address{}, nil, 0, fmt.Errorf("st: transaction intent is nil")
	}
	if kind == model.StTxAttemptCancellation {
		return from, nil, 21_000, nil
	}
	if kind != model.StTxAttemptExecution {
		return common.Address{}, nil, 0, fmt.Errorf("st: unsupported transaction attempt kind %q", kind)
	}
	return common.HexToAddress(intent.ToAddress), append([]byte(nil), intent.Calldata...), 0, nil
}

func (self *CoreStClient) buildTransactionAttempt(
	ctx context.Context,
	client *ethclient.Client,
	key *ecdsa.PrivateKey,
	intent *model.StTransactionIntent,
	previous *model.StTransactionAttempt,
	kind string,
) (*model.StTransactionAttempt, error) {
	if intent == nil || intent.AttemptCount < 0 {
		return nil, errors.New("st: transaction intent is absent or invalid")
	}
	// Recheck at the construction boundary: another worker can consume the
	// last attempt after the wait loop admitted a replacement. Cancellation
	// shares this original allowance and never authorizes a fourth signature.
	if intent.AttemptCount >= stTxMaxAttempts || previous != nil && previous.Attempt >= stTxMaxAttempts {
		return nil, errStTransactionAttemptLimit
	}
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	from := crypto.PubkeyToAddress(key.PublicKey)
	if !strings.EqualFold(from.Hex(), intent.FromAddress) {
		return nil, fmt.Errorf("st: signing key address %s does not own intent account %s", from.Hex(), intent.FromAddress)
	}
	gasPolicy, gasAuthority, err := self.operatorGasAdmission(ctx, from)
	if err != nil {
		return nil, err
	}
	if gasPolicy != nil {
		pending, err := model.GetPendingStTransactionGasReservation(ctx, intent.IntentId)
		if err != nil {
			return nil, err
		}
		if pending != nil {
			return self.signReservedStTransaction(ctx, client, key, intent, kind, pending, gasPolicy, gasAuthority)
		}
	}
	if err := self.validateDepositAttempt(ctx, client, intent, kind, false); err != nil {
		return nil, err
	}
	to, calldata, gasLimit, err := stTransactionAttemptPayload(intent, from, kind)
	if err != nil {
		return nil, err
	}
	chainId := new(big.Int).SetUint64(intent.ChainId)
	envelope, err := self.transactionEnvelope(ctx, client, intent, from, to, calldata, gasLimit, previous, kind, gasPolicy)
	if err != nil {
		return nil, err
	}
	unsigned := envelope.transaction(chainId, intent.Nonce, to, calldata)
	attempt := &model.StTransactionAttempt{
		IntentId: intent.IntentId, Attempt: intent.AttemptCount + 1, Kind: kind, GasLimit: envelope.gasLimit,
	}
	if envelope.legacy {
		attempt.GasPrice = stBigIntString(envelope.price)
	} else {
		attempt.GasTipCap, attempt.GasFeeCap = stBigIntString(envelope.tip), stBigIntString(envelope.fee)
	}
	if err := stPayoutAdmission(ctx, self.cfg); err != nil {
		return nil, err
	}
	if gasPolicy != nil {
		reservation, err := model.ReserveStTransactionGasAttempt(ctx, gasPolicy, gasAuthority, intent.IntentId, attempt.Attempt, kind, unsigned)
		if err != nil {
			return nil, err
		}
		return self.signReservedStTransaction(ctx, client, key, intent, kind, reservation, gasPolicy, gasAuthority)
	}
	signed, err := types.SignTx(unsigned, types.LatestSignerForChainID(chainId), key)
	if err != nil {
		return nil, fmt.Errorf("st: sign transaction: %w", err)
	}
	raw, err := signed.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("st: encode signed transaction: %w", err)
	}
	attempt.TxHash = strings.ToLower(signed.Hash().Hex())
	attempt.RawTransaction = raw
	stored := model.AddStTransactionAttempt(ctx, attempt) // durable before broadcast
	if stored == nil {
		return nil, fmt.Errorf("st: transaction intent became terminal before attempt %d was stored", attempt.Attempt)
	}
	return stored, nil
}

// stTransactionEnvelope is one attempt's gas limit and fees, which do not
// depend on its nonce.
type stTransactionEnvelope struct {
	gasLimit uint64
	legacy   bool
	price    *big.Int
	tip, fee *big.Int
}

// transactionEnvelope sizes and prices an attempt of intent, which sends
// calldata to `to` from `from`. Its gas limit is gasLimit when given (a
// cancellation's intrinsic gas), a replacement's earlier limit, or the
// estimate plus 20%, and never below the stake-move floor as the operator gas
// policy caps it. A replacement's fees are bumped.
func (self *CoreStClient) transactionEnvelope(ctx context.Context, client *ethclient.Client, intent *model.StTransactionIntent, from, to common.Address, calldata []byte, gasLimit uint64, previous *model.StTransactionAttempt, kind string, gasPolicy *server.StOperatorGasPolicy) (*stTransactionEnvelope, error) {
	if gasLimit != 0 {
		// intrinsic gas was selected by the cancellation payload
	} else if previous != nil {
		gasLimit = previous.GasLimit
	} else {
		gasLimit = self.claimRelay.plannedGasLimit(calldata)
	}
	estimate := gasLimit == 0 && previous == nil
	forceLegacy := previous != nil && previous.GasPrice != nil
	var prepared *stTransactionFeePreparation
	err := self.readTransactionRpc(ctx, client, func(ctx context.Context) error {
		var err error
		prepared, err = readStTransactionFeePreparation(ctx, client, from, to, calldata, estimate, forceLegacy)
		return err
	})
	if err != nil {
		return nil, err
	}
	if estimate {
		if gasLimit, err = stEstimatedGasLimit(prepared.estimatedGas); err != nil {
			return nil, err
		}
	}
	envelope := &stTransactionEnvelope{legacy: prepared.legacy}
	feeCap := prepared.fee
	if prepared.legacy {
		envelope.price = prepared.fee
		if previous != nil {
			envelope.price = stReplacementFee(previous.GasPrice, self.claimRelay.replacementQuote(envelope.price))
		}
		feeCap = envelope.price
	} else {
		envelope.tip = prepared.fee
		envelope.fee = new(big.Int).Mul(prepared.header.BaseFee, big.NewInt(2))
		envelope.fee.Add(envelope.fee, envelope.tip)
		if self.claimRelay != nil {
			envelope.fee = snClaimRelayFeeCap(prepared.header.BaseFee, envelope.tip)
		}
		if previous != nil {
			envelope.tip = stReplacementFee(previous.GasTipCap, self.claimRelay.replacementQuote(envelope.tip))
			envelope.fee = stReplacementFee(previous.GasFeeCap, self.claimRelay.replacementQuote(envelope.fee))
			if envelope.fee.Cmp(envelope.tip) < 0 {
				envelope.fee.Set(envelope.tip)
			}
		}
		feeCap = envelope.fee
	}
	// A stake move is never signed below its floor, whatever its estimate or
	// an earlier attempt's limit. The floor is capped at the gas the operator
	// gas policy still accepts at this fee cap: its maximum_gas, and what the
	// liability that the operation's and the scope's other nonces leave
	// covers. The floor alone therefore never makes the policy refuse an
	// attempt that the estimate's limit would pass.
	floor := self.stakeMoveGasFloor(to, calldata, kind)
	if gasPolicy != nil && floor != 0 {
		operation, lifetime, err := model.StOperatorGasRemainingLiability(ctx, gasPolicy, intent.LogicalKey, intent.IntentId)
		if err != nil {
			return nil, err
		}
		accepted := min(gasPolicy.MaximumGas, stGasCoveredBy(operation, feeCap), stGasCoveredBy(lifetime, feeCap))
		floor = min(floor, accepted)
		if previous != nil && gasLimit > accepted {
			// The earlier limit, such as a floor capped at the earlier fee, no
			// longer fits at the bumped fee. The replacement is sized as a
			// first attempt is: by its estimate and the floor capped anew.
			err := self.readTransactionRpc(ctx, client, func(ctx context.Context) error {
				var err error
				prepared, err = readStTransactionFeePreparation(ctx, client, from, to, calldata, true, forceLegacy)
				return err
			})
			if err != nil {
				return nil, err
			}
			if gasLimit, err = stEstimatedGasLimit(prepared.estimatedGas); err != nil {
				return nil, err
			}
		}
	}
	envelope.gasLimit = max(gasLimit, floor)
	return envelope, nil
}

// stEstimatedGasLimit is the gas limit of an estimate: the estimate plus 20%.
func stEstimatedGasLimit(estimated uint64) (uint64, error) {
	// A stable 20% margin avoids a replacement changing gas limit because
	// unrelated state shifted between attempts.
	if estimated > ^uint64(0)/6*5 {
		return 0, fmt.Errorf("st: estimated gas overflows safety margin")
	}
	return estimated + (estimated+4)/5, nil
}

// stGasCoveredBy is the most gas a liability in wei covers at a fee cap, and 0
// for a fee cap the policy refuses anyway.
func stGasCoveredBy(liability *big.Int, feeCap *big.Int) uint64 {
	if feeCap == nil || feeCap.Sign() <= 0 {
		return 0
	}
	covered := new(big.Int).Quo(liability, feeCap)
	if !covered.IsUint64() {
		return math.MaxUint64
	}
	return covered.Uint64()
}

// transaction is the envelope's unsigned transaction at nonce.
func (self *stTransactionEnvelope) transaction(chainId *big.Int, nonce uint64, to common.Address, calldata []byte) *types.Transaction {
	if self.legacy {
		return types.NewTx(&types.LegacyTx{
			Nonce: nonce, To: &to, Gas: self.gasLimit, GasPrice: self.price,
			Value: new(big.Int), Data: append([]byte(nil), calldata...),
		})
	}
	return types.NewTx(&types.DynamicFeeTx{
		ChainID: chainId, Nonce: nonce, To: &to, Gas: self.gasLimit,
		GasTipCap: self.tip, GasFeeCap: self.fee, Value: new(big.Int),
		Data: append([]byte(nil), calldata...),
	})
}

func stDecodeStoredTransaction(attempt *model.StTransactionAttempt) (*types.Transaction, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(attempt.RawTransaction); err != nil {
		return nil, fmt.Errorf("decode stored transaction %s: %w", attempt.TxHash, err)
	}
	if !strings.EqualFold(tx.Hash().Hex(), attempt.TxHash) {
		return nil, fmt.Errorf("stored transaction hash mismatch for attempt %d", attempt.Attempt)
	}
	return &tx, nil
}

func stAmbiguousBroadcastError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "already known") || strings.Contains(s, "known transaction") ||
		strings.Contains(s, "nonce too low") || strings.Contains(s, "replacement transaction underpriced")
}

func (self *CoreStClient) broadcastStoredAttempt(
	ctx context.Context,
	client *ethclient.Client,
	intent *model.StTransactionIntent,
	attempt *model.StTransactionAttempt,
) error {
	if policy, authority, err := self.operatorGasAdmission(ctx, common.HexToAddress(intent.FromAddress)); err != nil {
		return err
	} else if policy != nil {
		if err := model.ValidateStTransactionGasBroadcast(ctx, policy, authority, intent.IntentId, attempt); err != nil {
			return fmt.Errorf("%w: %w", model.ErrStOperatorGasAllowance, err)
		}
	}
	tx, err := stDecodeStoredTransaction(attempt)
	if err != nil {
		// Invalid local bytes have not consumed the account nonce. Keep the
		// intent nonterminal so a same-nonce replacement can repair the row.
		model.MarkStTransactionUncertain(ctx, intent.IntentId, attempt.Attempt, err)
		return err
	}
	sendCtx, cancel := context.WithTimeout(ctx, stSendTimeout)
	defer cancel()
	err = client.SendTransaction(sendCtx, tx)
	if err != nil && !stAmbiguousBroadcastError(err) {
		model.MarkStTransactionUncertain(ctx, intent.IntentId, attempt.Attempt, err)
		return fmt.Errorf("st: broadcast %s is uncertain: %w", attempt.TxHash, err)
	}
	model.MarkStTransactionBroadcast(ctx, intent.IntentId, attempt.Attempt)
	return nil
}

// Checks every same-nonce candidate once. A receipt is not a decision boundary:
// its block must be finalized and its inclusion hash must remain canonical.
func (self *CoreStClient) observeTransactionAttempts(
	ctx context.Context,
	client *ethclient.Client,
	intent *model.StTransactionIntent,
	attempts []*model.StTransactionAttempt,
) (terminal bool, receiptPending bool, txHash string, observationErr error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return false, false, "", err
	}
	defer stopRead()
	var lastErr error
	for _, attempt := range attempts {
		hash := common.HexToHash(attempt.TxHash)
		observation, err := self.readTransactionReceipt(ctx, client, hash)
		if observation != nil && observation.receipt != nil && ctx.Err() == nil {
			// A valid inclusion remains useful even when finality is unknown.
			// This provisional fact never grants a replacement or new nonce.
			receipt := observation.receipt
			inclusionBlock := receipt.BlockNumber.Uint64()
			inclusionHash := strings.ToLower(receipt.BlockHash.Hex())
			model.MarkStTransactionMined(ctx, intent.IntentId, attempt.Attempt, attempt.TxHash, inclusionBlock, inclusionHash)
			attempt.Status, attempt.InclusionBlock, attempt.InclusionHash = model.StTxMined, &inclusionBlock, &inclusionHash
		}
		if err != nil {
			if observation != nil && observation.receipt != nil {
				receiptPending = true
			}
			lastErr = errors.Join(lastErr, err)
			continue
		}
		receipt := observation.receipt
		if receipt == nil {
			if attempt.InclusionBlock != nil && attempt.InclusionHash != nil {
				orphanErr := &stOrphanedTransactionReceiptError{message: fmt.Sprintf("st: receipt %s disappeared before finality", attempt.TxHash)}
				model.MarkStTransactionOrphaned(ctx, intent.IntentId, attempt.Attempt, attempt.TxHash,
					*attempt.InclusionBlock, *attempt.InclusionHash, orphanErr)
				attempt.Status = model.StTxUncertain
				attempt.InclusionBlock, attempt.InclusionHash = nil, nil
				lastErr = errors.Join(lastErr, orphanErr)
			}
			continue
		}
		if observation.orphaned {
			err = &stOrphanedTransactionReceiptError{message: fmt.Sprintf("st: receipt %s was orphaned before finality", attempt.TxHash)}
			model.MarkStTransactionOrphaned(ctx, intent.IntentId, attempt.Attempt, attempt.TxHash,
				receipt.BlockNumber.Uint64(), strings.ToLower(receipt.BlockHash.Hex()), err)
			attempt.Status = model.StTxUncertain
			attempt.InclusionBlock, attempt.InclusionHash = nil, nil
			lastErr = errors.Join(lastErr, err)
			continue
		}
		finalized := observation.finalized
		if finalized == nil {
			receiptPending = true
			continue
		}
		finalizedHash := strings.ToLower(common.BytesToHash(finalized.Hash[:]).Hex())
		if attempt.Kind == model.StTxAttemptCancellation {
			var cancelErr error
			if receipt.Status != types.ReceiptStatusSuccessful {
				cancelErr = fmt.Errorf("st: finalized cancellation %s reverted", attempt.TxHash)
			}
			model.MarkStTransactionCanceled(ctx, intent.IntentId, attempt.Attempt, attempt.TxHash,
				finalized.Number, finalizedHash, cancelErr)
			return true, false, attempt.TxHash, nil
		}
		if attempt.Kind != model.StTxAttemptExecution {
			err = fmt.Errorf("st: stored transaction %s has unknown attempt kind %q", attempt.TxHash, attempt.Kind)
			return false, true, attempt.TxHash, err
		}
		if receipt.Status != types.ReceiptStatusSuccessful {
			err = fmt.Errorf("st: finalized transaction %s reverted", attempt.TxHash)
			model.MarkStTransactionReverted(ctx, intent.IntentId, attempt.Attempt, err)
			return true, false, attempt.TxHash, err
		}
		model.MarkStTransactionFinalized(ctx, intent.IntentId, attempt.Attempt, attempt.TxHash,
			finalized.Number, finalizedHash)
		return true, false, attempt.TxHash, nil
	}
	return false, receiptPending, "", lastErr
}

// Waits until one same-nonce attempt is canonical or the bounded caller may
// create a fee replacement. Receipt observation remains reusable by the
// account-gap reconciler without sleeps or implicit broadcasts.
func (self *CoreStClient) waitFinalizedAttempt(
	ctx context.Context,
	client *ethclient.Client,
	intent *model.StTransactionIntent,
	attempts []*model.StTransactionAttempt,
) (string, error) {
	if len(attempts) == 0 {
		return "", fmt.Errorf("st: transaction intent %s has no signed attempt", intent.IntentKey)
	}
	ticker := time.NewTicker(stTxPollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		terminal, receiptPending, txHash, err := self.observeTransactionAttempts(ctx, client, intent, attempts)
		if terminal {
			return txHash, err
		}
		if err != nil {
			lastErr = err
		}

		current := attempts[0]
		// A failed receipt census says nothing about the existing signatures.
		// Only complete absence can grant a bounded fee replacement.
		if stTransactionReceiptCensusComplete(err) && ctx.Err() == nil && !receiptPending && current.Attempt < stTxMaxAttempts && time.Now().After(current.CreateTime.Add(stTxReplacementDelay)) {
			return current.TxHash, errStReplaceTransaction
		}
		select {
		case <-ctx.Done():
			lastErr = errors.Join(lastErr, ctx.Err())
			model.MarkStTransactionUncertain(context.WithoutCancel(ctx), intent.IntentId, current.Attempt, lastErr)
			return current.TxHash, fmt.Errorf("st: transaction %s finality uncertain: %w", current.TxHash, lastErr)
		case <-ticker.C:
		}
	}
}

// Drives one durable intent without allocating another nonce. Concurrent
// callers may build candidates, but the database elects one signed byte string
// and every caller broadcasts/reconciles that winner.
func (self *CoreStClient) runTransactionIntent(
	ctx context.Context,
	client *ethclient.Client,
	key *ecdsa.PrivateKey,
	intent *model.StTransactionIntent,
	desiredKind string,
	replaceImmediately bool,
) (string, error) {
	waitCtx, cancelWait := context.WithTimeout(ctx, stWaitFinalizedTimeout)
	defer cancelWait()
	var refused error
	for {
		attempts := model.GetStTransactionAttempts(ctx, intent.IntentId)
		var current *model.StTransactionAttempt
		if len(attempts) > 0 {
			current = attempts[0]
			intent.AttemptCount = current.Attempt
		}
		if current == nil {
			var err error
			current, err = self.buildTransactionAttempt(waitCtx, client, key, intent, nil, desiredKind)
			if err != nil {
				return "", err
			}
			attempts = model.GetStTransactionAttempts(ctx, intent.IntentId)
		} else if replaceImmediately && current.Kind != model.StTxAttemptCancellation && current.Status != model.StTxMined {
			if _, err := self.buildTransactionAttempt(waitCtx, client, key, intent, current, model.StTxAttemptCancellation); err != nil {
				// The operation can no longer succeed, but its cancellation
				// cannot be signed, as when the operation has spent its
				// signatures. Its latest signed attempt is broadcast again
				// below, which takes no new signature or liability; it reverts
				// and frees the nonce. A stale deployment's stored bytes target
				// the old coordinator and are not sent again.
				if intent.DeploymentKey != self.cfg.DeploymentKey() {
					return current.TxHash, err
				}
				refused = err
			}
			attempts = model.GetStTransactionAttempts(ctx, intent.IntentId)
			current = attempts[0]
		}
		if current.Status == model.StTxSigned || current.Status == model.StTxBroadcast || current.Status == model.StTxUncertain {
			// Re-broadcasting identical signed bytes is safe and repairs a node or
			// process restart that forgot its mempool while preserving the nonce.
			if err := self.broadcastStoredAttempt(waitCtx, client, intent, current); errors.Is(err, model.ErrStOperatorGasAllowance) {
				return current.TxHash, err
			}
		}
		txHash, waitErr := self.waitFinalizedAttempt(waitCtx, client, intent, attempts)
		if !errors.Is(waitErr, errStReplaceTransaction) {
			if waitErr != nil && refused != nil {
				waitErr = errors.Join(waitErr, refused)
			}
			return txHash, waitErr
		}
		current = model.GetCurrentStTransactionAttempt(ctx, intent.IntentId)
		if current == nil {
			return txHash, fmt.Errorf("st: replacement lost current attempt for intent %s", intent.IntentKey)
		}
		intent.AttemptCount = current.Attempt
		replacementKind := desiredKind
		if current.Kind == model.StTxAttemptCancellation {
			replacementKind = model.StTxAttemptCancellation
		}
		if _, err := self.buildTransactionAttempt(waitCtx, client, key, intent, current, replacementKind); err != nil {
			return txHash, err
		}
		replaceImmediately, refused = false, nil
	}
}

// A close that expired at a finalized block cannot become valid again. Retire
// its nonce through the ordinary cancellation transaction so a later defer can
// proceed without discarding the original intent or any signed attempt.
func (self *CoreStClient) expiredCloseIntent(ctx context.Context, client *ethclient.Client, intent *model.StTransactionIntent, finalized *stBlockIdentity) (bool, error) {
	if self.coordinator == nil || intent.DeploymentKey != self.cfg.DeploymentKey() ||
		!strings.EqualFold(intent.ToAddress, self.cfg.ContractAddress.Hex()) || len(intent.Calldata) != 68 {
		return false, nil
	}
	epoch := new(big.Int).SetBytes(intent.Calldata[4:36])
	noID := new(big.Int).SetBytes(intent.Calldata[36:68])
	if !bytes.Equal(intent.Calldata, self.coordinator.PackCloseOperatorEpoch(epoch, noID)) {
		return false, nil
	}
	if !epoch.IsUint64() || !noID.IsUint64() {
		return false, errors.New("st: close intent epoch/operator exceeds supported range")
	}
	logicalKey, err := stTransactionLogicalKey(self.cfg, fmt.Sprintf("close:%d:%d", epoch.Uint64(), noID.Uint64()))
	if err != nil || intent.LogicalKey != logicalKey || !strings.EqualFold(intent.CalldataHash, crypto.Keccak256Hash(intent.Calldata).Hex()) {
		return false, errors.New("st: close intent has inconsistent immutable operation identity")
	}
	if client == nil || finalized == nil || finalized.Hash == ([32]byte{}) {
		return false, errors.New("st: close intent finalized nonce boundary is absent")
	}
	// Expiry is a signing decision. Its complete policy/end read belongs to
	// the same endpoint and original canonical hash that proved this nonce.
	// A transient retry cannot replace that boundary or borrow another route.
	boundary := *finalized
	var deadline uint64
	err = self.readTransactionRpc(ctx, client, func(ctx context.Context) error {
		selector := rpc.BlockNumberOrHashWithHash(common.Hash(boundary.Hash), true)
		var policyRaw, endRaw hexutil.Bytes
		if err := client.Client().CallContext(ctx, &policyRaw, "eth_call", map[string]any{"to": self.cfg.ContractAddress, "data": hexutil.Bytes(self.coordinator.PackPolicyAt(epoch))}, selector); err != nil {
			return fmt.Errorf("st: close intent epoch policy: %w", err)
		}
		policy, err := self.coordinator.UnpackPolicyAt(policyRaw)
		if err != nil {
			return fmt.Errorf("st: close intent epoch policy: %w", err)
		}
		if err := client.Client().CallContext(ctx, &endRaw, "eth_call", map[string]any{"to": self.cfg.ContractAddress, "data": hexutil.Bytes(self.coordinator.PackEpochEndBlock(epoch))}, selector); err != nil {
			return fmt.Errorf("st: close intent epoch end: %w", err)
		}
		end, err := self.coordinator.UnpackEpochEndBlock(endRaw)
		if err != nil {
			return fmt.Errorf("st: close intent epoch end: %w", err)
		}
		if end == nil || !end.IsUint64() || end.Uint64() > math.MaxUint64-policy.CloseGraceBlocks {
			return errors.New("st: close intent deadline exceeds supported range")
		}
		closing, err := readStRPCBlockIdentity(ctx, client, hexutil.EncodeUint64(boundary.Number), &boundary.Number)
		if err != nil {
			return err
		}
		if closing.Hash != boundary.Hash {
			return errors.New("st: finalized transaction boundary changed during close expiry observation")
		}
		deadline = end.Uint64() + policy.CloseGraceBlocks
		return nil
	})
	if err != nil {
		return false, err
	}
	if boundary.Number <= deadline {
		return false, nil
	}
	glog.Infof("[st]cancel expired close intent %s nonce %d epoch %d operator %d finalized_block %d close_deadline %d", intent.IntentKey, intent.Nonce, epoch.Uint64(), noID.Uint64(), boundary.Number, deadline)
	return true, nil
}

// A deposit whose encoded deadline has finalized cannot execute in a later
// epoch. Its immutable intent is kept and its EVM nonce retired: by a
// cancellation, or, when its execution was reserved and not signed, by that
// execution signed as reserved, which reverts. Every original signed attempt
// is retained and reconciled first, and the coordinator deposit nonce is
// untouched. action, logged for an expired deposit, says what the caller does.
func (self *CoreStClient) expiredDepositIntent(intent *model.StTransactionIntent, from common.Address, finalized uint64, action string) (bool, error) {
	if self.cfg == nil || self.coordinator == nil || self.cfg.DepositKey == nil || intent == nil ||
		intent.Profile != self.cfg.Profile || intent.DeploymentId != self.cfg.DeploymentId || intent.DeploymentKey != self.cfg.DeploymentKey() || intent.ChainId != self.cfg.ChainId ||
		!strings.EqualFold(intent.GenesisHash, "0x"+hex.EncodeToString(self.cfg.GenesisHash[:])) ||
		from != crypto.PubkeyToAddress(self.cfg.DepositKey.PublicKey) || !strings.EqualFold(intent.FromAddress, from.Hex()) ||
		!strings.EqualFold(intent.ToAddress, self.cfg.ContractAddress.Hex()) || len(intent.Calldata) != 132 {
		return false, nil
	}
	noID := new(big.Int).SetBytes(intent.Calldata[4:36])
	amount := new(big.Int).SetBytes(intent.Calldata[36:68])
	nonce := new(big.Int).SetBytes(intent.Calldata[68:100])
	deadline := new(big.Int).SetBytes(intent.Calldata[100:132])
	if !noID.IsUint64() || noID.Uint64() != self.cfg.NoId || amount.Sign() <= 0 || !deadline.IsUint64() || deadline.Sign() == 0 {
		return false, nil
	}
	canonical, err := self.coordinator.TryPackDeposit(noID, amount, nonce, deadline.Uint64())
	if err != nil || !bytes.Equal(intent.Calldata, canonical) {
		return false, nil
	}
	if !strings.EqualFold(intent.CalldataHash, crypto.Keccak256Hash(intent.Calldata).Hex()) {
		return false, errors.New("st: deposit intent has inconsistent immutable calldata hash")
	}
	if finalized <= deadline.Uint64() {
		return false, nil
	}
	glog.Infof("[st]%s expired deposit intent %s nonce %d operator %d amount %s deposit_nonce %s finalized_block %d deposit_deadline %d", action, intent.IntentKey, intent.Nonce, noID.Uint64(), amount, nonce, finalized, deadline.Uint64())
	return true, nil
}

// Drains every lower account nonce before a new operation can reserve one. An
// active-deployment intent resumes its exact stored business transaction. An
// expired close or deposit, a spent v2 operation and a stale coordinator's
// intent are retired with a same-nonce self-transaction, except that an
// expired or spent execution reserved and not signed is signed as reserved and
// reverts.
func (self *CoreStClient) reconcileAccountIntents(
	ctx context.Context,
	client *ethclient.Client,
	key *ecdsa.PrivateKey,
	from common.Address,
) error {
	genesisHash := "0x" + hex.EncodeToString(self.cfg.GenesisHash[:])
	fromAddress := strings.ToLower(from.Hex())
	intents := model.GetUnresolvedStTransactionIntents(ctx, self.cfg.ChainId, genesisHash, fromAddress)
	for _, intent := range intents {
		if intent.Status == model.StTxFailed || intent.Status == model.StTxInvalid {
			return fmt.Errorf("st: unresolved legacy/invalid intent %s owns account nonce %d", intent.IntentKey, intent.Nonce)
		}
		attempts := model.GetStTransactionAttempts(ctx, intent.IntentId)
		if len(attempts) > 0 {
			terminal, receiptPending, _, observeErr := self.observeTransactionAttempts(ctx, client, intent, attempts)
			if terminal {
				if observeErr != nil && intent.DeploymentKey == self.cfg.DeploymentKey() {
					return observeErr
				}
				continue
			}
			// An advanced nonce cannot identify the winner of an incomplete
			// receipt census. Keep every attempt discoverable for the next turn.
			if !stTransactionReceiptCensusComplete(observeErr) {
				return fmt.Errorf("st: reconcile retained attempts for nonce %d: %w", intent.Nonce, observeErr)
			}
			if receiptPending {
				desiredKind := model.StTxAttemptExecution
				if intent.DeploymentKey != self.cfg.DeploymentKey() {
					desiredKind = model.StTxAttemptCancellation
				}
				_, waitErr := self.runTransactionIntent(ctx, client, key, intent, desiredKind, false)
				if waitErr != nil && intent.DeploymentKey == self.cfg.DeploymentKey() {
					return waitErr
				}
				if waitErr != nil {
					latest := model.GetStTransactionIntent(ctx, intent.LogicalKey)
					if latest == nil || (latest.Status != model.StTxFinalized && latest.Status != model.StTxReverted && latest.Status != model.StTxCanceled && latest.Status != model.StTxSuperseded) {
						return fmt.Errorf("st: reconcile stale intent %s nonce %d: %w", intent.IntentKey, intent.Nonce, waitErr)
					}
				}
				continue
			}
		}

		finalized, finalizedNonce, err := self.readFinalizedTransactionNonce(ctx, client, from)
		if err != nil {
			return fmt.Errorf("st: finalized account nonce while reconciling %d: %w", intent.Nonce, err)
		}
		if finalizedNonce > intent.Nonce {
			err := fmt.Errorf("st: account nonce %d was consumed without a known canonical attempt", intent.Nonce)
			// Receipt indexing can lag finality, or our own signature may land
			// between the census and nonce read. Signed liability remains live.
			if !model.MarkStTransactionSuperseded(ctx, intent.IntentId, err) || intent.DeploymentKey == self.cfg.DeploymentKey() {
				return err
			}
			continue
		}

		stale := intent.DeploymentKey != self.cfg.DeploymentKey()
		expiredClose, err := self.expiredCloseIntent(ctx, client, intent, finalized)
		if err != nil {
			return err
		}
		expiredDeposit, err := self.expiredDepositIntent(intent, from, finalized.Number, "retire")
		if err != nil {
			return err
		}
		spent := self.spentLedgerV2Intent(ctx, client, intent, from, finalized)
		// A staging transfer reserved and never signed before its epoch rolled.
		// Never an intent with an attempt, whose bytes may be out there.
		rolledStaging := false
		if len(attempts) == 0 {
			// A retirement already made is durable: its cancellation is signed as
			// reserved, without reading custody again (turnedDepositStaging).
			if rolledStaging, err = self.turnedDepositStaging(ctx, intent, from); err != nil {
				return err
			}
			if !rolledStaging {
				if rolledStaging, err = self.retireRolledDepositStaging(ctx, client, intent, from); err != nil {
					return err
				}
			}
		}
		retired := self.claimRelay.retiresUnsigned(attempts)
		cancelIntent := stale || expiredClose || expiredDeposit || spent || retired || rolledStaging
		desiredKind := model.StTxAttemptExecution
		if cancelIntent {
			desiredKind = model.StTxAttemptCancellation
		}
		replaceImmediately := cancelIntent
		if expiredClose || expiredDeposit || spent {
			// The process may have stopped between an execution's gas
			// reservation and its signature, and a cancellation cannot take
			// that reservation's place. The execution is signed and sent as
			// reserved: its close has expired, its deposit's deadline has
			// passed or its operation is spent, so it reverts and frees the
			// nonce. Only a fee replacement of it is the cancellation.
			pending, err := model.GetPendingStTransactionGasReservation(ctx, intent.IntentId)
			if err != nil {
				return err
			}
			if pending != nil && pending.Kind == model.StTxAttemptExecution {
				if _, err := self.buildTransactionAttempt(ctx, client, key, intent, nil, model.StTxAttemptExecution); err != nil {
					return err
				}
				replaceImmediately = false
			}
		}
		_, runErr := self.runTransactionIntent(ctx, client, key, intent, desiredKind, replaceImmediately)
		if runErr != nil && !stale {
			return runErr
		}
		if runErr != nil {
			latest := model.GetStTransactionIntent(ctx, intent.LogicalKey)
			if latest == nil || (latest.Status != model.StTxFinalized && latest.Status != model.StTxReverted && latest.Status != model.StTxCanceled && latest.Status != model.StTxSuperseded) {
				return fmt.Errorf("st: cancel stale intent %s nonce %d: %w", intent.IntentKey, intent.Nonce, runErr)
			}
		}
	}
	return nil
}

// send persists an immutable logical intent and reserves its account nonce
// before signing.  It reconciles every prior attempt after restart, performs
// bounded same-nonce fee replacement, and returns success only after canonical
// finalized inclusion.  `operation` must be stable for an idempotent logical
// call (for example root:<epoch>:<noId>).
func (self *CoreStClient) send(ctx context.Context, operation string, key *ecdsa.PrivateKey, to common.Address, calldata []byte) (string, error) {
	if operation == "" || len(operation) > 96 {
		return "", fmt.Errorf("st: invalid transaction operation key")
	}
	if _, err := stTransactionLogicalKey(self.cfg, operation); err != nil {
		return "", err
	}
	return self.sendPrepared(ctx, key, func(context.Context, *ethclient.Client) (string, common.Address, []byte, error) {
		return operation, to, calldata, nil
	})
}

// Dynamic deposit preparation runs after every lower retained account nonce
// has been reconciled. It may return an empty operation when no spend remains.
func (self *CoreStClient) sendPrepared(ctx context.Context, key *ecdsa.PrivateKey, prepare func(context.Context, *ethclient.Client) (string, common.Address, []byte, error)) (string, error) {
	if key == nil {
		return "", fmt.Errorf("st: signing key not configured in st.yml")
	}

	var client *ethclient.Client
	// The chain identity handshake is a read and shares the bounded transient
	// retry policy. Select one verified endpoint before any durable transaction
	// work; retries here never enclose preparation, signing or broadcast.
	if err := self.eachRpc(ctx, func(_ context.Context, candidate *ethclient.Client) error {
		client = candidate
		return nil
	}); err != nil {
		return "", fmt.Errorf("st: no rpc endpoint answered: %w", err)
	}

	from := crypto.PubkeyToAddress(key.PublicKey)
	if err := self.reconcileAccountIntents(ctx, client, key, from); err != nil {
		return "", err
	}
	if err := stPayoutAdmission(ctx, self.cfg); err != nil {
		return "", err
	}
	// Adopt the independently approved original history before reserving a
	// fresh nonce. Reconciliation above remains possible without new authority.
	gasPolicy, gasAuthority, err := self.operatorGasAdmission(ctx, from)
	if err != nil {
		return "", err
	}
	operation, to, calldata, err := prepare(ctx, client)
	if err != nil || operation == "" {
		return "", err
	}
	logicalKey, err := stTransactionLogicalKey(self.cfg, operation)
	if err != nil {
		return "", err
	}
	var pendingNonce uint64
	err = self.readTransactionRpc(ctx, client, func(ctx context.Context) error {
		var err error
		pendingNonce, err = client.PendingNonceAt(ctx, from)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("st: pending nonce for %s: %w", from, err)
	}
	genesisHash, fromAddress, toAddress := "0x"+hex.EncodeToString(self.cfg.GenesisHash[:]), strings.ToLower(from.Hex()), strings.ToLower(to.Hex())
	calldataHash := strings.ToLower(crypto.Keccak256Hash(calldata).Hex())
	var intent *model.StTransactionIntent
	if gasPolicy == nil {
		intent = model.ReserveStTransactionIntent(
			ctx, logicalKey, self.cfg.Profile, self.cfg.DeploymentId, self.cfg.DeploymentKey(), self.cfg.ChainId,
			genesisHash, fromAddress, toAddress, calldataHash, calldata, pendingNonce,
		)
	} else if intent, err = model.ReserveStTransactionIntentGas(ctx, gasPolicy, gasAuthority, logicalKey, self.cfg.Profile, self.cfg.DeploymentId, self.cfg.DeploymentKey(), self.cfg.ChainId,
		genesisHash, fromAddress, toAddress, calldataHash, calldata, pendingNonce, nil); errors.Is(err, model.ErrStTransactionIntentNew) {
		intent, err = self.reserveSignableIntent(ctx, client, gasPolicy, gasAuthority, logicalKey, from, to, calldata, pendingNonce)
	}
	if err != nil {
		return "", err
	}
	if intent.Status == model.StTxFinalized && intent.CurrentTxHash != nil {
		return *intent.CurrentTxHash, nil
	}
	if intent.Status == model.StTxFailed || intent.Status == model.StTxCanceled || intent.Status == model.StTxSuperseded || intent.Status == model.StTxInvalid {
		return "", fmt.Errorf("st: intent %s is terminal with status %s: %v", operation, intent.Status, intent.Error)
	}

	return self.runTransactionIntent(ctx, client, key, intent, model.StTxAttemptExecution, false)
}

// reserveSignableIntent reserves a new intent under the operator gas policy.
// Its nonce is taken only together with its first attempt's gas reservation,
// so a policy that refuses that attempt leaves no intent to hold the
// account's later sends; the attempt is then signed from the reservation. An
// intent another sender reserved first is returned as it is.
func (self *CoreStClient) reserveSignableIntent(ctx context.Context, client *ethclient.Client, gasPolicy *server.StOperatorGasPolicy, gasAuthority *server.StOperatorGasAuthority, logicalKey string, from, to common.Address, calldata []byte, pendingNonce uint64) (*model.StTransactionIntent, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	// The intent as it will be reserved, without an id yet, for the checks
	// and the sizing of an attempt.
	planned := &model.StTransactionIntent{LogicalKey: logicalKey, Profile: self.cfg.Profile, DeploymentId: self.cfg.DeploymentId, DeploymentKey: self.cfg.DeploymentKey(),
		ChainId: self.cfg.ChainId, GenesisHash: "0x" + hex.EncodeToString(self.cfg.GenesisHash[:]), FromAddress: strings.ToLower(from.Hex()), ToAddress: strings.ToLower(to.Hex()),
		CalldataHash: strings.ToLower(crypto.Keccak256Hash(calldata).Hex()), Calldata: calldata}
	if err := self.validateDepositAttempt(ctx, client, planned, model.StTxAttemptExecution, false); err != nil {
		return nil, err
	}
	envelope, err := self.transactionEnvelope(ctx, client, planned, from, to, calldata, 0, nil, model.StTxAttemptExecution, gasPolicy)
	if err != nil {
		return nil, err
	}
	if err := stPayoutAdmission(ctx, self.cfg); err != nil {
		return nil, err
	}
	chainId := new(big.Int).SetUint64(planned.ChainId)
	intent, err := model.ReserveStTransactionIntentGas(ctx, gasPolicy, gasAuthority, planned.LogicalKey, planned.Profile, planned.DeploymentId, planned.DeploymentKey, planned.ChainId,
		planned.GenesisHash, planned.FromAddress, planned.ToAddress, planned.CalldataHash, calldata, pendingNonce,
		func(nonce uint64) *types.Transaction { return envelope.transaction(chainId, nonce, to, calldata) })
	if err != nil {
		return nil, err
	}
	return intent, nil
}

// Hashing a length-framed exact deployment and operation keeps the durable key
// fixed-size without letting a signer, target, amount, or human label silently
// select a second logical transaction.
func stTransactionLogicalKey(cfg *StConfig, operation string) (string, error) {
	if cfg == nil || cfg.DeploymentKey() == "" || operation == "" || len(operation) > 96 {
		return "", fmt.Errorf("st: invalid transaction deployment or operation key")
	}
	deployment := string(cfg.DeploymentKey())
	genesisHash := "0x" + hex.EncodeToString(cfg.GenesisHash[:])
	framed := fmt.Sprintf("st-transaction-intent-v2:%d:%s:%d:%s:%d:%s", len(genesisHash), genesisHash, len(deployment), deployment, len(operation), operation)
	digest := sha256.Sum256([]byte(framed))
	return "st:v2:" + hex.EncodeToString(digest[:]), nil
}

func (self *CoreStClient) Epoch(ctx context.Context) (*StEpochState, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	head, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, fmt.Errorf("finalized head: %w", err)
	}
	block := head.Number
	if self.coordinator != nil {
		epoch, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.coordinator.PackCurrentEpoch(), self.coordinator.UnpackCurrentEpoch)
		if err != nil {
			return nil, fmt.Errorf("currentEpoch(): %w", err)
		}
		policy, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.coordinator.PackPolicyAt(epoch), self.coordinator.UnpackPolicyAt)
		if err != nil {
			return nil, fmt.Errorf("policyAt(): %w", err)
		}
		start, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.coordinator.PackEpochStartBlock(epoch), self.coordinator.UnpackEpochStartBlock)
		if err != nil {
			return nil, fmt.Errorf("epochStartBlock(): %w", err)
		}
		return &StEpochState{Epoch: epoch.Uint64(), PendingEpoch: epoch.Uint64(), EpochStartBlock: start.Uint64(),
			TEpochBlocks: policy.EpochBlocks, CommitWindowBlocks: policy.RootCommitWindowBlocks,
			TrailsWindowBlocks: policy.RootCommitWindowBlocks, FinalizeOffsetBlocks: policy.FinalizeOffsetBlocks,
			CloseGraceBlocks: policy.CloseGraceBlocks,
			HeadBlock:        head.Number, HeadBlockTime: head.Time}, nil
	}
	state := &StEpochState{}

	epoch, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackEpoch(), self.st.UnpackEpoch)
	if err != nil {
		return nil, fmt.Errorf("epoch(): %w", err)
	}
	state.Epoch = epoch.Uint64()
	pending, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackPendingEpoch(), self.st.UnpackPendingEpoch)
	if err != nil {
		return nil, fmt.Errorf("pendingEpoch(): %w", err)
	}
	state.PendingEpoch = pending.Uint64()
	if state.EpochStartBlock, err = stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackEpochStartBlock(), self.st.UnpackEpochStartBlock); err != nil {
		return nil, fmt.Errorf("epochStartBlock(): %w", err)
	}
	if state.TEpochBlocks, err = stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackTEpoch(), self.st.UnpackTEpoch); err != nil {
		return nil, fmt.Errorf("tEpoch(): %w", err)
	}
	if state.CommitWindowBlocks, err = stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackCommitWindowBlocks(), self.st.UnpackCommitWindowBlocks); err != nil {
		return nil, fmt.Errorf("commitWindowBlocks(): %w", err)
	}
	if state.TrailsWindowBlocks, err = stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackTrailsWindowBlocks(), self.st.UnpackTrailsWindowBlocks); err != nil {
		return nil, fmt.Errorf("trailsWindowBlocks(): %w", err)
	}
	if state.FinalizeOffsetBlocks, err = stViewAtBlock(self, ctx, self.cfg.ContractAddress, block, self.st.PackFinalizeOffsetBlocks(), self.st.UnpackFinalizeOffsetBlocks); err != nil {
		return nil, fmt.Errorf("finalizeOffsetBlocks(): %w", err)
	}

	state.HeadBlock, state.HeadBlockTime = head.Number, head.Time
	return state, nil
}

func (self *CoreStClient) PendingEpoch(ctx context.Context) (uint64, error) {
	if self.coordinator != nil {
		epoch, err := stViewAt(self, ctx, self.cfg.ContractAddress, self.coordinator.PackCurrentEpoch(), self.coordinator.UnpackCurrentEpoch)
		if err != nil {
			return 0, err
		}
		return epoch.Uint64(), nil
	}
	pending, err := stView(self, ctx, self.st.PackPendingEpoch(), self.st.UnpackPendingEpoch)
	if err != nil {
		return 0, err
	}
	return pending.Uint64(), nil
}

func (self *CoreStClient) EpochCloseBlock(ctx context.Context, epoch uint64) (uint64, error) {
	if self.coordinator != nil {
		end, err := stViewAt(self, ctx, self.cfg.ContractAddress, self.coordinator.PackEpochEndBlock(new(big.Int).SetUint64(epoch)), self.coordinator.UnpackEpochEndBlock)
		if err != nil {
			return 0, err
		}
		return end.Uint64(), nil
	}
	return stView(self, ctx, self.st.PackEpochCloseBlock(new(big.Int).SetUint64(epoch)), self.st.UnpackEpochCloseBlock)
}

func (self *CoreStClient) BlockTime(ctx context.Context, block uint64) (time.Time, error) {
	var blockTime time.Time
	err := self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		defer cancel()
		identity, err := readStRPCBlockIdentity(callCtx, client, hexutil.EncodeUint64(block), &block)
		if err != nil {
			return err
		}
		blockTime = identity.Time
		return nil
	})
	return blockTime, err
}

func (self *CoreStClient) FinalizedHead(ctx context.Context) (uint64, [32]byte, time.Time, error) {
	header, err := self.finalizedBlock(ctx)
	if err != nil {
		return 0, [32]byte{}, time.Time{}, err
	}
	return header.Number, header.Hash, header.Time, nil
}

func (self *CoreStClient) BlockHash(ctx context.Context, block uint64) ([32]byte, error) {
	hashes, err := self.BlockHashes(ctx, []uint64{block})
	if err != nil {
		return [32]byte{}, err
	}
	return hashes[0], nil
}

// readStRPCBlockIdentities reads numbered blocks in bounded JSON-RPC batches,
// then checks every embedded number/hash/time tuple against its input position.
func readStRPCBlockIdentities(ctx context.Context, client *ethclient.Client, blocks []uint64) ([]*stBlockIdentity, error) {
	if client == nil || len(blocks) == 0 {
		return nil, errors.New("EVM RPC block batch is unavailable")
	}
	seen := make(map[uint64]bool, len(blocks))
	for _, block := range blocks {
		if seen[block] {
			return nil, fmt.Errorf("EVM RPC block batch contains duplicate block %d", block)
		}
		seen[block] = true
	}
	identities := make([]*stBlockIdentity, len(blocks))
	for start := 0; start < len(blocks); start += stMaximumEVMRPCBatchCalls {
		end := min(start+stMaximumEVMRPCBatchCalls, len(blocks))
		raw := make([]*stRPCBlockIdentity, end-start)
		batch := make([]rpc.BatchElem, end-start)
		for index := start; index < end; index++ {
			block := blocks[index]
			batch[index-start] = rpc.BatchElem{
				Method: "eth_getBlockByNumber",
				Args:   []any{hexutil.EncodeUint64(block), false},
				Result: &raw[index-start],
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		err := client.Client().BatchCallContext(callCtx, batch)
		cancel()
		if err != nil {
			return nil, err
		}
		for index := range batch {
			absolute := start + index
			if batch[index].Error != nil {
				return nil, fmt.Errorf("EVM RPC block batch element %d: %w", absolute, batch[index].Error)
			}
			identity, err := decodeStRPCBlockIdentity(raw[index], &blocks[absolute])
			if err != nil {
				return nil, fmt.Errorf("EVM RPC block batch element %d: %w", absolute, err)
			}
			identities[absolute] = identity
		}
	}
	return identities, nil
}

// BlockHashes returns explicit EVM-RPC hashes in the same order as the
// requested unique block numbers.
func (self *CoreStClient) BlockHashes(ctx context.Context, blocks []uint64) ([][32]byte, error) {
	if len(blocks) == 0 {
		return nil, errors.New("EVM RPC block batch is empty")
	}
	var identities []*stBlockIdentity
	err := self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		values, err := readStRPCBlockIdentities(ctx, client, blocks)
		if err != nil {
			return err
		}
		identities = values
		return nil
	})
	if err != nil {
		return nil, err
	}
	hashes := make([][32]byte, len(identities))
	for index, identity := range identities {
		if identity == nil {
			return nil, fmt.Errorf("EVM RPC block batch element %d is empty", index)
		}
		hashes[index] = identity.Hash
	}
	return hashes, nil
}

func (self *CoreStClient) RollEpochs(ctx context.Context) (string, error) {
	if self.coordinator != nil {
		return "", nil // release 1.0 epochs are a pure block-clock function
	}
	return self.send(ctx, "legacy:roll", self.cfg.OpsKey, self.cfg.ContractAddress, self.st.PackRollEpochs())
}

// stV1CloseGasFloor is the least gas limit the engine signs a v1 close with,
// for stLedgerV2StakeMoveGasFloor's reason: the v1 vault's capture moves
// stake, runtime 478 admits the move with gas that grows with the vault's
// own StakingHotkeys list, and third parties can lengthen that list between
// the close's estimate and its inclusion. Measured on 2026-10-13 on the
// runtime 477 rehearsal node (scripts/runtime-rehearsal), whose admission is
// 475's, a v1 close capturing 200 TAO of stake needed a gas limit of
// 2,657,271 and eth_estimateGas gave 2,662,786, which the engine signed 20%
// above, at 3,195,344. The floor is that size, rounded up. On runtime 478 the
// same close estimated 361,258 and needed 336,422.
const stV1CloseGasFloor = 3_200_000

// stV1DepositGasFloor and stV1DepositStagingGasFloor are the least gas limits
// the engine signs the deposit key's two stake moves with, for
// stV1CloseGasFloor's reason: runtime 478 admits each with gas that grows
// with its caller's own StakingHotkeys list. Measured on 2026-10-13 on the
// runtime 477 rehearsal node, the coordinator's deposit, a moveStake and a
// transferStake, needed a gas limit of 2,655,491 and eth_estimateGas gave
// 2,831,419, which the engine signed 20% above, at 3,397,703; the staging
// transferStake to the staking precompile needed 2,316,879 and estimated
// 2,331,211, signed at 2,797,454. Each floor is that size, rounded up. On
// runtime 478 they estimated 441,046 and 95,406.
const (
	stV1DepositGasFloor        = 3_400_000
	stV1DepositStagingGasFloor = 2_800_000
)

// stCloseSelector is the selector of closeOperatorEpoch(uint256,uint256),
// which the v1 coordinator and STSettlement2 share; stDepositSelector is the
// coordinator's deposit, and stTransferStakeSelector the staking precompile's
// transferStake.
var (
	stCloseSelector         = crypto.Keccak256([]byte("closeOperatorEpoch(uint256,uint256)"))[:4]
	stDepositSelector       = crypto.Keccak256([]byte("deposit(uint256,uint256,uint256,uint64)"))[:4]
	stTransferStakeSelector = crypto.Keccak256([]byte("transferStake(bytes32,bytes32,uint256,uint256,uint256)"))[:4]
)

// stakeMoveGasFloor is the least gas limit an attempt that sends calldata to
// `to` is signed with: the floor of a stake-moving send for its execution (a
// v1 or v2 close, a deposit or its staging), and 0 for any other attempt.
// Every close can capture, since emission reaches the pool hotkey between a
// close's estimate and its inclusion.
func (self *CoreStClient) stakeMoveGasFloor(to common.Address, calldata []byte, kind string) uint64 {
	if kind != model.StTxAttemptExecution {
		return 0
	}
	switch {
	case bytes.HasPrefix(calldata, stCloseSelector) && self.cfg.LedgerV2Enabled() && to == self.cfg.SettlementV2:
		return stLedgerV2StakeMoveGasFloor
	case bytes.HasPrefix(calldata, stCloseSelector) && to == self.cfg.ContractAddress:
		return stV1CloseGasFloor
	case bytes.HasPrefix(calldata, stDepositSelector) && to == self.cfg.ContractAddress:
		return stV1DepositGasFloor
	case bytes.HasPrefix(calldata, stTransferStakeSelector) && to == stStakingPrecompileAddress:
		return stV1DepositStagingGasFloor
	case stDemandStakeCall(to, calldata):
		return stV1DepositStagingGasFloor
	case (bytes.HasPrefix(calldata, stV1ClaimSelector) || bytes.HasPrefix(calldata, stV1WithdrawClaimCreditSelector)) && to == self.cfg.SettlementVault:
		return stV1ClaimGasFloor
	case bytes.HasPrefix(calldata, stLedgerV2AbsorbStakeSelector) && self.cfg.LedgerV2Enabled() && to == self.cfg.VaultV2:
		return stLedgerV2StakeMoveGasFloor
	case bytes.HasPrefix(calldata, stMakeupTopUpSelector) && self.cfg.LedgerV2Enabled() && to == self.cfg.SettlementV2:
		// a make-up's topUp absorbs vault2's coldkey's stake (st_makeup.go)
		return stLedgerV2StakeMoveGasFloor
	case bytes.HasPrefix(calldata, stCtfRecycleSelector) && self.cfg.Ctf.CarryAddress != (common.Address{}) && to == self.cfg.Ctf.CarryAddress:
		// the carry's recycle claims and makes two stake moves from its own
		// coldkey, whose StakingHotkeys list third parties can lengthen
		return stLedgerV2StakeMoveGasFloor
	}
	return 0
}

// stV1ClaimGasFloor is the least gas limit of the sweep's vault1 claim and
// claim-credit withdrawal, each a transferStake from vault1's own coldkey, for
// stV1CloseGasFloor's reason: the admission grows with that coldkey's
// StakingHotkeys list, which third parties can lengthen after the estimate.
// It is the claim floor of VERSION2-FINAL.md §8.1. vault2's absorbStake, a
// moveStake from vault2's coldkey, takes the capture's floor.
const stV1ClaimGasFloor = 2_600_000

var (
	stV1ClaimSelector               = crypto.Keccak256([]byte("claim(uint256,uint256,bytes32,uint256,bytes32[])"))[:4]
	stV1WithdrawClaimCreditSelector = crypto.Keccak256([]byte("withdrawClaimCredit(bytes32)"))[:4]
	stLedgerV2AbsorbStakeSelector   = crypto.Keccak256([]byte("absorbStake(bytes32)"))[:4]
)

func (self *CoreStClient) CloseOperatorEpoch(ctx context.Context, epoch uint64, noId uint64) (string, error) {
	if self.coordinator == nil {
		return self.RollEpochs(ctx)
	}
	return self.send(ctx, fmt.Sprintf("close:%d:%d", epoch, noId), self.cfg.RootKey, self.cfg.ContractAddress, self.coordinator.PackCloseOperatorEpoch(new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(noId)))
}

func (self *CoreStClient) DeferMissedEmission(ctx context.Context, epoch uint64, noId uint64) (string, error) {
	if self.coordinator == nil {
		return "", fmt.Errorf("defer missed emission unavailable on legacy contract")
	}
	return self.send(ctx, fmt.Sprintf("defer:%d:%d", epoch, noId), self.cfg.RootKey, self.cfg.ContractAddress, self.coordinator.PackDeferMissedEmission(new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(noId)))
}

// stStakingPrecompileAddress is the subtensor StakingV2 precompile
// (vendored at sn/evm/src/interfaces/stakingV2.sol, subtensor v3.2.7; ABI
// unverified against the live runtime — SP-1 gated).
var stStakingPrecompileAddress = common.HexToAddress("0x0000000000000000000000000000000000000805")

var stAbiBytes32Type = func() abi.Type {
	t, err := abi.NewType("bytes32", "", nil)
	if err != nil {
		panic(err)
	}
	return t
}()

var stAbiUint256Type = func() abi.Type {
	t, err := abi.NewType("uint256", "", nil)
	if err != nil {
		panic(err)
	}
	return t
}()

// stPackTransferStake hand-packs IStaking.transferStake for isolated native
// staging before the coordinator's atomic reserve transition.
func stPackTransferStake(destinationColdkey [32]byte, hotkey [32]byte, netuid uint64, amount *big.Int) ([]byte, error) {
	arguments := abi.Arguments{
		{Name: "destination_coldkey", Type: stAbiBytes32Type},
		{Name: "hotkey", Type: stAbiBytes32Type},
		{Name: "origin_netuid", Type: stAbiUint256Type},
		{Name: "destination_netuid", Type: stAbiUint256Type},
		{Name: "amount", Type: stAbiUint256Type},
	}
	netuidBig := new(big.Int).SetUint64(netuid)
	packed, err := arguments.Pack(destinationColdkey, hotkey, netuidBig, netuidBig, amount)
	if err != nil {
		return nil, fmt.Errorf("pack transferStake: %w", err)
	}
	selector := crypto.Keccak256([]byte("transferStake(bytes32,bytes32,uint256,uint256,uint256)"))[:4]
	return append(selector, packed...), nil
}

// stPackGetStake hand-packs IStaking.getStake(hotkey, coldkey, netuid).
func stPackGetStake(hotkey [32]byte, coldkey [32]byte, netuid uint64) ([]byte, error) {
	arguments := abi.Arguments{
		{Name: "hotkey", Type: stAbiBytes32Type},
		{Name: "coldkey", Type: stAbiBytes32Type},
		{Name: "netuid", Type: stAbiUint256Type},
	}
	packed, err := arguments.Pack(hotkey, coldkey, new(big.Int).SetUint64(netuid))
	if err != nil {
		return nil, fmt.Errorf("pack getStake: %w", err)
	}
	selector := crypto.Keccak256([]byte("getStake(bytes32,bytes32,uint256)"))[:4]
	return append(selector, packed...), nil
}

func (self *CoreStClient) DepositPush(ctx context.Context, epoch uint64, alphaRao *big.Int) (string, error) {
	if self.coordinator != nil {
		return self.sendPrepared(ctx, self.cfg.DepositKey, func(ctx context.Context, client *ethclient.Client) (string, common.Address, []byte, error) {
			state, err := self.readDepositCustody(ctx, client, &epoch)
			if err != nil {
				return "", common.Address{}, nil, err
			}
			if err := state.validateFunding(self.cfg, alphaRao); err != nil {
				return "", common.Address{}, nil, err
			}
			calldata, err := stPackTransferStake(state.selfColdkey, self.cfg.DepositHotkey, self.cfg.Netuid, alphaRao)
			operation := fmt.Sprintf("deposit-fund:%d:%d:%s", epoch, self.cfg.NoId, state.nonce)
			if err == nil {
				logicalKey, keyErr := stTransactionLogicalKey(self.cfg, operation)
				if keyErr != nil {
					return "", common.Address{}, nil, keyErr
				}
				err = stDepositRetainedCalldata(self.cfg, operation, stStakingPrecompileAddress, calldata, model.GetStTransactionIntent(ctx, logicalKey))
			}
			return operation, stStakingPrecompileAddress, calldata, err
		})
	}
	// Legacy-only shared treasury staging.
	destColdkey := ss58.EvmMirrorPubkey(self.cfg.ContractAddress)
	calldata, err := stPackTransferStake(destColdkey, self.cfg.TreasuryHotkey, self.cfg.Netuid, alphaRao)
	if err != nil {
		return "", err
	}
	return self.send(ctx, fmt.Sprintf("legacy:deposit-fund:%d:%s", epoch, alphaRao), self.cfg.DepositKey, stStakingPrecompileAddress, calldata)
}

// Pins the transaction to the intended contract epoch. The contract derives
// currentEpoch at inclusion, so any deadline at or beyond endBlock could
// silently attribute a late transaction to the following epoch.
func stDepositDeadline(epoch uint64, endBlock uint64, headBlock uint64) (uint64, error) {
	if endBlock == 0 || headBlock >= endBlock {
		return 0, fmt.Errorf("st: epoch %d deposit window ended at block %d (head %d)", epoch, endBlock, headBlock)
	}
	return endBlock - 1, nil
}

func (self *CoreStClient) DepositCredit(ctx context.Context, epoch uint64, noId uint64, alphaRao *big.Int) (string, error) {
	if self.coordinator != nil {
		if noId != self.cfg.NoId {
			return "", errors.New("st: deposit credit names another operator")
		}
		return self.sendPrepared(ctx, self.cfg.DepositKey, func(ctx context.Context, client *ethclient.Client) (string, common.Address, []byte, error) {
			state, err := self.readDepositCustody(ctx, client, &epoch)
			if err != nil {
				return "", common.Address{}, nil, err
			}
			if err := state.validatePrincipal(self.cfg, alphaRao); err != nil {
				if errors.Is(err, errStDepositAlreadyCredited) {
					return "", common.Address{}, nil, nil
				}
				return "", common.Address{}, nil, err
			}
			if state.staged.Cmp(new(big.Int).Add(alphaRao, big.NewInt(stDepositReserveAllowanceRao))) < 0 {
				return "", common.Address{}, nil, errors.New("st: deposit staging lacks principal plus exact reserve rounding allowance")
			}
			if err := self.requireDepositDeadlineOpen(ctx, epoch, state.deadline); err != nil {
				return "", common.Address{}, nil, err
			}
			operation := fmt.Sprintf("deposit:%d:%d:%s", epoch, noId, state.nonce)
			logicalKey, err := stTransactionLogicalKey(self.cfg, operation)
			if err != nil {
				return "", common.Address{}, nil, err
			}
			calldata := self.coordinator.PackDeposit(new(big.Int).SetUint64(noId), alphaRao, state.nonce, state.deadline)
			err = stDepositRetainedCalldata(self.cfg, operation, self.cfg.ContractAddress, calldata, model.GetStTransactionIntent(ctx, logicalKey))
			return operation, self.cfg.ContractAddress, calldata, err
		})
	}
	calldata := self.st.PackDeposit(new(big.Int).SetUint64(noId), alphaRao)
	return self.send(ctx, fmt.Sprintf("legacy:deposit:%d:%d:%s", epoch, noId, alphaRao), self.cfg.DepositKey, self.cfg.ContractAddress, calldata)
}

func (self *CoreStClient) BuybackTotal(ctx context.Context) (*big.Int, error) {
	if self.reserve != nil {
		return stViewAt(self, ctx, self.cfg.ReserveSink, self.reserve.PackPrincipal(), self.reserve.UnpackPrincipal)
	}
	return stView(self, ctx, self.st.PackBuybackTotal(), self.st.UnpackBuybackTotal)
}

func (self *CoreStClient) UnaccountedStakeRao(ctx context.Context) (*big.Int, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	head, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, err
	}
	if self.coordinator != nil {
		selfColdkey, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.coordinator.PackSelfColdkey(), self.coordinator.UnpackSelfColdkey)
		if err != nil {
			return nil, fmt.Errorf("selfColdkey(): %w", err)
		}
		return self.stakeAtBlock(ctx, head.Number, self.cfg.DepositHotkey, selfColdkey)
	}
	// selfColdkey is read from the contract (authoritative — the
	// setSelfColdkey SP-1 escape hatch may have overridden the mirror)
	selfColdkey, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.st.PackSelfColdkey(), self.st.UnpackSelfColdkey)
	if err != nil {
		return nil, fmt.Errorf("selfColdkey(): %w", err)
	}
	accounted, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.st.PackAccountedStake(), self.st.UnpackAccountedStake)
	if err != nil {
		return nil, fmt.Errorf("accountedStake(): %w", err)
	}
	calldata, err := stPackGetStake(self.cfg.TreasuryHotkey, selfColdkey, self.cfg.Netuid)
	if err != nil {
		return nil, err
	}
	var stake *big.Int
	err = self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		defer cancel()
		out, err := client.CallContract(callCtx, ethereum.CallMsg{
			To:   &stStakingPrecompileAddress,
			Data: calldata,
		}, new(big.Int).SetUint64(head.Number))
		if err != nil {
			return err
		}
		if len(out) < 32 {
			return fmt.Errorf("getStake returned %d bytes", len(out))
		}
		stake = new(big.Int).SetBytes(out[:32])
		return nil
	})
	if err != nil {
		return nil, err
	}
	unaccounted := new(big.Int).Sub(stake, accounted)
	if unaccounted.Sign() < 0 {
		unaccounted.SetInt64(0)
	}
	return unaccounted, nil
}

func (self *CoreStClient) stakeAtBlock(ctx context.Context, block uint64, hotkey [32]byte, coldkey [32]byte) (*big.Int, error) {
	calldata, err := stPackGetStake(hotkey, coldkey, self.cfg.Netuid)
	if err != nil {
		return nil, err
	}
	var stake *big.Int
	err = self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		defer cancel()
		out, callErr := client.CallContract(callCtx, ethereum.CallMsg{To: &stStakingPrecompileAddress, Data: calldata}, new(big.Int).SetUint64(block))
		if callErr != nil {
			return callErr
		}
		if len(out) < 32 {
			return fmt.Errorf("getStake returned %d bytes", len(out))
		}
		stake = new(big.Int).SetBytes(out[:32])
		return nil
	})
	return stake, err
}

func (self *CoreStClient) CommitPayoutRoot(ctx context.Context, epoch uint64, noId uint64, root [32]byte, off []byte) (string, error) {
	if self.coordinator != nil {
		if len(off) != 32 {
			return "", fmt.Errorf("release payout artifact hash must be exactly 32 bytes, got %d", len(off))
		}
		var artifactHash [32]byte
		copy(artifactHash[:], off)
		return self.send(ctx, fmt.Sprintf("root:%d:%d", epoch, noId), self.cfg.RootKey, self.cfg.ContractAddress, self.coordinator.PackCommitOperatorRoot(new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(noId), root, artifactHash))
	}
	calldata := self.st.PackCommitOperator(
		new(big.Int).SetUint64(epoch),
		new(big.Int).SetUint64(noId),
		root,
		off,
	)
	return self.send(ctx, fmt.Sprintf("legacy:root:%d:%d", epoch, noId), self.cfg.OpsKey, self.cfg.ContractAddress, calldata)
}

func (self *CoreStClient) FinalizeEpoch(ctx context.Context, epoch uint64) (string, error) {
	if self.coordinator != nil {
		return self.send(ctx, fmt.Sprintf("finalize:%d:%d", epoch, self.cfg.NoId), self.cfg.RootKey, self.cfg.ContractAddress, self.coordinator.PackFinalizeOperatorEpoch(new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(self.cfg.NoId)))
	}
	return self.send(ctx, fmt.Sprintf("legacy:finalize:%d", epoch), self.cfg.OpsKey, self.cfg.ContractAddress, self.st.PackFinalizeEpoch(new(big.Int).SetUint64(epoch)))
}

func (self *CoreStClient) NextFinalizeEpoch(ctx context.Context) (uint64, error) {
	if self.coordinator != nil {
		return 0, nil // release finalization is independent per (epoch,noId)
	}
	next, err := stView(self, ctx, self.st.PackNextFinalizeEpoch(), self.st.UnpackNextFinalizeEpoch)
	if err != nil {
		return 0, err
	}
	return next.Uint64(), nil
}

func (self *CoreStClient) PoolState(ctx context.Context, epoch uint64, noId uint64) (*StPoolState, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	head, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, err
	}
	e := new(big.Int).SetUint64(epoch)
	n := new(big.Int).SetUint64(noId)
	if self.coordinator != nil {
		commit, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.coordinator.PackRootCommitments(e, n), self.coordinator.UnpackRootCommitments)
		if err != nil {
			return nil, fmt.Errorf("rootCommitments(): %w", err)
		}
		entitlement, err := stViewAtBlock(self, ctx, self.cfg.SettlementVault, head.Number, self.vault.PackEntitlement(e, n), self.vault.UnpackEntitlement)
		if err != nil {
			return nil, fmt.Errorf("entitlement(): %w", err)
		}
		return &StPoolState{CommittedRoot: commit.PayoutRoot, ArtifactHash: commit.ArtifactHash,
			Finalized:    entitlement.Status == 2 || entitlement.Status == 3 || entitlement.Status == 4,
			PoolTotalRao: new(big.Int).Set(entitlement.Total), ClaimedRao: new(big.Int).Set(entitlement.Claimed), Status: entitlement.Status}, nil
	}

	commit, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.st.PackNoCommit(e, n), self.st.UnpackNoCommit)
	if err != nil {
		return nil, fmt.Errorf("noCommit(): %w", err)
	}
	finalized, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.st.PackFinalized(e), self.st.UnpackFinalized)
	if err != nil {
		return nil, fmt.Errorf("finalized(): %w", err)
	}
	poolTotal, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.st.PackPoolTotal(e, n), self.st.UnpackPoolTotal)
	if err != nil {
		return nil, fmt.Errorf("poolTotal(): %w", err)
	}
	claimed, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.st.PackClaimedMiner(e, n), self.st.UnpackClaimedMiner)
	if err != nil {
		return nil, fmt.Errorf("claimedMiner(): %w", err)
	}
	// v0.4 (D25): no DT()/totalDT read — the contract dropped the deposit
	// ledger; deposits come from the Deposited event log (SumStDepositedRao).
	return &StPoolState{
		CommittedRoot: commit.PayoutRoot,
		Finalized:     finalized,
		PoolTotalRao:  poolTotal,
		ClaimedRao:    claimed,
	}, nil
}

// Reads one binding at the latest finalized head. Release settlement uses the
// explicit two-boundary batch surface below instead of this convenience path.
func (self *CoreStClient) BindingAt(ctx context.Context, clientId [16]byte, epoch uint64) (*StFleetBindingState, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	if self.coordinator == nil {
		return &StFleetBindingState{}, nil
	}
	finalized, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, fmt.Errorf("finalized binding head: %w", err)
	}
	var binding *StFleetBindingState
	err = self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		bindings, err := stReadBindingsAt(ctx, client, self.coordinator, self.cfg.ContractAddress, finalized.Number, [][16]byte{clientId}, epoch)
		if err != nil {
			return err
		}
		if bindings, err = self.stEpoch8BindingsAt(ctx, client, finalized.Number, [][16]byte{clientId}, epoch, bindings); err != nil {
			return err
		}
		merged, err := stMergeBindingBoundaries(bindings, bindings, epoch)
		if err != nil {
			return err
		}
		binding = merged[0]
		return nil
	})
	return binding, err
}

// stReadBindingsAt performs bounded eth_call batches against an already
// selected endpoint and canonical block. rpc.BatchElem matches responses by
// JSON-RPC id, so endpoint response order cannot change client-id ordering.
func stReadBindingsAt(
	ctx context.Context,
	client *ethclient.Client,
	coordinator *stabi.STCoordinator,
	address common.Address,
	block uint64,
	clientIds [][16]byte,
	epoch uint64,
) ([]*StFleetBindingState, error) {
	if client == nil || coordinator == nil || address == (common.Address{}) {
		return nil, errors.New("EVM RPC binding batch is unavailable")
	}
	bindings := make([]*StFleetBindingState, len(clientIds))
	epochValue := new(big.Int).SetUint64(epoch)
	for start := 0; start < len(clientIds); start += stMaximumEVMRPCBatchCalls {
		end := min(start+stMaximumEVMRPCBatchCalls, len(clientIds))
		raw := make([]hexutil.Bytes, end-start)
		batch := make([]rpc.BatchElem, end-start)
		for index := start; index < end; index++ {
			calldata := coordinator.PackBindingAt(clientIds[index], epochValue)
			batch[index-start] = rpc.BatchElem{
				Method: "eth_call",
				Args: []any{
					map[string]any{"to": address, "data": hexutil.Bytes(calldata)},
					hexutil.EncodeUint64(block),
				},
				Result: &raw[index-start],
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		err := client.Client().BatchCallContext(callCtx, batch)
		cancel()
		if err != nil {
			return nil, err
		}
		for index := range batch {
			absolute := start + index
			if batch[index].Error != nil {
				return nil, fmt.Errorf("EVM RPC binding batch element %d: %w", absolute, batch[index].Error)
			}
			if len(raw[index]) == 0 {
				return nil, fmt.Errorf("EVM RPC binding batch element %d is empty", absolute)
			}
			out, err := coordinator.UnpackBindingAt(raw[index])
			if err != nil {
				return nil, fmt.Errorf("EVM RPC binding batch element %d: %w", absolute, err)
			}
			bindings[absolute] = &StFleetBindingState{
				Active: out.Active, FleetId: out.Record.FleetId, Hotkey: out.Record.Hotkey,
				ClientKey: out.Record.ClientKey, CommitmentHash: out.Record.CommitmentHash,
				Generation: out.Record.Generation, ValidFrom: out.Record.ValidFromEpoch,
				ValidTo: out.Record.ValidToEpoch, CleanedAtEpoch: out.Record.CleanedAtEpoch,
				Uid: out.Record.Uid, Cleaned: out.Record.Cleaned,
			}
		}
	}
	return bindings, nil
}

// stBindingRowError is a row-level invariant of an epoch's two boundary
// bindingAt answers that failed for one client: the evidence is contradictory
// or impossible. The epoch step refuses it; past its window's midpoint it
// quarantines the row instead (st_ledger_v2_quarantine.go).
type stBindingRowError struct {
	index   int
	message string
}

func (self *stBindingRowError) Error() string {
	return self.message
}

// Keeps an epoch head-excluded when the runtime identity was live at either
// exact boundary. Two active responses must name the same immutable binding;
// otherwise the archive evidence is contradictory. Only the validity's end may
// differ: a revocation from a later epoch on shortens it between the
// boundaries, so the close answer may end before the start's, never after, and
// both still cover the epoch. With both active the merged row is the start
// answer, whose ValidTo may predate such a revocation; no reader uses it.
func stMergeBindingBoundaries(startBindings []*StFleetBindingState, closeBindings []*StFleetBindingState, epoch uint64) ([]*StFleetBindingState, error) {
	if len(startBindings) != len(closeBindings) {
		return nil, fmt.Errorf("binding boundary row counts differ: start=%d close=%d", len(startBindings), len(closeBindings))
	}
	bindings := make([]*StFleetBindingState, len(startBindings))
	for index := range startBindings {
		merged, err := stMergeBindingBoundaryRow(index, startBindings[index], closeBindings[index], epoch)
		if err != nil {
			return nil, err
		}
		bindings[index] = merged
	}
	return bindings, nil
}

// One client's two boundary answers merged as stMergeBindingBoundaries merges
// them, or the row's invariant that failed (*stBindingRowError).
func stMergeBindingBoundaryRow(index int, startBinding *StFleetBindingState, closeBinding *StFleetBindingState, epoch uint64) (*StFleetBindingState, error) {
	identityMatches := func(atStart *StFleetBindingState, atClose *StFleetBindingState) bool {
		return atStart.FleetId == atClose.FleetId && atStart.Hotkey == atClose.Hotkey && atStart.ClientKey == atClose.ClientKey &&
			atStart.CommitmentHash == atClose.CommitmentHash && atStart.Generation == atClose.Generation &&
			atStart.ValidFrom == atClose.ValidFrom && atClose.ValidTo <= atStart.ValidTo && atStart.Uid == atClose.Uid
	}
	validateActive := func(boundary string, binding *StFleetBindingState) error {
		if !binding.Active {
			return nil
		}
		if binding.FleetId == ([32]byte{}) || binding.Hotkey == ([32]byte{}) || binding.ClientKey == ([32]byte{}) ||
			binding.CommitmentHash == ([32]byte{}) || binding.Generation == 0 || epoch < binding.ValidFrom || binding.ValidTo < epoch ||
			(binding.Cleaned && (binding.CleanedAtEpoch == 0 || binding.CleanedAtEpoch <= epoch)) || (!binding.Cleaned && binding.CleanedAtEpoch != 0) {
			return &stBindingRowError{index: index, message: fmt.Sprintf("%s binding boundary row %d is active with an impossible record", boundary, index)}
		}
		return nil
	}
	if startBinding == nil || closeBinding == nil {
		return nil, &stBindingRowError{index: index, message: fmt.Sprintf("binding boundary row %d is nil", index)}
	}
	if err := validateActive("start", startBinding); err != nil {
		return nil, err
	}
	if err := validateActive("close", closeBinding); err != nil {
		return nil, err
	}
	if startBinding.Active && closeBinding.Active && !identityMatches(startBinding, closeBinding) {
		return nil, &stBindingRowError{index: index, message: fmt.Sprintf("binding boundary row %d has divergent active records", index)}
	}
	selected := closeBinding
	if startBinding.Active {
		selected = startBinding
	}
	merged := *selected
	merged.Active = startBinding.Active || closeBinding.Active
	return &merged, nil
}

// Selects exactly one finalized head, proves the closed interval is immutable,
// then reads every requested binding at both boundary blocks. An empty input
// still performs the finality proof before returning zero rows.
func (self *CoreStClient) BindingsAt(ctx context.Context, clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	if closeBlock < startBlock {
		return nil, fmt.Errorf("binding block window [%d,%d] is invalid", startBlock, closeBlock)
	}
	finalized, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, fmt.Errorf("finalized binding head: %w", err)
	}
	if finalized.Number < closeBlock {
		return nil, fmt.Errorf("binding close block %d is ahead of finalized head %d", closeBlock, finalized.Number)
	}
	if len(clientIds) == 0 {
		return []*StFleetBindingState{}, nil
	}
	if self.coordinator == nil {
		bindings := make([]*StFleetBindingState, len(clientIds))
		for index := range bindings {
			bindings[index] = &StFleetBindingState{}
		}
		return bindings, nil
	}
	var bindings []*StFleetBindingState
	read := func(ctx context.Context, client *ethclient.Client) error {
		startBindings, err := stReadBindingsAt(ctx, client, self.coordinator, self.cfg.ContractAddress, startBlock, clientIds, epoch)
		if err != nil {
			return err
		}
		if startBindings, err = self.stEpoch8BindingsAt(ctx, client, startBlock, clientIds, epoch, startBindings); err != nil {
			return err
		}
		if startBlock == closeBlock {
			bindings, err = stMergeBindingBoundaries(startBindings, startBindings, epoch)
			return err
		}
		closeBindings, err := stReadBindingsAt(ctx, client, self.coordinator, self.cfg.ContractAddress, closeBlock, clientIds, epoch)
		if err != nil {
			return err
		}
		if closeBindings, err = self.stEpoch8BindingsAt(ctx, client, closeBlock, clientIds, epoch, closeBindings); err != nil {
			return err
		}
		bindings, err = stMergeBindingBoundaries(startBindings, closeBindings, epoch)
		if err != nil {
			return err
		}
		return nil
	}
	err = self.eachRpc(ctx, read)
	// endpoints without the epoch's history: the binding views at its two
	// boundary blocks from the Finney archive (st_archive_fallback.go)
	if stIsHistoricalChainReadMissing(err) {
		configured := err
		if err = stReadFromArchive(ctx, read); err != nil {
			return nil, errors.Join(configured, err)
		}
		stLogArchiveRead("epoch %d bindingAt of %d clients at blocks %d and %d", epoch, len(clientIds), startBlock, closeBlock)
	}
	return bindings, err
}

func (self *CoreStClient) EpochDeposit(ctx context.Context, epoch uint64, noId uint64) (*big.Int, error) {
	if self.coordinator == nil {
		return big.NewInt(0), nil
	}
	return stViewAt(self, ctx, self.cfg.ContractAddress,
		self.coordinator.PackEpochDeposits(new(big.Int).SetUint64(epoch), new(big.Int).SetUint64(noId)),
		self.coordinator.UnpackEpochDeposits)
}

func (self *CoreStClient) ConvictionBeforeEpoch(ctx context.Context, epoch uint64, noId uint64) (*big.Int, error) {
	ctx, stopRead, err := beginStRpcRead(ctx, self.readHooks)
	if err != nil {
		return nil, err
	}
	defer stopRead()
	if self.coordinator == nil {
		return nil, fmt.Errorf("conviction snapshots require the release coordinator")
	}
	head, err := self.finalizedBlock(ctx)
	if err != nil {
		return nil, err
	}
	e := new(big.Int).SetUint64(epoch)
	n := new(big.Int).SetUint64(noId)
	cumulative, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.coordinator.PackCumulativeConviction(n), self.coordinator.UnpackCumulativeConviction)
	if err != nil {
		return nil, err
	}
	deposit, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.coordinator.PackEpochDeposits(e, n), self.coordinator.UnpackEpochDeposits)
	if err != nil {
		return nil, err
	}
	added, err := stViewAtBlock(self, ctx, self.cfg.ContractAddress, head.Number, self.coordinator.PackEpochConvictionAdded(e, n), self.coordinator.UnpackEpochConvictionAdded)
	if err != nil {
		return nil, err
	}
	before := new(big.Int).Sub(new(big.Int).Set(cumulative), deposit)
	before.Sub(before, added)
	if before.Sign() < 0 {
		return nil, fmt.Errorf("conviction snapshot underflow")
	}
	return before, nil
}

// stEventDecoder adapts one generated Unpack<Name>Event into (kind, args).
type stEventDecoder func(log *types.Log) (string, map[string]any, bool)

func stEvent[E any](kind string, unpack func(*types.Log) (*E, error), format func(*E) map[string]any) stEventDecoder {
	return func(log *types.Log) (string, map[string]any, bool) {
		parsed, err := unpack(log)
		if err != nil {
			return "", nil, false
		}
		return kind, format(parsed), true
	}
}

// stEventDecoders lists the settlement-relevant STSubnet events mirrored
// into `st_event`. DataJson number fields are decimal strings (uint256-safe);
// 32-byte values and addresses are 0x-hex.
func (self *CoreStClient) stEventDecoders() []stEventDecoder {
	if self.coordinator != nil {
		c, v, r := self.coordinator, self.vault, self.reserve
		return []stEventDecoder{
			stEvent("Deposited", c.UnpackDepositEvent, func(e *stabi.STCoordinatorDeposit) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "from": e.Funder.Hex(), "amount": e.Amount.String(), "policy_hash": fmt.Sprintf("0x%x", e.PolicyHash), "nonce": e.Nonce.String()}
			}),
			stEvent("ConvictionAdded", c.UnpackConvictionAddedEvent, func(e *stabi.STCoordinatorConvictionAdded) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "from": e.Funder.Hex(), "amount": e.Amount.String(), "policy_hash": fmt.Sprintf("0x%x", e.PolicyHash), "nonce": e.Nonce.String()}
			}),
			stEvent("OperatorCommitted", c.UnpackOperatorRootCommittedEvent, func(e *stabi.STCoordinatorOperatorRootCommitted) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "payout_root": fmt.Sprintf("0x%x", e.PayoutRoot), "artifact_hash": fmt.Sprintf("0x%x", e.ArtifactHash), "committer": e.Committer.Hex()}
			}),
			stEvent("EpochFinalized", c.UnpackOperatorEpochFinalizedEvent, func(e *stabi.STCoordinatorOperatorEpochFinalized) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "root_present": e.RootPresent}
			}),
			stEvent("PoolSwept", v.UnpackEmissionCapturedEvent, func(e *stabi.STSettlementVaultEmissionCaptured) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "pool_hotkey": fmt.Sprintf("0x%x", e.PoolHotkey), "measured": e.Amount.String(), "swept": e.Amount.String(), "move_ok": true}
			}),
			stEvent("EmissionDeferred", v.UnpackEmissionDeferredEvent, func(e *stabi.STSettlementVaultEmissionDeferred) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String()}
			}),
			stEvent("EmissionDustDeferred", v.UnpackEmissionDustDeferredEvent, func(e *stabi.STSettlementVaultEmissionDustDeferred) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "pool_hotkey": fmt.Sprintf("0x%x", e.PoolHotkey), "observed_alpha_rao": e.ObservedAlphaRao.String(), "tao_equivalent_rao": e.TaoEquivalentRao.String(), "minimum_transfer_tao_rao": fmt.Sprintf("%d", e.MinimumTransferTaoRao)}
			}),
			stEvent("EntitlementFinalized", v.UnpackEntitlementFinalizedEvent, func(e *stabi.STSettlementVaultEntitlementFinalized) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "payout_root": fmt.Sprintf("0x%x", e.PayoutRoot), "artifact_hash": fmt.Sprintf("0x%x", e.ArtifactHash), "pool_total": e.Total.String(), "expiry_block": e.ExpiryBlock}
			}),
			stEvent("PoolCarried", v.UnpackRootMissedEvent, func(e *stabi.STSettlementVaultRootMissed) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "carried": e.Carried.String()}
			}),
			stEvent("MinerClaimed", v.UnpackClaimedEvent, func(e *stabi.STSettlementVaultClaimed) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "coldkey": fmt.Sprintf("0x%x", e.Coldkey), "share_bps": e.ShareBps.String(), "amount": e.Amount.String(), "caller": e.Relayer.Hex()}
			}),
			stEvent("ClaimPaymentDeferred", v.UnpackClaimPaymentDeferredEvent, func(e *stabi.STSettlementVaultClaimPaymentDeferred) map[string]any {
				return map[string]any{"coldkey": fmt.Sprintf("0x%x", e.Coldkey), "credit_alpha_rao": e.CreditAlphaRao.String(), "tao_equivalent_rao": e.TaoEquivalentRao.String(), "minimum_transfer_tao_rao": fmt.Sprintf("%d", e.MinimumTransferTaoRao), "reason": fmt.Sprintf("%d", e.Reason)}
			}),
			stEvent("ClaimPaid", v.UnpackClaimPaidEvent, func(e *stabi.STSettlementVaultClaimPaid) map[string]any {
				return map[string]any{"coldkey": fmt.Sprintf("0x%x", e.Coldkey), "amount": e.Amount.String(), "caller": e.Relayer.Hex()}
			}),
			stEvent("BuybackReserved", r.UnpackReservePrincipalAddedEvent, func(e *stabi.STReserveSinkReservePrincipalAdded) map[string]any {
				return map[string]any{"e": e.Epoch.String(), "no_id": e.NoId.String(), "amount": e.Amount.String(), "buyback_total": e.TotalPrincipal.String(), "live_stake": e.LiveStake.String()}
			}),
		}
	}
	st := self.st
	return []stEventDecoder{
		stEvent("EpochRolled", st.UnpackEpochRolledEvent, func(e *stabi.STSubnetEpochRolled) map[string]any {
			return map[string]any{
				"closed_epoch": e.ClosedEpoch.String(),
				"new_epoch":    e.NewEpoch.String(),
				"close_block":  fmt.Sprintf("%d", e.CloseBlock),
			}
		}),
		stEvent("Deposited", st.UnpackDepositedEvent, func(e *stabi.STSubnetDeposited) map[string]any {
			return map[string]any{
				"e":      e.E.String(),
				"no_id":  e.NoId.String(),
				"from":   e.From.Hex(),
				"amount": e.Amount.String(),
			}
		}),
		// Buyback reserve audit trail (WHITEPAPER §7.4 / D23): every deposit's
		// full amount moves onto the locked reserve hotkey; buyback_total is
		// the running locked reserve.
		stEvent("BuybackReserved", st.UnpackBuybackReservedEvent, func(e *stabi.STSubnetBuybackReserved) map[string]any {
			return map[string]any{
				"e":             e.E.String(),
				"no_id":         e.NoId.String(),
				"amount":        e.Amount.String(),
				"buyback_total": e.BuybackTotal.String(),
			}
		}),
		stEvent("OperatorCommitted", st.UnpackOperatorCommittedEvent, func(e *stabi.STSubnetOperatorCommitted) map[string]any {
			return map[string]any{
				"e":           e.E.String(),
				"no_id":       e.NoId.String(),
				"payout_root": fmt.Sprintf("0x%x", e.PayoutRoot),
				"off":         fmt.Sprintf("0x%x", e.Off),
			}
		}),
		// v0.4 (D25): EpochFinalized lost its totalDT field (the contract no
		// longer weights deposits) — emit just the epoch.
		stEvent("EpochFinalized", st.UnpackEpochFinalizedEvent, func(e *stabi.STSubnetEpochFinalized) map[string]any {
			return map[string]any{
				"e": e.E.String(),
			}
		}),
		stEvent("PoolFinalized", st.UnpackPoolFinalizedEvent, func(e *stabi.STSubnetPoolFinalized) map[string]any {
			return map[string]any{
				"e":          e.E.String(),
				"no_id":      e.NoId.String(),
				"pool_total": e.PoolTotal.String(),
			}
		}),
		stEvent("PoolCarried", st.UnpackPoolCarriedEvent, func(e *stabi.STSubnetPoolCarried) map[string]any {
			return map[string]any{
				"e":       e.E.String(),
				"no_id":   e.NoId.String(),
				"carried": e.Carried.String(),
			}
		}),
		stEvent("PoolSwept", st.UnpackPoolSweptEvent, func(e *stabi.STSubnetPoolSwept) map[string]any {
			return map[string]any{
				"no_id":    e.NoId.String(),
				"measured": e.Measured.String(),
				"swept":    e.Swept.String(),
				"move_ok":  e.MoveOk,
			}
		}),
		stEvent("MinerClaimed", st.UnpackMinerClaimedEvent, func(e *stabi.STSubnetMinerClaimed) map[string]any {
			return map[string]any{
				"e":         e.E.String(),
				"no_id":     e.NoId.String(),
				"coldkey":   fmt.Sprintf("0x%x", e.Coldkey),
				"share_bps": e.ShareBps.String(),
				"amount":    e.Amount.String(),
				"caller":    e.Caller.Hex(),
			}
		}),
		// Head-binding registry (WHITEPAPER §8.4/§11.4): `ckey` is the promoted
		// provider's client public key (the contract's bytes32 clientId, not a
		// server UUID). The sync task mirrors these into st_head_binding to
		// exclude promoted providers from pool payouts.
		stEvent("HeadBound", st.UnpackHeadBoundEvent, func(e *stabi.STSubnetHeadBound) map[string]any {
			return map[string]any{
				"ckey":       fmt.Sprintf("0x%x", e.ClientId),
				"hotkey":     fmt.Sprintf("0x%x", e.Hotkey),
				"uid":        fmt.Sprintf("%d", e.Uid),
				"registrant": e.Registrant.Hex(),
			}
		}),
		stEvent("HeadUnbound", st.UnpackHeadUnboundEvent, func(e *stabi.STSubnetHeadUnbound) map[string]any {
			return map[string]any{
				"ckey":       fmt.Sprintf("0x%x", e.ClientId),
				"hotkey":     fmt.Sprintf("0x%x", e.Hotkey),
				"uid":        fmt.Sprintf("%d", e.Uid),
				"registrant": e.Registrant.Hex(),
			}
		}),
	}
}

func (self *CoreStClient) SyncEvents(ctx context.Context, fromBlock uint64, toBlock uint64) ([]*model.StChainEvent, uint64, error) {
	if toBlock < fromBlock {
		return nil, fromBlock, nil
	}
	var logs []types.Log
	err := self.eachRpc(ctx, func(ctx context.Context, client *ethclient.Client) error {
		callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
		defer cancel()
		addresses := []common.Address{self.cfg.ContractAddress}
		if self.coordinator != nil {
			addresses = append(addresses, self.cfg.SettlementVault, self.cfg.ReserveSink)
		}
		if self.cfg.LedgerV2Enabled() {
			addresses = append(addresses, self.cfg.SettlementV2, self.cfg.VaultV2)
		}
		if carry := stCtfCarryMirrored(self.cfg); carry != (common.Address{}) {
			addresses = append(addresses, carry)
		}
		out, err := client.FilterLogs(callCtx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(fromBlock),
			ToBlock:   new(big.Int).SetUint64(toBlock),
			Addresses: addresses,
		})
		if err != nil {
			return err
		}
		logs = out
		return nil
	})
	if err != nil {
		return nil, fromBlock, err
	}

	decoders := self.stEventDecoders()
	events := []*model.StChainEvent{}
	for i := range logs {
		log := &logs[i]
		if log.Removed {
			continue
		}
		kind := ""
		var args map[string]any
		logDecoders := decoders
		if v2Decoders, ok := self.stLedgerV2EventDecoders(log.Address); ok {
			logDecoders = v2Decoders
		} else if ctfDecoders, ok := self.stCtfEventDecoders(log.Address); ok {
			logDecoders = ctfDecoders
		}
		for _, decode := range logDecoders {
			if k, a, ok := decode(log); ok {
				kind = k
				args = a
				break
			}
		}
		if kind == "" {
			// governance/registry events are not mirrored — state polling
			// covers parameter changes
			continue
		}
		argsJson, err := json.Marshal(args)
		if err != nil {
			return nil, fromBlock, err
		}
		originalLog, err := json.Marshal(log)
		if err != nil {
			return nil, fromBlock, err
		}
		events = append(events, &model.StChainEvent{
			BlockNumber: log.BlockNumber,
			BlockHash:   log.BlockHash.Hex(),
			LogIndex:    int(log.Index),
			TxHash:      log.TxHash.Hex(),
			Kind:        kind,
			DataJson:    string(argsJson),
			OriginalLog: originalLog,
		})
	}
	return events, toBlock + 1, nil
}

// ---------------------------------------------------------------------------
// Pure epoch computation (unit-testable without pg/redis/chain)
// ---------------------------------------------------------------------------

// StShareEntry is one (network, coldkey) input row of the payout-share
// computation: the network's settled usage in the epoch window and its
// summed verify counters.
type StShareEntry struct {
	NetworkId     server.Id
	Coldkey       [32]byte
	UsageBytes    int64
	Assignments   int64
	Confirmations int64
}

// StPayoutShare is one computed leaf value: a coldkey's share of the epoch
// pool in basis points. Results are ordered by ascending coldkey bytes —
// the canonical leaf order (LeafIndex = slice index).
type StPayoutShare struct {
	NetworkId server.Id
	Coldkey   [32]byte
	ShareBps  int
}

// stBuildShareEntries assembles the per-network payout inputs for an epoch:
// one entry per network that has settled usage AND a claim wallet (networks
// without a wallet drop out of the normalization, redistributing their share
// over the claimable set rather than burning it), carrying the network's
// summed verify counters.
//
// It also applies the head-tier exclusion (WHITEPAPER §8.4/§11.4): a network
// whose contributing verify client resolves (client_id -> ckey) to an active
// head binding is dropped entirely, so a provider promoted to the head tier —
// already paid natively by Yuma — never contributes to a pool payoutRoot
// (never paid twice). Legacy payout usage is aggregated per-network (it is not
// client-attributed), so the network is the finest unit at which a promoted
// provider can be removed; a promoted provider only ever earns a leaf when it
// has verify confirmations, and those confirmations name the client_id, so the
// reliability set is exactly the right exclusion driver.
//
// Pure: the caller hoists the usage/reliability reads, the claim-wallet map,
// the contributing client_id -> ckey map, and the active head-binding ckey
// set. With no head bindings (nil/empty ckey set) the result matches the
// unfiltered computation exactly.
func stBuildShareEntries(
	usages []*model.StNetworkUsage,
	reliabilities []*model.StClientReliability,
	wallets map[server.Id][32]byte,
	clientCkeys map[server.Id][32]byte,
	headBoundCkeys map[[32]byte]bool,
) []*StShareEntry {
	// networks with a head-bound contributing client are excluded wholesale
	excludedNetworkIds := map[server.Id]bool{}
	if 0 < len(headBoundCkeys) {
		for _, reliability := range reliabilities {
			if ckey, ok := clientCkeys[reliability.ClientId]; ok && headBoundCkeys[ckey] {
				excludedNetworkIds[reliability.NetworkId] = true
			}
		}
	}

	// aggregate the per-(client, network) verify counters per network
	type networkReliability struct {
		assignments   int64
		confirmations int64
	}
	byNetwork := map[server.Id]*networkReliability{}
	for _, reliability := range reliabilities {
		if excludedNetworkIds[reliability.NetworkId] {
			continue
		}
		aggregate, ok := byNetwork[reliability.NetworkId]
		if !ok {
			aggregate = &networkReliability{}
			byNetwork[reliability.NetworkId] = aggregate
		}
		aggregate.assignments += reliability.Assignments
		aggregate.confirmations += reliability.Confirmations
	}

	entries := []*StShareEntry{}
	for _, usage := range usages {
		if excludedNetworkIds[usage.NetworkId] {
			continue
		}
		coldkey, ok := wallets[usage.NetworkId]
		if !ok {
			continue
		}
		entry := &StShareEntry{
			NetworkId:  usage.NetworkId,
			Coldkey:    coldkey,
			UsageBytes: usage.PayoutByteCount,
		}
		if aggregate, ok := byNetwork[usage.NetworkId]; ok {
			entry.Assignments = aggregate.assignments
			entry.Confirmations = aggregate.confirmations
		}
		entries = append(entries, entry)
	}
	return entries
}

// stComputePayoutShares implements the WHITEPAPER §8.2 v1 share basis:
//
//	weight_n   = usage_bytes_n × reliability_n
//	reliability_n = confirmations_n / max(assignments_n, a_min)
//
// aggregated per coldkey (the contract dedups claims by (noId, coldkey) —
// exactly one leaf per coldkey), then allocated to exactly 10,000 basis
// points using largest remainder. Equal remainders are awarded in ascending
// coldkey order, which is also the canonical leaf order.
//
// Zero-weight and zero-bps entries produce no leaf (the contract rejects
// shareBps == 0 claims). Exact big.Rat arithmetic + canonical internal
// ordering make the output deterministic regardless of input order. A
// coldkey backing multiple networks keeps the smallest network id as its
// representative (informational only).
func stComputePayoutShares(entries []*StShareEntry, aMin int64) []*StPayoutShare {
	if aMin < 1 {
		aMin = 1
	}

	type coldkeyWeight struct {
		weight    *big.Rat
		networkId server.Id
	}
	byColdkey := map[[32]byte]*coldkeyWeight{}
	for _, entry := range entries {
		if entry.UsageBytes <= 0 || entry.Confirmations <= 0 {
			continue
		}
		confirmations := entry.Confirmations
		if entry.Assignments < confirmations {
			// defensive: confirmations can never exceed assignments
			confirmations = entry.Assignments
		}
		denominator := entry.Assignments
		if denominator < aMin {
			denominator = aMin
		}
		weight := new(big.Rat).SetFrac(
			new(big.Int).Mul(big.NewInt(entry.UsageBytes), big.NewInt(confirmations)),
			big.NewInt(denominator),
		)
		if weight.Sign() <= 0 {
			continue
		}
		if aggregate, ok := byColdkey[entry.Coldkey]; ok {
			aggregate.weight.Add(aggregate.weight, weight)
			if entry.NetworkId.Less(aggregate.networkId) {
				aggregate.networkId = entry.NetworkId
			}
		} else {
			byColdkey[entry.Coldkey] = &coldkeyWeight{
				weight:    weight,
				networkId: entry.NetworkId,
			}
		}
	}
	if len(byColdkey) == 0 {
		return nil
	}

	// canonical leaf order: ascending coldkey bytes
	coldkeys := make([][32]byte, 0, len(byColdkey))
	totalWeight := new(big.Rat)
	for coldkey, aggregate := range byColdkey {
		coldkeys = append(coldkeys, coldkey)
		totalWeight.Add(totalWeight, aggregate.weight)
	}
	if totalWeight.Sign() <= 0 {
		return nil
	}
	sort.Slice(coldkeys, func(a, b int) bool {
		return string(coldkeys[a][:]) < string(coldkeys[b][:])
	})

	type provisionalShare struct {
		share     *StPayoutShare
		remainder *big.Rat
	}
	provisional := make([]provisionalShare, 0, len(coldkeys))
	allocated := int64(0)
	for _, coldkey := range coldkeys {
		aggregate := byColdkey[coldkey]
		// Compute both the floor and its exact fractional remainder. big.Rat
		// keeps this path identical across architectures and input order.
		scaled := new(big.Rat).Mul(aggregate.weight, big.NewRat(10000, 1))
		scaled.Quo(scaled, totalWeight)
		floor := new(big.Int).Quo(scaled.Num(), scaled.Denom())
		allocated += floor.Int64()
		provisional = append(provisional, provisionalShare{
			share: &StPayoutShare{
				NetworkId: aggregate.networkId,
				Coldkey:   coldkey,
				ShareBps:  int(floor.Int64()),
			},
			remainder: new(big.Rat).Sub(scaled, new(big.Rat).SetInt(floor)),
		})
	}
	remainderOrder := append([]provisionalShare(nil), provisional...)
	sort.SliceStable(remainderOrder, func(i, j int) bool {
		if cmp := remainderOrder[i].remainder.Cmp(remainderOrder[j].remainder); cmp != 0 {
			return cmp > 0
		}
		return string(remainderOrder[i].share.Coldkey[:]) < string(remainderOrder[j].share.Coldkey[:])
	})
	for i := int64(0); i < 10000-allocated; i++ {
		remainderOrder[i%int64(len(remainderOrder))].share.ShareBps++
	}
	shares := make([]*StPayoutShare, 0, len(provisional))
	for _, item := range provisional {
		// A pathological payout set can contain more than 10,000 coldkeys; the
		// immutable vault rejects zero-share leaves, so omit those deterministically.
		if item.share.ShareBps > 0 {
			shares = append(shares, item.share)
		}
	}
	return shares
}

// stEstimateBlockTime maps a block number to an estimated wall-clock time
// from a (headBlock, headTime) anchor at ~blockSeconds per block. Works for
// past and future blocks. Estimates only — the contract clock (blocks) is
// authoritative for every deadline decision.
func stEstimateBlockTime(headBlock uint64, headTime time.Time, block uint64, blockSeconds int64) time.Time {
	if blockSeconds <= 0 {
		blockSeconds = stDefaultBlockSeconds
	}
	if headBlock <= block {
		return headTime.Add(time.Duration(block-headBlock) * time.Duration(blockSeconds) * time.Second)
	}
	return headTime.Add(-time.Duration(headBlock-block) * time.Duration(blockSeconds) * time.Second)
}

// StEstimateBlockTime is stEstimateBlockTime with the configured block
// cadence — the block -> RunAt hint used by the st tasks.
func StEstimateBlockTime(headBlock uint64, headTime time.Time, block uint64) time.Time {
	blockSeconds := int64(stDefaultBlockSeconds)
	if cfg := stConfig(); cfg != nil {
		blockSeconds = cfg.BlockSeconds
	}
	return stEstimateBlockTime(headBlock, headTime, block, blockSeconds)
}

// stDepositSizeRao sizes the automated epoch deposit under one tier:
// min(capRao, floor(usageBytes × rate / (GiB × denominator) + users ×
// userRate / denominator)), in rao. A zero denominator or a zero cap disables
// automated deposits (returns 0); a zero rate for both components is the
// zero-price mode and also sizes to 0.
func stDepositSizeRao(usageBytes, users int64, rateNumerator, userRateNumerator, rateDenominator, capRao uint64) *big.Int {
	if usageBytes < 0 || users < 0 || rateDenominator == 0 || capRao == 0 {
		return big.NewInt(0)
	}
	policy := protocol.DepositPolicy{EpochCapRaoPerOperator: capRao, Tiers: []protocol.DepositTier{{RateNumeratorRaoPerGiB: rateNumerator, RateNumeratorRaoPerUser: userRateNumerator, RateDenominator: rateDenominator}}}
	amount, _, err := protocol.RequiredDepositRao(uint64(usageBytes), uint64(users), big.NewInt(0), policy)
	if err != nil {
		return big.NewInt(0)
	}
	return amount
}

// stDepositTierForConviction selects the configured tier exactly as validators
// do from the conviction snapshot before the epoch.
func stDepositTierForConviction(tiers []StDepositTier, conviction *big.Int) (protocol.DepositTier, error) {
	return protocol.DepositTierAt(stDepositPolicy(&StConfig{DepositTiers: tiers, DepositEpochCapRao: ^uint64(0)}), conviction)
}

// stDepositPolicy is the configured schedule in the shared protocol shape, so
// sizing, tier selection and validation use the exact validator formula.
func stDepositPolicy(cfg *StConfig) protocol.DepositPolicy {
	policy := protocol.DepositPolicy{EpochCapRaoPerOperator: cfg.DepositEpochCapRao, ZeroRateAction: cfg.DepositZeroRateAction, Tiers: make([]protocol.DepositTier, len(cfg.DepositTiers))}
	for i, tier := range cfg.DepositTiers {
		policy.Tiers[i] = protocol.DepositTier{MinConvictionRao: tier.MinConvictionRao, RateNumeratorRaoPerGiB: tier.RateNumerator, RateNumeratorRaoPerUser: tier.UserRateNumerator, RateDenominator: tier.RateDenominator}
	}
	return policy
}

// stDepositArtifactUsage verifies the complete operator/artifact identity and
// finalized boundaries before the next deposit consumes its usage and user
// totals. The artifact itself has already passed canonical reconstruction in
// startifact.Read.
func stDepositArtifactUsage(
	artifact *startifact.Artifact,
	record *model.StPayoutArtifact,
	cfg *StConfig,
	epoch uint64,
	policyHash [32]byte,
	startBlock uint64,
	startHash [32]byte,
	endBlock uint64,
	endHash [32]byte,
) (usageBytes uint64, users uint64, err error) {
	if artifact == nil || record == nil || cfg == nil || cfg.ArtifactKey == nil || policyHash == ([32]byte{}) {
		return 0, 0, errors.New("deposit artifact identity is incomplete")
	}
	expectedSigner := crypto.PubkeyToAddress(cfg.ArtifactKey.PublicKey)
	if artifact.DeploymentID != cfg.DeploymentId || artifact.ChainID != cfg.ChainId || artifact.Netuid != uint16(cfg.Netuid) || artifact.Coordinator != cfg.ContractAddress || artifact.SettlementVault != cfg.SettlementVault || artifact.Epoch != epoch || artifact.NoID != cfg.NoId || artifact.Signer != expectedSigner || !strings.EqualFold(artifact.GenesisHash, fmt.Sprintf("0x%x", cfg.GenesisHash)) || !strings.EqualFold(artifact.PolicyHash, fmt.Sprintf("0x%x", policyHash)) {
		return 0, 0, fmt.Errorf("epoch %d payout artifact deployment identity mismatch", epoch)
	}
	if !strings.EqualFold(artifact.ContentHash, record.ContentHash) || artifact.PayoutRoot != record.PayoutRoot {
		return 0, 0, fmt.Errorf("epoch %d payout artifact record mismatch", epoch)
	}
	if artifact.Start.Number != startBlock || artifact.End.Number != endBlock || !strings.EqualFold(artifact.Start.Hash, common.BytesToHash(startHash[:]).Hex()) || !strings.EqualFold(artifact.End.Hash, common.BytesToHash(endHash[:]).Hex()) {
		return 0, 0, fmt.Errorf("epoch %d payout artifact finalized boundary mismatch", epoch)
	}
	return artifact.TotalUsageBytes, artifact.TotalUsers, nil
}

// StDepositSizing is the exact deposit the operator owes for one epoch under
// its configured, policy-mirrored schedule: the previous epoch's signed usage
// and user totals priced at the tier its conviction snapshot selects.
type StDepositSizing struct {
	Epoch       uint64
	SourceEpoch uint64
	UsageBytes  uint64
	Users       uint64
	// ConvictionRao is the conviction snapshot before Epoch.
	ConvictionRao *big.Int
	Tier          protocol.DepositTier
	RequiredRao   *big.Int
	// ZeroPrice is set when the configured schedule prices nothing: no deposit
	// is required, none is sent, and nothing is alerted. The artifact totals
	// are then informational and may be absent (see Note).
	ZeroPrice bool
	Note      string
	// CapSafeHarbor says why the deposit is exactly the cap under the cap safe
	// harbor (st_cap_safe_harbor.go): the source epoch's root is not committed,
	// so it has no totals, and RequiredRao is the cap.
	CapSafeHarbor string
}

func (self *StDepositSizing) String() string {
	if self == nil {
		return ""
	}
	if self.ZeroPrice {
		note := ""
		if self.Note != "" {
			note = "; " + self.Note
		}
		return fmt.Sprintf("price is zero: no demand deposit is required for epoch %d (epoch %d artifact: %d bytes, %d users%s)", self.Epoch, self.SourceEpoch, self.UsageBytes, self.Users, note)
	}
	if self.Epoch == 0 {
		return "epoch 0 has no prior usage artifact: no deposit"
	}
	if self.CapSafeHarbor != "" {
		return fmt.Sprintf("epoch %d requires the cap, %s rao: %s (conviction %s rao; tier >= %d rao)", self.Epoch, self.RequiredRao, self.CapSafeHarbor, self.ConvictionRao, self.Tier.MinConvictionRao)
	}
	return fmt.Sprintf("epoch %d requires %s rao (epoch %d artifact: %d bytes, %d users; conviction %s rao; tier >= %d rao at %d rao/GiB, %d rao/user over %d)", self.Epoch, self.RequiredRao, self.SourceEpoch, self.UsageBytes, self.Users, self.ConvictionRao, self.Tier.MinConvictionRao, self.Tier.RateNumeratorRaoPerGiB, self.Tier.RateNumeratorRaoPerUser, self.Tier.RateDenominator)
}

// stDepositArtifactTotals reads the previous epoch's immutable signed payout
// artifact and returns its usage and user totals, or a retryable outcome when
// it is not available yet.
func stDepositArtifactTotals(ctx context.Context, cfg *StConfig, client StClient, sourceEpoch uint64) (usageBytes uint64, users uint64, failed *StPublishOutcome) {
	authority, err := client.PayoutEpochAuthority(ctx, sourceEpoch)
	if err != nil {
		return 0, 0, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}
	}
	if authority == nil || authority.Epoch != sourceEpoch {
		return 0, 0, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: "payout epoch authority is absent or differs", Retry: true}
	}
	artifactRecord := model.GetStPayoutArtifact(ctx, cfg.DeploymentKey(), sourceEpoch, cfg.NoId)
	if artifactRecord == nil {
		return 0, 0, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: fmt.Sprintf("epoch %d signed payout artifact is not published yet", sourceEpoch), Retry: true}
	}
	store, ok := server.LoadBlobStore()
	if !ok {
		return 0, 0, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: "st payout artifact store is unavailable", Retry: true}
	}
	artifact, _, artifactErr := startifact.Read(ctx, store, artifactRecord.ContentHash)
	if artifactErr != nil {
		return 0, 0, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: fmt.Sprintf("epoch %d signed payout artifact: %v", sourceEpoch, artifactErr), Retry: true}
	}
	usageBytes, users, identityErr := stDepositArtifactUsage(artifact, artifactRecord, cfg, sourceEpoch, authority.PolicyHash, authority.Start.Block, authority.Start.Hash, authority.End.Block, authority.End.Hash)
	if identityErr != nil {
		return 0, 0, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: identityErr.Error(), Retry: true}
	}
	return usageBytes, users, nil
}

// stEpochDepositSizing sizes the epoch's automated deposit under the price the last
// verified sheet puts in force, fetching nothing (bringyourctl st status). The deposit
// task fetches the sheet itself, once per attempt, and sizes under what that returned.
func stEpochDepositSizing(ctx context.Context, cfg *StConfig, client StClient, state *StEpochState, epoch uint64) (*StDepositSizing, *StPublishOutcome, error) {
	policy, failed := stDepositStoredPolicy(ctx, cfg, epoch)
	if failed != nil {
		return nil, failed, nil
	}
	return stEpochDepositSizingUnder(ctx, cfg, client, state, epoch, policy)
}

// stEpochDepositSizingUnder sizes the epoch's automated deposit (D-3) under the
// policy in force for it: the previous epoch's usage and user totals at the
// conviction-snapshot tier, capped by the policy's epoch cap. Epoch 0 has no prior
// usage and sizes to zero. Under a zero-price schedule the requirement is zero
// without reading the source, so a total that is not published yet neither blocks
// nor retries the task; the artifact's totals are still reported when available. A
// priced source epoch's totals come from what settled it (stDepositSourceTotals),
// except that while its v2 root is not committed and the cap safe harbor's signed
// entry is in force the deposit is exactly the cap (st_cap_safe_harbor.go).
func stEpochDepositSizingUnder(ctx context.Context, cfg *StConfig, client StClient, state *StEpochState, epoch uint64, policy protocol.DepositPolicy) (*StDepositSizing, *StPublishOutcome, error) {
	sizing := &StDepositSizing{Epoch: epoch, ConvictionRao: big.NewInt(0), RequiredRao: big.NewInt(0), ZeroPrice: policy.IsZeroPrice()}
	if epoch == 0 {
		return sizing, nil, nil
	}
	sizing.SourceEpoch = epoch - 1
	var usageBytes, users uint64
	var failed *StPublishOutcome
	head := uint64(0)
	if state != nil {
		head = state.HeadBlock
	}
	if sizing.ZeroPrice {
		usageBytes, users, failed = stDepositArtifactTotals(ctx, cfg, client, sizing.SourceEpoch)
	} else {
		usageBytes, users, failed = stDepositSourceTotals(ctx, cfg, client, sizing.SourceEpoch, head)
	}
	if failed != nil {
		if !sizing.ZeroPrice {
			// While the source epoch's root is not committed, the cap safe harbor's
			// signed entry makes the deposit the cap (st_cap_safe_harbor.go).
			if harbor := stDepositCapSafeHarbor(ctx, cfg, client, epoch, sizing.SourceEpoch, head, policy); harbor != "" {
				return stCapSafeHarborSizing(ctx, cfg, client, sizing, policy, harbor)
			}
			return nil, failed, nil
		}
		sizing.Note = failed.Reason
		return sizing, nil, nil
	}
	sizing.UsageBytes, sizing.Users = usageBytes, users
	conviction, convictionErr := client.ConvictionBeforeEpoch(ctx, epoch, cfg.NoId)
	if convictionErr != nil {
		if sizing.ZeroPrice {
			sizing.Note = convictionErr.Error()
			return sizing, nil, nil
		}
		return nil, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: convictionErr.Error(), Retry: true}, nil
	}
	amount, tier, err := protocol.RequiredDepositRao(usageBytes, users, conviction, policy)
	if err != nil {
		return nil, nil, err
	}
	sizing.ConvictionRao, sizing.Tier, sizing.RequiredRao = conviction, tier, amount
	return sizing, nil, nil
}

// StGetDepositSizing reports what the automated deposit for epoch would send
// (bringyourctl st status). An input that is not available yet is an error.
func StGetDepositSizing(ctx context.Context, epoch uint64) (*StDepositSizing, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	state, err := client.Epoch(ctx)
	if err != nil {
		return nil, err
	}
	sizing, failed, err := stEpochDepositSizing(ctx, cfg, client, state, epoch)
	if err != nil {
		return nil, err
	}
	if failed != nil {
		return nil, errors.New(failed.Reason)
	}
	return sizing, nil
}

// stBuildPayoutTree rebuilds the canonical payout Merkle tree from stored
// leaves. Leaves MUST be in LeafIndex order (GetStPayoutLeaves order) so
// Tree.ProofAt(leaf.LeafIndex) addresses the right leaf.
func stBuildPayoutTree(leaves []*model.StPayoutLeaf) (*merkle.Tree, error) {
	merkleLeaves := make([]merkle.Leaf, len(leaves))
	for i, leaf := range leaves {
		merkleLeaves[i] = merkle.PayoutLeaf(leaf.Coldkey, big.NewInt(int64(leaf.ShareBps)))
	}
	return merkle.NewTree(merkleLeaves)
}

// stEpochRowFromState maps the live contract state to the open epoch's
// mirror row (all fields in contract block numbers).
func stEpochRowFromState(state *StEpochState) *model.StEpoch {
	closeBlock := state.EpochStartBlock + state.TEpochBlocks
	return &model.StEpoch{
		Epoch:               state.Epoch,
		StartBlock:          state.EpochStartBlock,
		CommitDeadlineBlock: closeBlock + state.CommitWindowBlocks,
		TrailsDeadlineBlock: closeBlock + state.TrailsWindowBlocks,
		FinalizeBlock:       closeBlock + state.FinalizeOffsetBlocks,
		Status:              model.StEpochStatusOpen,
	}
}

// ---------------------------------------------------------------------------
// Publish flows (st_work + bringyourctl st entry points)
// ---------------------------------------------------------------------------

// StPublishOutcome is the result of one idempotent publish flow.
type StPublishOutcome struct {
	// Status is the model.StPublishStatus* the flow resolved to.
	Status string
	TxHash string
	Reason string
	// Retry is set when the flow should be re-attempted later (transient
	// failure or a window that has not opened yet).
	Retry bool
	// RetryAt optionally hints when (block-deadline derived).
	RetryAt time.Time
}

func (self *StPublishOutcome) String() string {
	parts := []string{self.Status}
	if self.TxHash != "" {
		parts = append(parts, self.TxHash)
	}
	if self.Reason != "" {
		parts = append(parts, self.Reason)
	}
	if self.Retry {
		parts = append(parts, "retry")
	}
	return strings.Join(parts, " ")
}

var errStNotConfigured = errors.New("st: not configured (st.yml missing or disabled)")

// The epoch's root commit window closed before its payout was computed, so no
// root can be committed for it. Finalize records the missed root and the
// funded pool total carries to the next finalized epoch (D-11).
var ErrStCommitWindowClosed = errors.New("st: root commit window closed before the payout was computed")

// stRequire returns the config + client or the not-configured error.
func stRequire() (*StConfig, StClient, error) {
	cfg := stConfig()
	client := stClient()
	if cfg == nil || client == nil {
		return nil, nil, errStNotConfigured
	}
	return cfg, client, nil
}

// stBlockTimeOrEstimate reads a mined block's header time, falling back to
// the ~12s/block estimate from the head anchor.
func stBlockTimeOrEstimate(ctx context.Context, client StClient, state *StEpochState, block uint64, blockSeconds int64) time.Time {
	if block <= state.HeadBlock {
		if blockTime, err := client.BlockTime(ctx, block); err == nil {
			return blockTime
		}
	}
	return stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, block, blockSeconds)
}

// stEpochWindow resolves a closed epoch's [startTime, endTime) wall-clock
// usage window and its boundary blocks [startBlock, closeBlock] (the latter
// drives the head-tier exclusion, which must key off blocks, not wall time).
func stEpochWindow(ctx context.Context, deploymentKey model.StDeploymentKey, client StClient, state *StEpochState, epoch uint64, blockSeconds int64) (startTime time.Time, endTime time.Time, startBlock uint64, closeBlock uint64, err error) {
	closeBlock, err = client.EpochCloseBlock(ctx, epoch)
	if err != nil {
		return time.Time{}, time.Time{}, 0, 0, err
	}
	if row := model.GetStEpoch(ctx, deploymentKey, epoch); row != nil {
		startBlock = row.StartBlock
		if closeBlock == 0 {
			// contract roll has not reached e yet: the intended boundary is
			// still start + tEpoch
			closeBlock = row.StartBlock + state.TEpochBlocks
		}
	} else if closeBlock != 0 {
		if closeBlock < state.TEpochBlocks {
			startBlock = 0
		} else {
			startBlock = closeBlock - state.TEpochBlocks
		}
	} else {
		return time.Time{}, time.Time{}, 0, 0, fmt.Errorf("st: epoch %d window unknown (no mirror row, not rolled)", epoch)
	}
	startTime = stBlockTimeOrEstimate(ctx, client, state, startBlock, blockSeconds)
	endTime = stBlockTimeOrEstimate(ctx, client, state, closeBlock, blockSeconds)
	return startTime, endTime, startBlock, closeBlock, nil
}

// stContributingClientCkeys preloads the client_id -> ckey (client Ed25519
// public key) map for every distinct verify client contributing to an epoch,
// so the head-tier exclusion resolves membership without a per-leaf lookup. It
// is skipped entirely when there is no active head binding (the common case),
// and otherwise issues a single batched read (one Redis MGET).
func stContributingClientCkeys(ctx context.Context, reliabilities []*model.StClientReliability, hasHeadBindings bool) map[server.Id][32]byte {
	if !hasHeadBindings {
		return nil
	}
	seen := map[server.Id]bool{}
	clientIds := make([]server.Id, 0, len(reliabilities))
	for _, reliability := range reliabilities {
		if !seen[reliability.ClientId] {
			seen[reliability.ClientId] = true
			clientIds = append(clientIds, reliability.ClientId)
		}
	}
	return model.GetStContributingClientCkeys(ctx, clientIds)
}

// StCloseOperatorEpoch captures exactly one operator pool at its deterministic
// boundary. If the close-grace window was missed, the immutable vault records
// a zero-funded deferred epoch; accumulated stake remains for the next timely
// boundary and can never be lumped into the missed epoch.
func StCloseOperatorEpoch(ctx context.Context, epoch uint64) (*StPublishOutcome, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	if err := stPayoutAdmission(ctx, cfg); err != nil {
		return nil, err
	}
	if err := stV1EpochAdmission(ctx, cfg, epoch); err != nil {
		return nil, err
	}
	pool, err := client.PoolState(ctx, epoch, cfg.NoId)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if pool.Status != 0 {
		return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: "operator epoch already captured/deferred"}, nil
	}
	state, err := client.Epoch(ctx)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	end, err := client.EpochCloseBlock(ctx, epoch)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if state.HeadBlock < end {
		return &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("close opens at block %d", end), Retry: true, RetryAt: stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, end, cfg.BlockSeconds)}, nil
	}
	var txHash string
	if state.CloseGraceBlocks != 0 && state.HeadBlock > end+state.CloseGraceBlocks {
		txHash, err = client.DeferMissedEmission(ctx, epoch, cfg.NoId)
	} else {
		txHash, err = client.CloseOperatorEpoch(ctx, epoch, cfg.NoId)
	}
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, TxHash: txHash, Reason: err.Error(), Retry: true}, nil
	}
	return &StPublishOutcome{Status: model.StPublishStatusConfirmed, TxHash: txHash}, nil
}

func stSnapshotHash(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:])
}

func stId16(id server.Id) [16]byte {
	var out [16]byte
	copy(out[:], id.Bytes())
	return out
}

// Copies and deterministically orders database rows before any positional
// binding lookup or snapshot commitment. One logical provider must have one
// network attribution in a payout epoch; ambiguous duplicates fail closed.
func stCanonicalProviderUsages(usages []*model.StProviderUsage) ([]*model.StProviderUsage, error) {
	result := append([]*model.StProviderUsage(nil), usages...)
	for index, usage := range result {
		if usage == nil || usage.ClientId == (server.Id{}) || usage.NetworkId == (server.Id{}) || usage.PayoutByteCount < 0 {
			return nil, fmt.Errorf("provider usage row %d is nil, zero-identity, or negative", index)
		}
	}
	sort.Slice(result, func(left, right int) bool {
		if compared := result[left].ClientId.Cmp(result[right].ClientId); compared != 0 {
			return compared < 0
		}
		return result[left].NetworkId.Less(result[right].NetworkId)
	})
	for index := 1; index < len(result); index++ {
		if result[index-1].ClientId == result[index].ClientId {
			return nil, fmt.Errorf("provider %s has ambiguous usage in multiple network rows", result[index].ClientId)
		}
	}
	return result, nil
}

// Joins canonical per-client usage to that same client's wallet, reliability,
// and positional fleet binding. Sharing an account network never merges
// provider eligibility or lets one promoted head suppress another provider.
func stBuildReleaseProviderInputs(
	usages []*model.StProviderUsage,
	reliabilityRows []*model.StClientReliability,
	wallets map[server.Id]*model.StProviderWallet,
	bindings []*StFleetBindingState,
	reliabilityAMin int64,
) ([]startifact.ProviderInput, error) {
	if len(bindings) != len(usages) {
		return nil, fmt.Errorf("bindingAt batch returned %d rows for %d clients", len(bindings), len(usages))
	}
	type reliability struct{ assignments, confirmations uint64 }
	reliabilities := map[server.Id]reliability{}
	for _, row := range reliabilityRows {
		r := reliabilities[row.ClientId]
		if row.Assignments > 0 {
			r.assignments += uint64(row.Assignments)
		}
		if row.Confirmations > 0 {
			r.confirmations += uint64(row.Confirmations)
		}
		reliabilities[row.ClientId] = r
	}
	providers := make([]startifact.ProviderInput, 0, len(usages))
	for index, usage := range usages {
		provider := startifact.ProviderInput{ClientID: stId16(usage.ClientId), NetworkID: stId16(usage.NetworkId)}
		if usage.PayoutByteCount > 0 {
			provider.UsageBytes = uint64(usage.PayoutByteCount)
		}
		r := reliabilities[usage.ClientId]
		provider.Assignments, provider.Confirmations = r.assignments, r.confirmations
		if provider.Confirmations > provider.Assignments {
			provider.Confirmations = provider.Assignments
		}
		if wallet := wallets[usage.ClientId]; wallet != nil {
			provider.Coldkey = wallet.ColdkeyPubkey
		} else {
			provider.ExclusionReason = "missing_payout_wallet"
		}
		binding := bindings[index]
		if binding == nil {
			return nil, fmt.Errorf("bindingAt batch row %d for %s is nil", index, usage.ClientId)
		}
		if binding.Active {
			provider.HeadExcluded = true
			provider.BindingGeneration = binding.Generation
			provider.ExclusionReason = "head_fleet_active"
		}
		provider.Eligible = provider.UsageBytes > 0 && provider.Assignments >= uint64(reliabilityAMin) && provider.Confirmations > 0 && provider.Coldkey != ([32]byte{}) && !provider.HeadExcluded
		if !provider.Eligible && provider.ExclusionReason == "" {
			provider.ExclusionReason = "reliability_exposure_floor"
		}
		providers = append(providers, provider)
	}
	return providers, nil
}

func stComputeReleasePayout(
	ctx context.Context,
	cfg *StConfig,
	client StClient,
	epoch uint64,
	startTime, endTime time.Time,
	startBlock, closeBlock uint64,
	authority *StPayoutEpochAuthority,
) ([32]byte, int, error) {
	if prior := model.GetStPayoutArtifact(ctx, cfg.DeploymentKey(), epoch, cfg.NoId); prior != nil {
		return prior.PayoutRoot, len(model.GetStPayoutLeaves(ctx, cfg.DeploymentKey(), epoch, cfg.NoId)), nil
	}
	payout, err := stPrepareReleasePayout(ctx, cfg, client, epoch, startTime, endTime, startBlock, closeBlock, authority, false)
	if err != nil {
		return [32]byte{}, 0, err
	}
	return stPublishReleasePayout(ctx, cfg, epoch, endTime, payout)
}

// Everything one release payout reads and derives before anything is retained
// or published. Preparing it publishes nothing and sends no transaction, and
// without a configured roster it writes no row, so the dry run shares the
// close's exact computation.
type stReleasePayout struct {
	// signed and verified, not yet published
	Artifact          *payoutartifact.Artifact
	Wallets           map[server.Id]*model.StProviderWallet
	WalletSelection   *StPayoutWalletSelection
	NetworkForClient  map[[16]byte]server.Id
	WholeExpectation  payoutartifact.WholeWorkExpectation
	UsageStart        time.Time
	UsageEnd          time.Time
	UsageReadDuration time.Duration
}

func stPrepareReleasePayout(
	ctx context.Context,
	cfg *StConfig,
	client StClient,
	epoch uint64,
	startTime, endTime time.Time,
	startBlock, closeBlock uint64,
	authority *StPayoutEpochAuthority,
	// the dry run: a configured roster's preparation retains observations
	readOnly bool,
) (*stReleasePayout, error) {
	if err := stPayoutAdmission(ctx, cfg); err != nil {
		return nil, err
	}
	transition, err := server.LoadProviderPayoutEarningPolicy(ctx)
	if err != nil {
		return nil, err
	}
	usageStart, usageEnd := transition.SnWindow(startTime, endTime)
	if !usageStart.Before(usageEnd) {
		return nil, fmt.Errorf("sn: epoch has no post-cutoff earning window")
	}
	usageReadStart := time.Now()
	usages, closedWork, wholeWindow, err := model.GetStEpochProviderUsageWholeCensus(ctx, epoch, startTime, endTime)
	usageReadDuration := time.Since(usageReadStart)
	if err != nil {
		return nil, err
	}
	usages, err = stCanonicalProviderUsages(usages)
	if err != nil {
		return nil, err
	}
	// The close path already owns the read which selected this exact window.
	// Direct retained-window callers must obtain the same authority here.
	if authority == nil {
		authority, err = client.PayoutEpochAuthority(ctx, epoch)
		if err != nil {
			return nil, err
		}
	}
	// The current configuration supplies the pricing and reliability rules.
	// It cannot mint a historical artifact under a different policy. Existing
	// signed artifacts above remain immutable and need no original local file.
	if authority == nil || authority.Epoch != epoch || authority.PolicyHash != cfg.PolicyHash || authority.Start.Block != startBlock || authority.End.Block != closeBlock || !authority.StartTime.Equal(startTime) || !authority.EndTime.Equal(endTime) {
		return nil, errors.New("st: payout policy or window differs from authenticated epoch authority")
	}
	workAuthority, workConfigured, err := stLoadProviderWorkAuthority(ctx, cfg, authority)
	if err != nil {
		return nil, err
	}
	if readOnly && workConfigured {
		return nil, ErrStPayoutDryRunRosterConfigured
	}
	usages, err = stProviderWorkUsages(ctx, workAuthority, usages)
	if err != nil {
		return nil, err
	}
	usageClientIds := make([]server.Id, len(usages))
	for index, usage := range usages {
		usageClientIds[index] = usage.ClientId
	}
	reliabilityRows, err := model.GetStEpochPayoutReliability(ctx, usageStart, usageEnd, usageClientIds)
	if err != nil {
		return nil, err
	}
	wallets, walletSelection, err := stSelectReleasePayoutWallets(ctx, cfg, workAuthority, workConfigured, authority, usages)
	if err != nil {
		return nil, err
	}
	networkForClient := map[[16]byte]server.Id{}
	clientIds := make([][16]byte, len(usages))
	for index, usage := range usages {
		clientIds[index] = stId16(usage.ClientId)
		networkForClient[clientIds[index]] = usage.NetworkId
	}
	bindings, err := client.BindingsAt(ctx, clientIds, epoch, startBlock, closeBlock)
	if err != nil {
		return nil, fmt.Errorf("bindingAt batch: %w", err)
	}
	providers, err := stBuildReleaseProviderInputs(usages, reliabilityRows, wallets, bindings, cfg.ReliabilityAMin)
	if err != nil {
		return nil, err
	}
	// The attested user count is the stats feed's per-block `users` figure
	// over this epoch's window; with the usage bytes it sizes the next deposit.
	epochUsers := model.CountTopLevelClientsWithContractInEpoch(ctx, usageStart, usageEnd)
	if epochUsers < 0 {
		return nil, fmt.Errorf("epoch %d user count is negative", epoch)
	}
	operatorSnapshot := map[string]any{"no_id": cfg.NoId, "epoch": epoch, "policy_hash": fmt.Sprintf("0x%x", authority.PolicyHash)}
	if transition != nil {
		operatorSnapshot["earning_policy_sha256"] = transition.ConfigSha256
		operatorSnapshot["earning_start_utc"] = usageStart.UTC().Format(time.RFC3339Nano)
		operatorSnapshot["earning_end_utc"] = usageEnd.UTC().Format(time.RFC3339Nano)
	}
	fleetSnapshot := make([]map[string]any, 0, len(providers))
	for _, p := range providers {
		fleetSnapshot = append(fleetSnapshot, map[string]any{"client_id": fmt.Sprintf("%x", p.ClientID), "head": p.HeadExcluded, "generation": p.BindingGeneration})
	}
	if closedWork != nil {
		closedWork.DeploymentId, closedWork.ChainId = cfg.DeploymentId, cfg.ChainId
		closedWork.GenesisHash, closedWork.Netuid = fmt.Sprintf("0x%x", cfg.GenesisHash), uint16(cfg.Netuid)
		closedWork.Coordinator, closedWork.SettlementVault = cfg.ContractAddress, cfg.SettlementVault
		closedWork.Epoch, closedWork.NoId = epoch, cfg.NoId
		closedWork.PolicyHash = fmt.Sprintf("0x%x", authority.PolicyHash)
		closedWork.Start = startifact.Boundary{Number: startBlock, Hash: common.Hash(authority.Start.Hash).Hex()}
		closedWork.End = startifact.Boundary{Number: closeBlock, Hash: common.Hash(authority.End.Hash).Hex()}
	}
	wholeInventory, wholeExpectation, err := stPrepareApprovedWholeWorkInventory(ctx, workAuthority, authority, wholeWindow)
	if err != nil {
		return nil, err
	}
	if workAuthority != nil && workAuthority.Authority.ExpectedProviders != nil && wholeInventory == nil {
		return nil, payoutartifact.ErrClosedWorkUnavailable
	}
	if closedWork != nil {
		closedWork.WholeInventory = wholeInventory
	}
	artifact, err := startifact.BuildWithContext(ctx, startifact.BuildInput{
		ClosedWork:   closedWork,
		DeploymentID: cfg.DeploymentId, GenesisHash: fmt.Sprintf("0x%x", cfg.GenesisHash), PolicyHash: fmt.Sprintf("0x%x", authority.PolicyHash),
		ChainID: cfg.ChainId, Netuid: uint16(cfg.Netuid), Coordinator: cfg.ContractAddress,
		SettlementVault: cfg.SettlementVault, Epoch: epoch, NoID: cfg.NoId,
		Start:                startifact.Boundary{Number: startBlock, Hash: common.Hash(authority.Start.Hash).Hex()},
		End:                  startifact.Boundary{Number: closeBlock, Hash: common.Hash(authority.End.Hash).Hex()},
		OperatorSnapshotHash: stSnapshotHash(operatorSnapshot), FleetSnapshotHash: stSnapshotHash(fleetSnapshot),
		Providers:       providers,
		TotalUsers:      uint64(epochUsers),
		ReliabilityAMin: uint64(cfg.ReliabilityAMin), CreatedAt: endTime,
	})
	if err != nil {
		return nil, err
	}
	if err := startifact.Sign(artifact, cfg.ArtifactKey); err != nil {
		return nil, err
	}
	if artifact.ClosedWork != nil && artifact.ClosedWork.WholeInventory == nil {
		selection, err := model.GetProviderPayoutEarningSelection(ctx)
		if err != nil {
			return nil, err
		}
		if _, err := payoutartifact.VerifyClosedWorkReportsWithEarningSelection(ctx, artifact, common.Address{}, selection); err != nil {
			return nil, err
		}
	}
	return &stReleasePayout{
		Artifact:          artifact,
		Wallets:           wallets,
		WalletSelection:   walletSelection,
		NetworkForClient:  networkForClient,
		WholeExpectation:  wholeExpectation,
		UsageStart:        usageStart,
		UsageEnd:          usageEnd,
		UsageReadDuration: usageReadDuration,
	}, nil
}

// The artifact record is written last, so a recorded artifact always has its
// whole-work window, wallet resolutions and leaves.
func stPublishReleasePayout(ctx context.Context, cfg *StConfig, epoch uint64, endTime time.Time, payout *stReleasePayout) ([32]byte, int, error) {
	artifact := payout.Artifact
	if err := stRetainWholeWorkWindow(ctx, artifact, payout.WholeExpectation); err != nil {
		return [32]byte{}, 0, err
	}
	store, ok := server.LoadBlobStore()
	if !ok {
		return [32]byte{}, 0, fmt.Errorf("st payout artifact store is unavailable")
	}
	published, err := startifact.Publish(ctx, store, artifact)
	if err != nil {
		return [32]byte{}, 0, err
	}
	// which consent selected each earning wallet, retained before the artifact
	// record so a recorded artifact always has its resolutions
	resolutions := make([]*model.StPayoutWalletResolution, 0, len(payout.Wallets))
	for _, wallet := range payout.Wallets {
		if wallet.Resolution != nil {
			resolutions = append(resolutions, wallet.Resolution)
		}
	}
	if err := model.AddStPayoutWalletResolutions(ctx, cfg.DeploymentKey(), epoch, cfg.NoId, resolutions); err != nil {
		return [32]byte{}, 0, err
	}
	leaves := make([]*model.StPayoutLeaf, len(artifact.Leaves))
	for i, leaf := range artifact.Leaves {
		clientId := server.Id(leaf.ClientID)
		leaves[i] = &model.StPayoutLeaf{Epoch: epoch, NoId: cfg.NoId, ClientId: &clientId, NetworkId: payout.NetworkForClient[leaf.ClientID], Coldkey: leaf.Coldkey, ShareBps: int(leaf.ShareBPS), LeafIndex: i}
	}
	model.SetStPayoutLeaves(ctx, cfg.DeploymentKey(), epoch, cfg.NoId, leaves)
	model.AddStPayoutArtifact(ctx, cfg.DeploymentKey(), &model.StPayoutArtifact{Epoch: epoch, NoId: cfg.NoId, ContentHash: published.ContentHash,
		ContentKey: published.ContentKey, HistoryKey: published.HistoryKey, PayoutRoot: artifact.PayoutRoot, CreateTime: endTime})
	return artifact.PayoutRoot, len(leaves), nil
}

// StComputeEpochPayout computes and stores the payout leaves for a closed
// epoch (the StEpochClose step): map the epoch boundary blocks to a
// wall-clock window, read payment-independent completed usage × reliability
// (`verify_provider_stats`), join claim wallets, aggregate per coldkey,
// allocate exactly 10,000 bps by largest remainder, and store the canonical leaf set. Returns the Merkle
// root (zero when there are no leaves).
//
// Recomputation before the root is committed on chain is idempotent
// (SetStPayoutLeaves replaces the set).
func StComputeEpochPayout(ctx context.Context, epoch uint64) (root [32]byte, leafCount int, returnErr error) {
	cfg, client, err := stRequire()
	if err != nil {
		return root, 0, err
	}
	if err := stPayoutAdmission(ctx, cfg); err != nil {
		return root, 0, err
	}
	if err := stV1EpochAdmission(ctx, cfg, epoch); err != nil {
		return root, 0, err
	}
	// A fully published release artifact is immutable and proves that all
	// preceding close/snapshot work succeeded. Retried or duplicate close tasks
	// must return it before consuming any public-RPC quota.
	if cfg.SettlementVault != (common.Address{}) {
		if prior := model.GetStPayoutArtifact(ctx, cfg.DeploymentKey(), epoch, cfg.NoId); prior != nil {
			return prior.PayoutRoot, len(model.GetStPayoutLeaves(ctx, cfg.DeploymentKey(), epoch, cfg.NoId)), nil
		}
	}
	state, err := client.Epoch(ctx)
	if err != nil {
		return root, 0, err
	}
	if epoch >= state.PendingEpoch {
		return root, 0, fmt.Errorf("st: epoch %d is not closed yet (pending %d)", epoch, state.PendingEpoch)
	}
	if cfg.SettlementVault != (common.Address{}) {
		outcome, closeErr := StCloseOperatorEpoch(ctx, epoch)
		if closeErr != nil {
			return root, 0, closeErr
		}
		if outcome.Retry || outcome.Status == model.StPublishStatusFailed {
			return root, 0, fmt.Errorf("st: epoch %d emission close not confirmed: %s", epoch, outcome)
		}
		// The emission is captured or deferred, so finalize can record a
		// missed root. Past the deadline the commit path refuses, so the
		// payout is not recomputed on every retry.
		closeBlock, err := client.EpochCloseBlock(ctx, epoch)
		if err != nil {
			return root, 0, err
		}
		if closeBlock != 0 && closeBlock+state.CommitWindowBlocks < state.HeadBlock {
			return root, 0, ErrStCommitWindowClosed
		}
		authority, err := client.PayoutEpochAuthority(ctx, epoch)
		if err != nil {
			return root, 0, err
		}
		if authority == nil || authority.Epoch != epoch {
			return root, 0, errors.New("st: payout epoch authority is absent or differs")
		}
		return stComputeReleasePayout(ctx, cfg, client, epoch, authority.StartTime, authority.EndTime, authority.Start.Block, authority.End.Block, authority)
	}

	startTime, endTime, startBlock, closeBlock, err := stEpochWindow(ctx, cfg.DeploymentKey(), client, state, epoch, cfg.BlockSeconds)
	if err != nil {
		return root, 0, err
	}

	usages, err := model.GetStEpochNetworkUsage(ctx, startTime, endTime)
	if err != nil {
		return root, 0, err
	}
	reliabilities := model.GetStEpochClientReliability(ctx, startTime, endTime)
	wallets := model.GetAllStWalletColdkeys(ctx)

	// Head-tier exclusion (WHITEPAPER §8.4/§11.4): a provider promoted to the
	// head tier is paid natively by Yuma, so it must never also earn a pool
	// share (never paid twice). Head bindings are keyed by the provider's
	// client public key (ckey); preload the contributing clients' ckeys (one
	// batched read, and only when a head binding actually exists) and drop any
	// network with a head-bound client before aggregation, so a promoted
	// provider's usage/reliability never enters a leaf.
	//
	// HF-1: exclude any ckey head-bound at ANY block in the epoch's
	// [startBlock, closeBlock] window — NOT just the ones still bound now. The
	// validator pays head emission per tempo across the epoch, so a provider
	// bound for the epoch that calls unbindHead just before close still earned
	// head emission and must stay out of the pool for that epoch.
	headBoundCkeys := model.GetHeadBoundCkeysInEpoch(ctx, cfg.DeploymentKey(), startBlock, closeBlock)
	clientCkeys := stContributingClientCkeys(ctx, reliabilities, 0 < len(headBoundCkeys))

	entries := stBuildShareEntries(usages, reliabilities, wallets, clientCkeys, headBoundCkeys)

	shares := stComputePayoutShares(entries, cfg.ReliabilityAMin)
	leaves := make([]*model.StPayoutLeaf, len(shares))
	for i, share := range shares {
		leaves[i] = &model.StPayoutLeaf{
			Epoch:     epoch,
			NoId:      cfg.NoId,
			NetworkId: share.NetworkId,
			Coldkey:   share.Coldkey,
			ShareBps:  share.ShareBps,
			LeafIndex: i,
		}
	}
	model.SetStPayoutLeaves(ctx, cfg.DeploymentKey(), epoch, cfg.NoId, leaves)

	if len(leaves) == 0 {
		glog.Infof("[st]epoch %d close: no payout leaves (usage networks=%d, wallets=%d)\n", epoch, len(usages), len(wallets))
		return root, 0, nil
	}
	tree, err := stBuildPayoutTree(leaves)
	if err != nil {
		return root, 0, err
	}
	root = tree.Root()
	glog.Infof("[st]epoch %d close: %d leaves, root 0x%x, window [%s, %s)\n", epoch, len(leaves), root, startTime, endTime)
	return root, len(leaves), nil
}

// stPublishReasonMaxChars is st_publish.error's varchar(1024).
const stPublishReasonMaxChars = 1024

// stPublishResolveTimeout bounds recording an outcome after its attempt has stopped.
const stPublishResolveTimeout = 30 * time.Second

// stPublishReason is an outcome's reason as the publish column can hold it: no
// endpoint and its key, valid text, and no longer than the column.
func stPublishReason(reason string) string {
	reason = strings.ReplaceAll(strings.ToValidUTF8(stScrubEndpoints(reason), "\uFFFD"), "\x00", "")
	if utf8.RuneCountInString(reason) <= stPublishReasonMaxChars {
		return reason
	}
	return string([]rune(reason)[:stPublishReasonMaxChars])
}

// stResolvePublish records the outcome of a publish attempt. It runs on a bounded
// context of its own, so an attempt whose task was stopped still resolves its row
// rather than leaving it pending forever.
func stResolvePublish(ctx context.Context, publishId server.Id, outcome *StPublishOutcome) {
	var txHash *string
	if outcome.TxHash != "" {
		txHash = &outcome.TxHash
	}
	var errorMessage *string
	if outcome.Reason != "" {
		reason := stPublishReason(outcome.Reason)
		errorMessage = &reason
	}
	resolveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stPublishResolveTimeout)
	defer cancel()
	model.UpdateStPublish(resolveCtx, publishId, outcome.Status, txHash, errorMessage)
}

// StCommitEpochRoot publishes the payout root for a closed epoch
// (commitOperator, the ≤ +commitWindow deadline path — D-11). Idempotent:
// a root already on chain resolves to skipped. Emits the T-2h alert when
// the (estimated) time to the commit deadline is under stCommitAlertLead
// and the root is still unconfirmed.
func StCommitEpochRoot(ctx context.Context, epoch uint64) (*StPublishOutcome, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	if err := stPayoutAdmission(ctx, cfg); err != nil {
		return nil, err
	}
	if err := stV1EpochAdmission(ctx, cfg, epoch); err != nil {
		return nil, err
	}

	// idempotency: the root may already be on chain (previous attempt,
	// manual bringyourctl/stctl commit, or an ambiguous timed-out send)
	pool, err := client.PoolState(ctx, epoch, cfg.NoId)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if pool.CommittedRoot != ([32]byte{}) {
		model.SetStEpochStatus(ctx, cfg.DeploymentKey(), epoch, model.StEpochStatusCommitted)
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: fmt.Sprintf("root already committed on chain: 0x%x", pool.CommittedRoot),
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindCommit)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}
	if pool.Finalized {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: "epoch already finalized without a commit (pool total carried)",
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindCommit)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}

	leaves := model.GetStPayoutLeaves(ctx, cfg.DeploymentKey(), epoch, cfg.NoId)
	if len(leaves) == 0 {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: "no payout leaves for epoch (nothing to commit; pool total carries)",
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindCommit)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}
	tree, err := stBuildPayoutTree(leaves)
	if err != nil {
		return nil, err
	}
	root := tree.Root()
	var artifactCommitment []byte
	if cfg.SettlementVault != (common.Address{}) {
		artifact := model.GetStPayoutArtifact(ctx, cfg.DeploymentKey(), epoch, cfg.NoId)
		if artifact == nil {
			return nil, fmt.Errorf("st: epoch %d payout artifact is missing", epoch)
		}
		if artifact.PayoutRoot != root {
			return nil, fmt.Errorf("st: epoch %d artifact root does not match stored leaves", epoch)
		}
		hashHex := strings.TrimPrefix(artifact.ContentHash, "sha256:")
		artifactCommitment, err = hex.DecodeString(hashHex)
		if err != nil || len(artifactCommitment) != 32 {
			return nil, fmt.Errorf("st: epoch %d artifact content hash is invalid", epoch)
		}
	}

	// window checks — in blocks, per the contract clock
	state, err := client.Epoch(ctx)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	closeBlock, err := client.EpochCloseBlock(ctx, epoch)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if closeBlock == 0 {
		if epoch >= state.PendingEpoch {
			return &StPublishOutcome{
				Status: model.StPublishStatusSkipped,
				Reason: fmt.Sprintf("epoch %d not closed yet (pending %d)", epoch, state.PendingEpoch),
				Retry:  true,
			}, nil
		}
		// closed by chain time but not rolled: commitOperator rolls lazily
		// on entry, so the send below is still valid; use the projected
		// boundary for the deadline math
		closeBlock = state.EpochStartBlock + state.TEpochBlocks
	}
	deadlineBlock := closeBlock + state.CommitWindowBlocks
	if deadlineBlock < state.HeadBlock {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusFailed,
			Reason: fmt.Sprintf("commit window closed at block %d (head %d); pool total carries to the next epoch", deadlineBlock, state.HeadBlock),
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindCommit)
		stResolvePublish(ctx, publishId, outcome)
		glog.Errorf("[st]epoch %d commit MISSED: %s\n", epoch, outcome.Reason)
		return outcome, nil
	}

	// D-11 T-2h alert
	blocksLeft := deadlineBlock - state.HeadBlock
	timeLeft := time.Duration(blocksLeft) * time.Duration(cfg.BlockSeconds) * time.Second
	if timeLeft < stCommitAlertLead {
		glog.Errorf("[st]epoch %d commit DEADLINE ALERT: unconfirmed with ~%s left (deadline block %d, head %d)\n", epoch, timeLeft, deadlineBlock, state.HeadBlock)
	}

	publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindCommit)
	txHash, err := client.CommitPayoutRoot(ctx, epoch, cfg.NoId, root, artifactCommitment)
	if err != nil {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusFailed,
			TxHash: txHash,
			Reason: err.Error(),
			Retry:  true,
		}
		stResolvePublish(ctx, publishId, outcome)
		glog.Errorf("[st]epoch %d commit attempt failed: %s\n", epoch, err)
		return outcome, nil
	}
	outcome := &StPublishOutcome{
		Status: model.StPublishStatusConfirmed,
		TxHash: txHash,
	}
	stResolvePublish(ctx, publishId, outcome)
	model.SetStEpochStatus(ctx, cfg.DeploymentKey(), epoch, model.StEpochStatusCommitted)
	glog.Infof("[st]epoch %d commit confirmed: root 0x%x tx %s\n", epoch, root, txHash)
	return outcome, nil
}

const (
	// stDepositMaxAttemptRows bounds the publish rows of one kind one epoch's
	// attempts write. A refusal can last the whole epoch, and every sync turn and
	// every retry reads the epoch's rows.
	stDepositMaxAttemptRows = 16
	// stDepositStaleRowAge is past the deposit task's MaxTime, so a row still pending
	// after it belongs to an attempt that is gone.
	stDepositStaleRowAge = 61 * time.Minute
)

// stDepositPublishRow is the publish row of one attempt. The first rows of a kind are
// new; past the bound the newest is reused unless it records a transaction, so a
// long refusal keeps its first rows and its latest state. A row an attempt that is
// gone left pending is resolved here. A row's update time is when it last became
// pending, created or reused, so a row another attempt has just reused is not taken
// for one left behind.
func stDepositPublishRow(ctx context.Context, cfg *StConfig, epoch uint64, kind string) server.Id {
	count := 0
	var last *model.StPublish
	for _, publish := range model.GetStPublishes(ctx, cfg.DeploymentKey(), epoch) {
		if publish.Kind != kind {
			continue
		}
		count, last = count+1, publish
		if publish.Status == model.StPublishStatusPending && stDepositStaleRowAge < server.NowUtc().Sub(publish.UpdateTime) {
			stResolvePublish(ctx, publish.PublishId, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: "the attempt stopped before it resolved"})
		}
	}
	if count < stDepositMaxAttemptRows || last.Status == model.StPublishStatusConfirmed || last.TxHash != nil {
		return model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, kind)
	}
	model.UpdateStPublish(ctx, last.PublishId, model.StPublishStatusPending, nil, nil)
	return last.PublishId
}

// stDepositRecordFailure records a failed attempt that wrote nothing to chain. The
// same reason as the kind's newest row updates that row, so its create and update
// times say how long the refusal has lasted.
func stDepositRecordFailure(ctx context.Context, cfg *StConfig, epoch uint64, kind string, outcome *StPublishOutcome) {
	var last *model.StPublish
	for _, publish := range model.GetStPublishes(ctx, cfg.DeploymentKey(), epoch) {
		if publish.Kind == kind {
			last = publish
		}
	}
	if last != nil && last.Status == outcome.Status && last.Error != nil && *last.Error == stPublishReason(outcome.Reason) {
		stResolvePublish(ctx, last.PublishId, outcome)
		return
	}
	stResolvePublish(ctx, stDepositPublishRow(ctx, cfg, epoch, kind), outcome)
}

// stDepositResolveOnPanic is deferred around one chain write. A send that panics,
// as a database read does once its task is stopped, still resolves its row.
func stDepositResolveOnPanic(ctx context.Context, publishId server.Id) {
	if r := recover(); r != nil {
		stResolvePublish(ctx, publishId, &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: fmt.Sprintf("the attempt stopped: %v", r)})
		panic(r)
	}
}

// StDepositForEpoch is one attempt of the demand deposit for the CURRENT open
// epoch (a deposit for a passed epoch is skipped). The price is the signed sheet's
// for this epoch, fetched once per attempt, and prices the PREVIOUS epoch's usage,
// hard-capped by the policy in force and deposit_epoch_cap_rao (D-3). The attempt
// converts USDC for what the alpha wallet lacks, stages into this NO's isolated
// deposit hotkey and executes the exact reserve transition, each recorded as a
// publish row (kinds deposit_push / deposit). A size the caller names does not
// convert: see StDepositForEpochConverting.
func StDepositForEpoch(ctx context.Context, epoch uint64, overrideRao *big.Int) (*StPublishOutcome, error) {
	return stDepositScrubbed(ctx, epoch, overrideRao, overrideRao == nil)
}

// StDepositForEpochConverting is StDepositForEpoch with the conversion of USDC
// allowed for a size the caller names, which only its explicit request may spend.
func StDepositForEpochConverting(ctx context.Context, epoch uint64, overrideRao *big.Int) (*StPublishOutcome, error) {
	return stDepositScrubbed(ctx, epoch, overrideRao, true)
}

// Whatever an attempt returns reaches a log or the operator's terminal, and an RPC
// read's error names the endpoint it tried. Every attempt is counted by its outcome
// (urnetwork_st_deposit_attempts_total).
func stDepositScrubbed(ctx context.Context, epoch uint64, overrideRao *big.Int, convert bool) (*StPublishOutcome, error) {
	outcome, err := stDepositAttempt(ctx, epoch, overrideRao, convert)
	stDepositAttempts.WithLabelValues(stDepositOutcomeClass(outcome, err)).Inc()
	if err != nil {
		if scrubbed := stScrubEndpoints(err.Error()); scrubbed != err.Error() {
			err = errors.New(scrubbed)
		}
		return nil, err
	}
	if outcome != nil {
		outcome.Reason = stScrubEndpoints(outcome.Reason)
	}
	return outcome, nil
}

func stDepositAttempt(ctx context.Context, epoch uint64, overrideRao *big.Int, convert bool) (*StPublishOutcome, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	if err := stPayoutAdmission(ctx, cfg); err != nil {
		return nil, err
	}

	state, err := client.Epoch(ctx)
	if err != nil {
		return stDepositSoon(err.Error()), nil
	}
	if state.Epoch != epoch || state.PendingEpoch != epoch {
		// deposit() lazily rolls, so a send now would credit a different
		// epoch than intended — never send. Only a view past the epoch ends its
		// chain: one behind it, as after a failover to a node that lags, writes
		// nothing and comes again shortly.
		if !stDepositEpochPassedAt(state, epoch) {
			return stDepositSoon(fmt.Sprintf("the chain view is at epoch %d (pending %d), behind epoch %d", state.Epoch, state.PendingEpoch, epoch)), nil
		}
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: fmt.Sprintf("epoch %d is not the current epoch (rolled %d, pending %d)", epoch, state.Epoch, state.PendingEpoch),
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindDeposit)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}

	// Idempotency: release 1.0 reads the coordinator's exact per-NO epoch
	// counter. The event-log fallback below exists only for the quarantined
	// legacy contract generation.
	deposited := model.SumStDepositedRao(ctx, cfg.DeploymentKey(), epoch, cfg.NoId)
	if cfg.SettlementVault != (common.Address{}) {
		deposited, err = client.EpochDeposit(ctx, epoch, cfg.NoId)
		if err != nil {
			return stDepositSoon(err.Error()), nil
		}
	}
	if 0 < deposited.Sign() {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: fmt.Sprintf("epoch %d already has %s rao deposited", epoch, deposited),
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindDeposit)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}

	// sizing
	var amount *big.Int
	if overrideRao != nil {
		amount = new(big.Int).Set(overrideRao)
		// the config cap is the custody blast-radius control (D-3) and
		// applies to manual sizes too
		capBig := new(big.Int).SetUint64(cfg.DepositEpochCapRao)
		if cfg.DepositEpochCapRao == 0 || 0 < amount.Cmp(capBig) {
			return nil, fmt.Errorf("st: deposit %s rao exceeds deposit_epoch_cap_rao %d", amount, cfg.DepositEpochCapRao)
		}
	} else {
		policy, unknown := stDepositEffectivePolicy(ctx, cfg, epoch)
		if unknown != nil {
			return unknown, nil
		}
		sizing, failed, err := stEpochDepositSizingUnder(ctx, cfg, client, state, epoch, policy)
		if err != nil {
			return nil, err
		}
		if failed != nil {
			// The source totals are on their way: the deposit is due as soon as
			// they exist.
			if failed.RetryAt.IsZero() {
				failed.RetryAt = server.NowUtc().Add(stDepositSoonDelay)
			}
			// Totals that never will be are recorded, so the epoch's rows say why
			// nothing is sent; its newest row stays the one blocked row while it
			// lasts (stDepositRecordFailure).
			if StDepositBlocked(failed) {
				stDepositRecordFailure(ctx, cfg, epoch, model.StPublishKindDeposit, failed)
			}
			return failed, nil
		}
		if sizing.ZeroPrice {
			// Zero price: nothing is owed, so no transaction is sent, no nonce
			// is reserved and nothing is retried or alerted.
			outcome := &StPublishOutcome{
				Status: model.StPublishStatusSkipped,
				Reason: sizing.String(),
			}
			publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindDeposit)
			stResolvePublish(ctx, publishId, outcome)
			return outcome, nil
		}
		amount = sizing.RequiredRao
	}
	if amount.Sign() <= 0 {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: "deposit size is zero (no usage, or deposit rate/cap not configured)",
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindDeposit)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}

	if core, ok := client.(*CoreStClient); ok {
		if err := core.preflightDepositRuntimeMinimum(ctx, amount); err != nil {
			if errors.Is(err, errStDepositBelowRuntimeMinimum) {
				return stDepositTerminal(ctx, cfg, epoch, stDepositBelowMinimum(epoch, err)), nil
			}
			outcome := &StPublishOutcome{
				Status: model.StPublishStatusFailed,
				Reason: err.Error(),
				Retry:  true,
			}
			stDepositRecordFailure(ctx, cfg, epoch, model.StPublishKindDeposit, outcome)
			return outcome, nil
		}
	}
	return stDepositFundAndSend(ctx, cfg, client, epoch, amount, convert), nil
}

// stDepositTerminal records a refusal below the runtime minimum, which is terminal
// for the epoch: its deposit row is what stops the chain.
func stDepositTerminal(ctx context.Context, cfg *StConfig, epoch uint64, outcome *StPublishOutcome) *StPublishOutcome {
	stResolvePublish(ctx, model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindDeposit), outcome)
	return outcome
}

// stDepositFundAndSend makes the wallet able to pay an admitted amount and sends it.
func stDepositFundAndSend(ctx context.Context, cfg *StConfig, client StClient, epoch uint64, amount *big.Int, convert bool) *StPublishOutcome {
	// STAGE: move alpha into this NO's unique coordinator-owned deposit
	// position. Skip (partially) when an approved campaign preload or a prior
	// stage whose reserve transition failed already covers the amount.
	if core, ok := client.(*CoreStClient); ok && core.coordinator != nil {
		// FUND: the alpha wallet pays from what it holds, and converts USDC for
		// what it lacks (st_demand.go). A size named by hand converts only when
		// its caller says so.
		if convert {
			if outcome := core.fundDemandDeposit(ctx, epoch, amount); outcome != nil {
				if outcome.Status == model.StPublishStatusRefused {
					return stDepositTerminal(ctx, cfg, epoch, outcome)
				}
				stDepositRecordFailure(ctx, cfg, epoch, model.StPublishKindDepositPush, outcome)
				return outcome
			}
		}
		pushPublishId := stDepositPublishRow(ctx, cfg, epoch, model.StPublishKindDepositPush)
		txHash, err := func() (string, error) {
			defer stDepositResolveOnPanic(ctx, pushPublishId)
			return core.stageDepositPrincipal(ctx, epoch, amount)
		}()
		if errors.Is(err, errStDepositAlreadyCredited) {
			outcome := &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: err.Error()}
			stResolvePublish(ctx, pushPublishId, outcome)
			return outcome
		}
		if errors.Is(err, errStDepositBelowRuntimeMinimum) {
			outcome := stDepositBelowMinimum(epoch, err)
			stResolvePublish(ctx, pushPublishId, outcome)
			return stDepositTerminal(ctx, cfg, epoch, outcome)
		}
		if err != nil {
			outcome := &StPublishOutcome{
				Status: model.StPublishStatusFailed,
				TxHash: txHash,
				Reason: fmt.Sprintf("push transferStake: %s", err),
				Retry:  true,
			}
			stResolvePublish(ctx, pushPublishId, outcome)
			return outcome
		}
		status := model.StPublishStatusConfirmed
		if txHash == "" {
			status = model.StPublishStatusSkipped
		}
		stResolvePublish(ctx, pushPublishId, &StPublishOutcome{Status: status, TxHash: txHash})
	} else {
		pushPublishId := stDepositPublishRow(ctx, cfg, epoch, model.StPublishKindDepositPush)
		unaccounted, err := client.UnaccountedStakeRao(ctx)
		if err != nil {
			outcome := &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}
			stResolvePublish(ctx, pushPublishId, outcome)
			return outcome
		}
		pushAmount := new(big.Int).Sub(amount, unaccounted)
		if pushAmount.Sign() <= 0 {
			stResolvePublish(ctx, pushPublishId, &StPublishOutcome{Status: model.StPublishStatusSkipped, Reason: fmt.Sprintf("%s rao already staged on the isolated deposit hotkey", unaccounted)})
		} else {
			txHash, err := client.DepositPush(ctx, epoch, pushAmount)
			if err != nil {
				outcome := &StPublishOutcome{Status: model.StPublishStatusFailed, TxHash: txHash, Reason: fmt.Sprintf("push transferStake: %s", err), Retry: true}
				stResolvePublish(ctx, pushPublishId, outcome)
				return outcome
			}
			stResolvePublish(ctx, pushPublishId, &StPublishOutcome{Status: model.StPublishStatusConfirmed, TxHash: txHash})
		}
	}

	// RESERVE: deposit() atomically moves and attributes the staged alpha.
	creditPublishId := stDepositPublishRow(ctx, cfg, epoch, model.StPublishKindDeposit)
	txHash, err := func() (string, error) {
		defer stDepositResolveOnPanic(ctx, creditPublishId)
		return client.DepositCredit(ctx, epoch, cfg.NoId, amount)
	}()
	if errors.Is(err, errStDepositBelowRuntimeMinimum) {
		outcome := stDepositBelowMinimum(epoch, err)
		stResolvePublish(ctx, creditPublishId, outcome)
		return outcome
	}
	if err != nil {
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusFailed,
			TxHash: txHash,
			Reason: fmt.Sprintf("deposit credit: %s", err),
			Retry:  true,
		}
		stResolvePublish(ctx, creditPublishId, outcome)
		glog.Errorf("[st]epoch %d deposit credit failed: %s\n", epoch, stScrubEndpoints(err.Error()))
		return outcome
	}
	outcome := &StPublishOutcome{
		Status: model.StPublishStatusConfirmed,
		TxHash: txHash,
	}
	stResolvePublish(ctx, creditPublishId, outcome)
	glog.Infof("[st]epoch %d deposit confirmed: %s rao tx %s\n", epoch, amount, txHash)
	return outcome
}

// StDepositEpochPassed reports whether an epoch is known to have passed, which ends
// its deposit chain whatever stopped its last attempt. A chain read that fails knows
// nothing, and nor does a view behind the epoch: the chain goes on.
func StDepositEpochPassed(ctx context.Context, epoch uint64) (bool, error) {
	_, client, err := stRequire()
	if err != nil {
		return false, err
	}
	state, err := client.Epoch(ctx)
	if err != nil {
		return false, err
	}
	return stDepositEpochPassedAt(state, epoch), nil
}

// stDepositEpochPassedAt reports whether a view of the chain is past an epoch: the
// coordinator's epoch, or under the legacy contract either its rolled or its pending
// epoch, is later. On the coordinator both are its currentEpoch at the finalized head.
func stDepositEpochPassedAt(state *StEpochState, epoch uint64) bool {
	return epoch < state.Epoch || epoch < state.PendingEpoch
}

// stMaxFinalizePerPoke bounds the in-order finalize catch-up loop per run.
const stMaxFinalizePerPoke = 8

// StFinalizeEpochPoke pokes the permissionless finalizeEpoch for epoch (and
// any unfinalized epochs before it — the contract finalizes strictly in
// order). Before the finalize block it returns a retry outcome with a
// block-derived RetryAt hint.
func StFinalizeEpochPoke(ctx context.Context, epoch uint64) (*StPublishOutcome, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	if err := stPayoutAdmission(ctx, cfg); err != nil {
		return nil, err
	}

	// idempotency: already finalized (by anyone — the call is permissionless)
	pool, err := client.PoolState(ctx, epoch, cfg.NoId)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if pool.Finalized {
		stMarkEpochFinalized(ctx, cfg.DeploymentKey(), epoch)
		outcome := &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: "epoch already finalized on chain",
		}
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindFinalize)
		stResolvePublish(ctx, publishId, outcome)
		return outcome, nil
	}

	state, err := client.Epoch(ctx)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	closeBlock, err := client.EpochCloseBlock(ctx, epoch)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if closeBlock == 0 {
		// the lazy roll has not registered the epoch boundary yet; poke it
		// and retry
		if epoch < state.PendingEpoch {
			if _, err := client.RollEpochs(ctx); err != nil {
				glog.Infof("[st]rollEpochs poke failed: %s\n", err)
			}
		}
		return &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: fmt.Sprintf("epoch %d boundary not rolled yet", epoch),
			Retry:  true,
		}, nil
	}
	finalizeBlock := closeBlock + state.FinalizeOffsetBlocks
	if state.HeadBlock < finalizeBlock {
		return &StPublishOutcome{
			Status:  model.StPublishStatusSkipped,
			Reason:  fmt.Sprintf("finalize window opens at block %d (head %d)", finalizeBlock, state.HeadBlock),
			Retry:   true,
			RetryAt: stEstimateBlockTime(state.HeadBlock, state.HeadBlockTime, finalizeBlock, cfg.BlockSeconds),
		}, nil
	}
	if cfg.SettlementVault != (common.Address{}) {
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), epoch, model.StPublishKindFinalize)
		txHash, sendErr := client.FinalizeEpoch(ctx, epoch)
		if sendErr != nil {
			outcome := &StPublishOutcome{Status: model.StPublishStatusFailed, TxHash: txHash, Reason: sendErr.Error(), Retry: true}
			stResolvePublish(ctx, publishId, outcome)
			return outcome, nil
		}
		outcome := &StPublishOutcome{Status: model.StPublishStatusConfirmed, TxHash: txHash}
		stResolvePublish(ctx, publishId, outcome)
		stMarkEpochFinalized(ctx, cfg.DeploymentKey(), epoch)
		return outcome, nil
	}

	// finalize is strictly in order: catch up from nextFinalizeEpoch
	next, err := client.NextFinalizeEpoch(ctx)
	if err != nil {
		return &StPublishOutcome{Status: model.StPublishStatusFailed, Reason: err.Error(), Retry: true}, nil
	}
	if epoch < next {
		// raced with another finalizer
		stMarkEpochFinalized(ctx, cfg.DeploymentKey(), epoch)
		return &StPublishOutcome{
			Status: model.StPublishStatusSkipped,
			Reason: "epoch already finalized on chain",
		}, nil
	}
	if epoch-next+1 > stMaxFinalizePerPoke {
		// deep backlog: finalize a bounded batch this run and retry
		epoch = next + stMaxFinalizePerPoke - 1
	}
	var lastOutcome *StPublishOutcome
	for e := next; e <= epoch; e++ {
		publishId := model.AddStPublish(ctx, cfg.DeploymentKey(), e, model.StPublishKindFinalize)
		txHash, err := client.FinalizeEpoch(ctx, e)
		if err != nil {
			outcome := &StPublishOutcome{
				Status: model.StPublishStatusFailed,
				TxHash: txHash,
				Reason: err.Error(),
				Retry:  true,
			}
			stResolvePublish(ctx, publishId, outcome)
			glog.Errorf("[st]epoch %d finalize failed: %s\n", e, err)
			return outcome, nil
		}
		stResolvePublish(ctx, publishId, &StPublishOutcome{
			Status: model.StPublishStatusConfirmed,
			TxHash: txHash,
		})
		stMarkEpochFinalized(ctx, cfg.DeploymentKey(), e)
		glog.Infof("[st]epoch %d finalize confirmed: tx %s\n", e, txHash)
		lastOutcome = &StPublishOutcome{
			Status: model.StPublishStatusConfirmed,
			TxHash: txHash,
		}
	}
	return lastOutcome, nil
}

// stEpochSummaryTtl bounds staleness of the redis epoch mirror if the sync
// task stalls (the task refreshes it about every minute).
const stEpochSummaryTtl = 5 * time.Minute

// StSyncChainState refreshes the epoch mirror from the contract: pokes
// rollEpochs when the lazy epoch counter is behind, upserts the open
// epoch's `st_epoch` row, and refreshes the redis epoch summary cache.
// Returns the state for the caller's scheduling decisions.
func StSyncChainState(ctx context.Context) (*StEpochState, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	// Without its recorded v2 pair an activated deployment's turn stops here,
	// before the event mirror and any scheduling (SV-9).
	if err := stLedgerV2ActivationAdmission(ctx, cfg); err != nil {
		return nil, err
	}
	state, err := client.Epoch(ctx)
	if err != nil {
		return nil, err
	}

	if state.Epoch < state.PendingEpoch && stPayoutAdmission(ctx, cfg) == nil {
		// permissionless poke; the contract measures pool emission at each
		// roll, so keeping the roll current keeps the D-4 measurement tight
		if txHash, err := client.RollEpochs(ctx); err != nil {
			glog.Infof("[st]rollEpochs poke failed: %s\n", err)
		} else {
			glog.Infof("[st]rollEpochs poked: tx %s (rolled %d -> pending %d)\n", txHash, state.Epoch, state.PendingEpoch)
			if rolled, err := client.Epoch(ctx); err == nil {
				state = rolled
			}
		}
	}

	model.UpsertStEpoch(ctx, cfg.DeploymentKey(), stEpochRowFromState(state))
	model.SetStEpochSummaryCache(ctx, cfg.DeploymentKey(), snEpochSummaryWithChainSettings(cfg, &model.StEpochSummary{
		Epoch:               state.Epoch,
		StartBlock:          state.EpochStartBlock,
		CommitDeadlineBlock: state.EpochStartBlock + state.TEpochBlocks + state.CommitWindowBlocks,
		TrailsDeadlineBlock: state.EpochStartBlock + state.TEpochBlocks + state.TrailsWindowBlocks,
		FinalizeBlock:       state.EpochStartBlock + state.TEpochBlocks + state.FinalizeOffsetBlocks,
		TEpochBlocks:        state.TEpochBlocks,
		ChainId:             cfg.ChainId,
		ContractAddress:     cfg.ContractAddress.Hex(),
	}), stEpochSummaryTtl)
	return state, nil
}

const (
	// stSyncEventsBlockRange bounds each eth_getLogs range (SP-4: public
	// endpoints reject wide ranges). The official testnet endpoint accepts the
	// production query at one thousand inclusive blocks and rejects two
	// thousand, so the worker and doctor share this exact ceiling.
	stSyncEventsBlockRange = stconn.EventLogBlockRange
	// stSyncEventsMaxRanges bounds the catch-up work per sync run.
	stSyncEventsMaxRanges = 5
)

// Computes the inclusive end of one bounded forward range without allowing
// uint64 addition to wrap near the chain-number limit.
func stBoundedInclusiveRangeEnd(fromBlock uint64, headBlock uint64, blockCount uint64) (uint64, error) {
	if blockCount == 0 {
		return 0, errors.New("st block range size must be nonzero")
	}
	if headBlock < fromBlock {
		return 0, fmt.Errorf("st block range head %d precedes start %d", headBlock, fromBlock)
	}
	maxOffset := blockCount - 1
	if maxOffset < headBlock-fromBlock {
		return fromBlock + maxOffset, nil
	}
	return headBlock, nil
}

// StSyncChainEvents advances the contract event mirror from the high-water
// block toward headBlock in bounded ranges, and applies the status
// transitions the events prove (our OperatorCommitted -> committed,
// EpochFinalized -> finalized).
func StSyncChainEvents(ctx context.Context, _ uint64) (int, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return 0, err
	}
	// The checkpoint is shared with the v2 logs, so it never moves without
	// the recorded v2 pair (SV-9).
	if err := stLedgerV2ActivationAdmission(ctx, cfg); err != nil {
		return 0, err
	}

	finalizedBlock, _, _, err := client.FinalizedHead(ctx)
	if err != nil {
		return 0, fmt.Errorf("st finalized head: %w", err)
	}
	checkpoint := model.GetStChainCheckpoint(ctx, cfg.DeploymentKey())
	fromBlock := checkpoint.NextBlock
	if fromBlock == 0 {
		if cfg.DeployBlock == 0 {
			return 0, fmt.Errorf("st deploy_block must be nonzero before first event sync")
		}
		fromBlock = cfg.DeployBlock
	} else if fromBlock > 0 && checkpoint.BlockHash != "" {
		canonical, hashErr := client.BlockHash(ctx, fromBlock-1)
		if hashErr != nil {
			return 0, fmt.Errorf("st checkpoint block %d: %w", fromBlock-1, hashErr)
		}
		if !strings.EqualFold(checkpoint.BlockHash, common.BytesToHash(canonical[:]).Hex()) {
			return 0, fmt.Errorf("st checkpoint mismatch at block %d: stored %s canonical %s; writers halted for reconciliation", fromBlock-1, checkpoint.BlockHash, common.BytesToHash(canonical[:]).Hex())
		}
	}

	synced := 0
	for range stSyncEventsMaxRanges {
		if finalizedBlock < fromBlock {
			break
		}
		toBlock, rangeErr := stBoundedInclusiveRangeEnd(fromBlock, finalizedBlock, stSyncEventsBlockRange)
		if rangeErr != nil {
			return synced, rangeErr
		}
		events, nextBlock, err := client.SyncEvents(ctx, fromBlock, toBlock)
		if err != nil {
			return synced, err
		}
		if toBlock == math.MaxUint64 || nextBlock != toBlock+1 {
			return synced, fmt.Errorf("st event sync range %d..%d returned next block %d", fromBlock, toBlock, nextBlock)
		}
		blockNumbers := make([]uint64, 0, len(events)+1)
		seenBlockNumbers := make(map[uint64]bool, len(events)+1)
		for _, event := range events {
			if event == nil || event.BlockNumber < fromBlock || event.BlockNumber > toBlock {
				return synced, fmt.Errorf("st event sync range %d..%d returned an event outside the requested range", fromBlock, toBlock)
			}
			if !seenBlockNumbers[event.BlockNumber] {
				seenBlockNumbers[event.BlockNumber] = true
				blockNumbers = append(blockNumbers, event.BlockNumber)
			}
		}
		if !seenBlockNumbers[toBlock] {
			blockNumbers = append(blockNumbers, toBlock)
		}
		blockHashes, hashErr := client.BlockHashes(ctx, blockNumbers)
		if hashErr != nil {
			return synced, hashErr
		}
		if len(blockHashes) != len(blockNumbers) {
			return synced, fmt.Errorf("st canonical block batch returned %d hashes, want %d", len(blockHashes), len(blockNumbers))
		}
		canonicalHashes := make(map[uint64]string, len(blockNumbers))
		for index, blockNumber := range blockNumbers {
			canonicalHashes[blockNumber] = common.BytesToHash(blockHashes[index][:]).Hex()
		}
		for _, event := range events {
			canonical := canonicalHashes[event.BlockNumber]
			if !strings.EqualFold(event.BlockHash, canonical) {
				return synced, fmt.Errorf("st log block hash mismatch at %d: log %s canonical %s", event.BlockNumber, event.BlockHash, canonical)
			}
		}
		model.UpsertStEvents(ctx, cfg.DeploymentKey(), events)
		stApplyEventStatuses(ctx, cfg, events)
		stApplyHeadBindings(ctx, cfg, events)
		stApplyLedgerV2Events(ctx, cfg, events)
		stApplyCtfEvents(ctx, cfg, events)
		model.SetStChainCheckpoint(ctx, cfg.DeploymentKey(), model.StChainCheckpoint{NextBlock: nextBlock, BlockHash: canonicalHashes[toBlock]})
		synced += len(events)
		fromBlock = nextBlock
	}
	return synced, nil
}

// StBackfillEpochRow mirrors a closed epoch that was never observed while
// open (e.g. the worker was down across the boundary), so the close/commit
// pipeline can still pick it up. Returns true when a row was created.
func StBackfillEpochRow(ctx context.Context, state *StEpochState, epoch uint64) (bool, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return false, err
	}
	if model.GetStEpoch(ctx, cfg.DeploymentKey(), epoch) != nil {
		return false, nil
	}
	closeBlock, err := client.EpochCloseBlock(ctx, epoch)
	if err != nil {
		return false, err
	}
	if closeBlock == 0 {
		return false, nil
	}
	var startBlock uint64
	if state.TEpochBlocks < closeBlock {
		startBlock = closeBlock - state.TEpochBlocks
	}
	model.UpsertStEpoch(ctx, cfg.DeploymentKey(), &model.StEpoch{
		Epoch:               epoch,
		StartBlock:          startBlock,
		CommitDeadlineBlock: closeBlock + state.CommitWindowBlocks,
		TrailsDeadlineBlock: closeBlock + state.TrailsWindowBlocks,
		FinalizeBlock:       closeBlock + state.FinalizeOffsetBlocks,
		Status:              model.StEpochStatusOpen,
	})
	return true, nil
}

// stEventEpochNo is the (e, no_id) subset of a mirrored event's DataJson.
type stEventEpochNo struct {
	E    string `json:"e"`
	NoId string `json:"no_id"`
}

// stApplyEventStatuses advances `st_epoch` statuses from mirrored events.
// Status only ever advances (UpsertStEpoch/SetStEpochStatus guarantee), so
// replays are harmless.
func stApplyEventStatuses(ctx context.Context, cfg *StConfig, events []*model.StChainEvent) {
	for _, event := range events {
		switch event.Kind {
		case "OperatorCommitted":
			var data stEventEpochNo
			if err := json.Unmarshal([]byte(event.DataJson), &data); err != nil {
				continue
			}
			epoch, epochErr := stParseUint(data.E)
			noId, noIdErr := stParseUint(data.NoId)
			if epochErr != nil || noIdErr != nil || noId != cfg.NoId {
				continue
			}
			model.SetStEpochStatus(ctx, cfg.DeploymentKey(), epoch, model.StEpochStatusCommitted)
		case "EpochFinalized":
			var data stEventEpochNo
			if err := json.Unmarshal([]byte(event.DataJson), &data); err != nil {
				continue
			}
			epoch, err := stParseUint(data.E)
			if err != nil {
				continue
			}
			if data.NoId != "" {
				noId, noErr := stParseUint(data.NoId)
				if noErr != nil || noId != cfg.NoId {
					continue
				}
			}
			stMarkEpochFinalized(ctx, cfg.DeploymentKey(), epoch)
		}
	}
}

func stParseUint(value string) (uint64, error) {
	parsed, ok := new(big.Int).SetString(value, 10)
	if !ok || !parsed.IsUint64() {
		return 0, fmt.Errorf("st: not a uint64: %q", value)
	}
	return parsed.Uint64(), nil
}

// stHeadBindingEvent is the (ckey, hotkey, uid) subset of a mirrored
// HeadBound/HeadUnbound event's DataJson.
type stHeadBindingEvent struct {
	Ckey   string `json:"ckey"`
	Hotkey string `json:"hotkey"`
	Uid    string `json:"uid"`
}

// stApplyHeadBindings mirrors HeadBound/HeadUnbound events into the
// st_head_binding registry in block/log order (a later HeadUnbound
// deactivates). The model upsert's update_block guard is block-granular
// (HF-6), so same-block bind/unbind resolution rests on application order —
// sort explicitly by (block, log) rather than trusting eth_getLogs ordering
// end-to-end; the guard then makes a conservative re-scan idempotent (replays
// never regress a newer state). Note the epoch payout exclusion does NOT read
// this registry — it replays the st_event log directly with its own ORDER BY
// (GetHeadBoundCkeysInEpoch), so st_head_binding is an ops/debug mirror.
func stApplyHeadBindings(ctx context.Context, cfg *StConfig, events []*model.StChainEvent) {
	ordered := make([]*model.StChainEvent, len(events))
	copy(ordered, events)
	sort.SliceStable(ordered, func(a, b int) bool {
		if ordered[a].BlockNumber != ordered[b].BlockNumber {
			return ordered[a].BlockNumber < ordered[b].BlockNumber
		}
		return ordered[a].LogIndex < ordered[b].LogIndex
	})
	for _, event := range ordered {
		var active bool
		switch event.Kind {
		case "HeadBound":
			active = true
		case "HeadUnbound":
			active = false
		default:
			continue
		}
		var data stHeadBindingEvent
		if err := json.Unmarshal([]byte(event.DataJson), &data); err != nil {
			continue
		}
		ckey, err := stParseHex32(data.Ckey)
		if err != nil {
			continue
		}
		hotkey, err := stParseHex32(data.Hotkey)
		if err != nil {
			continue
		}
		uid, err := stParseUint(data.Uid)
		if err != nil {
			continue
		}
		model.UpsertStHeadBinding(ctx, cfg.DeploymentKey(), ckey, hotkey, uid, active, event.BlockNumber)
	}
}

// ---------------------------------------------------------------------------
// Ops accessors (bringyourctl st)
//
// The `/sn/*` control-plane implementations (SnSetWallet, SnPoolClaim,
// SnEpoch) live in sn_controller.go — they only read settled state; chain
// writes stay here.
// ---------------------------------------------------------------------------

// StNoId exposes the configured operator id (bringyourctl st).
func StNoId() (uint64, error) {
	cfg := stConfig()
	if cfg == nil {
		return 0, errStNotConfigured
	}
	return cfg.NoId, nil
}

// StGetEpochState reads the live contract epoch state (bringyourctl st).
func StGetEpochState(ctx context.Context) (*StEpochState, error) {
	_, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	return client.Epoch(ctx)
}

// StGetPoolState reads the live per-(epoch, noId) pool state
// (bringyourctl st).
func StGetPoolState(ctx context.Context, epoch uint64) (*StPoolState, error) {
	cfg, client, err := stRequire()
	if err != nil {
		return nil, err
	}
	return client.PoolState(ctx, epoch, cfg.NoId)
}
