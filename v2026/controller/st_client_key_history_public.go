// Consumer-shaped read of a client's signed key-registration history.
//
// `SnClientKeyObservation` is validator-shaped: it requires a validator hotkey,
// a native chain decision and an EVM decision boundary, and it SIGNS a fresh
// observation, which needs the operator's root key, its artifact key and a
// chain RPC. A consumer client has none of those and is not chain-aware.
//
// This read exists so an ordinary client can corroborate the identity key a
// contract handed it against evidence the operator already signed. Every
// record it returns was signed when it was stored, and it touches no RPC. See
// connect/DESIGNNOTES3 §6.1.
//
// A client with post quantum on also asks for the platform's post-quantum
// attestation of the history's head (G6, connect PLATFORM-AUTH.md §11), which
// the api's key-history signer makes for the answer (platform_signature.go):
// one ML-DSA-87 signature, under a key a pinned platform root certified, over
// the head's hash, which the hash chain extends to every generation.
package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/connect/v2026"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// MaxPublicClientKeyHistoryRegistrations bounds a consumer read. It is far
// below the storage bound: a consumer corroborating one peer does not need a
// thousand generations, and a smaller ceiling bounds the work a hostile client
// id can ask of the API.
const MaxPublicClientKeyHistoryRegistrations = 64

// MaxPublicClientKeyHistoryBytes bounds the same read by size.
const MaxPublicClientKeyHistoryBytes = 1024 * 1024

// stClientKeyHistoryDomain builds the deployment domain from configuration
// alone. Unlike `newStClientKeyAuthorityOwner` it needs no signer and no chain
// reader, because nothing on this path signs.
func stClientKeyHistoryDomain() (protocol.ClientKeyHistoryDomain, bool) {
	cfg := stConfig()
	if cfg == nil || !cfg.Enabled || cfg.Netuid == 0 || math.MaxUint16 < cfg.Netuid {
		return protocol.ClientKeyHistoryDomain{}, false
	}
	domain := protocol.ClientKeyHistoryDomain{
		ChainID:          cfg.ChainId,
		GenesisHash:      cfg.GenesisHash,
		Netuid:           uint16(cfg.Netuid),
		Coordinator:      cfg.ContractAddress,
		SettlementVault:  cfg.SettlementVault,
		DeploymentIDHash: sha256.Sum256([]byte(cfg.DeploymentId)),
		PolicyHash:       cfg.PolicyHash,
		NoID:             cfg.NoId,
	}
	if err := domain.Validate(); err != nil {
		return protocol.ClientKeyHistoryDomain{}, false
	}
	return domain, true
}

type GetClientKeyHistoryArgs struct {
	ClientId server.Id `json:"client_id"`
	// The request reads registration v2 (the query's registration=v2,
	// connect ClientKeyHistoryRegistrationV2Query). A client on v2 is served
	// only to such a request: a v1-only verifier refuses v2 bytes as a
	// contradiction, so any other request for it is answered 410, which that
	// verifier takes as unavailable evidence under its pin (connect
	// DESIGNNOTES3 §5.3, §11).
	RegistrationV2 bool `json:"-"`
	// The request asks for the post-quantum attestation of the head (the
	// query's post_quantum=v1, connect ParsePlatformSignatureRequest), and
	// names the key-history signer certificates the client holds.
	PostQuantum                 bool                                                      `json:"-"`
	HeldCertificateHashPrefixes [][connectprotocol.PlatformCertificateHashPrefixSize]byte `json:"-"`
}

// History is the ordered signed registrations, generation 1 first, or, for a
// client on registration v2, from its v2 step. Empty means
// this client has no signed history — a legacy client, or an operator that does
// not run the signed path. A consumer treats that as the unsigned tier, which
// is why it must be an empty list with HTTP 200 and never an error: an error is
// an availability signal and a consumer must not confuse the two.
type GetClientKeyHistoryResult struct {
	History [][]byte `json:"history"`
	// The post-quantum attestation of the head, when the request asked for it
	// and the api's key-history signer made one; never for an empty history.
	PostQuantum *connect.ClientKeyHistoryPostQuantum `json:"post_quantum,omitempty"`
}

// Reads of a child client's history refused (404): app window clients and
// other clients created on behalf of another client. GET /key/<client_id>/
// history and the observation routes count here.
var clientKeyHistoryChildRefusalCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_client_key_history_child_refusals_total",
	Help: "Reads of a child client's key history (network_client.source_client_id) refused: answered 404 by GET /key/<client_id>/history and by POST /sn/client-key/observation(s) for any client other than the child itself, or, in a batch whose reader takes every member form, answered without the history",
})

func init() {
	prometheus.MustRegister(clientKeyHistoryChildRefusalCounter)
}

// Refuses (404) an observation that names another client's child client, as
// GET /key/<client_id>/history refuses every child (owner, 2026-12-12;
// docs/operations/client-key-history-children.md). A v1 registration names
// the client's network, and any network's client token reaches the
// observation routes, so a party that sees a window client id could look up
// the user's account. A client may observe itself. Validators observe bound
// providers, which are top-level clients, and their own client. A failed read
// is unavailable, never served. A batch whose reader takes every member form is
// not refused: the child alone gets a result without its history
// (keylessChildClientKeyObservations).
func refuseChildClientKeyObservations(ctx context.Context, callerClientId server.Id, clientIds []server.Id) error {
	children, err := model.ChildNetworkClients(ctx, clientIds)
	if err != nil {
		return err
	}
	for _, child := range children {
		if child != callerClientId {
			clientKeyHistoryChildRefusalCounter.Inc()
			return errors.New("404 client key history is not published for this client")
		}
	}
	return nil
}

// GetClientKeyHistory backs `GET /key/<client_id>/history`. Unauthenticated,
// matching `GET /key/<client_id>`: every byte it returns is already-published
// signed evidence, and authenticating the read would protect nothing while
// costing the client a round trip.
//
// A child client's history is not served (owner, 2026-12-12; docs/operations/
// client-key-history-children.md): it is answered 404. A v1 registration names
// the client's network, and a provider sees its consumers' window client ids,
// so the route let a provider look up a user's account and link the user's
// sessions. No verifier reads a child's history: providers run Opportunistic
// and never resolve their peers' histories, a Required session resolves only
// its destination, a provider, and validators observe provider bindings. An
// error, not an empty history, so a client that ever pinned one keeps the
// contract key under its pin instead of refusing the peer (connect
// DESIGNNOTES3 §5.3). The local authority reads the same.
func GetClientKeyHistory(
	args *GetClientKeyHistoryArgs,
	clientSession *session.ClientSession,
) (*GetClientKeyHistoryResult, error) {
	empty := &GetClientKeyHistoryResult{History: [][]byte{}}
	if args == nil || args.ClientId == (server.Id{}) {
		return nil, errors.New("client key history lookup identity is missing")
	}
	if clientSession == nil || clientSession.Ctx == nil {
		return nil, errors.New("client key history lookup session is missing")
	}
	child, err := model.IsChildNetworkClient(clientSession.Ctx, args.ClientId)
	if err != nil {
		// unavailable, never "no signed evidence"
		return nil, err
	}
	if child {
		clientKeyHistoryChildRefusalCounter.Inc()
		return nil, errors.New("404 client key history is not published for this client")
	}
	domain, ok := stClientKeyHistoryDomain()
	if !ok {
		// the operator does not run the signed path at all
		return empty, nil
	}
	ctx, cancel := context.WithTimeout(clientSession.Ctx, stCallTimeout)
	defer cancel()
	records, err := model.LoadStClientKeyHistory(
		ctx,
		domain,
		args.ClientId,
		MaxPublicClientKeyHistoryRegistrations,
		MaxPublicClientKeyHistoryBytes,
	)
	if err != nil || len(records) == 0 {
		// No head, a retired head, or a census the loader refused. From a
		// consumer's point of view all of these are "no signed evidence for
		// this client", which is the unsigned tier and not a transport
		// failure. The ratchet on the client side is what stops an operator
		// using this branch as a silent downgrade.
		stClientKeyHistoryAnswerCounter.WithLabelValues("none").Inc()
		return empty, nil
	}
	// A client on registration v2 is served from its v2 step on
	// (model.LoadStClientKeyHistory), and only to a request that reads v2.
	if records[len(records)-1].Registration.IsV2() {
		if !args.RegistrationV2 {
			stClientKeyHistoryAnswerCounter.WithLabelValues("v2_unrequested").Inc()
			return nil, errors.New("410 client key history is registration v2; request it with registration=v2")
		}
		stClientKeyHistoryAnswerCounter.WithLabelValues("v2").Inc()
	} else {
		stClientKeyHistoryAnswerCounter.WithLabelValues("v1").Inc()
	}
	history := make([][]byte, 0, len(records))
	for _, record := range records {
		history = append(history, record.RegistrationBytes)
	}
	result := &GetClientKeyHistoryResult{History: history}
	if args.PostQuantum {
		result.PostQuantum = keyHistoryPostQuantum(domain, args.ClientId, records, args.HeldCertificateHashPrefixes)
	}
	return result, nil
}
