// Authenticated ClientKey control writes become independently operator-signed
// durable registrations. A separate authenticated API read signs its actual
// current generation for one exact validator request, then publishes immutable
// evidence before returning. No endpoint accepts a caller-selected key to sign.
package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urfoundation/sn/v2026/stabi"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/startifact"
)

// A private per-operation owner retains all domain/key/routing inputs before
// the first real external read. Its shared concrete RPC pool owns connections.
type stClientKeyAuthorityOwner struct {
	domain       protocol.ClientKeyHistoryDomain
	deploymentID string
	rootKey      *ecdsa.PrivateKey
	artifactKey  *ecdsa.PrivateKey
	client       *CoreStClient
	rpcURLs      []string
	// st.yml lists client_key_rpc_urls, and a current boundary is read by the
	// endpoint rules (stClientKeyEndpoints)
	endpointRules bool
	store         server.BlobStore
	// st.yml client_key_registration_v2_from_epoch, 0 when off
	// (st_client_key_registration_v2.go)
	registrationV2FromEpoch uint64
}

// This is a scoped request/domain disagreement, never a caller-selected domain
// to be signed by a different operator or a reason to alter other key owners.
var ErrStClientKeyDomain = errors.New("client-key enrollment domain differs from the actual operator owner")

// Ordinary key registration never falls back to a legacy unsigned write when
// a configured release operator lacks its real signer, RPC owner or evidence.
func newStClientKeyAuthorityOwner() (*stClientKeyAuthorityOwner, error) {
	cfg := stConfig()
	client, ok := stClient().(*CoreStClient)
	if cfg == nil || !cfg.Enabled || cfg.Netuid == 0 || cfg.Netuid > math.MaxUint16 || !ok || client == nil || client.cfg == nil || client.cfg.ChainId != cfg.ChainId || client.cfg.ContractAddress != cfg.ContractAddress || len(cfg.RpcUrls) == 0 || len(cfg.clientKeyRpcUrls()) > 16 {
		return nil, errors.New("client-key authority requires the actual configured release operator and chain reader")
	}
	owner := &stClientKeyAuthorityOwner{
		domain:       protocol.ClientKeyHistoryDomain{ChainID: cfg.ChainId, GenesisHash: cfg.GenesisHash, Netuid: uint16(cfg.Netuid), Coordinator: cfg.ContractAddress, SettlementVault: cfg.SettlementVault, DeploymentIDHash: sha256.Sum256([]byte(cfg.DeploymentId)), PolicyHash: cfg.PolicyHash, NoID: cfg.NoId},
		deploymentID: cfg.DeploymentId, client: client, rpcURLs: cfg.clientKeyRpcUrls(), endpointRules: 0 < len(cfg.ClientKeyRpcUrls),
		registrationV2FromEpoch: cfg.ClientKeyRegistrationV2FromEpoch,
	}
	if err := owner.domain.Validate(); err != nil {
		return nil, err
	}
	for index, key := range []*ecdsa.PrivateKey{cfg.RootKey, cfg.ArtifactKey} {
		if key == nil || key.D == nil || key.Curve != crypto.S256() || key.X == nil || key.Y == nil || key.D.Sign() <= 0 || key.D.Cmp(crypto.S256().Params().N) >= 0 || !crypto.S256().IsOnCurve(key.X, key.Y) {
			return nil, errors.New("client-key authority signing owner is malformed")
		}
		owned, err := crypto.ToECDSA(crypto.FromECDSA(key))
		if err != nil || owned.X.Cmp(key.X) != 0 || owned.Y.Cmp(key.Y) != 0 {
			return nil, errors.Join(errors.New("client-key authority private/public signer differs"), err)
		}
		if index == 0 {
			owner.rootKey = owned
		} else {
			owner.artifactKey = owned
		}
	}
	if crypto.PubkeyToAddress(owner.rootKey.PublicKey) == crypto.PubkeyToAddress(owner.artifactKey.PublicKey) {
		return nil, errors.New("client-key root authority and artifact publication signers must remain distinct")
	}
	store, ok := server.LoadBlobStore()
	if !ok || store == nil {
		return nil, errors.New("client-key authority immutable evidence store is unavailable")
	}
	owner.store = store
	return owner, nil
}

// Uses actual raw RPC bytes at one EIP-1898 canonical hash. No mockable
// already-approved signer/boundary verdict enters the production path.
func readStClientKeyAuthorityAt(ctx context.Context, client *ethclient.Client, domain protocol.ClientKeyHistoryDomain, requested *protocol.ClientKeyEffectiveBoundary) (protocol.ClientKeyEffectiveBoundary, stabi.STCoordinatorOperatorVersion, error) {
	limits := stabi.ClientKeyAuthorityRpcLimits{MaximumRequests: protocol.MaxClientKeyObservationBatchRpcRequests, MaximumMethods: protocol.MaxClientKeyObservationBatchRpcMethods, MaximumBytes: protocol.MaxClientKeyObservationBatchControlBytes}
	if requested == nil {
		observed, _, err := stabi.ReadCurrentClientKeyAuthorityContext(ctx, client, domain, limits)
		return observed.Query.Boundary, observed.Operator, err
	}
	observed, _, err := stabi.ReadClientKeyAuthoritiesContext(ctx, client, []stabi.ClientKeyAuthorityQuery{{Domain: domain, Boundary: *requested}}, limits)
	if err != nil {
		return protocol.ClientKeyEffectiveBoundary{}, stabi.STCoordinatorOperatorVersion{}, err
	}
	return observed[0].Query.Boundary, observed[0].Operator, nil
}

// Ordered failover restarts the complete read at an endpoint; it never splices
// one endpoint's finality or chain ID into another endpoint's root signer.
// Each endpoint's attempt is bounded, so a stalled first endpoint cannot hold
// every registration past the point where the next endpoint would answer.
// With client_key_rpc_urls the endpoint rules apply too: one that failed is
// tried after the others while it rests, and a read of the current boundary is
// used only while it is fresh and no other endpoint contests it.
func (self *stClientKeyAuthorityOwner) readBoundary(ctx context.Context, requested *protocol.ClientKeyEffectiveBoundary) (protocol.ClientKeyEffectiveBoundary, stabi.STCoordinatorOperatorVersion, error) {
	if self == nil || self.client == nil || ctx == nil {
		return protocol.ClientKeyEffectiveBoundary{}, stabi.STCoordinatorOperatorVersion{}, errors.New("client-key chain owner is absent")
	}
	var boundary protocol.ClientKeyEffectiveBoundary
	var operator stabi.STCoordinatorOperatorVersion
	read := func(ctx context.Context, client *ethclient.Client) error {
		var err error
		boundary, operator, err = readStClientKeyAuthorityAt(ctx, client, self.domain, requested)
		return err
	}
	var err error
	if self.endpointRules {
		endpoints := self.client.clientKeyEndpoints()
		err = self.client.eachRpcAttempt(ctx, func() []stRpcAttempt {
			return endpoints.pass(self.rpcURLs)
		}, func(ctx context.Context, url string, client *ethclient.Client) error {
			if err := read(ctx, client); err != nil || requested != nil {
				return err
			}
			return endpoints.admit(ctx, self.client, self.rpcURLs, url, client, self.domain, boundary)
		}, func(url string, err error) {
			endpoints.outcome(self.rpcURLs, url, requested != nil, err)
		})
	} else {
		err = self.client.eachRpcUrlsWithin(ctx, self.rpcURLs, self.client.clientKeyAuthorityAttemptBudget(), read)
	}
	if err != nil {
		return protocol.ClientKeyEffectiveBoundary{}, stabi.STCoordinatorOperatorVersion{}, err
	}
	return boundary, operator, ctx.Err()
}

// Called directly by the existing authenticated ClientKey control dispatch.
// A registration commits its signed generation, whose exact wrapper
// st_client_key_history keeps, and publishes nothing. The public copy that
// GET /sn/evidence serves by content hash is created when a validator first
// observes the client: the observation routes create and read back every
// history record before they answer (SnClientKeyObservation,
// SnClientKeyObservations), so until then the hash answers 404. Nothing reads
// a registration by hash before observing it; validators receive the
// wrappers inline from those routes. Owner 2026-12-08: about 6M registrations
// a day, almost all of short-lived app window clients, filled edge-5's MinIO
// with objects no reader asked for.
func StRegisterClientKey(ctx context.Context, clientID server.Id, publicKey []byte) error {
	return StRegisterClientKeyForDomain(ctx, clientID, publicKey, nil)
}

// The optional digest is supplied by the actual provider launch domain and is
// compared against this operation's owned configuration before RPC or mutation.
// Empty legacy messages retain the existing operator-selected namespace.
// A failure is marked with the stage that failed (clientKeyFailureClass), or
// as canceled when the caller's context had ended.
func StRegisterClientKeyForDomain(ctx context.Context, clientID server.Id, publicKey, domainHash []byte) error {
	if ctx == nil || clientID == (server.Id{}) || len(publicKey) != 0 && len(publicKey) != 32 {
		return newClientKeyFailure(clientKeyFailureInvalidMessage, errors.New("client-key registration context, identity or key length is invalid"))
	}
	if len(domainHash) != 0 && len(domainHash) != 32 {
		return ErrStClientKeyDomain
	}
	failed := func(class string, err error) error {
		if ctx.Err() != nil {
			class = clientKeyFailureCanceled
		}
		return newClientKeyFailure(class, err)
	}
	if err := ctx.Err(); err != nil {
		return failed(clientKeyFailureCanceled, err)
	}
	publicKey = bytes.Clone(publicKey)
	domainHash = bytes.Clone(domainHash)
	owner, err := newStClientKeyAuthorityOwner()
	if err != nil {
		return failed(clientKeyFailureAuthorityUnavailable, err)
	}
	if len(domainHash) != 0 {
		actual, err := owner.domain.Digest()
		if err != nil || !bytes.Equal(domainHash, actual[:]) {
			return errors.Join(ErrStClientKeyDomain, err)
		}
	}
	operationCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
	defer cancel()
	reservation, err := owner.client.registrationCohorts().admit(operationCtx, owner)
	if err != nil {
		return failed(clientKeyFailureCohortRefused, err)
	}
	defer reservation.release()
	boundary, operator, err := reservation.readBoundary(operationCtx)
	if err != nil {
		return failed(clientKeyFailureAuthorityRead, errors.Join(errors.New("client-key registration could not read the actual operator version"), err))
	}
	if operator.RootSigner != crypto.PubkeyToAddress(owner.rootKey.PublicKey) {
		return failed(clientKeyFailureSignerMismatch, errors.New("client-key registration signer differs from the actual operator version"))
	}
	// registration v2 is on at this boundary from st.yml's epoch on; a client
	// already on v2 stays on v2 either way
	registrationV2 := stClientKeyRegistrationV2At(owner.registrationV2FromEpoch, boundary)
	if _, _, err := model.StoreStClientKeyRegistrationReportingRetry(operationCtx, model.StClientKeyRegistrationInput{Domain: owner.domain, DeploymentID: owner.deploymentID, ClientID: clientID, PublicKey: publicKey, Boundary: boundary, RootKey: owner.rootKey, ArtifactKey: owner.artifactKey, CreatedAt: server.NowUtc(), RegistrationV2: registrationV2}); err != nil {
		return failed(clientKeyFailureStore, err)
	}
	// the generation is committed; the observation routes publish it
	return nil
}

// Client identity is separately parsed by the authenticated API. Request bytes
// encode only the fixed observation context, never a caller's proposed key.
type SnClientKeyObservationArgs struct {
	ClientID server.Id `json:"client_id"`
	Request  []byte    `json:"request"`
}

// These are exact complete existing-envelope bytes, not storage acknowledgments
// or a later mutable current-key response. The validator owns and replays them.
type SnClientKeyObservationResult = protocol.ClientKeyHistoryResponse

// Real validator sessions use this bounded read instead of today's unsigned
// key endpoint. The same retained bytes are public through /sn/evidence.
func SnClientKeyObservation(args *SnClientKeyObservationArgs, clientSession *session.ClientSession) (result *SnClientKeyObservationResult, resultErr error) {
	if args == nil || clientSession == nil || clientSession.Ctx == nil || clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil || *clientSession.ByJwt.ClientId == (server.Id{}) || args.ClientID == (server.Id{}) || len(args.Request) == 0 || len(args.Request) > protocol.MaxClientKeyStatementBytes {
		return nil, errors.New("400 client-key observation authenticated request is incomplete")
	}
	ctx, cancel := context.WithTimeout(clientSession.Ctx, stCallTimeout)
	defer cancel()
	defer func() {
		resultErr = errors.Join(resultErr, ctx.Err())
		if resultErr != nil {
			result = nil
		}
	}()
	requestBytes, clientID := bytes.Clone(args.Request), args.ClientID
	var request protocol.ClientKeyObservationRequest
	decoder := json.NewDecoder(bytes.NewReader(requestBytes))
	decoder.DisallowUnknownFields()
	// Malformed requests are the caller's and declare 400. Every later failure
	// declares no status: the API answers it with a fixed, retryable 503.
	if err := decoder.Decode(&request); err != nil {
		return nil, router.PrivateCause(http.StatusBadRequest, "client-key observation request is invalid", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("400 client-key observation request has trailing JSON")
	}
	canonical, err := json.Marshal(request)
	if err != nil || !bytes.Equal(canonical, requestBytes) || request.ClientID != [16]byte(clientID) {
		return nil, router.PrivateCause(http.StatusBadRequest, "client-key observation request is noncanonical or names another client", err)
	}
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("400 %w", err)
	}
	// before any chain read, signature or publication
	if err := refuseChildClientKeyObservations(ctx, *clientSession.ByJwt.ClientId, []server.Id{clientID}); err != nil {
		return nil, err
	}
	owner, err := newStClientKeyAuthorityOwner()
	if err != nil {
		return nil, err
	}
	_, operator, err := owner.readBoundary(ctx, &request.DecisionBoundary)
	if err != nil || operator.RootSigner != crypto.PubkeyToAddress(owner.rootKey.PublicKey) {
		return nil, errors.Join(errors.New("client-key observation signer differs from the exact decision operator"), err)
	}
	history, err := model.LoadStClientKeyHistory(ctx, owner.domain, clientID, model.MaxStClientKeyHistoryRegistrations, model.MaxStClientKeyHistoryBytes)
	if err != nil || len(history) == 0 {
		return nil, errors.Join(errors.New("client-key observation has no complete durable registration history"), err)
	}
	latest := history[len(history)-1].Registration
	if latest.EffectiveBoundary.Block > request.DecisionBoundary.Block || latest.EffectiveBoundary.Epoch > request.DecisionBoundary.Epoch || latest.EffectiveBoundary.Block == request.DecisionBoundary.Block && latest.EffectiveBoundary != request.DecisionBoundary {
		return nil, errors.New("current key registration follows the requested decision boundary")
	}
	result = &SnClientKeyObservationResult{History: make([][]byte, len(history))}
	for index, record := range history {
		_, priorOperator, err := owner.readBoundary(ctx, &record.Registration.EffectiveBoundary)
		if err != nil || priorOperator.RootSigner != record.Registration.Signer {
			return nil, errors.Join(errors.New("client-key history signer lacks actual historical operator authority"), err)
		}
		if _, err := startifact.PublishClientKeyEvidence(ctx, owner.store, record.EvidenceBytes, record.EvidenceHash); err != nil {
			return nil, err
		}
		result.History[index] = record.EvidenceBytes
	}
	registrationHash, err := latest.ContentHash()
	if err != nil {
		return nil, err
	}
	observation := protocol.ClientKeyObservation{Domain: owner.domain, ClientID: [16]byte(clientID), Generation: latest.Generation, RegistrationHash: registrationHash, Request: request}
	if err := protocol.SignClientKeyObservation(&observation, owner.rootKey); err != nil {
		return nil, err
	}
	encoded, contentHash, err := startifact.SealClientKeyObservationEvidence(owner.deploymentID, observation, owner.artifactKey, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if _, err := startifact.PublishClientKeyEvidence(ctx, owner.store, encoded, contentHash); err != nil {
		return nil, err
	}
	result.Observation = encoded
	return result, ctx.Err()
}
