package controller

// GET /sidecar/waiting (decision 1232): the devices of the caller's own member that enrolled in its network and wait to
// be let in, so a person whose only other device is a computer without a screen finds the phone to approve. Client
// class, on the strict_exp allowlist: the caller is a sidecar's own client whose device stands in the network's
// verified state, untagged and not ephemeral. It reads alone, and answers nobody else's device, none that is in and
// none that was taken out.
//
// Where the network keeps its log in a storage of its own, the server has no state to ask, and answers with all of the
// member's own devices to one of them, as the core topic does there (sidecar_member_devices_controller.go). The device
// that asks reads the log itself and leaves out those that are in or were taken out.
//
// The answer authorizes nothing. The device that approves reads the waiting device's binding itself, and its person
// compares the safety number both devices show before it signs (OpenDeviceAdmission in sidecar).

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The most devices one answer lists, the newest first.
const sidecarWaitingCount = 100

// A device that waits to be let in.
type SidecarWaitingDevice struct {
	SidecarId server.Id `json:"sidecar_id"`
	// what the device says it is called, left out where it has no name
	DeviceName *string `json:"device_name,omitempty"`
	// when it was set up
	CreateTime time.Time `json:"create_time"`
}

// GET /sidecar/waiting's answer.
type SidecarWaitingResult struct {
	Devices []*SidecarWaitingDevice `json:"devices"`
}

// See the file header.
func SidecarWaiting(clientSession *session.ClientSession) (*SidecarWaitingResult, error) {
	if !server.SidecarMg1Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, sidecarIdentityUnavailableMessage)
	}
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	// one answer for a caller with no device, one that does not stand and one whose member is gone, so nothing is told
	refused := fmt.Errorf("%d The caller is not an admitted device of a member.", http.StatusForbidden)
	if byJwt == nil || byJwt.ClientId == nil {
		return nil, refused
	}
	member := model.ResolveNetworkSignIn(ctx, byJwt.UserId, byJwt.NetworkId, server.NowUtc())
	if member == nil || (member.MemberId == nil) != (byJwt.MemberId == nil) || member.MemberId != nil && *member.MemberId != *byJwt.MemberId {
		return nil, refused
	}
	memberId := member.UserId
	if member.MemberId != nil {
		memberId = *member.MemberId
	}
	caller := model.GetSidecarIdentityByClient(ctx, byJwt.NetworkId, *byJwt.ClientId)
	if caller == nil || caller.NetworkId != byJwt.NetworkId {
		return nil, refused
	}
	unavailable := fmt.Errorf("%d The network's state is not available.", http.StatusServiceUnavailable)
	local, inGrace, err := sidecarWaitingLogLocal(ctx, byJwt.NetworkId)
	if err != nil {
		return nil, unavailable
	}
	stateless := local && !inGrace
	if stateless && (caller.Tagged == nil || *caller.Tagged || strings.EqualFold(caller.Status, model.SidecarIdentityStatusRevoked)) {
		return nil, refused
	}
	devices := model.GetMemberSidecars(ctx, member, *byJwt.ClientId)
	sidecarIds := []sidecar.Id{sidecar.Id(caller.SidecarId)}
	for _, device := range devices {
		sidecarIds = append(sidecarIds, sidecar.Id(device.SidecarId))
	}
	rows := map[sidecar.Id]*bridge.SidecarRow{}
	if !stateless {
		if rows, err = sidecarWakeRows(ctx, byJwt.NetworkId, sidecarIds); err != nil {
			return nil, unavailable
		}
		callerRow := rows[sidecar.Id(caller.SidecarId)]
		if !sidecarWakeMemberDevice(callerRow) || string(callerRow.GetMemberId()) != string(memberId.Bytes()) {
			return nil, refused
		}
	}
	result := &SidecarWaitingResult{Devices: []*SidecarWaitingDevice{}}
	for _, device := range devices {
		// a revoked device keeps its row, so it is not listed again
		if device.SidecarId == caller.SidecarId || rows[sidecar.Id(device.SidecarId)] != nil {
			continue
		}
		if len(result.Devices) == sidecarWaitingCount {
			break
		}
		result.Devices = append(result.Devices, &SidecarWaitingDevice{
			SidecarId:  device.SidecarId,
			DeviceName: device.DeviceName,
			CreateTime: device.CreateTime,
		})
	}
	return result, nil
}
