package controller

// A control request whose every frame is a CreateContract this owner already
// refused for the same client, destination and companion flag is answered
// after the credential's signature, claims and session checks and before its
// client state query (router.WrapWithInputRequireClientUnlessAnswered). Old
// provider sdks retry such routes every 5s for hours, and each retry ran the
// state query only to be told again the refusal recorded for that client.
//
// The answer grants nothing: it reports recorded refusals, creates no
// contract and keeps no result of any state query. A removed or rotated
// client keeps receiving the refusals recorded for it until each expires (60s
// in the ring, an hour for a terminal refusal) or an origin edge removes it;
// any other request from it still runs the state query and is refused. A
// refusal is replayed only for the exact route key it was recorded under,
// with the credential's verified client id as the source.
//
// The replay runs the same frame and contract paths as an authenticated
// request, so every per-frame counter reads as for a route rejection hit.
// urnetwork_connect_control_refusal_replays_total counts the requests
// answered this way, which run no state query. A replay whose every refusal
// is terminal and was refused to a top-level source, for a pack without a
// sender role, also counts toward the client's stuck provider run
// (connect_control_stuck_provider.go), after the answer is made.
//
// A frame repeating a route refused for its payer's balance is answered the
// same way, from a proof of the payer's grants made before the state query
// (connect_control_balance_refusal.go). The proofs run only once every frame
// of the pack has a recorded refusal of either kind.

import (
	"context"
	"encoding/base64"
	"errors"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

var connectControlRefusalReplayCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_control_refusal_replays_total",
	Help: "Connect control requests answered from route refusals recorded for the credential's own client, after its signature, claims and session checks and without its client state query, by the refusals' cause (mixed when its frames differ; insufficient_balance from a proof of the payer's grants made before the query).",
}, []string{"cause"})

func init() {
	for _, cause := range []string{"inactive_destination", "missing_companion_origin", "insufficient_balance", "mixed"} {
		connectControlRefusalReplayCounter.WithLabelValues(cause)
	}
	prometheus.MustRegister(connectControlRefusalReplayCounter)
}

// A frame reached the frame or contract path of a replay without a refusal
// prepared for it. Preparation rules this out; nothing is run for it.
var errConnectControlRefusalNotPrepared = errors.New("control frame has no recorded refusal to replay")

type connectControlRefusalsKey struct{}

type connectControlRefusalKey struct {
	destinationId server.Id
	companion     bool
}

// The recorded refusal of every frame of one control pack, for one client.
// Read-only once prepared, so safe for concurrent use.
type ConnectControlRefusals struct {
	clientId           server.Id
	frames             []*protocol.Frame
	routeKeyRejections map[connectControlRefusalKey]model.ContractRouteRejection
	// the refusal a proof of the payer's grants made for each direct
	// non-companion frame repeating a route refused for its payer's balance,
	// by destination
	destinationBalanceRefusals map[server.Id]error
	cause                      string
	// every frame's refusal is terminal and was refused to a top-level source,
	// and no frame carries a sender role: the retry of a provider sdk that
	// cannot retire the route (connect_control_stuck_provider.go)
	stuckProviderRetry bool
}

// Decides from the owner's recorded refusals whether every frame of the pack
// is a CreateContract that clientId was already refused for. A route refusal
// is decided from the record alone. A route refused for its payer's balance is
// decided by a proof of the payer's grants, which reads them, only once every
// frame has a record of either kind (prepareContractBalanceRefusal); no other
// database, Redis or network work is done, and nothing is recorded.
func PrepareConnectControlRefusals(ctx context.Context, clientId server.Id, connectControl *ConnectControlArgs) (*ConnectControlRefusals, bool) {
	notifications := model.GetContractOriginNotifications(ctx)
	if connectControl == nil || clientId == ControlId {
		return nil, false
	}
	// a plain decode: the frames must not borrow a pooled buffer
	packBytes, err := base64.StdEncoding.DecodeString(connectControl.Pack)
	if err != nil {
		return nil, false
	}
	pack := &protocol.Pack{}
	if err := proto.Unmarshal(packBytes, pack); err != nil || len(pack.Frames) == 0 {
		return nil, false
	}
	refusals := &ConnectControlRefusals{
		clientId:                   clientId,
		frames:                     pack.Frames,
		routeKeyRejections:         map[connectControlRefusalKey]model.ContractRouteRejection{},
		destinationBalanceRefusals: map[server.Id]error{},
		stuckProviderRetry:         true,
	}
	addCause := func(cause string) {
		switch refusals.cause {
		case "", cause:
			refusals.cause = cause
		default:
			refusals.cause = "mixed"
		}
	}
	// the frames repeating a route refused for its payer's balance, proven
	// once every frame has a record
	balanceCreateContracts := map[server.Id]*protocol.CreateContract{}
	for _, frame := range pack.Frames {
		message, err := connect.FromFrame(frame)
		if err != nil {
			return nil, false
		}
		createContract, ok := message.(*protocol.CreateContract)
		if !ok {
			return nil, false
		}
		destinationId, err := server.IdFromBytes(createContract.DestinationId)
		if err != nil || destinationId == ControlId {
			return nil, false
		}
		var rejection model.ContractRouteRejection
		if notifications != nil {
			rejection, ok = notifications.RouteRejection(clientId, destinationId, createContract.Companion)
		} else {
			ok = false
		}
		if !ok {
			// one proof per destination, for one request size
			if _, repeated := balanceCreateContracts[destinationId]; repeated ||
				!contractBalanceRefusalCandidate(clientId, destinationId, createContract) {
				return nil, false
			}
			balanceCreateContracts[destinationId] = createContract
			refusals.stuckProviderRetry = false
			addCause("insufficient_balance")
			continue
		}
		refusals.routeKeyRejections[connectControlRefusalKey{destinationId: destinationId, companion: createContract.Companion}] = rejection
		if !rejection.Terminal() ||
			rejection.Relationship.SourceLifecycle != model.NetworkClientLifecycleActiveTop ||
			createContract.SenderRole != nil {
			refusals.stuckProviderRetry = false
		}
		cause := "inactive_destination"
		if rejection.Cause == model.ContractRouteMissingOrigin {
			cause = "missing_companion_origin"
		}
		addCause(cause)
	}
	for destinationId, createContract := range balanceCreateContracts {
		refusal := prepareContractBalanceRefusal(ctx, clientId, destinationId, createContract)
		if refusal == nil {
			return nil, false
		}
		refusals.destinationBalanceRefusals[destinationId] = refusal
	}
	return refusals, true
}

func (self *ConnectControlRefusals) rejection(clientId server.Id, destinationId server.Id, companion bool) (model.ContractRouteRejection, bool) {
	if clientId != self.clientId {
		return model.ContractRouteRejection{}, false
	}
	rejection, ok := self.routeKeyRejections[connectControlRefusalKey{destinationId: destinationId, companion: companion}]
	return rejection, ok
}

// The refusal prepared for a frame repeating a route refused for its payer's
// balance; nil when none was.
func (self *ConnectControlRefusals) balanceRefusal(clientId server.Id, destinationId server.Id, companion bool) error {
	if clientId != self.clientId || companion {
		return nil
	}
	return self.destinationBalanceRefusals[destinationId]
}

func connectControlRefusalsFromContext(ctx context.Context) *ConnectControlRefusals {
	refusals, _ := ctx.Value(connectControlRefusalsKey{}).(*ConnectControlRefusals)
	return refusals
}

// Reports the prepared refusals again through the frame and contract paths of
// an authenticated request. A frame or route without a prepared refusal is
// refused there without being run.
func ReplayConnectControlRefusals(ctx context.Context, refusals *ConnectControlRefusals) (*ConnectControlResult, error) {
	ctx = context.WithValue(ctx, controlHttpIngressKey{}, true)
	ctx = context.WithValue(ctx, connectControlRefusalsKey{}, refusals)
	resultFrames, resultErr := ConnectControlFrames(ctx, refusals.clientId, refusals.frames, connect.DefaultContractManagerSettings())
	defer returnConnectControlFrames(resultFrames)
	result, err := connectControlResult(resultFrames, resultErr)
	if err != nil {
		return nil, err
	}
	connectControlRefusalReplayCounter.WithLabelValues(refusals.cause).Inc()
	if refusals.stuckProviderRetry {
		stuckProviderSignalsFromContext(ctx).observeTerminalRetry(refusals.clientId)
	}
	return result, nil
}
