package controller

// §7.9's routes for the authorization log (TEAM-M2-13), Client class on the
// strict_exp allowlist (api/route_authz.go): POST /network/config/delta
// appends a statement, POST /network/config/projection a base, and GET
// /network/config/projection?after= reads entries, each verbatim, as JSON
// with base64 bytes (sidecar/api/sidecar.yml), so TestSpecConformance
// covers them and signed bytes never pass through a re-marshal.
//
// The bearer's own client's sidecar must stand admitted at the tip to append,
// save that an unadmitted client of a member may read the log and post a
// recovery-signed statement only (§7.9's Recovery `before admission` row),
// and base 1 comes from the network's first device, which carries its
// genesis: the owner's client, an app's sidecar among them, bound to the
// sidecar the genesis names, and neither it nor its device's client tagged or
// ephemeral: before base 1 a tagged or ephemeral enrollment answers no_genesis
// (TEAM-M1-04), and base 1 refuses such a client whenever it was minted. The
// statements themselves are judged by their signatures and the log's rules
// (model/config_log_model.go), so this is defense in depth, not the authority.
//
// One check is api's alone: a forwarding Delegation's host client is the
// source client of its sidecar's current client, with that client's
// registered key (config_delegation_check.go; D-TEAM-33; owner decision 197),
// since no reader holds a client row.
//
// Once an append is answered, §12.7's edge address records follow the state
// it leaves, the zone's and each of its Team scopes' (model.SyncDnsEdgeRecordsAtTip;
// owner decision 335), best effort, so the answer never fails with the zone's
// write.
//
// A base that turns on an authorization feature some service serving the
// network does not implement is refused before anything is appended, 403
// feature_unsupported with the tip (DESIGN-COMPUTE §16.6's point row;
// CACL-M11-03): api reads only the base's rows' ProjectionSettings.auth_features,
// which carry its head's ServiceSettings, the newest base's, and the services'
// bits (server.SidecarConfig.AuthFeaturesFor), and judges no content. A bit the
// newest base already set turns nothing on, so only the bits a base adds are
// held to the services. api's verifier judges the base again at the tip as every
// reader does, a bit its own release lacks or rows clearing one included.
//
// Community (owner decision 816; D-TEAM-36; D-EVS-80): on a network whose log a local store holds
// (model.NetworkLogLocal) the POSTs answer 409 local_store, the read too outside a downgrade's grace, and base 1 is
// refused for a network whose sidecars enrolled while it was Community. POST /network/config/adopt takes the log
// from the local store: an upgrade's first migration, or a renewal's hand-back inside a grace
// (model/config_log_adopt.go).
//
// Refusals answer {"error", "code", "tip"}: 403 config_refused, 409
// config_tip_moved, config_unadmitted's 403 and feature_unsupported's 403; an
// unavailable store or a process with no first metadata cluster answers 503.

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// POST /network/config/delta's body.
type NetworkConfigDeltaArgs struct {
	// One Signed statement, verbatim.
	Signed []byte `json:"signed"`
}

// The entry's position and chain value, {n, A_n}.
type NetworkConfigPinResult struct {
	N     uint64 `json:"n"`
	Chain []byte `json:"chain"`
}

// POST /network/config/projection's body.
type NetworkConfigProjectionPublishArgs struct {
	// The Signed ProjectionHeader, verbatim.
	SignedHeader []byte `json:"signed_header"`
	// The ProjectionRows bytes, verbatim, at most 4 MiB.
	Rows []byte `json:"rows"`
	// The Signed Genesis, with base 1 only.
	Genesis []byte `json:"genesis,omitempty"`
	// The Signed EvsPush of each config version the base adds, oldest first.
	ConfigPushes [][]byte `json:"config_pushes,omitempty"`
}

// GET /network/config/projection's query.
type NetworkConfigProjectionArgs struct {
	// The newest position the caller holds; 0 reads from the genesis.
	After uint64
}

// GET /network/config/projection's answer.
type NetworkConfigProjectionResult struct {
	// The Signed Genesis, when the read starts at 0.
	Genesis []byte `json:"genesis,omitempty"`
	// The entries after the position asked, each AuthEntry verbatim.
	Entries [][]byte `json:"entries"`
	// The rows of each base among the entries, verbatim.
	Rows [][]byte `json:"rows"`
	// The newest entry read.
	Tip *NetworkConfigPinResult `json:"tip,omitempty"`
	// More entries follow the last one.
	More bool `json:"more"`
}

func configPinResult(pin *bridge.AuthPin) *NetworkConfigPinResult {
	if pin == nil {
		return nil
	}
	return &NetworkConfigPinResult{N: pin.GetVersion(), Chain: pin.GetChain()}
}

// An unadmitted client's refusal.
func configUnadmitted(text string) error {
	return &model.ConfigLogError{Status: http.StatusForbidden, Code: "config_unadmitted", Err: errors.New(text)}
}

// The code of a base turning on a feature a service serving the network lacks.
const configFeatureUnsupported = "feature_unsupported"

// Nil where the base's rows turn on no feature beyond those every service
// serving the network implements; else feature_unsupported, 403 with the tip.
// Rows that do not parse are the verifier's to refuse, as config_refused.
func configBaseFeatureCheck(clientSession *session.ClientSession, sequencer *model.ConfigLogSequencer, rows []byte) error {
	features, err := sidecar.ConfigRowsAuthFeatures(rows)
	if err != nil || features == 0 {
		return nil
	}
	networkId := clientSession.ByJwt.NetworkId
	state, err := sequencer.CaughtUpState(clientSession.Ctx, networkId)
	if err != nil {
		return &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	var on sidecar.AuthFeature
	var tip *bridge.AuthPin
	if state != nil {
		on, tip = state.AuthFeatures(), state.Pin()
	}
	if lacking := (features &^ on) &^ server.CurrentSidecarConfig().AuthFeaturesFor(networkId); lacking != 0 {
		return &model.ConfigLogError{
			Status: http.StatusForbidden,
			Code:   configFeatureUnsupported,
			Tip:    tip,
			Err:    fmt.Errorf("a service serving the network does not implement %s", lacking),
		}
	}
	return nil
}

// The sidecar the bearer's client binds, zero for none.
func configClientSidecar(clientSession *session.ClientSession) server.Id {
	if clientSession.ByJwt.ClientId == nil {
		return server.Id{}
	}
	view := model.GetSidecarIdentityByClient(clientSession.Ctx, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId)
	if view == nil {
		return server.Id{}
	}
	return view.SidecarId
}

// Whether the bearer's client's sidecar stands admitted at the tip.
func configClientAdmitted(sequencer *model.ConfigLogSequencer, clientSession *session.ClientSession) (bool, error) {
	sidecarId := configClientSidecar(clientSession)
	if sidecarId == (server.Id{}) {
		return false, nil
	}
	return sequencer.Admitted(clientSession.Ctx, clientSession.ByJwt.NetworkId, sidecar.Id(sidecarId))
}

// Whether the bearer is the network's owner as base 1's genesis names it
// (§7.9's who): a personal network's admin_user_id, whose member_id is its user
// id, or in a team a live Owner membership, the genesis's member its member_id.
// A team's credential with no member_id names its owner of record, a tagged
// lineage's since QD-1194, which is never the genesis's owner.
func configGenesisOwner(clientSession *session.ClientSession, genesis *bridge.Genesis) bool {
	memberId, ok := configOwnerMember(clientSession)
	return ok && bytes.Equal(genesis.GetOwnerMemberId(), sidecar.Id(memberId).Bytes())
}

// The network's owner as a genesis names them, false where the bearer is none.
func configOwnerMember(clientSession *session.ClientSession) (server.Id, bool) {
	byJwt := clientSession.ByJwt
	if byJwt.MemberId != nil {
		signIn := model.ResolveNetworkSignIn(clientSession.Ctx, byJwt.UserId, byJwt.NetworkId, server.NowUtc())
		if signIn == nil || signIn.MemberId == nil || *signIn.MemberId != *byJwt.MemberId || signIn.Role != model.NetworkMemberRoleOwner {
			return server.Id{}, false
		}
		return *byJwt.MemberId, true
	}
	if model.NetworkIsTeam(clientSession.Ctx, byJwt.NetworkId) {
		return server.Id{}, false
	}
	network := model.GetNetwork(clientSession)
	if network == nil || network.AdminUserId == nil || *network.AdminUserId != byJwt.UserId {
		return server.Id{}, false
	}
	return *network.AdminUserId, true
}

// Whether an unadmitted client may post the statement (§8.9): one a recovery key
// signed, or its own admission, which its pre-approved key's Delegation signed
// (model.ClientFilesOwnAdmission).
func configUnadmittedFiles(clientSession *session.ClientSession, signedBytes []byte) (bool, error) {
	signed := &bridge.Signed{}
	if proto.Unmarshal(signedBytes, signed) != nil || len(signed.GetKeyId()) != sha256.Size {
		return false, nil
	}
	if len(signed.GetSignerId()) == len(sidecar.Id{}) {
		return true, nil
	}
	if clientSession.ByJwt.ClientId == nil {
		return false, nil
	}
	return model.ClientFilesOwnAdmission(clientSession.Ctx, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId, signedBytes)
}

// POST /network/config/delta: verifies the statement at the tip and appends
// it, answering {n, A_n}; a retry of the same bytes answers its entry.
func NetworkConfigDelta(args *NetworkConfigDeltaArgs, clientSession *session.ClientSession) (*NetworkConfigPinResult, error) {
	if args == nil || len(args.Signed) == 0 {
		return nil, fmt.Errorf("%d A statement is required.", http.StatusBadRequest)
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	// a local store holds a Community network's log, and api appends none from NetworkDowngradeTime on (D-TEAM-36)
	if err := model.ConfigLogAppendLocalCheck(clientSession.Ctx, clientSession.ByJwt.NetworkId); err != nil {
		return nil, err
	}
	admitted, err := configClientAdmitted(sequencer, clientSession)
	if err != nil {
		return nil, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if !admitted {
		files, err := configUnadmittedFiles(clientSession, args.Signed)
		if err != nil {
			return nil, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
		}
		if !files {
			return nil, configUnadmitted("an unadmitted client posts a recovery-signed statement or its own pre-approved admission only")
		}
	}
	// what the log's rule cannot judge: a forwarding Delegation's host client, against api's own client rows
	// (config_delegation_check.go; D-TEAM-33)
	if err := configDelegationHostCheck(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.Signed); err != nil {
		return nil, err
	}
	pin, err := sequencer.AppendStatement(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.Signed)
	if err != nil {
		return nil, err
	}
	model.SyncDnsEdgeRecordsAtTip(clientSession.Ctx, sequencer, clientSession.ByJwt.NetworkId)
	return configPinResult(pin), nil
}

// POST /network/config/projection: a config writer's base, base 1 with its
// genesis from the network's first device.
func NetworkConfigProjectionPublish(args *NetworkConfigProjectionPublishArgs, clientSession *session.ClientSession) (result *NetworkConfigPinResult, returnErr error) {
	if args == nil || len(args.SignedHeader) == 0 {
		return nil, fmt.Errorf("%d A signed header is required.", http.StatusBadRequest)
	}
	if args.Genesis != nil {
		// a new device whose first base a removed device's move keeps out
		defer func() {
			refusal := &model.ConfigLogError{}
			if errors.As(returnErr, &refusal) && refusal.Code == model.ConfigLogCodeLocalStore {
				networkLogMoveClear(clientSession.Ctx, clientSession.ByJwt.NetworkId)
			}
		}()
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	if err := model.ConfigLogAppendLocalCheck(clientSession.Ctx, clientSession.ByJwt.NetworkId); err != nil {
		return nil, err
	}
	if args.Genesis != nil {
		// a network whose sidecars enrolled while it was Community takes its Genesis with its first migration
		// (D-EVS-80), by POST /network/config/adopt
		if err := model.ConfigLogBaseOneLocalCheck(clientSession.Ctx, clientSession.ByJwt.NetworkId); err != nil {
			return nil, err
		}
		// base 1: the genesis must name this network and the bearer's own
		// client's sidecar as its first device (§7.9's who); its owner being
		// the network's owner is checked where the genesis's member rows are,
		// with enrollment's owner rows (TEAM-M1-04)
		signedGenesis := &bridge.Signed{}
		if err := proto.Unmarshal(args.Genesis, signedGenesis); err != nil {
			return nil, &model.ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: err}
		}
		message, err := sidecar.ParseConfigStatement(bridge.SignedPurposeAuthority, bridge.SignedType_SIGNED_GENESIS, signedGenesis.GetBody())
		if err != nil {
			return nil, &model.ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: err}
		}
		genesis := message.(*bridge.Genesis)
		sidecarId := configClientSidecar(clientSession)
		if !bytes.Equal(genesis.GetNetworkId(), sidecar.Id(clientSession.ByJwt.NetworkId).Bytes()) ||
			sidecarId == (server.Id{}) || !bytes.Equal(genesis.GetOwnerSidecarId(), sidecar.Id(sidecarId).Bytes()) {
			return nil, configUnadmitted("base 1 comes from the device its genesis names, in its own network")
		}
		// §7.9's who: the network owner's own sidecar, the genesis naming that owner as its member: in a personal
		// network the owner's user, admin_user_id; in a team an Owner's membership, which the client's credential
		// names, never the team's synthetic owner of record (TEAM-M6-02). An app's sidecar, a child of its device's
		// client, is one like any other: a person's phone may be the network's first device (START-1)
		if !configGenesisOwner(clientSession, genesis) {
			return nil, configUnadmitted("base 1 comes from the network owner's device")
		}
		// and an untagged, lasting one: enrollment refuses a tagged or ephemeral
		// client before base 1 (no_genesis), and this refuses one minted after
		// a lost base 1 too
		taggedOrEphemeral, err := model.ClientTaggedOrEphemeral(clientSession.Ctx, *clientSession.ByJwt.ClientId)
		if err != nil {
			return nil, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
		}
		if taggedOrEphemeral {
			return nil, configUnadmitted("base 1 comes from an untagged device that is not ephemeral")
		}
	} else {
		admitted, err := configClientAdmitted(sequencer, clientSession)
		if err != nil {
			return nil, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
		}
		if !admitted {
			return nil, configUnadmitted("an unadmitted client publishes no base")
		}
	}
	// DESIGN-COMPUTE §16.6's point row: a feature some service serving the network lacks
	if err := configBaseFeatureCheck(clientSession, sequencer, args.Rows); err != nil {
		return nil, err
	}
	pin, err := sequencer.AppendBase(clientSession.Ctx, clientSession.ByJwt.NetworkId, &model.ConfigLogBase{
		SignedHeader: args.SignedHeader,
		Rows:         args.Rows,
		Genesis:      args.Genesis,
		ConfigPushes: args.ConfigPushes,
	})
	if err != nil {
		return nil, err
	}
	model.SyncDnsEdgeRecordsAtTip(clientSession.Ctx, sequencer, clientSession.ByJwt.NetworkId)
	return configPinResult(pin), nil
}

// GET /network/config/projection?after=: the entries after the position the
// caller holds, which it verifies against its own pin.
func NetworkConfigProjection(args *NetworkConfigProjectionArgs, clientSession *session.ClientSession) (*NetworkConfigProjectionResult, error) {
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	// a local network's log is api's to serve only through a downgrade's grace
	if err := model.ConfigLogReadLocalCheck(clientSession.Ctx, clientSession.ByJwt.NetworkId); err != nil {
		return nil, err
	}
	read, err := sequencer.Read(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.After)
	if errors.Is(err, model.ErrConfigLogGenesisMissing) {
		return nil, fmt.Errorf("%d The log's genesis is not written yet.", http.StatusServiceUnavailable)
	}
	if err != nil {
		return nil, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	return &NetworkConfigProjectionResult{
		Genesis: read.SignedGenesis,
		Entries: read.Entries,
		Rows:    read.Rows,
		Tip:     configPinResult(read.Tip),
		More:    read.More,
	}, nil
}

// POST /network/config/adopt's body: a local store's log, each message verbatim (§7.9's upgrade and downgrade rows).
type NetworkConfigAdoptArgs struct {
	// A step of a move of the network's log from its device to our servers (network_log_move_controller.go): check,
	// reserve, cancel or state. Empty for an adoption.
	Step string `json:"step,omitempty"`
	// The move, the device's own id for it. With it an adoption takes the log whose tip the move reserved, whatever the
	// network's plan is by then.
	MoveId *server.Id `json:"move_id,omitempty"`
	// For check: the bytes that would move, and the paid seats of a Team about to be bought.
	ByteCount int64 `json:"byte_count,omitempty"`
	SeatCount int64 `json:"seat_count,omitempty"`
	// The Owner device's verified hosted pin for an empty renewal hand-back.
	Pin *NetworkConfigPinResult `json:"pin,omitempty"`
	// The Signed Genesis; required for an upgrade's first migration.
	Genesis []byte `json:"genesis,omitempty"`
	// The entries from the retention point, or for a renewal's hand-back those past api's tip, each AuthEntry.
	Entries [][]byte `json:"entries"`
	// The rows of each base among the entries.
	Rows [][]byte `json:"rows"`
	// The Signed EvsPush of each config version, oldest first, from version 1.
	ConfigPushes [][]byte `json:"config_pushes,omitempty"`
}

// POST /network/config/adopt: api takes the log from a local store during an upgrade or after payment in a grace,
// answering the adopted tip {n, A_n}. The caller is an untagged, lasting client, an app's among them,
// whose sidecar the run admits standing at its tip; an upgrade's Genesis names that sidecar, the network owner's,
// as base 1's does (§7.9's who).
func NetworkConfigAdopt(args *NetworkConfigAdoptArgs, clientSession *session.ClientSession) (*NetworkConfigAdoptResult, error) {
	if args != nil && args.Step != "" {
		return networkLogMoveStep(args, clientSession)
	}
	if args == nil || (len(args.Entries) == 0 && len(args.Genesis) != 0) {
		return nil, fmt.Errorf("%d An adoption carries its entries.", http.StatusBadRequest)
	}
	var verifiedPin *bridge.AuthPin
	if args.Pin != nil {
		if args.Pin.N == 0 || len(args.Pin.Chain) != sha256.Size {
			return nil, fmt.Errorf("%d A hand-back pin carries a position and chain digest.", http.StatusBadRequest)
		}
		verifiedPin = &bridge.AuthPin{Version: args.Pin.N, Chain: args.Pin.Chain}
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if args.MoveId == nil {
		// a network whose plan keeps its own storage keeps its log there; api adopts a compute plan's or a Team's alone,
		// which keeps its own until then
		if model.NetworkPlanLeavesLogAtHomeFresh(ctx, networkId) {
			return nil, model.NewConfigLogLocalStoreError("the log of a network that keeps its own storage stays with its local store")
		}
		if err := model.NetworkLogMoveStands(ctx, networkId); err != nil {
			networkLogMoveClear(ctx, networkId)
			return nil, err
		}
	}
	sidecarId, err := configLogHandoverDevice(clientSession)
	if err != nil {
		return nil, err
	}
	adoption := configLogAdoptionOf(args, verifiedPin)
	var pin *bridge.AuthPin
	if args.MoveId != nil {
		pin, err = sequencer.AdoptMove(ctx, networkId, *args.MoveId, adoption, configLogMoveCaller(clientSession, sidecarId))
	} else {
		pin, err = sequencer.Adopt(ctx, networkId, adoption, &model.ConfigLogAdoptCaller{
			SidecarId: sidecar.Id(sidecarId),
			CheckGenesis: func(genesis *bridge.Genesis) error {
				// the caller's own sidecar, an untagged one of the network's owner (checked above), as base 1's
				if !bytes.Equal(genesis.GetOwnerSidecarId(), sidecar.Id(sidecarId).Bytes()) {
					return configUnadmitted("an upgrade's genesis names the uploading device")
				}
				if !configGenesisOwner(clientSession, genesis) {
					return configUnadmitted("an upgrade's genesis names the network's owner")
				}
				return nil
			},
		})
	}
	if err != nil {
		// the caller reads only that the log is unavailable, and tries again: why stands here
		if status := (&model.ConfigLogError{}); errors.As(err, &status) && status.Status == http.StatusServiceUnavailable {
			glog.Warningf("[config]%s's log was not adopted: %v\n", networkId, status.Unwrap())
		}
		return nil, err
	}
	model.SyncDnsEdgeRecordsAtTip(ctx, sequencer, networkId)
	return &NetworkConfigAdoptResult{N: pin.GetVersion(), Chain: pin.GetChain()}, nil
}

func configLogAdoptionOf(args *NetworkConfigAdoptArgs, pin *bridge.AuthPin) *model.ConfigLogAdoption {
	return &model.ConfigLogAdoption{
		Pin:          pin,
		Genesis:      args.Genesis,
		Entries:      args.Entries,
		Rows:         args.Rows,
		ConfigPushes: args.ConfigPushes,
	}
}

// The device a log may be handed over by: an untagged, lasting client's, an app's among them.
func configLogHandoverDevice(clientSession *session.ClientSession) (server.Id, error) {
	sidecarId := configClientSidecar(clientSession)
	if sidecarId == (server.Id{}) {
		return server.Id{}, configUnadmitted("an adoption comes from a bound device")
	}
	taggedOrEphemeral, err := model.ClientTaggedOrEphemeral(clientSession.Ctx, *clientSession.ByJwt.ClientId)
	if err != nil {
		return server.Id{}, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if taggedOrEphemeral {
		return server.Id{}, configUnadmitted("an adoption comes from an untagged device that is not ephemeral")
	}
	return sidecarId, nil
}

// POST /network/config/release: an Owner's device, whose store takes over the hosted log of a network whose plan keeps
// its store on its own devices, has api stop it at its tip {n, A_n}, which it answers; from then on api appends nothing
// until the log is handed back by POST /network/config/adopt (§7.9's downgrade row). The caller is an untagged, lasting
// client whose sidecar the log admits as an Owner's at that tip. A log an entry landed in as it stopped answers 409
// config_tip_moved with that tip, and stays stopped there for the next call.
func NetworkConfigRelease(args *NetworkConfigPinResult, clientSession *session.ClientSession) (*NetworkConfigPinResult, error) {
	if args == nil || args.N == 0 || len(args.Chain) != sha256.Size {
		return nil, fmt.Errorf("%d A release names the log's position and chain digest.", http.StatusBadRequest)
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	sidecarId := configClientSidecar(clientSession)
	if sidecarId == (server.Id{}) {
		return nil, configUnadmitted("a release comes from a bound device")
	}
	taggedOrEphemeral, err := model.ClientTaggedOrEphemeral(clientSession.Ctx, *clientSession.ByJwt.ClientId)
	if err != nil {
		return nil, &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	if taggedOrEphemeral {
		return nil, configUnadmitted("a release comes from an untagged device that is not ephemeral")
	}
	pin, err := sequencer.Release(clientSession.Ctx, clientSession.ByJwt.NetworkId, &bridge.AuthPin{Version: args.N, Chain: args.Chain}, sidecar.Id(sidecarId))
	if err != nil {
		return nil, err
	}
	return configPinResult(pin), nil
}
