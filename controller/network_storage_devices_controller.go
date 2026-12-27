package controller

// GET /network/storage/move?devices=all: the moves, and when each device of the account holder was last heard. The page
// that moves the storage from one device to another shows them, so that nobody chooses one that is off. Only a device of
// the account holder is told: another member's reads no device's name here.

import (
	"strings"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// NetworkStorageMoveGet with every device of the network, for the account holder's own devices; else as it is.
func NetworkStorageMoveGetDevices(clientSession *session.ClientSession) (*NetworkStorageMoveResult, error) {
	result, err := NetworkStorageMoveGet(clientSession)
	if err != nil {
		return nil, err
	}
	ctx, networkId := clientSession.Ctx, clientSession.ByJwt.NetworkId
	if clientSession.ByJwt.ClientId == nil {
		return result, nil
	}
	if adminUserId, _, ok := model.GetNetworkAdminUserIdAndUserAuth(ctx, networkId); !ok || adminUserId != clientSession.ByJwt.UserId {
		return result, nil
	}
	devices, err := model.GetNetworkLogDevices(ctx, networkId)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	sidecarIds := make([]server.Id, 0, len(devices))
	for _, device := range devices {
		sidecarIds = append(sidecarIds, device.SidecarId)
	}
	heard, err := model.GetNetworkLogDevicesHeard(ctx, networkId, sidecarIds)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	result.Now, result.Devices = server.NowUtc().UnixMilli(), []*NetworkStorageMoveHeardDevice{}
	for _, sidecarId := range sidecarIds {
		if device := heard[sidecarId]; device != nil {
			result.Devices = append(result.Devices, &NetworkStorageMoveHeardDevice{
				SidecarId:  sidecarId,
				ClientId:   device.ClientId,
				DeviceName: device.DeviceName,
				Phone:      networkStorageMovePhone(device.DeviceSpec),
				Browser:    networkStorageMoveBrowser(device.DeviceSpec),
				HeardAt:    device.HeardTime.UnixMilli(),
			})
		}
	}
	return result, nil
}

// Whether deviceSpec is a browser's, by the name that each one's user agent begins with.
func networkStorageMoveBrowser(deviceSpec string) bool {
	return strings.Contains(strings.ToLower(deviceSpec), "mozilla/")
}
