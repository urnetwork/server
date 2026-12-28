// sn_controller implements the `/sn/*` subnet control-plane routes
// (sn/PLAN.md §5, D-13): the provider claim wallet, on-demand pool claim
// proofs, and the mirrored contract epoch clock. This file only reads
// settled state — chain writes belong to the st pipeline — and hands a
// provider everything needed to call `claim` on the subnet contract itself
// (D-2: claims are permissionless, keyed by ss58 coldkey).
//
// Wire contract: the result structs here must stay field-for-field
// compatible with the client bindings in connect/api_verify.go
// (SnSetWalletResult, SnPoolClaimResult, SnEpochResult). Raw 32-byte values
// (coldkey, noId word, root, proof nodes) travel as `[]byte` — base64 in
// JSON — and the contract address as 0x-hex.
package controller

import (
	"context"
	"encoding/binary"
	"fmt"
	"math/big"
	"net/http"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/urfoundation/sn/merkle"
	"github.com/urfoundation/sn/protocol"
	"github.com/urfoundation/sn/ss58"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

type SnSetWalletArgs struct {
	ColdkeySs58 string `json:"coldkey_ss58"`
	// ClientId is optional for backward compatibility. A client-scoped JWT
	// automatically selects its own client id; an explicit id must belong to
	// the caller's network. Release 1.0 settlement uses this provider-level
	// history, while the network wallet remains available for old epochs.
	ClientId *server.Id `json:"client_id,omitempty"`
	// Signature is the coldkey's sr25519 signature (hex) over Message, and
	// Message is the exact single-use challenge text issued by
	// `POST /auth/wallet-challenge` for blockchain TAO with purpose "connect"
	// to the caller's network (the request carries the network's bearer). A
	// sign-in challenge, or one issued to another network, is refused. Both
	// are required unless the deployment keeps the CLI compatibility gate open
	// (the selected st.yml wallet_allow_unsigned policy).
	Signature string `json:"signature,omitempty"`
	Message   string `json:"message,omitempty"`
	// The coldkey's double key and its signature over the same Message, for a
	// coldkey that also signs in to a network that registered one
	// (model/wallet_auth_double_key.go), base64.
	DoublePublicKey string `json:"double_public_key,omitempty"`
	DoubleSignature string `json:"double_signature,omitempty"`
}

// Stable machine codes for a refused wallet set. Apps pick a localized
// message from the code and fall back to `Message`.
const (
	// the signature is well formed but does not verify for the coldkey over
	// the challenge: in practice the user signed with another account than the
	// address they typed (or signed other text). sr25519 cannot name the key
	// that did sign. Malformed input and a wrong, used or expired challenge
	// carry no code. A wallet mapping consent signed by another account than
	// the coldkey it names carries it too. The same value as the wallet
	// sign-in refusals.
	SnSetWalletErrorCodeSignatureMismatch = model.WalletAuthErrorCodeSignatureMismatch
)

// the coded refusal's message, which clients that do not know the code show
const snSetWalletSignatureMismatchMessage = "The signature does not match this coldkey address. Sign the challenge with this address."

// the refusal of a challenge that was not issued to this network for a payout
// wallet: a sign-in challenge, or another network's
const snSetWalletChallengeNotIssuedMessage = "This wallet challenge was not issued to this account for a payout wallet. Update the app, then connect the wallet again."

type SnSetWalletError struct {
	// one of the `SnSetWalletErrorCode*` values. Added after `Message`; older
	// clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type SnSetWalletResult struct {
	Error             *SnSetWalletError `json:"error,omitempty"`
	MappingHash       string            `json:"mapping_hash,omitempty"`
	MappingGeneration uint64            `json:"mapping_generation,omitempty"`
}

// SnSetWallet sets the caller network's subnet claim wallet — the ss58
// coldkey its pool payouts are claimable by. Deliberately separate from
// `account_wallet`/`payout_wallet` (D-2) so the USDC payout planner never
// sees subnet wallets. The upsert is idempotent; the latest set wins and
// applies from the next committed epoch's leaf set. A message that starts
// with a wallet mapping consent prefix is accepted as that consent instead:
// a provider consent (sn_wallet_consent.go), or a network consent or a hotkey
// network delegation from the network owner's session
// (sn_network_wallet_consent.go, sn_hotkey_wallet_consent.go). A global hotkey
// consent is submitted as a chain to POST /sn/wallet/hotkey-consent, never here.
func SnSetWallet(
	setWallet *SnSetWalletArgs,
	clientSession *session.ClientSession,
) (result *SnSetWalletResult, resultErr error) {
	defer func() { resultErr = snWalletMappingAnswer(resultErr) }()
	if setWallet == nil {
		return nil, protocol.ErrWalletMappingIntegrity
	}
	if strings.HasPrefix(setWallet.Message, protocol.WalletMappingConsentPrefix) {
		return snAcceptWalletMapping(setWallet, clientSession)
	}
	if strings.HasPrefix(setWallet.Message, protocol.NetworkWalletMappingConsentPrefix) {
		return snAcceptNetworkWalletMapping(setWallet, clientSession)
	}
	if strings.HasPrefix(setWallet.Message, protocol.HotkeyNetworkDelegationPrefix) {
		return snAcceptHotkeyNetworkDelegation(setWallet, clientSession)
	}
	if strings.HasPrefix(setWallet.Message, protocol.HotkeyWalletMappingConsentPrefix) {
		return nil, protocol.ErrWalletMappingIntegrity
	}
	fail := func(message string) (*SnSetWalletResult, error) {
		return &SnSetWalletResult{Error: &SnSetWalletError{Message: message}}, nil
	}
	clientId, ownerErr := snWalletClientOwner(setWallet.ClientId, clientSession)
	if ownerErr != nil {
		return fail("Client does not match the authenticated provider.")
	}
	coldkeySs58 := strings.TrimSpace(setWallet.ColdkeySs58)
	coldkeyPubkey, err := ss58.DecodeWithPrefix(coldkeySs58, ss58.BittensorPrefix)
	if err != nil {
		return fail(fmt.Sprintf("Invalid ss58 coldkey: %s", err))
	}
	if SnWalletBanned(coldkeyPubkey) {
		return fail("This wallet address cannot be used.")
	}
	// proof of key possession: the coldkey signs a single-use challenge issued
	// to this network for a payout wallet, so a pasted address alone can never
	// redirect a payout, and neither a captured signature nor a challenge
	// signed for a sign-in or for another network can set this network's
	// wallet
	if strings.TrimSpace(setWallet.Signature) == "" || setWallet.Message == "" {
		if !snUnsignedWalletSetAllowed() {
			return fail("A coldkey signature over the wallet challenge is required.")
		}
		glog.Infof("[sn]unsigned wallet set for network %s (selected wallet_allow_unsigned policy)\n", clientSession.ByJwt.NetworkId)
	} else {
		use, useErr := model.UseWalletAuthChallenge(&model.UseWalletAuthChallengeArgs{
			Blockchain: model.TAO.String(),
			PublicKey:  coldkeySs58,
			Message:    setWallet.Message,
			Signature:  setWallet.Signature,
			Purpose:    model.WalletAuthChallengePurposeSnWallet,
			NetworkId:  &clientSession.ByJwt.NetworkId,

			DoublePublicKey: setWallet.DoublePublicKey,
			DoubleSignature: setWallet.DoubleSignature,
		}, clientSession.Ctx)
		if useErr != nil {
			return nil, useErr
		}
		if !use.Valid {
			if use.SignatureMismatch {
				return &SnSetWalletResult{Error: &SnSetWalletError{
					Code:    SnSetWalletErrorCodeSignatureMismatch,
					Message: snSetWalletSignatureMismatchMessage,
				}}, nil
			}
			message := "Invalid wallet signature."
			switch {
			case use.NotIssuedForThisUse:
				// an app from before payout wallet challenges asks for a
				// sign-in challenge, which sets no payout wallet
				message = snSetWalletChallengeNotIssuedMessage
			case use.Error != nil:
				message = use.Error.Message
			}
			return fail(message)
		}
	}
	setWallet.ColdkeySs58 = coldkeySs58

	if clientId != nil {
		networkId, findErr := model.FindClientNetwork(clientSession.Ctx, *clientId)
		if findErr != nil || networkId != clientSession.ByJwt.NetworkId {
			return &SnSetWalletResult{Error: &SnSetWalletError{Message: "Client does not belong to this network."}}, nil
		}
	}
	var originalMessage, originalSignature *string
	if setWallet.Message != "" && strings.TrimSpace(setWallet.Signature) != "" {
		originalMessage, originalSignature = &setWallet.Message, &setWallet.Signature
	}
	model.SetStWalletOriginal(clientSession.Ctx, clientSession.ByJwt.NetworkId, clientId, setWallet.ColdkeySs58, coldkeyPubkey, originalMessage, originalSignature)

	return &SnSetWalletResult{}, nil
}

// SnPoolClaimArgs selects the payout epoch. A nil epoch means the latest
// finalized epoch — claims are served against finalized epochs by default.
// (Epoch 0 is a real contract epoch, so absence is a nil, not a zero.)
type SnPoolClaimArgs struct {
	Epoch *uint64
	// Explicit original coldkey for legacy proof reads; never provider ownership.
	LegacyColdkey string
}

type SnPoolClaimError struct {
	Message string `json:"message"`
}

// SnPoolClaimResult is everything a provider needs to call `claim` on the
// subnet contract (PLAN.md §5). `NoId` is the abi uint256 word (32-byte
// big-endian) the contract keys operators by; `Coldkey`, `PayoutRoot`, and
// each `Proof` node are raw 32-byte values. A claimant that earned nothing
// in the epoch gets `ShareBps` 0 with no proof. `Error` is set — instead of
// the claim fields — when the caller has no wallet or the epoch is not
// claimable; it is additive relative to the connect binding, which ignores
// unknown fields.
type SnPoolClaimResult struct {
	Epoch                  uint64            `json:"epoch"`
	NoId                   []byte            `json:"no_id"`
	Coldkey                []byte            `json:"coldkey"`
	ShareBps               int               `json:"share_bps"`
	Proof                  [][]byte          `json:"proof"`
	PayoutRoot             []byte            `json:"payout_root"`
	ContractAddress        string            `json:"contract_address"`
	ChainId                uint64            `json:"chain_id"`
	ClaimOpenBlock         uint64            `json:"claim_open_block"`
	ArtifactHash           string            `json:"artifact_hash,omitempty"`
	ArtifactUri            string            `json:"artifact_uri,omitempty"`
	SettlementVaultAddress string            `json:"settlement_vault_address,omitempty"`
	Error                  *SnPoolClaimError `json:"error,omitempty"`
}

// SnPoolClaim rebuilds the authenticated provider's merkle pool claim for an epoch:
// wallet coldkey -> payout leaf -> proof against the committed payout root.
// The tree is rebuilt from the stored leaves in leaf_index order — the
// exact input order the committed root was built from — and the proof is
// self-verified before it is returned.
func SnPoolClaim(
	poolClaim *SnPoolClaimArgs,
	clientSession *session.ClientSession,
) (*SnPoolClaimResult, error) {
	ctx := clientSession.Ctx
	cfg := stConfig()
	if cfg == nil || cfg.DeploymentKey() == "" {
		return &SnPoolClaimResult{Error: &SnPoolClaimError{Message: "No claimable epoch."}}, nil
	}
	deploymentKey := cfg.DeploymentKey()
	var stEpoch *model.StEpoch
	if poolClaim.Epoch != nil {
		stEpoch = model.GetStEpoch(ctx, deploymentKey, *poolClaim.Epoch)
	} else {
		stEpoch = model.GetLatestFinalizedStEpoch(ctx, deploymentKey)
	}
	if stEpoch == nil {
		return &SnPoolClaimResult{
			Error: &SnPoolClaimError{
				Message: "No claimable epoch.",
			},
		}, nil
	}

	// leaves remain replaceable until the root is committed on chain
	// (SetStPayoutLeaves); only serve proofs once the tree can no longer
	// change. Claims execute at finalize — ClaimOpenBlock below.
	switch stEpoch.Status {
	case model.StEpochStatusCommitted, model.StEpochStatusFinalized:
	default:
		return &SnPoolClaimResult{
			Epoch: stEpoch.Epoch,
			Error: &SnPoolClaimError{
				Message: fmt.Sprintf("Epoch %d payout root is not committed yet.", stEpoch.Epoch),
			},
		}, nil
	}

	artifactRecord := model.GetStPayoutArtifact(ctx, deploymentKey, stEpoch.Epoch, cfg.NoId)
	leaf, err := snPoolClaimOwnedLeaf(poolClaim, clientSession, cfg, stEpoch, artifactRecord)
	if err != nil {
		return nil, err
	}
	if leaf == nil {
		result := &SnPoolClaimResult{Epoch: stEpoch.Epoch, Error: &SnPoolClaimError{Message: "Provider claim is not ready: no owned payout leaf; legacy reads require an explicit original coldkey and retained network-only evidence."}}
		if artifactRecord != nil {
			result.ArtifactHash = artifactRecord.ContentHash
			result.ArtifactUri = "/sn/artifact?hash=" + artifactRecord.ContentHash
		}
		return result, nil
	}
	coldkey, noId := leaf.Coldkey, leaf.NoId

	leaves := model.GetStPayoutLeaves(ctx, deploymentKey, stEpoch.Epoch, noId)
	root, proof, err := snPoolClaimProof(leaves, coldkey, leaf.ShareBps)
	if err != nil {
		// a proof that does not self-verify is a server bug; never hand it out
		return nil, err
	}

	if artifactRecord != nil && root != artifactRecord.PayoutRoot {
		return nil, snPoolClaimUnavailable("payout leaf set differs from its retained artifact root", nil)
	}

	result := &SnPoolClaimResult{
		Epoch:          stEpoch.Epoch,
		NoId:           snNoIdBytes(noId),
		Coldkey:        coldkey[:],
		ShareBps:       leaf.ShareBps,
		Proof:          snProofBytes(proof),
		PayoutRoot:     root[:],
		ClaimOpenBlock: stEpoch.FinalizeBlock,
	}
	if artifactRecord != nil {
		result.ArtifactHash = artifactRecord.ContentHash
		result.ArtifactUri = "/sn/artifact?hash=" + artifactRecord.ContentHash
	}
	if cfg.SettlementVault != (common.Address{}) {
		result.ContractAddress = cfg.SettlementVault.Hex()
		result.SettlementVaultAddress = cfg.SettlementVault.Hex()
		result.ChainId = cfg.ChainId
	}
	// contract coordinates ride along from the hot epoch mirror; on a cache
	// miss they are zero and the claimant falls back to its own config
	if summary := model.GetStEpochSummaryCache(ctx, deploymentKey); summary != nil {
		if result.ContractAddress == "" {
			result.ContractAddress = summary.ContractAddress
			result.ChainId = summary.ChainId
		}
	}
	return result, nil
}

// getStPayoutNoIdForColdkey finds which operator pool (noId) holds a payout
// leaf for the coldkey in the epoch — the st_model leaf accessors all key by
// noId, and the claim route does not take one. With the single-NO bootstrap
// (PLAN.md §10) a coldkey has at most one pool leaf; should multiple
// operators ever pool the same coldkey, the lowest noId is served.
func getStPayoutNoIdForColdkey(ctx context.Context, deploymentKey model.StDeploymentKey, epoch uint64, coldkey [32]byte) (uint64, bool) {
	var noId uint64
	var found bool
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
                SELECT no_id
                FROM st_payout_leaf
				WHERE deployment_key = $1 AND epoch = $2 AND coldkey = $3
                ORDER BY no_id ASC
                LIMIT 1
            `,
			string(deploymentKey),
			int64(epoch),
			coldkey[:],
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var noIdInt int64
				server.Raise(result.Scan(&noIdInt))
				noId = uint64(noIdInt)
				found = true
			}
		})
	})
	return noId, found
}

// snPoolClaimProof rebuilds the canonical payout tree from the stored leaf
// rows and extracts the proof for (coldkey, shareBps). The proof is
// self-checked with merkle.Verify before it is returned: the rebuilt tree
// must reproduce the exact root committed on chain, so a proof that fails
// locally is a server bug and must never reach a claimant. A (coldkey,
// shareBps) pair not in the leaf set returns merkle.ErrUnknownLeaf.
func snPoolClaimProof(
	leaves []*model.StPayoutLeaf,
	coldkey [32]byte,
	shareBps int,
) ([32]byte, [][32]byte, error) {
	merkleLeaves := make([]merkle.Leaf, len(leaves))
	for i, leaf := range leaves {
		merkleLeaves[i] = merkle.PayoutLeaf(leaf.Coldkey, big.NewInt(int64(leaf.ShareBps)))
	}
	tree, err := merkle.NewTree(merkleLeaves)
	if err != nil {
		return [32]byte{}, nil, err
	}

	claimLeaf := merkle.PayoutLeaf(coldkey, big.NewInt(int64(shareBps)))
	proof, err := tree.Proof(claimLeaf)
	if err != nil {
		return [32]byte{}, nil, err
	}

	root := tree.Root()
	if !merkle.Verify(root, claimLeaf, proof) {
		return [32]byte{}, nil, fmt.Errorf("payout proof failed self-verification")
	}
	return root, proof, nil
}

// snNoIdBytes abi-encodes a noId as the uint256 word the contract keys
// operators by: 32 bytes, big-endian.
func snNoIdBytes(noId uint64) []byte {
	word := make([]byte, 32)
	binary.BigEndian.PutUint64(word[24:], noId)
	return word
}

// snProofBytes flattens proof nodes to the `[][]byte` wire shape (each node
// 32 bytes, base64 in JSON). An empty proof (single-leaf tree) marshals as
// `[]`, not `null`.
func snProofBytes(proof [][32]byte) [][]byte {
	out := make([][]byte, len(proof))
	for i := range proof {
		out[i] = proof[i][:]
	}
	return out
}

// SnEpoch returns the contract epoch clock mirrored from chain — the
// read-through Redis summary the chain sync task refreshes — so clients do
// not need their own RPC. On a cache miss it degrades to the newest
// `st_epoch` row: the block deadlines remain exact but `t_epoch_blocks`,
// `chain_id`, and `contract_address` are zero until the sync task
// repopulates the cache. With no epoch state at all it returns 503 so
// callers can tell "not synced yet" apart from a real epoch-0 mirror.
func SnEpoch(clientSession *session.ClientSession) (*model.StEpochSummary, error) {
	ctx := clientSession.Ctx
	cfg := stConfig()
	if cfg == nil || cfg.DeploymentKey() == "" {
		return nil, fmt.Errorf("%d Subnet epoch state is not synced yet.", http.StatusServiceUnavailable)
	}
	deploymentKey := cfg.DeploymentKey()

	if summary := model.GetStEpochSummaryCache(ctx, deploymentKey); summary != nil {
		return summary, nil
	}

	if stEpoch := model.GetLatestStEpoch(ctx, deploymentKey); stEpoch != nil {
		return snEpochSummaryWithChainSettings(cfg, &model.StEpochSummary{
			Epoch:               stEpoch.Epoch,
			StartBlock:          stEpoch.StartBlock,
			CommitDeadlineBlock: stEpoch.CommitDeadlineBlock,
			TrailsDeadlineBlock: stEpoch.TrailsDeadlineBlock,
			FinalizeBlock:       stEpoch.FinalizeBlock,
		}), nil
	}

	return nil, fmt.Errorf("%d Subnet epoch state is not synced yet.", http.StatusServiceUnavailable)
}
