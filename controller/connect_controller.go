package controller

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

var ControlId = server.Id(connect.ControlId)

var errContractDestinationInactive = model.ErrContractDestinationInactive

// The write boundary's fresh lifecycle read found the destination missing or
// inactive. One value, so the route rejection cache can match it exactly.
var errContractDestinationInactiveAtWrite = fmt.Errorf("%w: %v", errContractDestinationInactive, model.ErrActiveClientNotFound)

// A request that names its own client as the destination. A client never
// contracts with itself: its sends to itself stay inside it (connect's
// loopback), so a self-pair carries nothing, and one client cannot report as
// both parties of a contract.
var errContractSelfPair = errors.New("contract destination is the requesting client")

type contractOriginFenceKey struct{}

// Set on the request's context when both ends carry the sidecar mark
// (network_client_owner.strict_exp), for newContract's relayed reservation
// (DESIGN.md 20.6). Written and read by the one synchronous request.
type contractRelayedPairKey struct{}

// Carries the update channel that the companion origin wait armed immediately
// before its final authoritative read, and whether that read was fenced, from
// newContract back to CreateContract, with the wait's watch. CreateContract
// closes the watch only after it has recorded the verdict, whose refusal then
// holds the pair: until then an origin edge must still find the pair
// registered, to close the fence or remove the stored refusal
// (CPUOPT7-ORIGIN-DELIVERY.md §1.7). Written and read by the one synchronous
// request.
type contractOriginFence struct {
	update <-chan struct{}
	fenced bool
	watch  *model.ContractOriginWatch
}

var MinContractTransferByteCount = func() model.ByteCount {
	settings := connect.DefaultClientSettings()
	return max(
		settings.ContractManagerSettings.InitialContractTransferByteCount,
		settings.SendBufferSettings.MinMessageByteCount,
		settings.ReceiveBufferSettings.MinMessageByteCount,
	)
}()

var MaxContractTransferByteCount = func() model.ByteCount {
	settings := connect.DefaultClientSettings()
	return max(
		2 * settings.ContractManagerSettings.StandardContractTransferByteCount,
	)
}()

// Sets the contract ceiling every payer is granted up to, returning the
// restore. It never goes below MinContractTransferByteCount, so a granted
// contract still fits a message. It changes the process-wide ceiling: tests
// that call it must not run in parallel and must defer the restore.
func Testing_SetMaxContractTransferByteCount(byteCount model.ByteCount) (restore func()) {
	previous := MaxContractTransferByteCount
	MaxContractTransferByteCount = max(MinContractTransferByteCount, byteCount)
	return func() {
		MaxContractTransferByteCount = previous
	}
}

// urnetwork_connect_transfer_bytes counts bytes transferred on the connect
// path, summed from the acked byte counts of closed and checkpointed transfer
// contracts (see CloseContract). the acked byte count reported at each
// checkpoint is incremental (the contract_close table accumulates it with
// used_transfer_byte_count + $3), so adding it on every successful close, as far
// as it lies within the contract's size, is the running total of transferred
// bytes. exported to grafana via the default
// prometheus registry (see server/grafana.go StartStatsPusher)
var transferByteCounter = prometheus.NewCounter(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "transfer_bytes",
		Help:      "Bytes transferred on the connect path, summed from closed and checkpointed transfer contracts",
	},
)

var contractFailureCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "contract_failures_total",
		Help:      "Create-contract failures partitioned by a bounded cause class and companion mode",
	},
	[]string{"cause", "companion"},
)

// Every generated protocol rejection, including branches before accounting.
// Canceled owners may still return such a frame; this is not the completed
// timing counter, a delivered response, or a measured provider outcome. The
// request id record's in-progress and conflict answers are not rejections:
// its own counter counts them (connect_contract_create_request.go).
var contractRejectionCauses = []string{
	"inactive_destination", "provide_mode_unavailable", "provide_secret_unavailable",
	"insufficient_balance", "missing_companion_origin", "client_not_found",
	"source_inactive", "canceled", "deadline", "reservation_window_expired",
	"reservation_released", "self_pair", "declared_no_egress", "acl_no_permission",
	"acl_unavailable", "service_no_pair", "service_unavailable", "network_mode_refused", "other",
}

var contractRejectionCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_contract_rejections_total",
	Help: "Generated create-contract protocol rejections by fixed branch/cause, ingress and requested companion mode; not delivery or provider outcomes.",
}, []string{"ingress", "cause", "companion"})

var missingOriginDetailsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "missing_origin_details_total",
		Help:      "Missing companion-origin failures partitioned by bounded server-derived endpoint owners, sender lane, request resolution, and endpoint lifecycle classes",
	},
	[]string{"request_companion", "sender_role", "source_owner", "destination_owner", "resolution", "relationship", "source_lifecycle", "destination_lifecycle"},
)

var inactiveDestinationDetailsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "inactive_destination_details_total",
		Help:      "Inactive contract destination failures partitioned by bounded server-derived endpoint owners, sender lane, request resolution, and endpoint lifecycle classes",
	},
	[]string{"request_companion", "sender_role", "source_owner", "destination_owner", "resolution", "relationship", "source_lifecycle", "destination_lifecycle"},
)

// Deterministic route refusals answered from, stored in, or not stored in the
// owner's route rejection cache. A hit is also counted as a rejection above.
var contractRouteRejectionCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_connect_contract_route_rejection_cache_total",
	Help: "Inactive-destination and missing-companion-origin refusals by cache result: hit (answered without a database read), stored, or unstored (fenced by an origin edge during the read, bound disabled, or owner closed).",
}, []string{"cause", "result"})

var controlFrameFailureCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "connect",
		Name:      "control_frame_failures_total",
		Help:      "Control frame failures partitioned by message type and a bounded cause class",
	},
	[]string{"message", "cause"},
)

func init() {
	// CounterVec label children are lazy. Materialize both bounded partitions
	// for the lifecycle guard so Mimir can distinguish an explicit zero from an
	// API generation that predates the guard and cannot report it at all.
	for _, companion := range []string{"false", "true"} {
		contractFailureCounter.WithLabelValues("inactive_destination", companion)
		for _, ingress := range []string{"internal", "http"} {
			for _, cause := range contractRejectionCauses {
				contractRejectionCounter.WithLabelValues(ingress, cause, companion)
			}
		}
	}
	for _, cause := range []string{"inactive_destination", "missing_companion_origin"} {
		for _, result := range []string{"hit", "stored", "unstored"} {
			contractRouteRejectionCounter.WithLabelValues(cause, result)
		}
	}
	prometheus.MustRegister(
		transferByteCounter,
		contractFailureCounter,
		contractRejectionCounter,
		contractRouteRejectionCounter,
		missingOriginDetailsCounter,
		inactiveDestinationDetailsCounter,
		controlFrameFailureCounter,
	)
}

// controlFrameMessageLabel maps a control message to a bounded metric label.
// The label may never be derived from the message contents: a client controls
// what it sends, and an unbounded label set is a cardinality attack.
func controlFrameMessageLabel(message any) string {
	switch message.(type) {
	case *protocol.CreateContract:
		return "create_contract"
	case *protocol.CloseContract:
		return "close_contract"
	case *protocol.Provide:
		return "provide"
	case *protocol.EncryptedKey:
		return "encrypted_key"
	case *protocol.ClientKey:
		return "client_key"
	case *protocol.ControlPing:
		return "control_ping"
	case *protocol.ProvidePing:
		return "provide_ping"
	case *protocol.ResidentMoveResult:
		return "resident_move_result"
	default:
		return "other"
	}
}

// controlFrameErrorClass buckets a control frame failure. The benign,
// client-driven classes are the ones that dominate in normal operation:
// contract_already_closed is a routine ControlSync re-send under transport
// churn, and contract_not_found is its cousin after a reap.
func controlFrameErrorClass(err error) string {
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "already closed with outcome"):
		return "contract_already_closed"
	case strings.Contains(message, "contract not found"):
		return "contract_not_found"
	case strings.Contains(message, "is not a party to the contract"):
		return "not_a_party"
	case strings.Contains(message, "contract in dispute"):
		return "contract_in_dispute"
	case strings.Contains(message, "cannot handle oob control message"):
		return "unhandled_message"
	case strings.Contains(message, "panicked"):
		return "panic"
	default:
		return "other"
	}
}

// recordControlFrameFailure counts a control frame failure and emits its
// detail at V(1). Control frames are client-supplied, so a per-occurrence log
// line at the default level is a way for any client — or any resend loop — to
// spam the logs; the counter is the lossless signal. Watch the `other` class
// for causes that are not yet classified. A ClientKey failure is counted
// under its own class (clientKeyFailureClass), and a line per class is
// sampled into the default log (clientKeyFailureLog). A close of a contract
// that already has its outcome is also counted by who sent it and when
// (recordResolvedContractClose).
func recordControlFrameFailure(ctx context.Context, message any, err error) {
	cause := controlFrameErrorClass(err)
	_, clientKey := message.(*protocol.ClientKey)
	if clientKey {
		cause = clientKeyFailureClass(err)
	}
	messageLabel := controlFrameMessageLabel(message)
	controlFrameFailureCounter.WithLabelValues(messageLabel, cause).Inc()
	if clientKey {
		defaultClientKeyFailureLog.record(controlFrameIngress(ctx), cause, err)
	}
	if closeContract, ok := message.(*protocol.CloseContract); ok {
		recordResolvedContractClose(ctx, closeContract, err)
	}
	if glog.V(1) {
		glog.Infof("[control][error] message=%s class=%s err = %v\n", messageLabel, cause, err)
	}
}

func contractFailureClass(err error) string {
	if errors.Is(err, errContractDestinationInactive) {
		return "inactive_destination"
	}
	if errors.Is(err, errContractSelfPair) {
		return "self_pair"
	}
	// A pending Redis reservation the creation transaction refused to
	// publish (model.redisPendingReservation): its window closed before the
	// request fence, or its own request released it first.
	if errors.Is(err, model.ErrRedisPendingReservationExpired) {
		return "reservation_window_expired"
	}
	if errors.Is(err, model.ErrRedisPendingReservationReleased) {
		return "reservation_released"
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "insufficient balance"):
		return "insufficient_balance"
	case strings.Contains(message, "missing origin contract for companion"):
		return "missing_companion_origin"
	case strings.Contains(message, "client does not exist"):
		return "client_not_found"
	default:
		return "other"
	}
}

func contractRejectionFailureClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, model.ErrActiveClientNotFound):
		return "source_inactive"
	default:
		return contractFailureClass(err)
	}
}

// Preserves wire meaning while isolating the failure
// classes a client can act on safely. A missing companion origin or an
// inactive destination means the selected route itself is stale, so a current
// client must retire that exact window entry; a window's own companion request
// that found no origin says no such thing (contractRequestResultError). A
// missing or inactive source is the local caller's authorization failure, not
// evidence against the selected destination, so it receives NoPermission
// without poisoning provider selection.
//
// Only a refusal that found the payer's balance short is InsufficientBalance:
// the sdk raises its insufficient balance status for it and the apps tell the
// user they are out of data. Every other failure is Setup, because none of
// them shows that the payer lacks balance: a Redis error or timeout during
// admission, a grant census that reached its bound or met an unknown counter,
// a grant that changed under the request. Clients retry Setup exactly like
// InsufficientBalance. The send sequence's contract wait never reads the code
// and asks again on its own backoff, the multi-client retires a route only for
// Reliability, and the sdk ignores Setup. Setup has been in the protocol since
// 2023, so every client version knows it. Database failures do not normally
// reach here: the model raises them as panics, which fail the whole control
// request, and a failed control request is what trips the client's
// backend-degraded backoff.
//
// A self-pair is Invalid: the request itself is malformed, whatever the
// route's or the account's state.
func contractResultError(err error) protocol.ContractError {
	if errors.Is(err, errContractSelfPair) {
		return protocol.ContractError_Invalid
	}
	if errors.Is(err, model.ErrMissingCompanionOrigin) ||
		errors.Is(err, errContractDestinationInactive) {
		return protocol.ContractError_Reliability
	}
	if errors.Is(err, model.ErrActiveClientNotFound) {
		return protocol.ContractError_NoPermission
	}
	if contractFailureClass(err) == "insufficient_balance" {
		return protocol.ContractError_InsufficientBalance
	}
	return protocol.ContractError_Setup
}

// The wire result of a refused contract request from a source of
// sourceLifecycle: contractResultError's, except that a window's companion
// request that found no origin is answered Setup.
//
// A window client is the paying side toward its exit. Its companion requests
// there, a network quality hint, a subprotocol answer or a passive p2p signal
// on the reply lane of the exit's return traffic, chain on a contract the exit
// holds open toward the window, and an idle exit holds none. That says nothing
// about the window's own forward lane to the exit, whose requests report the
// exit's lifecycle themselves. But a client built before connect cf682f2d
// (2026-12-10) retires a window's exit for Reliability to any request toward
// it (multiClientWindow.contractStatusFromClient). Android sends a network
// quality hint on every change of cell bars or cell type, so one change could
// retire every idle exit of a window, and from 2026-12-09 these requests were
// most of the missing-origin refusals. Setup is the answer every client
// version reads as neither the route's nor the account's: the request's
// sequence asks again on its own backoff, the window keeps the exit and the
// sdk ignores it.
//
// A window is a derived client (network_client.source_client_id). A provider's
// companion request toward a window, its return traffic, keeps Reliability: a
// window with no forward contract open is gone for it, and the provider
// retires that source (connect RemoteUserNatProvider.contractStatus). So does
// a non-companion request that fell back to a companion Stream contract.
func contractRequestResultError(err error, companion bool, sourceLifecycle model.NetworkClientLifecycle) protocol.ContractError {
	if companion && errors.Is(err, model.ErrMissingCompanionOrigin) {
		switch sourceLifecycle {
		case model.NetworkClientLifecycleActiveDerived, model.NetworkClientLifecycleInactiveDerived:
			return protocol.ContractError_Setup
		}
	}
	return contractResultError(err)
}

func recordContractFailure(
	clientId server.Id,
	destinationId server.Id,
	companion bool,
	transferByteCount model.ByteCount,
	err error,
) {
	recordContractFailureResolved(
		clientId,
		destinationId,
		companion,
		transferByteCount,
		err,
		contractResolution{},
	)
}

func recordContractFailureResolved(
	clientId server.Id,
	destinationId server.Id,
	companion bool,
	transferByteCount model.ByteCount,
	err error,
	resolution contractResolution,
) {
	cause := contractFailureClass(err)
	companionLabel := fmt.Sprintf("%t", companion)
	contractFailureCounter.WithLabelValues(cause, companionLabel).Inc()
	if cause == "missing_companion_origin" {
		missingOriginDetailsCounter.WithLabelValues(
			companionLabel,
			contractSenderRoleLabel(resolution.senderRole),
			contractClientOwnerLabel(resolution.sourceOwner),
			contractClientOwnerLabel(resolution.destinationOwner),
			contractResolutionLabel(resolution.path),
			provideRelationshipLabel(resolution.relationship),
			clientLifecycleLabel(resolution.sourceLifecycle),
			clientLifecycleLabel(resolution.destinationLifecycle),
		).Inc()
	}
	if cause == "inactive_destination" {
		inactiveDestinationDetailsCounter.WithLabelValues(
			companionLabel,
			contractSenderRoleLabel(resolution.senderRole),
			contractClientOwnerLabel(resolution.sourceOwner),
			contractClientOwnerLabel(resolution.destinationOwner),
			contractResolutionLabel(resolution.path),
			provideRelationshipLabel(resolution.relationship),
			clientLifecycleLabel(resolution.sourceLifecycle),
			clientLifecycleLabel(resolution.destinationLifecycle),
		).Inc()
	}

	// A contract failure is driven by client-supplied request state (a
	// companion request racing its origin, an exhausted balance, an unknown
	// client), so it is counted rather than logged: a per-occurrence line at
	// the default level lets any client write to the logs, and this path
	// exceeded 1,000/minute in normal operation. The counter is the lossless
	// rate signal; watch the `other` class for causes that are not yet
	// classified, and enable V(1) for the per-failure detail.
	if glog.V(1) {
		glog.Infof(
			"[contract][error] class=%s %s->%s companion=%t transferByteCount=%d err = %v\n",
			cause,
			clientId,
			destinationId,
			companion,
			transferByteCount,
			err,
		)
	}
}

type ConnectControlArgs struct {
	Pack string `json:"pack"`
}

type ConnectControlResult struct {
	Pack  string               `json:"pack"`
	Error *ConnectControlError `json:"error"`
}

type ConnectControlError struct {
	Message string `json:"message"`
}

// Controller response frames own their pooled payloads until a caller copies
// them into its transport or deliberately drops them.
func returnConnectControlFrames(frames []*protocol.Frame) {
	for _, frame := range frames {
		connect.MessagePoolReturn(frame.MessageBytes)
	}
}

// the message is verified from source `clientId`
func ConnectControl(
	connectControl *ConnectControlArgs,
	clientSession *session.ClientSession,
) (*ConnectControlResult, error) {
	return connectControlObserved(connectControl, clientSession, nil)
}

// Runs the HTTP control boundary with an optional borrowed response-frame
// observer used by deterministic ownership tests. Nil is a production no-op.
func connectControlObserved(
	connectControl *ConnectControlArgs,
	clientSession *session.ClientSession,
	observeResultFrames func([]*protocol.Frame),
) (*ConnectControlResult, error) {
	packBytes, err := connect.DecodeBase64(base64.StdEncoding, connectControl.Pack)
	if err != nil {
		return nil, err
	}
	defer connect.MessagePoolReturn(packBytes)

	pack := &protocol.Pack{}
	err = proto.Unmarshal(packBytes, pack)
	if err != nil {
		return nil, err
	}

	resultFrames, resultErr := ConnectControlFrames(
		context.WithValue(clientSession.Ctx, controlHttpIngressKey{}, true),
		*clientSession.ByJwt.ClientId,
		pack.Frames,
		connect.DefaultContractManagerSettings(),
	)
	if observeResultFrames != nil {
		observeResultFrames(resultFrames)
	}
	// The response pack owns a serialized copy. Release the controller's
	// pooled frame payloads after every marshal or error return.
	defer returnConnectControlFrames(resultFrames)
	return connectControlResult(resultFrames, resultErr)
}

// Serializes reply frames into the response pack. The caller still owns the
// frames and returns them.
func connectControlResult(resultFrames []*protocol.Frame, resultErr error) (*ConnectControlResult, error) {
	resultPack := &protocol.Pack{
		Frames: resultFrames,
	}
	resultPackBytes, err := proto.Marshal(resultPack)
	if err != nil {
		return nil, err
	}

	result := &ConnectControlResult{
		Pack: connect.EncodeBase64(base64.StdEncoding, resultPackBytes),
	}
	if resultErr != nil {
		result.Error = &ConnectControlError{
			Message: resultErr.Error(),
		}
	}
	return result, nil
}

func ConnectControlFrames(
	ctx context.Context,
	clientId server.Id,
	frames []*protocol.Frame,
	contractManagerSettings *connect.ContractManagerSettings,
) ([]*protocol.Frame, error) {
	netOutFrames := []*protocol.Frame{}
	defer func() {
		if recovered := recover(); recovered != nil {
			// A propagated cancellation panic does not return accumulated replies
			// to the caller. Release replies from earlier frames first.
			returnConnectControlFrames(netOutFrames)
			panic(recovered)
		}
	}()

	// Control frames in one pack are independent operations: the send side
	// coalesces queued control messages (e.g. a burst of CloseContract syncs)
	// into one pack, and the transfer layer acks the pack on delivery, so a
	// frame skipped here is never retried by the sender. Aborting the batch on
	// the first error therefore silently discarded every later operation — one
	// benign duplicate close (e.g. "already closed" from a resent sync) leaked
	// the remaining contracts' closes until the straggler reaper. Process every
	// frame and report the joined errors.
	var errs []error
	refusals := connectControlRefusalsFromContext(ctx)

	for _, frame := range frames {
		if frame.MessageType == contractsNoRecordMessageType {
			// read by its number, before the generic decode, so this holds with
			// a connect that does or does not know the message
			// (connect_control_no_record.go)
			err := observeControlFrame(ctx, contractsNoRecordControlMessage{}, defaultControlFrameMetrics, func() error {
				if refusals != nil {
					return errConnectControlRefusalNotPrepared
				}
				return ContractsNoRecord(ctx, clientId, frame.MessageBytes)
			})
			if err != nil {
				recordControlFrameFailure(ctx, contractsNoRecordControlMessage{}, err)
				errs = append(errs, err)
			}
			continue
		}
		message, err := connect.FromFrame(frame)
		if err != nil {
			// a frame that will not decode is client-supplied bytes; `nil`
			// takes the bounded `other` message label
			recordControlFrameFailure(ctx, nil, err)
			_ = observeControlFrame(ctx, nil, defaultControlFrameMetrics, func() error { return err })
			errs = append(errs, err)
			continue
		}

		var outFrames []*protocol.Frame
		err = nil

		// The model layer raises db failures as panics (server.Raise). Two
		// classes reach here:
		// - a canceled caller context: propagate to the caller's lifecycle
		//   boundary rather than classifying cancellation as a live frame error.
		//   Resident controllers keep their context live until their admitted
		//   Client callback has joined, so transport teardown does not cancel an
		//   in-progress resident operation.
		// - a live-ctx failure that survived the db layer's own transient
		//   retries: treat as this frame's error so one poison frame cannot
		//   kill its batch siblings or resend-loop forever, and so it is
		//   REPORTED (observed: silent bulk destination-party contract leaks
		//   under chaos churn before this was surfaced).
		err = observeControlFrame(ctx, message, defaultControlFrameMetrics, func() error {
			// a request answered before its client state query carries only
			// CreateContract frames whose refusals were prepared from it
			if _, ok := message.(*protocol.CreateContract); refusals != nil && !ok {
				return errConnectControlRefusalNotPrepared
			}
			switch v := message.(type) {
			case *protocol.StreamAuthorization:
				// Only authenticated control requests can establish a clock
				// anchor. Client supplied lease grants never reach a peer.
				if len(v.ClockId) != 16 || len(v.StreamId) != 0 || v.Retired || len(v.AuthorizationGeneration) != 0 {
					return fmt.Errorf("invalid stream clock request")
				}
				outFrames = []*protocol.Frame{connect.RequireToFrameWithDefaultProtocolVersion(&protocol.StreamAuthorization{ClockId: v.ClockId, ClockUnixMillis: server.NowUtc().UnixMilli()})}
			case *protocol.CreateContract:
				originalCtx := model.WithProviderWorkRequestFrameHash(ctx, providerWorkOriginalRequestFrameHash(frame))
				outFrames, err = CreateContract(originalCtx, clientId, v, contractManagerSettings)
			case *protocol.CloseContract:
				err = CloseContract(ctx, clientId, v)
			case *protocol.Provide:
				err = Provide(ctx, clientId, v)
			case *protocol.EncryptedKey:
				err = SetEncryptedKey(ctx, clientId, v)
			case *protocol.ClientKey:
				err = SetClientKey(ctx, clientId, v)

			case *protocol.ControlPing, *protocol.ProvidePing:
				// keep-alives: the transfer-level ack is the only response the
				// sender waits for, and receipt already refreshes resident
				// activity. Older clients ping the control destination
				// constantly, so treating these as unhandled floods the log.

			case *protocol.PeerAudit:
				// nothing consumes an audit, and a pack of only audits was
				// answered before authentication (connect_control_discard.go).
				// One in any other pack is a no-op, so its error cannot make
				// the client drop the replies of the frames beside it.

			case *protocol.ExchangeSignals:
				// an extender's answer to a webrtc carrier offer the resident
				// relayed from the control id (connect/EXTENDER.md S8). The
				// resident's internal client takes it on its own signal
				// receive path, which waits for it; here it is a no-op, so the
				// answer is no control failure

			case *protocol.ResidentMoveResult:
				// validated against the client's move intent in Redis, since
				// any control path can carry it (resident_move_result.go)
				err = ReportResidentMoveResult(ctx, clientId, v)

			default:
				err = fmt.Errorf("Cannot handle oob control message: %T", message)
			}
			return err
		})

		if err != nil {
			// A handler may produce partial replies before reporting an error.
			// This API does not return those frames, so release them here.
			returnConnectControlFrames(outFrames)
			recordControlFrameFailure(ctx, message, err)
			errs = append(errs, err)
			continue
		}
		if 0 < len(outFrames) {
			netOutFrames = append(netOutFrames, outFrames...)
		}
	}

	return netOutFrames, errors.Join(errs...)
}

func GetProvideModes(ctx context.Context, destinationId server.Id) map[model.ProvideMode]bool {
	defer server.EnterContractCreationStage(ctx, server.ContractStageProvideModes)()

	if destinationId == ControlId {
		return map[model.ProvideMode]bool{
			model.ProvideModeNetwork: true,
		}
	}

	provideModes, err := model.GetProvideModes(ctx, destinationId)
	if err != nil {
		return map[model.ProvideMode]bool{}
	}
	return provideModes
}

// this is the "min" or most specific relationship
func GetProvideRelationship(ctx context.Context, sourceId server.Id, destinationId server.Id) model.ProvideMode {
	if sourceId == ControlId || destinationId == ControlId {
		return model.ProvideModeNetwork
	}

	return model.GetProvideRelationship(ctx, sourceId, destinationId)
}

func getProvideRelationshipDetails(ctx context.Context, sourceId server.Id, destinationId server.Id) model.ProvideRelationshipDetails {
	return getProvideRelationshipDetailsFor(ctx, sourceId, destinationId, false)
}

// getProvideRelationshipDetails, with each end's facts for §8.10's contract
// gate when withAcl, in the same single query (connect_acl_gate.go).
func getProvideRelationshipDetailsFor(ctx context.Context, sourceId server.Id, destinationId server.Id, withAcl bool) model.ProvideRelationshipDetails {
	defer server.EnterContractCreationStage(ctx, server.ContractStageRelationship)()
	var details model.ProvideRelationshipDetails
	if withAcl {
		details = model.GetProvideRelationshipDetailsWithAcl(ctx, sourceId, destinationId)
	} else {
		details = model.GetProvideRelationshipDetails(ctx, sourceId, destinationId)
	}
	if sourceId == ControlId {
		details.Mode = model.ProvideModeNetwork
		details.SourceLifecycle = model.NetworkClientLifecycle("control")
	}
	if destinationId == ControlId {
		details.Mode = model.ProvideModeNetwork
		details.DestinationLifecycle = model.NetworkClientLifecycle("control")
	}
	return details
}

type contractResolution struct {
	path                 string
	relationship         model.ProvideMode
	sourceLifecycle      model.NetworkClientLifecycle
	destinationLifecycle model.NetworkClientLifecycle
	sourceOwner          model.NetworkClientSourceOwner
	destinationOwner     model.NetworkClientSourceOwner
	senderRole           *protocol.SequenceRole
}

const (
	contractResolutionRequestedCompanion = "requested_companion"
	contractResolutionStreamFallback     = "stream_fallback"
	contractResolutionNetworkNormalized  = "network_normalized"
	contractResolutionRelationship       = "relationship"
	contractResolutionRejected           = "rejected"
	// §6.10.1's Service rule settled it, either direction
	contractResolutionService = "service"
)

func contractResolutionLabel(path string) string {
	switch path {
	case contractResolutionRequestedCompanion,
		contractResolutionStreamFallback,
		contractResolutionNetworkNormalized,
		contractResolutionRelationship,
		contractResolutionRejected,
		contractResolutionService:
		return path
	default:
		return "unknown"
	}
}

func provideRelationshipLabel(relationship model.ProvideMode) string {
	switch relationship {
	case model.ProvideModeNetwork:
		return "network"
	case model.ProvideModeFriendsAndFamily:
		return "friends_family"
	case model.ProvideModePublic:
		return "public"
	default:
		return "unknown"
	}
}

func clientLifecycleLabel(lifecycle model.NetworkClientLifecycle) string {
	switch lifecycle {
	case model.NetworkClientLifecycleMissing,
		model.NetworkClientLifecycleActiveTop,
		model.NetworkClientLifecycleInactiveTop,
		model.NetworkClientLifecycleActiveDerived,
		model.NetworkClientLifecycleInactiveDerived:
		return string(lifecycle)
	case model.NetworkClientLifecycle("control"):
		return "control"
	default:
		return "unknown"
	}
}

// contractSenderRoleLabel reduces the optional wire field to a fixed metric
// vocabulary. An absent field identifies a sender that did not report the
// capability; an explicitly unknown or future value remains distinct so a
// malformed value cannot be mistaken for a legacy sender.
func contractSenderRoleLabel(senderRole *protocol.SequenceRole) string {
	if senderRole == nil {
		return "absent"
	}
	switch *senderRole {
	case protocol.SequenceRole_SequenceRoleClient:
		return "client"
	case protocol.SequenceRole_SequenceRoleServer:
		return "server"
	default:
		return "unknown"
	}
}

// Accepts only the server-derived endpoint-owner
// vocabulary. Unlike sender_role, this label never comes from a wire field: it
// is resolved from the endpoint identity and the durable prober singleton in the
// same PostgreSQL snapshot as the lifecycle classes.
func contractClientOwnerLabel(owner model.NetworkClientSourceOwner) string {
	switch owner {
	case model.NetworkClientSourceOwnerEgressProber,
		model.NetworkClientSourceOwnerOther,
		model.NetworkClientSourceOwnerUnknown:
		return string(owner)
	default:
		return "unknown"
	}
}

func contractDestinationActive(lifecycle model.NetworkClientLifecycle) bool {
	switch lifecycle {
	case model.NetworkClientLifecycleActiveTop,
		model.NetworkClientLifecycleActiveDerived,
		model.NetworkClientLifecycle("control"):
		return true
	default:
		return false
	}
}

// resolveNonCompanionProvideMode selects the provide mode a non-companion
// contract is settled under, given the source->destination provideRelationship
// and the modes the destination advertises (provideModes). It returns
// companion=true when it falls back to a companion Stream contract, and
// allowed=false when the destination advertises neither the relationship mode
// nor Stream (the caller then rejects with NoPermission).
//
// The Stream fallback preserves backward compatibility with older clients. Such
// a client registers only ProvideModeStream, so a same-network return contract
// (which the provider requests under ProvideModeNetwork) would be rejected here
// outright, silently blocking its return traffic. Settling it as a companion
// Stream contract — the return path used before the ProvideModeNetwork
// optimization — keeps those clients working.
func resolveNonCompanionProvideMode(
	provideRelationship model.ProvideMode,
	provideModes map[model.ProvideMode]bool,
) (provideMode model.ProvideMode, companion bool, allowed bool) {
	switch {
	case provideModes[provideRelationship]:
		return provideRelationship, false, true
	case provideModes[model.ProvideModeStream]:
		return model.ProvideModeStream, true, true
	default:
		return provideRelationship, false, false
	}
}

func CreateContract(
	ctx context.Context,
	clientId server.Id,
	createContract *protocol.CreateContract,
	contractManagerSettings *connect.ContractManagerSettings,
) (resultFrames []*protocol.Frame, resultErr error) {
	httpIngress, _ := ctx.Value(controlHttpIngressKey{}).(bool)
	ctx, timing := server.BeginContractCreationTiming(ctx, httpIngress)
	timingResult := server.ContractCreationError
	rejectionCause := "other"
	// an in-progress or conflict answer of the request id record, which is
	// not a rejection
	requestIdAnswer := false
	defer func() {
		if recovered := recover(); recovered != nil {
			timing.Finish(server.ContractCreationPanic)
			panic(recovered)
		}
		if resultErr != nil {
			timingResult = server.ContractCreationError
		}
		if timingResult == server.ContractCreationRejected && !requestIdAnswer {
			ingress, companion := "internal", "false"
			if httpIngress {
				ingress = "http"
			}
			if createContract.Companion {
				companion = "true"
				if rejectionCause == "missing_companion_origin" {
					companionOriginRefusals.count(session.RequestClientInfoFromContext(ctx).AppVersion, createContract.ForceStream, server.NowUtc())
				}
			}
			contractRejectionCounter.WithLabelValues(ingress, rejectionCause, companion).Inc()
		}
		timing.Finish(timingResult)
	}()
	// server.Logger().Printf("CONTROL CREATE CONTRACT (companion=%t)\n", createContract.Companion)

	destinationId := server.RequireIdFromBytes(createContract.DestinationId)
	var provideMode model.ProvideMode

	// §19.10's restore hold, before any read: no contract while the restored
	// rows wait for the api step (connect_restore_hold.go)
	if contractRestoreHeld() {
		rejectionCause = contractRestoreHoldCause
		timingResult = server.ContractCreationRejected
		return contractRestoreHoldFrames()
	}

	// V(2) diagnostic: log every contract request up front, including the
	// companion requests rejected below (which never reach [contract][cert]).
	glog.V(2).Infof("[contract][req]%s->%s companion=%t\n", clientId, destinationId, createContract.Companion)

	// companion tracks whether this contract is settled as a companion (reply)
	// contract. It starts from the request flag but may also be set below when we
	// fall back to a companion contract because the destination does not advertise
	// the ideal relationship mode.
	companion := createContract.Companion

	// A missing or inactive destination and a missing companion origin repeat
	// for every identical request until the route changes, and old clients keep
	// asking on their own interval. The origin notification owner keeps each
	// such refusal briefly (model/contract_route_rejection.go), so a repeat is
	// answered here, before any read. Only those refusals are recorded, never a
	// contract, a canceled request or any other failure. A request answered
	// before its client state query arrives with the refusals prepared from it
	// (connect_control_refusal_replay.go) and may report only those.
	notifications := model.GetContractOriginNotifications(ctx)
	routeRejectable := clientId != ControlId && destinationId != ControlId
	var rejection model.ContractRouteRejection
	replayRejection := false
	if refusals := connectControlRefusalsFromContext(ctx); refusals != nil {
		// Answered before the client state query: only a refusal prepared
		// from this request is reported, and nothing is read.
		rejection, replayRejection = refusals.rejection(clientId, destinationId, createContract.Companion)
		if !replayRejection && routeRejectable {
			// A route refused for its payer's balance, which a proof of the
			// payer's grants refused again before the query
			// (connect_control_balance_refusal.go). Its request id held no
			// record then, and is not claimed: nothing is created.
			if balanceRefusal := refusals.balanceRefusal(clientId, destinationId, createContract.Companion); balanceRefusal != nil {
				rejectionCause = contractFailureClass(balanceRefusal)
				recordContractFailure(
					clientId,
					destinationId,
					createContract.Companion,
					model.ByteCount(createContract.TransferByteCount),
					balanceRefusal,
				)
				contractError := contractResultError(balanceRefusal)
				frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
				if err != nil {
					return nil, err
				}
				timingResult = server.ContractCreationRejected
				return []*protocol.Frame{frame}, nil
			}
		}
		if !replayRejection || !routeRejectable {
			return nil, errConnectControlRefusalNotPrepared
		}
	} else if routeRejectable {
		rejection, replayRejection = notifications.RouteRejection(clientId, destinationId, createContract.Companion)
	}
	if replayRejection {
		err := errContractDestinationInactive
		if rejection.Cause == model.ContractRouteMissingOrigin {
			err = model.ErrMissingCompanionOrigin
		}
		rejectionCause = contractFailureClass(err)
		// replay the labels of the recorded refusal, with this sender's lane
		recordContractFailureResolved(
			clientId,
			destinationId,
			createContract.Companion,
			model.ByteCount(createContract.TransferByteCount),
			err,
			contractResolution{
				path:                 rejection.ResolutionPath,
				relationship:         rejection.Relationship.Mode,
				sourceLifecycle:      rejection.Relationship.SourceLifecycle,
				destinationLifecycle: rejection.Relationship.DestinationLifecycle,
				sourceOwner:          rejection.Relationship.SourceOwner,
				destinationOwner:     rejection.Relationship.DestinationOwner,
				senderRole:           createContract.SenderRole,
			},
		)
		contractRouteRejectionCounter.WithLabelValues(rejectionCause, "hit").Inc()
		contractError := contractRequestResultError(err, createContract.Companion, rejection.Relationship.SourceLifecycle)
		frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// A client never contracts with itself (errContractSelfPair). Without
	// this refusal such a request created a contract whose source,
	// destination and payer were one client and network, and which no close
	// of that client could settle. It is refused as Invalid before its
	// request id is claimed and before any read, so nothing is created,
	// escrowed or recorded.
	if destinationId == clientId {
		rejectionCause = contractFailureClass(errContractSelfPair)
		recordContractFailure(
			clientId,
			destinationId,
			createContract.Companion,
			model.ByteCount(createContract.TransferByteCount),
			errContractSelfPair,
		)
		glog.V(2).Infof("[contract][reject]%s->%s self-pair (companion=%t)\n", clientId, destinationId, createContract.Companion)
		contractError := contractResultError(errContractSelfPair)
		frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// A request id is created at most once: a transport resend or a retry of
	// the same need is answered with the contract the id created, and the id
	// is held while one copy creates (connect_contract_create_request.go). The
	// refusals above create nothing, so they are answered as before.
	createRecord, createClaim, created, err := beginContractCreateRecord(ctx, clientId, createContract)
	if err != nil {
		return nil, err
	}
	// gives back a claim that recorded no contract, on every return and panic
	defer createRecord.finish(ctx)
	switch createClaim {
	case contractCreateRepeat:
		// Answered with the contract the id created, signed as its creation
		// was, from the destination's current provide secret and metadata.
		// Nothing is escrowed or written. A destination that no longer
		// provides the contract's mode is answered NoPermission, as a new
		// request would be, and the contract is left to the expiry sweep.
		leaveSecret := server.EnterContractCreationStage(ctx, server.ContractStageProvideSecret)
		provideSecretKey, err := getProvideSecretKey(ctx, destinationId, created.provideMode)
		leaveSecret()
		if err != nil {
			rejectionCause = "provide_secret_unavailable"
			contractError := protocol.ContractError_NoPermission
			frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
			if err != nil {
				return nil, err
			}
			timingResult = server.ContractCreationRejected
			return []*protocol.Frame{frame}, nil
		}
		leaveMetadata := server.EnterContractCreationStage(ctx, server.ContractStageMetadata)
		// as for a creation, a failed metadata read does not reject
		// (connect_contract_metadata.go)
		metadata := readContractMetadata(ctx, destinationId, contractMetadataPathRepeat)
		leaveMetadata()
		leaveResponse := server.EnterContractCreationStage(ctx, server.ContractStageResponse)
		defer leaveResponse()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		frame, err := signedContractResultFrame(
			ctx,
			clientId,
			destinationId,
			createContract,
			created,
			provideSecretKey,
			splitPemBlocks(metadata.TLSCertificatePEM),
			metadata.ClientKeySignedTLSCertificate,
			metadata.PublicKey,
			contractManagerSettings,
		)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationReply
		return []*protocol.Frame{frame}, nil
	case contractCreateInProgress:
		// Neither contract nor error: ask again with the same id. It completes
		// as protocol_reject, the timing outcome of an answer without a
		// contract, and is not counted as a rejection.
		frame, err := connect.ToFrame(&protocol.CreateContractResult{}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		requestIdAnswer = true
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	case contractCreateConflict:
		// An id with different content or an unreadable record is Invalid.
		// As with in progress above, this does not count as a rejection.
		contractError := protocol.ContractError_Invalid
		frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		requestIdAnswer = true
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// §8.10's gate, where this process installed one and sidecar.yml turns it
	// on. Its facts ride the relationship's one query, read whether or not a
	// gate is on, since C13 seals the subject they carry into every contract
	// (D-PROTO-19): where MG0, MG1 and MG2 are linked the query grows by its
	// columns, and elsewhere it is today's.
	aclGate, aclGateConfig := activeAclContractGate()
	relationshipDetails := getProvideRelationshipDetailsFor(ctx, clientId, destinationId, true)
	resolution := contractResolution{
		path:                 contractResolutionRelationship,
		relationship:         relationshipDetails.Mode,
		sourceLifecycle:      relationshipDetails.SourceLifecycle,
		destinationLifecycle: relationshipDetails.DestinationLifecycle,
		sourceOwner:          relationshipDetails.SourceOwner,
		destinationOwner:     relationshipDetails.DestinationOwner,
		senderRole:           createContract.SenderRole,
	}
	// A missing-origin refusal needs the fence its origin read armed, and only a
	// fenced read's is stored (`model.ContractOriginWatch.Update`); a
	// destination refusal has none (an inactive client is never reactivated).
	recordRouteRejection := func(cause model.ContractRouteRejectionCause, fence <-chan struct{}, fenced bool) {
		if !routeRejectable || notifications == nil || ctx.Err() != nil {
			return
		}
		result := "unstored"
		if cause == model.ContractRouteMissingOrigin && !fenced {
			// read before its pair's subscription was acknowledged
			contractRouteRejectionCounter.WithLabelValues(rejectionCause, result).Inc()
			return
		}
		if recordContractRouteRejection(notifications, clientId, destinationId, createContract.Companion, model.ContractRouteRejection{
			Cause:          cause,
			ResolutionPath: resolution.path,
			Relationship:   relationshipDetails,
		}, fence) {
			result = "stored"
		}
		contractRouteRejectionCounter.WithLabelValues(rejectionCause, result).Inc()
	}

	// A provide-mode key can outlive the derived identity that published it.
	// Reject that stale destination before mode selection or contract creation,
	// and make the reason explicit on the wire so the requesting multi-client
	// retires this exact route instead of retrying it for the full timeout.
	if !contractDestinationActive(relationshipDetails.DestinationLifecycle) {
		rejectionCause = "inactive_destination"
		resolution.path = contractResolutionRejected
		recordContractFailureResolved(
			clientId,
			destinationId,
			createContract.Companion,
			model.ByteCount(createContract.TransferByteCount),
			errContractDestinationInactive,
			resolution,
		)
		recordRouteRejection(model.ContractRouteDestinationInactive, nil, false)
		contractError := protocol.ContractError_Reliability
		result := &protocol.CreateContractResult{Error: &contractError}
		frame, err := connect.ToFrame(result, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// §8.10's contract rule for a network with a head row (connect_acl_gate.go),
	// on the request's own Companion bit, read before a same-network companion
	// is settled as Network below or a non-companion falls back to a Stream
	// companion, since either rewrites companion. A refusal is NoPermission and
	// never recorded as the route's: a grant can activate at any moment. The
	// class it gives is what C13 seals (PROTO-M4-02).
	aclVerdict, aclRefusal, err := contractAclGate(ctx, aclGate, aclGateConfig, notifications, clientId, destinationId, createContract, &relationshipDetails, contractManagerSettings)
	if err != nil {
		return nil, err
	}
	if aclRefusal != nil {
		rejectionCause = contractAclRejectionCause(aclVerdict)
		resolution.path = contractResolutionRejected
		timingResult = server.ContractCreationRejected
		return aclRefusal, nil
	}
	aclClass := aclVerdict.Class

	// §6.10.1's Service rule (C9, D-PROTO-9, D-PROTO-15): a contract with an
	// urnetwork-edge end is Service, for a pair a Find recorded, or nothing,
	// in either direction and on either Companion bit, since an edge's replies
	// settle as Service as same-network replies settle as Network. The
	// destination must advertise Service: without its key the secret read
	// below refuses. A refusal is never the route's: a Find can record the
	// pair at any moment.
	service := decideServiceContract(ctx, clientId, destinationId, &relationshipDetails, server.CurrentSidecarConfig(), server.NowUtc())
	switch service.outcome {
	case contractServiceRefuse:
		rejectionCause = service.cause
		resolution.path = contractResolutionRejected
		glog.V(2).Infof("[contract][reject]%s->%s no-permission (service %s, companion=%t)\n", clientId, destinationId, service.cause, createContract.Companion)
		contractError := protocol.ContractError_NoPermission
		frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	case contractServiceIssue:
		provideMode = model.ProvideModeService
		companion = false
		resolution.path = contractResolutionService
	}

	if service.outcome == contractServiceIssue {
		// settled above
	} else if companion {
		resolution.path = contractResolutionRequestedCompanion
		// companion contracts use `ProvideModeStream`
		provideMode = model.ProvideModeStream

		// network peers never fall back to stream: when the companion reply
		// is same-network and the destination advertises the network mode,
		// settle it as a non-companion network contract, escrowed from the
		// network's balance like the forward direction between network peers,
		// with the destination kept as its usage origin
		if relationshipDetails.Mode == model.ProvideModeNetwork &&
			GetProvideModes(ctx, destinationId)[model.ProvideModeNetwork] {
			glog.V(2).Infof("[contract][network-normalize]%s->%s companion settled as network\n", clientId, destinationId)
			provideMode = model.ProvideModeNetwork
			companion = false
			resolution.path = contractResolutionNetworkNormalized
		}
	} else {
		provideRelationship := relationshipDetails.Mode
		// §6.10.1 item 4 (§8.11, D-ACL-10): a Public pair the gate found a share
		// covering in both networks' projections, toward a marked sidecar and
		// never an sdk device client, settles as FriendsAndFamily, escrowed from
		// the dialer's network below; it is never normalized to Network
		if model.AclShareBetween(&relationshipDetails, aclVerdict) {
			provideRelationship = model.ProvideModeFriendsAndFamily
		}
		provideModes := GetProvideModes(ctx, destinationId)

		var allowed bool
		provideMode, companion, allowed = resolveNonCompanionProvideMode(provideRelationship, provideModes)
		if !allowed {
			rejectionCause = "provide_mode_unavailable"
			resolution.path = contractResolutionRejected
			glog.V(2).Infof("[contract][reject]%s->%s no-permission (companion=%t relationship=%d)\n", clientId, destinationId, createContract.Companion, provideRelationship)
			contractError := protocol.ContractError_NoPermission
			result := &protocol.CreateContractResult{
				Error: &contractError,
			}
			frame, err := connect.ToFrame(result, connect.DefaultProtocolVersion)
			// self.client.Send(frame, connect.Id(self.clientId), nil)
			if err != nil {
				return nil, err
			}
			timingResult = server.ContractCreationRejected
			return []*protocol.Frame{frame}, nil
		}
		if companion {
			resolution.path = contractResolutionStreamFallback
			// The fallback settles return traffic on the origin that already
			// carries the forward direction. It is not a session-setup race,
			// so one lookup decides it instead of the companion origin wait.
			ctx = withCompanionOriginSingleLookup(ctx)
			glog.V(2).Infof("[contract][companion-fallback]%s->%s relationship=%d not provided; using companion Stream\n", clientId, destinationId, provideRelationship)
		}
	}

	// D-PROTO-9: Network grants LAN and loopback egress, so it is minted only
	// for two clients the query found in one network, neither in urnetwork-edge,
	// whatever the mode selection above returned
	if provideMode == model.ProvideModeNetwork && !contractNetworkModeAllowed(clientId, destinationId, &relationshipDetails, server.CurrentSidecarConfig()) {
		rejectionCause = "network_mode_refused"
		resolution.path = contractResolutionRejected
		glog.V(2).Infof("[contract][reject]%s->%s no-permission (network mode across networks or with an edge)\n", clientId, destinationId)
		contractError := protocol.ContractError_NoPermission
		frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// DESIGN.md 20.8 (plan-QUOTA-small-readings #14): a sidecar that declares no
	// egress gets no Public contract, in any network, with or without an ACL
	// head row; ACL-M4-01's gate calls this same check. Refused as no
	// permission, and never recorded as a route rejection, since the route
	// stays open to every other source. An egress window the sidecar minted for
	// its compute tools is no declared source (QD-1421, owner decision 797):
	// its owner row carries no declaration, so it passes here, while the
	// sidecar's own client and its other windows, which inherit it, stay
	// refused.
	if relationshipDetails.DeclaredSourceRefused(provideMode) {
		rejectionCause = "declared_no_egress"
		resolution.path = contractResolutionRejected
		glog.V(2).Infof("[contract][reject]%s->%s no-permission (declared no egress)\n", clientId, destinationId)
		contractError := protocol.ContractError_NoPermission
		frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// Old providers keep returning traffic to windows whose forward contract
	// passed its deadline, and a Stream fallback decides its origin with one
	// lookup. Look it up before the secret, metadata and endpoint reads, which
	// only a contract needs; the write path still selects the origin again.
	// The watch stays registered until the verdict is recorded, so an origin
	// edge during the lookup still closes the fence it armed.
	if companionOriginSingleLookup(ctx) {
		originWatch := notifications.Watch(destinationId, clientId)
		defer originWatch.Close()
		originCloseLinger := max(contractManagerSettings.OriginContractLinger, model.CompanionOriginCloseLinger)
		leaveOrigin := server.EnterContractCreationStage(ctx, server.ContractStageCompanionOrigin)
		companionOriginLookupCounter.WithLabelValues("initial").Inc()
		lookups := 1
		// armed immediately before the read
		fence, fenced := originWatch.Update()
		originExists := companionOriginExists(ctx, clientId, destinationId, originCloseLinger)
		// A miss read before the pair's subscription was acknowledged may have
		// missed an origin whose edge went out before it, so it decides nothing
		// on its own: the pair subscribes, and once that is acknowledged, one
		// more read armed after it decides, fenced. Without the acknowledgement
		// in time the miss is answered and not stored.
		if !originExists && !fenced && ctx.Err() == nil && originWatch.AwaitRegistration(ctx) {
			companionOriginWakeCounter.WithLabelValues("registration").Inc()
			companionOriginLookupCounter.WithLabelValues("registration").Inc()
			lookups += 1
			fence, fenced = originWatch.Update()
			originExists = companionOriginExists(ctx, clientId, destinationId, originCloseLinger)
		}
		leaveOrigin()
		if originExists {
			originWatch.Close()
		} else {
			companionOriginLookupHistogram.Observe(float64(lookups))
			server.RecordContractCompanionOriginOutcome(ctx, server.ContractCompanionOriginMissing)
			rejectionCause = "missing_companion_origin"
			recordContractFailureResolved(
				clientId,
				destinationId,
				createContract.Companion,
				model.ByteCount(createContract.TransferByteCount),
				model.ErrMissingCompanionOrigin,
				resolution,
			)
			// a watch the owner declined armed nothing to fence the verdict
			if fence != nil {
				recordRouteRejection(model.ContractRouteMissingOrigin, fence, fenced)
			}
			// a non-companion request's fallback: Reliability whatever its source
			contractError := contractRequestResultError(model.ErrMissingCompanionOrigin, createContract.Companion, relationshipDetails.SourceLifecycle)
			frame, err := connect.ToFrame(&protocol.CreateContractResult{Error: &contractError}, connect.DefaultProtocolVersion)
			if err != nil {
				return nil, err
			}
			timingResult = server.ContractCreationRejected
			return []*protocol.Frame{frame}, nil
		}
	}

	leaveSecret := server.EnterContractCreationStage(ctx, server.ContractStageProvideSecret)
	provideSecretKey, err := getProvideSecretKey(ctx, destinationId, provideMode)
	leaveSecret()
	if err != nil {
		rejectionCause = "provide_secret_unavailable"
		// A companion request in symmetric mode lands here: provideMode=Stream(4)
		// has no secret key because the destination never provided Stream.
		glog.V(2).Infof("[contract][reject]%s->%s no-secret-key (companion=%t provideMode=%d err=%v)\n", clientId, destinationId, createContract.Companion, provideMode, err)
		contractError := protocol.ContractError_NoPermission
		result := &protocol.CreateContractResult{
			Error: &contractError,
		}
		frame, err := connect.ToFrame(result, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		// self.client.Send(frame, connect.Id(self.clientId), nil)
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// Attach the destination's published cert chain, the chain signature, and
	// its public client key to the contract. The sender verifies the cert during
	// the per-peer TLS handshake (nil chain → skip), and cross-checks the public
	// key against the unauthenticated `/key/<client_id>` lookup to defeat a
	// man-in-the-middle platform that swaps both cert and key in lockstep.
	leaveMetadata := server.EnterContractCreationStage(ctx, server.ContractStageMetadata)
	// A failed metadata read does not reject the contract; it is counted and
	// reported (connect_contract_metadata.go). A public-key
	// verification/fallback error preserves the valid cert.
	metadata := readContractMetadata(ctx, destinationId, contractMetadataPathCreate)
	leaveMetadata()
	provideTlsCertificatePem := metadata.TLSCertificatePEM
	clientKeySignedTlsCertificate := metadata.ClientKeySignedTLSCertificate
	destinationClientPublicKey := metadata.PublicKey

	provideTlsCertificate := splitPemBlocks(provideTlsCertificatePem)

	// V(2) diagnostic: confirm no companion contracts in symmetric mode, and
	// whether a destination cert is attached (the cert arms sender-side verification).
	glog.V(2).Infof(
		"[contract][cert]%s->%s companion=%t provideMode=%s class=%d certBlocks=%d certPemLen=%d clientKeySig=%d pubKey=%d\n",
		clientId, destinationId, createContract.Companion, provideMode, aclClass,
		len(provideTlsCertificate), len(provideTlsCertificatePem),
		len(clientKeySignedTlsCertificate), len(destinationClientPublicKey),
	)

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	originFence := &contractOriginFence{}
	// the companion wait's watch, which newContract hands over, outlives the
	// record of its verdict below
	defer func() { originFence.watch.Close() }()
	nextCtx := context.WithValue(ctx, contractOriginFenceKey{}, originFence)
	// DESIGN.md 20.6: a Network contract between two marked sidecar clients of
	// one network is relayed bytes, reserved from that network's balances
	if relationshipDetails.SourceStrictExp && relationshipDetails.DestinationStrictExp {
		nextCtx = context.WithValue(nextCtx, contractRelayedPairKey{}, true)
	}
	// a Service contract ends with its pair's grant, within the hour
	if service.outcome == contractServiceIssue {
		nextCtx = model.WithContractDeadline(nextCtx, service.deadline)
	}
	contractId, transferByteCount, streamId, expirationTime, err := nextContract(nextCtx, clientId, createContract, companion, provideMode, contractManagerSettings)
	// server.Logger().Printf("CONTROL CREATE CONTRACT TRANSFER BYTE COUNT %d %d %d\n", model.ByteCount(createContract.TransferByteCount), transferByteCount, uint64(transferByteCount))

	if err != nil {
		// Preserve the cause as a bounded metric. Destination lifecycle and
		// missing-origin failures are explicit Reliability results so a current
		// multi-client can replace the stale route, except a window's companion
		// request that found no origin, which is Setup
		// (contractRequestResultError). An inactive local source is
		// NoPermission without condemning that route. A balance refusal is
		// InsufficientBalance and any other failure is Setup.
		rejectionCause = contractRejectionFailureClass(err)
		recordContractFailureResolved(
			clientId,
			destinationId,
			createContract.Companion,
			model.ByteCount(createContract.TransferByteCount),
			err,
			resolution,
		)
		// Only the exact verdicts, never one joined with another failure.
		switch {
		case err == model.ErrMissingCompanionOrigin && originFence.update != nil:
			recordRouteRejection(model.ContractRouteMissingOrigin, originFence.update, originFence.fenced)
		case err == errContractDestinationInactiveAtWrite || err == errContractDestinationInactive:
			recordRouteRejection(model.ContractRouteDestinationInactive, nil, false)
		}
		// the verdict is recorded, and its refusal holds the pair, so the wait's
		// watch may let go of it
		originFence.watch.Close()
		contractError := contractRequestResultError(err, createContract.Companion, relationshipDetails.SourceLifecycle)
		result := &protocol.CreateContractResult{
			Error: &contractError,
		}
		frame, err := connect.ToFrame(result, connect.DefaultProtocolVersion)
		if err != nil {
			return nil, err
		}
		// self.client.Send(frame, connect.Id(self.clientId), nil)
		timingResult = server.ContractCreationRejected
		return []*protocol.Frame{frame}, nil
	}

	// a contract records no verdict
	originFence.watch.Close()
	if expirationTime.IsZero() {
		return nil, fmt.Errorf("new contract has no expiration time: %s", contractId)
	}
	createdContract := contractCreated{
		contractId:        contractId,
		transferByteCount: transferByteCount,
		streamId:          streamId,
		expirationTime:    expirationTime,
		provideMode:       provideMode,
		// C13's seals, in every provide mode, from what this request already
		// read; a repeat of the id signs the same (contractCreated.seals)
		seals: contractSealsFor(clientId, destinationId, &relationshipDetails, createContract, companion, aclClass),
	}
	// committed: an answer refused or lost from here on leaves the contract
	// to a repeat of the request's id
	createRecord.created(ctx, createdContract)
	leaveResponse := server.EnterContractCreationStage(ctx, server.ContractStageResponse)
	defer leaveResponse()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	frame, err := signedContractResultFrame(
		ctx,
		clientId,
		destinationId,
		createContract,
		createdContract,
		provideSecretKey,
		provideTlsCertificate,
		clientKeySignedTlsCertificate,
		destinationClientPublicKey,
		contractManagerSettings,
	)
	if err != nil {
		return nil, err
	}
	// self.client.Send(frame, connect.Id(self.clientId), nil)
	// server.Logger().Printf("CONTROL CREATE CONTRACT SENT\n")
	timingResult = server.ContractCreationReply
	return []*protocol.Frame{frame}, nil
}

// Signs the result of a committed contract with the destination's provide
// secret and attaches the destination's metadata. A creation and a repeat of
// its request id both answer this way.
func signedContractResultFrame(
	ctx context.Context,
	clientId server.Id,
	destinationId server.Id,
	createContract *protocol.CreateContract,
	created contractCreated,
	provideSecretKey []byte,
	provideTlsCertificate [][]byte,
	clientKeySignedTlsCertificate []byte,
	destinationClientPublicKey []byte,
	contractManagerSettings *connect.ContractManagerSettings,
) (*protocol.Frame, error) {
	expirationTimeUnixMilli := created.expirationTime.UnixMilli()
	// No paid status: contracts carried the payer's priority for the old idea
	// that paid traffic earned the provider more and should be prioritized,
	// which no longer holds (transfer.proto, StoredContract field 6).
	storedContract := &protocol.StoredContract{
		ContractId:                               created.contractId.Bytes(),
		TransferByteCount:                        uint64(created.transferByteCount),
		SourceId:                                 clientId.Bytes(),
		DestinationId:                            destinationId.Bytes(),
		ExpirationTimeUnixMilli:                  &expirationTimeUnixMilli,
		ProvideTlsCertificate:                    provideTlsCertificate,
		DestinationClientPublicKey:               destinationClientPublicKey,
		DestinationClientKeySignedTlsCertificate: clientKeySignedTlsCertificate,
	}
	if created.streamId != nil {
		storedContract.StreamId = created.streamId.Bytes()
	}
	// the source's roles and principal are sealed into the signed contract
	// bytes only when the provide mode is network. For all other provide
	// modes they are not set.
	if created.provideMode == model.ProvideModeNetwork {
		if identity := model.GetClientIdentity(ctx, clientId); identity != nil {
			storedContract.Roles = identity.Roles
			storedContract.Principal = identity.Principal
		}
	}
	// C13's seals, in every provide mode, as the creation read them
	created.seals.seal(storedContract)
	storedContractBytes, _ := proto.Marshal(storedContract)

	storedContractHmac := connect.SignStoredContract(contractManagerSettings, provideSecretKey, storedContractBytes)

	result := &protocol.CreateContractResult{
		Contract: &protocol.Contract{
			StoredContractBytes:                      storedContractBytes,
			StoredContractHmac:                       storedContractHmac,
			ProvideMode:                              protocol.ProvideMode(created.provideMode),
			ProvideTlsCertificate:                    provideTlsCertificate,
			DestinationClientPublicKey:               destinationClientPublicKey,
			DestinationClientKeySignedTlsCertificate: clientKeySignedTlsCertificate,
		},
	}
	streamVersion := 0
	if createContract.StreamVersion != nil {
		streamVersion = int(*createContract.StreamVersion)
	}
	switch streamVersion {
	case 0:
		// result CreateContract is unset
	default:
		result.CreateContract = createContract
	}
	return connect.ToFrame(result, connect.DefaultProtocolVersion)
}

// C13's seals for one contract (D-PROTO-19, §6.10.1 item 4, D-ACL-3): the subject the platform stored for the
// source client, its sidecar mark (QD-1872), the source's network, the contract class and the source window
// client's WindowDelegation. A value.
//
// Every seal but the delegation comes from the platform's own records, the relationship's one query, never from a
// request field, since a client-asserted subject is forgeable; the delegation is the customer-signed statement the
// window client passed, copied unchanged, which the receiving host verifies itself (§17.9's verify row). A reply,
// which is a companion request, a Stream fallback settled as a companion of the reverse origin, or a same-network
// companion normalized to Network, carries the seals of the forward contract it answers: that contract's source is
// this request's destination, so the subject and network are the destination's. The forward contract's delegation is
// held nowhere the signer can read it, and a companion request carries none (BRIDGE-M4-04), so a reply seals no
// delegation: a host admits a native flow only from a delegation whose window_client_id is the contract's own
// source, which an inherited copy never names on a reply either, so the empty seal changes no host's verdict.
// Contracts with the control id are left as they are.
type contractSeals struct {
	// nil when the platform does not know the subject: no subject row, or MG2 not linked
	sourceSubjectClientId *server.Id
	// The same end's binding or owner marks, including for a companion.
	sourceSubjectSidecarHeld bool
	// nil for a client the server does not have
	sourceNetworkId  *server.Id
	contractClass    protocol.ContractClass
	windowDelegation []byte
}

// The seals for a contract from clientId to destinationId, settled with companion and classed aclClass by §8.10's
// gate (data while no gate runs), from details, which the request already read. Reads nothing.
func contractSealsFor(
	clientId server.Id,
	destinationId server.Id,
	details *model.ProvideRelationshipDetails,
	createContract *protocol.CreateContract,
	companion bool,
	aclClass sidecar.AclContractClass,
) contractSeals {
	if clientId == ControlId || destinationId == ControlId {
		return contractSeals{}
	}
	seals := contractSeals{}
	switch aclClass {
	case sidecar.AclContractClassData:
		seals.contractClass = protocol.ContractClass_ContractClassData
	case sidecar.AclContractClassControl:
		seals.contractClass = protocol.ContractClass_ContractClassControl
	}
	end := details.SourceAcl
	seals.sourceNetworkId = details.SourceNetworkId
	if createContract.Companion || companion {
		// The forward contract's source is this request's destination.
		end = details.DestinationAcl
		seals.sourceNetworkId = details.DestinationNetworkId
	} else if 0 < len(createContract.WindowDelegation) {
		seals.windowDelegation = createContract.WindowDelegation
	}
	if end != nil {
		seals.sourceSubjectClientId = end.SubjectClientId
		seals.sourceSubjectSidecarHeld = end.SidecarId != nil || end.StrictExp || end.Tagged
	}
	return seals
}

// What §6.10.1's Service rule decided for one CreateContract.
type contractServiceOutcome int

const (
	// neither end is in urnetwork-edge, or sidecar.yml names no urnetwork-edge: the rule does not apply
	contractServiceNone contractServiceOutcome = iota
	// Service, ending at the decision's deadline
	contractServiceIssue
	// an urnetwork-edge end with no live pair, or one that could not be read: no contract in any mode
	contractServiceRefuse
)

// One request's Service verdict. A value.
type contractServiceDecision struct {
	outcome contractServiceOutcome
	// the earlier of the pair's grant expiry and the contract's hour, for an issue
	deadline time.Time
	// a refusal's bounded rejection cause (contractRejectionCauses)
	cause string
}

// The pair's one Redis read, and the bound on it: tests replace the read to count it, and the settings to bound it.
var getSocketServicePair = model.GetSocketServicePair
var serviceContractSettings = model.DefaultServiceContractSettings()

// §6.10.1 items 1-3 for a contract from clientId to destinationId (C9, D-PROTO-9, D-PROTO-15, I-12): when exactly one
// end is a platform client of config's urnetwork-edge network, the contract is Service only while field
// <edge client> of {svc_<other client>} lives, the pair a Find records with its grant expiry, read once, whichever
// end sends, so both directions read the same field. A missing, expired, malformed or unavailable pair refuses
// (connect/CODESTYLE.md, packet flow), and so do two edge ends, which no Find pairs. An edge end means Service or
// nothing: never Network, which grants LAN and loopback egress, and never Public, since edges run relay-only toward
// sidecars (D-PROTO-6). The ends' networks come from the relationship's one query, so the decision adds no PostgreSQL
// query and one Redis read; the control id's contracts are left as they are.
//
// Every pair is keyed by its end that is not the edge, whichever end listens (QD-728). A tls/ or smtp/ Find, an edge
// dialing a sidecar's listener, writes field <edge dialer> of {svc_<sidecar listener>}; a ur/ Find (SOCK-M9-01,
// D-SOCK-11), a sidecar dialing an edge's ur/<service>, writes field <edge listener> of {svc_<sidecar dialer>}. So the
// decision needs no namespace, which a contract does not carry, and a ur/ stream gets Service both ways while its pair
// lives: the service's grant, refreshed per Find, never past the sidecar's removal. The contract is still signed under
// the destination's own Service key, which the secret read after this requires, so a sidecar that advertises no
// Service gets no edge's reply (§6.10.1 item 2).
func decideServiceContract(
	ctx context.Context,
	clientId server.Id,
	destinationId server.Id,
	details *model.ProvideRelationshipDetails,
	config *server.SidecarConfig,
	now time.Time,
) contractServiceDecision {
	if clientId == ControlId || destinationId == ControlId {
		return contractServiceDecision{outcome: contractServiceNone}
	}
	edgeNetworkId, ok := config.UrnetworkEdge()
	if !ok {
		return contractServiceDecision{outcome: contractServiceNone}
	}
	sourceEdge := details.SourceNetworkId != nil && *details.SourceNetworkId == edgeNetworkId
	destinationEdge := details.DestinationNetworkId != nil && *details.DestinationNetworkId == edgeNetworkId
	// the pair's key is the end that is not the edge, and its field the edge, in either direction
	var pairClientId, edgeClientId server.Id
	switch {
	case sourceEdge && destinationEdge:
		return contractServiceDecision{outcome: contractServiceRefuse, cause: "service_no_pair"}
	case sourceEdge:
		pairClientId, edgeClientId = destinationId, clientId
	case destinationEdge:
		pairClientId, edgeClientId = clientId, destinationId
	default:
		return contractServiceDecision{outcome: contractServiceNone}
	}
	pairCtx, cancel := context.WithTimeout(ctx, serviceContractSettings.PairReadTimeout)
	defer cancel()
	grantExpireMillis, found, err := getSocketServicePair(pairCtx, connect.Id(pairClientId), connect.Id(edgeClientId))
	switch {
	case err != nil:
		return contractServiceDecision{outcome: contractServiceRefuse, cause: "service_unavailable"}
	case !found:
		return contractServiceDecision{outcome: contractServiceRefuse, cause: "service_no_pair"}
	}
	deadline, live := model.ServiceContractDeadline(now, grantExpireMillis)
	if !live {
		return contractServiceDecision{outcome: contractServiceRefuse, cause: "service_no_pair"}
	}
	return contractServiceDecision{outcome: contractServiceIssue, deadline: deadline}
}

// Whether a contract from clientId to destinationId may be Network (D-PROTO-9): the control id's and a client's own,
// or two clients the relationship's query found in one network that is not urnetwork-edge.
func contractNetworkModeAllowed(clientId server.Id, destinationId server.Id, details *model.ProvideRelationshipDetails, config *server.SidecarConfig) bool {
	if clientId == ControlId || destinationId == ControlId || clientId == destinationId {
		return true
	}
	if details.SourceNetworkId == nil || details.DestinationNetworkId == nil || *details.SourceNetworkId != *details.DestinationNetworkId {
		return false
	}
	if edgeNetworkId, ok := config.UrnetworkEdge(); ok && *details.SourceNetworkId == edgeNetworkId {
		return false
	}
	return true
}

// Writes the seals into storedContract, inside the bytes the platform signs.
func (self contractSeals) seal(storedContract *protocol.StoredContract) {
	if self.sourceSubjectClientId != nil {
		storedContract.SourceSubjectClientId = self.sourceSubjectClientId.Bytes()
	}
	if self.sourceNetworkId != nil {
		storedContract.SourceNetworkId = self.sourceNetworkId.Bytes()
	}
	storedContract.SourceSubjectSidecarHeld = self.sourceSubjectSidecarHeld
	storedContract.ContractClass = self.contractClass
	storedContract.WindowDelegation = self.windowDelegation
}

// Carries the committed creation result through to signing without another read.
func nextContract(
	ctx context.Context,
	clientId server.Id,
	createContract *protocol.CreateContract,
	companion bool,
	provideMode model.ProvideMode,
	contractManagerSettings *connect.ContractManagerSettings,
) (server.Id, model.ByteCount, *server.Id, time.Time, error) {
	destinationId := server.Id(createContract.DestinationId)

	/*
		if 0 < len(createContract.UsedContractIds) {
			// look for existing open contracts that the requestor does not have
			usedContractIds := map[server.Id]bool{}
			for _, contractIdBytes := range createContract.UsedContractIds {
				if contractId, err := server.IdFromBytes(contractIdBytes); err == nil {
					usedContractIds[contractId] = true
				}
			}
			escrows := model.GetOpenTransferEscrowsOrderedByCreateTime(
				ctx,
				clientId,
				destinationId,
				model.ByteCount(createContract.TransferByteCount),
			)
			for _, escrow := range escrows {
				if !usedContractIds[escrow.ContractId] {
					return escrow.ContractId, escrow.TransferByteCount, nil
				}
			}
		}
	*/

	var intermediaryIds []server.Id
	for _, intermediaryIdBytes := range createContract.IntermediaryIds {
		intermediaryId := server.Id(intermediaryIdBytes)
		intermediaryIds = append(intermediaryIds, intermediaryId)
	}

	forceStream := false
	if createContract.ForceStream != nil {
		forceStream = *createContract.ForceStream
	}
	streamVersion := 0
	if createContract.StreamVersion != nil {
		streamVersion = int(*createContract.StreamVersion)
	}
	// new contract
	return newContract(
		ctx,
		clientId,
		destinationId,
		intermediaryIds,
		// companion contracts reply to an existing open contract
		companion,
		!createContract.Companion && !companion,
		model.ByteCount(createContract.TransferByteCount),
		provideMode,
		forceStream,
		streamVersion,
		contractManagerSettings,
	)
}

// The lifecycle lookup, Stream fallback origin lookup, provide secret read,
// degradation valve, and escrow and zero escrow creation CreateContract and
// newContract perform, and the record of a route refusal. Tests replace them
// to check, without a database, which byte count the controller requests and
// signs for a given escrow, which creation path it takes, and which reads a
// refusal skips, and wrap the record to deliver an origin edge just before a
// verdict is recorded.
var findActiveClientPairNetworks = model.FindActiveClientPairNetworks
var companionOriginExists = model.CompanionOriginExists
var recordContractRouteRejection = (*model.ContractOriginNotifications).RecordRouteRejection
var getProvideSecretKey = model.GetProvideSecretKey
var zeroContractCost = model.ZeroContractCost
var createTransferEscrow = model.CreateTransferEscrow
var createCompanionTransferEscrow = model.CreateCompanionTransferEscrow
var createZeroEscrowContract = model.CreateZeroEscrowContract
var createZeroEscrowCompanionContract = model.CreateZeroEscrowCompanionContract
var reserveRelayedContract = model.ReserveRelayedContract
var relayedReservationEnabled = model.RelayedReservationEnabled

// Model creation owns commit and returns its immutable database deadline.
// Later stream work may reject the response but never changes that deadline.
// That work, the stream join after the escrow commit, keeps running when the
// request ends first (committed below), so a committed contract is always
// joined, and recorded for its request id (connect_contract_create_request.go).
// Every contract tries escrow first, so a payer is charged, shrink-to-fit
// included, while anything is left: public, network and friends-and-family
// contracts by their source's network, companions by their destination's, and
// a reply carrier, a companion whose origin is itself a companion, by the
// network whose forward contract it answers, its own source.
// Only when escrow admission finds the balance exhausted
// (model.ErrContractBalanceExhausted) and the contract degradation valve is
// open (model/network_degradation_model.go) is the contract created without
// escrow instead (model/subscription_zero_escrow.go), at the request size.
// Every other refusal, including a data cap or test drain, stands. Network and
// friends-and-family contracts escrow like public contracts and differ from
// them only in how they join streams (model/subscription_network_escrow.go).
func newContract(
	ctx context.Context,
	sourceId server.Id,
	destinationId server.Id,
	intermediaryIds []server.Id,
	companionContract bool,
	usageOriginIsSource bool,
	transferByteCount model.ByteCount,
	provideMode model.ProvideMode,
	forceStream bool,
	streamVersion int,
	contractManagerSettings *connect.ContractManagerSettings,
) (contractId server.Id, contractTransferByteCount model.ByteCount, streamId *server.Id, expirationTime time.Time, returnErr error) {
	// Recheck lifecycle at the write boundary. CreateContract's detailed lookup
	// provides the fast rejection and diagnosis; this fresh active-only read closes
	// the race where either endpoint is deactivated before the contract insert.
	sourceNetworkIdPointer, destinationNetworkIdPointer := findActiveClientPairNetworks(ctx, sourceId, destinationId)
	if sourceNetworkIdPointer == nil {
		// The local/source identity is no longer valid. This is not evidence
		// against the selected destination, so do not wrap it as Reliability.
		returnErr = model.ErrActiveClientNotFound
		return
	}
	if destinationNetworkIdPointer == nil {
		returnErr = errContractDestinationInactiveAtWrite
		return
	}
	sourceNetworkId, destinationNetworkId := *sourceNetworkIdPointer, *destinationNetworkIdPointer
	// Participant persistence happens after Redis assigns/reuses the stream id.
	// Resolve every intermediary before reserving the payer's balance so a
	// malformed or stale path cannot leave an unreturnable contract behind if
	// its participant row cannot be recorded.
	for _, intermediaryId := range intermediaryIds {
		if _, err := model.FindActiveClientNetwork(ctx, intermediaryId); err != nil {
			returnErr = fmt.Errorf("Contract intermediary is inactive: %s: %w", intermediaryId.String(), err)
			return
		}
	}

	contractTransferByteCount = min(
		max(MinContractTransferByteCount, transferByteCount),
		MaxContractTransferByteCount,
	) * model.ByteCount(len(intermediaryIds)+1)

	// The context of the work after an escrow commit: the request's values
	// without its cancellation, until the request's deadline or
	// PostCommitTimeout from the commit, whichever is later. Under the
	// request's own context, a client that went away during the stream join
	// would make the join raise after the commit and give the request id back,
	// and a retry of the id would create a second contract. A non-positive
	// PostCommitTimeout keeps the request's context.
	committed := func(ctx context.Context) (context.Context, context.CancelFunc) {
		timeout := contractCreateRequestSettingsFromContext(ctx).PostCommitTimeout
		if timeout <= 0 {
			return ctx, func() {}
		}
		deadline := time.Now().Add(timeout)
		if requestDeadline, ok := ctx.Deadline(); ok && deadline.Before(requestDeadline) {
			deadline = requestDeadline
		}
		return context.WithDeadline(context.WithoutCancel(ctx), deadline)
	}

	// Service has no escrow or payout either: §20's leases bill its bytes
	// (§6.10.1 item 1). FriendsAndFamily, a cross-network share's (§8.11), is
	// not here: it takes Public's source-pays escrow below, from the dialer's
	// network, and its companion the same network's as the destination pays a
	// companion (owner decision 11; §20.6's table)
	if provideMode == model.ProvideModeNetwork || provideMode == model.ProvideModeService {
		// the insert writes the stream the contract joins below
		// (model/contract_stream_binding.go)
		if streamVersion != 0 {
			if 0 < len(intermediaryIds) {
				ctx = model.WithAddStreamBinding(ctx, sourceId, destinationId, intermediaryIds)
			} else {
				ctx = model.WithPairStreamBinding(ctx, sourceId, destinationId, forceStream)
			}
		}
		// DESIGN.md 20.6's relayed bytes: two marked sidecar clients of one
		// network, a companion normalized to Network included, reserve from
		// that network's balances and sign the grant; a pair that rides a
		// stream reserves nothing (model.ReserveRelayedContract). A refusal is
		// InsufficientBalance, never a route rejection, and the degradation
		// valve never opens here. A Service contract holds no escrow: §20's
		// leases bill its bytes. Every other Network contract is escrowed from
		// its source's network (owner decisions on main, 2026-11-10).
		relayedPair, _ := ctx.Value(contractRelayedPairKey{}).(bool)
		var err error
		switch {
		case provideMode == model.ProvideModeNetwork && relayedPair && sourceNetworkId == destinationNetworkId &&
			len(intermediaryIds) == 0 && relayedReservationEnabled():
			contractId, contractTransferByteCount, expirationTime, err = reserveRelayedContract(
				ctx,
				sourceNetworkId,
				sourceId,
				destinationId,
				contractTransferByteCount,
				MinContractTransferByteCount,
				usageOriginIsSource,
			)
			if err != nil {
				returnErr = err
				return
			}
		case provideMode == model.ProvideModeService:
			contractId, expirationTime, err = model.CreateContractNoEscrowWithExpiration(
				ctx,
				sourceNetworkId,
				sourceId,
				destinationNetworkId,
				destinationId,
				contractTransferByteCount,
				usageOriginIsSource,
			)
			if err != nil {
				returnErr = err
				return
			}
		default:
			// Escrowed from the source's network like a public contract: for a
			// network contract the network both clients belong to. A
			// same-network companion normalized to a network contract keeps its
			// destination as its usage origin, while its source funds it.
			escrow, err := createSourcePaidContract(
				model.WithContractUsageOrigin(ctx, usageOriginIsSource),
				sourceNetworkId,
				sourceId,
				destinationNetworkId,
				destinationId,
				contractTransferByteCount,
			)
			if err != nil {
				// a repeat may be answered before its client state query
				// (connect_control_balance_refusal.go)
				noteContractBalanceRefusal(ctx, sourceId, destinationId, sourceNetworkId, usageOriginIsSource && len(intermediaryIds) == 0, err)
				returnErr = err
				return
			}
			contractId = escrow.ContractId
			expirationTime = escrow.ExpirationTime
			// Sign only the capacity actually held in escrow, which shrinks to fit
			// the payer's balance. A zero escrow contract holds none and returns
			// the request.
			contractTransferByteCount = escrow.TransferByteCount
		}

		ctx, cancel := committed(ctx)
		defer cancel()
		defer server.EnterContractCreationStage(ctx, server.ContractStageStream)()
		switch streamVersion {
		case 0:
			// force stream is not supported
		default:
			if 0 < len(intermediaryIds) {
				streamId_ := model.AddToStream(ctx, contractId, sourceId, destinationId, intermediaryIds)
				if err := model.SetContractStream(ctx, contractId, streamId_, intermediaryIds); err != nil {
					returnErr = err
					return
				}
				streamId = &streamId_
			} else {
				// When the pair has an active stream, every network contract
				// between the pair joins it. Check the active pair before using
				// force_stream to create a direct stream: a provider reply keeps
				// the receiver-visible force-stream lane but cannot reconstruct
				// the sender's local intermediary list. Creating a direct stream
				// in that case forks the two directions onto different stream ids.
				streamId_, ok := model.AddContractToPairStream(
					ctx,
					contractId,
					sourceId,
					destinationId,
				)
				if ok {
					if err := model.SetContractStream(ctx, contractId, streamId_, nil); err != nil {
						returnErr = err
						return
					}
					streamId = &streamId_
				} else if forceStream {
					streamId_ = model.AddToStream(ctx, contractId, sourceId, destinationId, nil)
					if err := model.SetContractStream(ctx, contractId, streamId_, nil); err != nil {
						returnErr = err
						return
					}
					streamId = &streamId_
				} else {
					// the pair stream the insert bound ended before the join
					model.ClearContractStreamBinding(ctx, contractId)
				}
			}
		}
	} else if companionContract {
		// A companion request that beats its origin contract is an ordering
		// race, not a refusal: at cold start both peers bring sessions up
		// simultaneously and the encryption control carrier asks for its
		// companion contract at session setup, frequently milliseconds before
		// the peer's origin lands. The client cannot tell this apart from a
		// real failure (at the time this wait was introduced, every cause
		// reached it as InsufficientBalance), so
		// answering the race with an error sent the client into its blind
		// 30s CreateContractTimeout retry loop — a full sequence starve per
		// occurrence (~12 per test-suite run), the residual behind the
		// chaos-family first-attempt timeouts and the multiclient
		// dead-on-arrival window clients. Waiting out the race here costs
		// sub-second latency in the worst observed case (origins land within
		// ~111-661ms of the losing request) and nothing when the origin
		// already exists.
		originWatch := model.GetContractOriginNotifications(ctx).Watch(destinationId, sourceId)
		// The wait arms the watch immediately before each authoritative read;
		// the last armed channel fences a missing-origin refusal (see
		// CreateContract). A nil watch arms nothing, so nothing is recorded.
		originFence, _ := ctx.Value(contractOriginFenceKey{}).(*contractOriginFence)
		if originFence != nil {
			// CreateContract records the verdict after this returns, and closes
			// the watch only then (see `contractOriginFence`)
			originFence.watch = originWatch
		} else {
			defer originWatch.Close()
		}
		armOriginRead := func() <-chan struct{} {
			update, fenced := originWatch.Update()
			if originFence != nil {
				originFence.update, originFence.fenced = update, fenced
			}
			return update
		}
		// a read that missed before the pair's subscription was acknowledged
		// re-reads once it is (`registration`)
		missedOriginRead := func() <-chan struct{} {
			registration, _ := originWatch.Missed()
			return registration
		}
		// A closed origin anchors companions until its original deadline, not
		// only for the client library's linger after its close. The reply path
		// therefore outlives a forward contract that settled early.
		originCloseLinger := max(contractManagerSettings.OriginContractLinger, model.CompanionOriginCloseLinger)
		// the insert writes the pair's stream, read before each attempt's
		// transaction, which the companion joins below with its origin
		// (model/contract_stream_binding.go)
		if streamVersion != 0 {
			ctx = model.WithCompanionStreamBinding(ctx, sourceId, destinationId)
		}
		leaveOrigin := server.EnterContractCreationStage(ctx, server.ContractStageCompanionOrigin)
		escrow, err := waitForCompanionOrigin(ctx, originWatch, func() (*model.TransferEscrow, error) {
			escrow, err := createCompanionTransferEscrow(
				ctx,
				sourceNetworkId,
				sourceId,
				destinationNetworkId,
				destinationId,
				contractTransferByteCount,
				originCloseLinger,
			)
			// deduct first: free data only once the payer has nothing left and
			// the valve is open; the companion keeps its origin link
			if errors.Is(err, model.ErrContractBalanceExhausted) && zeroContractCost(ctx) {
				return createZeroEscrowCompanionContract(
					ctx,
					sourceNetworkId,
					sourceId,
					destinationNetworkId,
					destinationId,
					contractTransferByteCount,
					originCloseLinger,
				)
			}
			return escrow, err
		}, companionOriginWaitEvents{arm: armOriginRead, missed: missedOriginRead})
		leaveOrigin()
		if err != nil {
			returnErr = err
			return
		}
		contractId = escrow.ContractId
		expirationTime = escrow.ExpirationTime
		// The prober's companion reservation may be smaller than the remote
		// provider requested. Sign only the capacity actually held in escrow.
		// A zero escrow companion holds none and returns the request.
		contractTransferByteCount = escrow.TransferByteCount

		ctx, cancel := committed(ctx)
		defer cancel()
		defer server.EnterContractCreationStage(ctx, server.ContractStageStream)()
		switch streamVersion {
		case 0:
			// companion stream is not supported
		default:
			// when the origin flow has an active stream, the companion must
			// carry the stream id — the receive sequence on the other side
			// inspects the contract to know the stream is active — and join
			// the stream so it stays open while the reply is in flight
			originContractId := *escrow.CompanionContractId
			streamId_, ok := model.AddCompanionContractToStream(
				ctx,
				contractId,
				originContractId,
				sourceId,
				destinationId,
			)
			if ok {
				if err := model.SetContractStream(ctx, contractId, streamId_, nil); err != nil {
					returnErr = err
					return
				}
				streamId = &streamId_
			} else {
				// the stream the insert bound ended before the join
				model.ClearContractStreamBinding(ctx, contractId)
			}
		}
	} else {
		// the insert writes the stream the contract is added to below
		// (model/contract_stream_binding.go)
		if streamVersion != 0 && (forceStream || 0 < len(intermediaryIds)) {
			ctx = model.WithAddStreamBinding(ctx, sourceId, destinationId, intermediaryIds)
		}
		escrow, err := createSourcePaidContract(
			ctx,
			sourceNetworkId,
			sourceId,
			destinationNetworkId,
			destinationId,
			contractTransferByteCount,
		)
		if err != nil {
			// a repeat may be answered before its client state query
			// (connect_control_balance_refusal.go)
			noteContractBalanceRefusal(ctx, sourceId, destinationId, sourceNetworkId, usageOriginIsSource && len(intermediaryIds) == 0, err)
			returnErr = err
			return
		}
		contractId = escrow.ContractId
		expirationTime = escrow.ExpirationTime
		// The escrow shrinks to fit when the payer's balance is below the
		// request. Sign only the capacity actually held in escrow. A zero
		// escrow contract holds none and returns the request.
		contractTransferByteCount = escrow.TransferByteCount

		ctx, cancel := committed(ctx)
		defer cancel()
		defer server.EnterContractCreationStage(ctx, server.ContractStageStream)()
		switch streamVersion {
		case 0:
			// force stream is not supported
		default:
			if forceStream || 0 < len(intermediaryIds) {
				streamId_ := model.AddToStream(ctx, contractId, sourceId, destinationId, intermediaryIds)
				if err := model.SetContractStream(ctx, contractId, streamId_, intermediaryIds); err != nil {
					returnErr = err
					return
				}
				streamId = &streamId_
			}
		}
	}

	return
}

// Escrow admission for a contract its source pays: public, network and
// friends-and-family. Deduct first: free data only once the payer has nothing
// left and the valve is open.
func createSourcePaidContract(
	ctx context.Context,
	sourceNetworkId server.Id,
	sourceId server.Id,
	destinationNetworkId server.Id,
	destinationId server.Id,
	contractTransferByteCount model.ByteCount,
) (*model.TransferEscrow, error) {
	escrow, err := createTransferEscrow(
		ctx,
		sourceNetworkId,
		sourceId,
		destinationNetworkId,
		destinationId,
		contractTransferByteCount,
	)
	if errors.Is(err, model.ErrContractBalanceExhausted) && zeroContractCost(ctx) {
		return createZeroEscrowContract(
			ctx,
			sourceNetworkId,
			sourceId,
			destinationNetworkId,
			destinationId,
			contractTransferByteCount,
		)
	}
	return escrow, err
}

// Provide registers the client's provide keys, and the capabilities the provide
// declares: post-quantum encryption sessions, kept as the record of what the
// provider announced. Discovery never matches a provider on its declaration: a
// client that requires post-quantum encryption is offered only providers with a
// probe's positive evidence (model/provide_capability_model.go). A provide from
// a release before the field declares none.
func Provide(
	ctx context.Context,
	clientId server.Id,
	provide *protocol.Provide,
) error {
	secretKeys := map[model.ProvideMode][]byte{}
	for _, provideKey := range provide.Keys {
		secretKeys[model.ProvideMode(provideKey.Mode)] = provideKey.ProvideSecretKey
	}
	model.SetProvideWithCapabilities(ctx, clientId, secretKeys, model.ProvideCapabilities{
		PostQuantumEncryption: provide.PostQuantumEncryption,
	})
	return nil
}

// SetEncryptedKey validates the published TLS cert chain and stores it with the
// client's signature over it (by its long-lived identity key). The platform
// attaches both to every contract destined for this client; the sender verifies
// the signature against the destination's public key before trusting the chain.
// An empty chain clears it; a nil signature is allowed (older clients).
func SetEncryptedKey(
	ctx context.Context,
	clientId server.Id,
	encryptedKey *protocol.EncryptedKey,
) error {
	for i, block := range encryptedKey.ProvideTlsCertificate {
		p, _ := pem.Decode(block)
		if p == nil {
			return fmt.Errorf("Invalid PEM in certificate chain at index %d", i)
		}
		if _, err := x509.ParseCertificate(p.Bytes); err != nil {
			return fmt.Errorf("Invalid X.509 certificate in chain at index %d: %w", i, err)
		}
	}
	tlsCertificatePem := concatenatePemBlocks(encryptedKey.ProvideTlsCertificate)
	model.SetClientTlsCertificateWithSignature(
		ctx,
		clientId,
		tlsCertificatePem,
		encryptedKey.ClientKeySignedTlsCertificate,
	)
	return nil
}

// SetClientKey stores the client's published long-lived public identity key
// (Ed25519, 32 bytes), keyed on `client_id` (rotation overwrites). Served by
// the unauthenticated `/key/<client_id>` API and attached to every contract
// destined for this client. An empty/nil key clears it.
//
// Once the Ed25519 key is accepted, the post-quantum key published beside it
// is listed, or the one listed before is removed (client_post_quantum_key.go).
// That part never changes the result. A failure carries its class
// (clientKeyFailureClass).
func SetClientKey(
	ctx context.Context,
	clientId server.Id,
	clientKey *protocol.ClientKey,
) error {
	if clientKey == nil {
		return newClientKeyFailure(clientKeyFailureInvalidMessage, errors.New("client public key message is missing"))
	}
	if len(clientKey.PublicKey) != 0 && len(clientKey.PublicKey) != ed25519.PublicKeySize {
		return newClientKeyFailure(clientKeyFailureInvalidMessage, fmt.Errorf("Invalid client public key length: %d (expected %d)", len(clientKey.PublicKey), ed25519.PublicKeySize))
	}
	// a small-order or non-canonical key signs for no one: anyone can forge
	// under it (connect/protocol/ed25519_public_key.go)
	if len(clientKey.PublicKey) != 0 {
		if err := protocol.CheckEd25519PublicKey(clientKey.PublicKey); err != nil {
			return newClientKeyFailure(clientKeyFailureInvalidMessage, fmt.Errorf("Invalid client public key: %w", err))
		}
	}
	if len(clientKey.HistoryDomainHash) != 0 && len(clientKey.HistoryDomainHash) != 32 {
		return ErrStClientKeyDomain
	}
	if StEnabled() {
		if err := StRegisterClientKeyForDomain(ctx, clientId, clientKey.PublicKey, clientKey.HistoryDomainHash); err != nil {
			return err
		}
		publishClientPostQuantumKey(ctx, clientId, clientKey)
		return nil
	}
	if len(clientKey.HistoryDomainHash) != 0 {
		return ErrStClientKeyDomain
	}
	model.SetClientPublicKey(ctx, clientId, clientKey.PublicKey)
	publishClientPostQuantumKey(ctx, clientId, clientKey)
	return nil
}

// GetClientKeyArgs / GetClientKeyResult / GetClientKey back the unauthenticated
// `GET /key/<client_id>` route. A client that has never published a key returns
// `{"public_key": null}` with HTTP 200, so callers can tell "not yet published"
// from a network error without parsing status codes.
type GetClientKeyArgs struct {
	ClientId server.Id `json:"client_id"`
}

type GetClientKeyResult struct {
	PublicKey []byte `json:"public_key"`
	// The hash of the post-quantum key the client published with this Ed25519
	// key, absent when it published none. Older readers ignore the field.
	PostQuantumKey *GetClientPostQuantumKeyResult `json:"post_quantum_key,omitempty"`
}

func GetClientKey(
	args *GetClientKeyArgs,
	clientSession *session.ClientSession,
) (*GetClientKeyResult, error) {
	pub, err := model.GetClientPublicKey(clientSession.Ctx, args.ClientId)
	if err != nil {
		return nil, err
	}
	return &GetClientKeyResult{
		PublicKey:      pub,
		PostQuantumKey: lookupClientPostQuantumKey(clientSession.Ctx, args.ClientId, pub),
	}, nil
}

// concatenatePemBlocks joins the wire-level PEM chain into one byte slice
// (`pem.Decode` re-extracts each block in order). Returns nil for an empty chain.
func concatenatePemBlocks(chain [][]byte) []byte {
	if len(chain) == 0 {
		return nil
	}
	total := 0
	for _, block := range chain {
		total += len(block)
	}
	out := make([]byte, 0, total)
	for _, block := range chain {
		out = append(out, block...)
	}
	return out
}

// splitPemBlocks is the inverse of concatenatePemBlocks: it splits a concatenated
// PEM blob back into its individual blocks. Returns nil when the blob has none.
func splitPemBlocks(blob []byte) [][]byte {
	if len(blob) == 0 {
		return nil
	}
	var out [][]byte
	rest := blob
	for len(rest) > 0 {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		out = append(out, pem.EncodeToMemory(block))
		rest = next
	}
	return out
}

func CloseContract(
	ctx context.Context,
	clientId server.Id,
	closeContract *protocol.CloseContract,
) error {
	contractId := server.RequireIdFromBytes(closeContract.ContractId)
	const maxByteCount = uint64(1<<63 - 1)
	if maxByteCount < closeContract.AckedByteCount {
		return fmt.Errorf("Invalid acked byte count %d (max %d)", closeContract.AckedByteCount, maxByteCount)
	}
	usedTransferByteCount := model.ByteCount(closeContract.AckedByteCount)
	checkpoint := closeContract.Checkpoint
	if (len(closeContract.OriginalReport) != 0 || len(closeContract.OriginalInventory) != 0) && len(closeContract.ReportId) == 0 {
		return model.ErrContractCloseOriginalIntegrity
	}

	if len(closeContract.ReportId) != 0 {
		reportId, err := server.IdFromBytes(closeContract.ReportId)
		if err != nil || reportId == (server.Id{}) {
			return model.ErrContractCloseReportInvalid
		}
		added, err := model.CloseContractWithReportUsage(ctx, model.ContractCloseReport{
			ReportId: reportId, ContractId: contractId, ClientId: clientId,
			AckedByteCount: usedTransferByteCount, UnackedByteCount: closeContract.UnackedByteCount,
			Checkpoint: checkpoint, OriginalReport: closeContract.OriginalReport, OriginalInventory: closeContract.OriginalInventory,
		})
		// Count the committed increment even if later settlement needs retry.
		transferByteCounter.Add(float64(added))
		return err
	}
	// Legacy checkpoints conservatively retain a lower bound. A successful
	// duplicate (including a final replay) contributes no additional bytes.
	added, err := model.CloseClientContractUsage(ctx, contractId, clientId, usedTransferByteCount, checkpoint)
	transferByteCounter.Add(float64(added))
	return err
}
