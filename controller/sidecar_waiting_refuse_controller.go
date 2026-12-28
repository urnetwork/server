package controller

// POST /sidecar/waiting-refuse {sidecar_id} (D-UI-69, TM3; owner decision 1452): a person refuses a device that waits
// to be let in and that they don't know. The device leaves the network's list at once. Nothing is signed and nobody is
// banned: the same person can sign in on it again and ask once more.
//
// Client class, on the strict_exp allowlist, as GET /sidecar/waiting. The caller is a sidecar's own client whose device
// stands in the network's verified state, a member's, neither parked, ephemeral nor one that only reads. Whom its person
// may refuse is the model's rule (sidecar_waiting_refuse_model.go).
//
// The app checks first that the network never let the device in, and the server asks the log itself: a device the log
// names, or one whose removal would cut such a device off, is refused here and stays. It is taken out by a signed
// removal alone. Where the network keeps its log in a store of its own, the server has none to ask: the caller's check
// stands alone, as it does for a signed removal there, and only for those who may sign one. Whoever invited the
// device's person may not refuse it there.

import (
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The codes of a refusal in the 200's error object, beside its message.
const (
	// The network's log names the device, or one that would go with it: it was let in, or removed, already.
	SidecarWaitingRefuseCodeSettled = "settled"
	// The device waits no more: it was refused, or removed, or it is none of the network's.
	SidecarWaitingRefuseCodeGone = "gone"
	// Somebody else has to refuse it.
	SidecarWaitingRefuseCodeForbidden = "forbidden"
)

// Whether the network's log is in a store of its own, which a test replaces.
var sidecarWaitingLogLocal = model.NetworkLogLocal

type SidecarWaitingRefuseArgs struct {
	SidecarId server.Id `json:"sidecar_id"`
}

type SidecarWaitingRefuseError struct {
	Message string `json:"message"`
	// a SidecarWaitingRefuseCode*
	Code string `json:"code"`
}

type SidecarWaitingRefuseResult struct {
	Error *SidecarWaitingRefuseError `json:"error,omitempty"`
}

// See the file header.
func SidecarWaitingRefuse(args *SidecarWaitingRefuseArgs, clientSession *session.ClientSession) (*SidecarWaitingRefuseResult, error) {
	if !server.SidecarMg1Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, sidecarIdentityUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	// one answer for a caller with no device, one that does not stand and one whose member is gone, so nothing is told
	refusedCaller := fmt.Errorf("%d The caller is not an admitted device of a member.", http.StatusForbidden)
	if byJwt == nil || byJwt.ClientId == nil {
		return nil, refusedCaller
	}
	if args == nil || args.SidecarId == (server.Id{}) {
		return nil, fmt.Errorf("%d A sidecar_id is required.", http.StatusBadRequest)
	}
	caller := model.GetSidecarIdentityByClient(ctx, byJwt.NetworkId, *byJwt.ClientId)
	if caller == nil || caller.NetworkId != byJwt.NetworkId {
		return nil, refusedCaller
	}
	if caller.SidecarId == args.SidecarId {
		return nil, fmt.Errorf("%d A device does not refuse itself.", http.StatusBadRequest)
	}
	unavailable := func(err error) error {
		glog.Infof("[sidecar]network %s: the log did not answer for a waiting device: %s\n", byJwt.NetworkId, err)
		return fmt.Errorf("%d The network's state is not available.", http.StatusServiceUnavailable)
	}
	local, _, err := sidecarWaitingLogLocal(ctx, byJwt.NetworkId)
	if err != nil {
		return nil, unavailable(err)
	}
	refuse := func(code string, message string) (*SidecarWaitingRefuseResult, error) {
		return &SidecarWaitingRefuseResult{Error: &SidecarWaitingRefuseError{Code: code, Message: message}}, nil
	}
	if !local {
		sidecarIds := []sidecar.Id{sidecar.Id(caller.SidecarId)}
		for _, sidecarId := range model.GetSidecarsRefusedWith(ctx, byJwt.NetworkId, args.SidecarId) {
			sidecarIds = append(sidecarIds, sidecar.Id(sidecarId))
		}
		rows, err := sidecarWakeRows(ctx, byJwt.NetworkId, sidecarIds)
		if err != nil {
			return nil, unavailable(err)
		}
		if !sidecarWaitingRefuser(rows[sidecarIds[0]], byJwt) {
			return nil, refusedCaller
		}
		for _, sidecarId := range sidecarIds[1:] {
			if rows[sidecarId] != nil {
				return refuse(SidecarWaitingRefuseCodeSettled, "The network let the device in, or removed it, already.")
			}
		}
	}
	switch model.RefuseWaitingSidecar(ctx, byJwt.NetworkId, *byJwt.ClientId, args.SidecarId, !local) {
	case model.SidecarWaitingRefused:
		return &SidecarWaitingRefuseResult{}, nil
	case model.SidecarWaitingRefusalNotWaiting:
		return refuse(SidecarWaitingRefuseCodeGone, "The device does not wait any more.")
	case model.SidecarWaitingRefusalForbidden:
		return refuse(SidecarWaitingRefuseCodeForbidden, "An Owner, Admin or IT admin has to refuse this device.")
	}
	return nil, refusedCaller
}

// Whether a row stands as a device of the credential's member whose person may answer for others: not one that only
// reads. In a personal network the owner's user id is the member id.
func sidecarWaitingRefuser(row *bridge.SidecarRow, byJwt *session.ByJwt) bool {
	memberId := byJwt.UserId
	if byJwt.MemberId != nil {
		memberId = *byJwt.MemberId
	}
	return sidecarWakeMemberDevice(row) && string(row.GetMemberId()) == string(memberId.Bytes()) &&
		row.GetCapabilities()&uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY) == 0
}
