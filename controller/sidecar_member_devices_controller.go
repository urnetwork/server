package controller

// What tells a member's devices that a new one waits (DESIGN §5.6; START-2; model/sidecar_member_devices_model.go): the
// core topic names the newest devices bound under the caller's member, and a device's first binding prompts the others
// to read it. In a team whose self_admit is off an Owner's or Admin's device lets in every member's, so it is named
// theirs and prompted too. A new member's first device, which asks to join by the invite its member accepted
// (POST /network/member-invite-join) and has no other to let it in, is named with the invite's id whatever self_admit
// says: to an Owner's or Admin's devices, and to those of whoever made the invite while they may still invite, whose
// device checks the join (§7.5's invited clause). Each post prompts them, one sent again after a lost answer too. All of
// it is best effort: a failure is logged, the core answer, the binding or the join stands without it, and the devices
// learn at their hourly sync.

import (
	"context"
	"slices"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// One device a core answer names.
type SidecarSyncCoreDeviceResult struct {
	SidecarId server.Id `json:"sidecar_id"`
	MemberId  server.Id `json:"member_id"`
	// the invite it asks to join the team by, left out for none
	InviteId *server.Id `json:"invite_id,omitempty"`
}

// The member a client's credential signs in as, and the network's state where api holds its log. known is false for a
// credential that signs in nowhere and for a log that could not be read or holds no base yet.
type sidecarMemberStanding struct {
	memberId server.Id
	// an Owner or Admin of a team
	teamAdmin bool
	// one whose role or rights may invite to it
	inviter bool
	// nil on a network whose log a device of its own holds
	state *sidecar.ConfigState
}

// Reads the caller's standing, nil for none.
func readSidecarMemberStanding(ctx context.Context, byJwt *session.ByJwt) (*sidecarMemberStanding, error) {
	signIn := model.ResolveNetworkSignIn(ctx, byJwt.UserId, byJwt.NetworkId, server.NowUtc())
	if signIn == nil {
		return nil, nil
	}
	standing := &sidecarMemberStanding{memberId: signIn.UserId}
	if signIn.MemberId != nil {
		standing.memberId = *signIn.MemberId
		standing.teamAdmin = signIn.Role == model.NetworkMemberRoleOwner || signIn.Role == model.NetworkMemberRoleAdmin
		standing.inviter = signIn.Access().Permits(model.RolePermissionPeople)
	}
	local, inGrace, err := model.NetworkLogLocal(ctx, byJwt.NetworkId)
	if err != nil {
		return nil, err
	}
	if local && !inGrace {
		return standing, nil
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	state, err := sequencer.CaughtUpState(ctx, byJwt.NetworkId)
	if err != nil || state == nil {
		return nil, err
	}
	standing.state = state
	return standing, nil
}

// The members of whom state admits a lasting device, revoked ones included.
func sidecarMembersWithDevices(state *sidecar.ConfigState) map[server.Id]bool {
	members := map[server.Id]bool{}
	for _, sidecarId := range state.SidecarIds() {
		if admission := state.Sidecar(sidecarId); admission != nil && len(admission.Row.GetTagIds()) == 0 {
			members[server.Id(admission.MemberId)] = true
		}
	}
	return members
}

// The devices a core answer names to the caller's sidecar: those bound under its member, or under any member for an
// Owner's or Admin's device while self_admit is off, but not itself or one api's log admits already. With self_admit
// on, an Owner's or Admin's device is named another member's only when it asks to join by an invite and its member has no
// device in the log, and so is another inviter's device, under either, for the invites its member made. None for a
// tagged caller, nor, where api holds the log, for one the log does not admit.
func sidecarSyncCoreMemberDevices(ctx context.Context, byJwt *session.ByJwt, caller *model.SidecarIdentityView) []*SidecarSyncCoreDeviceResult {
	if caller.Tagged == nil || *caller.Tagged {
		return nil
	}
	settings := model.DefaultSidecarMemberDevicesSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.ListTimeout)
	defer cancel()
	var named []*SidecarSyncCoreDeviceResult
	var err error
	if r := server.HandleError(func() {
		var standing *sidecarMemberStanding
		standing, err = readSidecarMemberStanding(ctx, byJwt)
		if err != nil || standing == nil {
			return
		}
		admitted := func(sidecarId server.Id) bool {
			return standing.state != nil && standing.state.SidecarRow(sidecar.Id(sidecarId)) != nil
		}
		if standing.state != nil && (!admitted(caller.SidecarId) || standing.state.SidecarRow(sidecar.Id(caller.SidecarId)).GetRevokedAt() != 0) {
			return
		}
		everyMember := standing.teamAdmin && standing.state != nil && !standing.state.SelfAdmit()
		invited := standing.inviter && standing.state != nil && !everyMember
		var devices []*model.SidecarMemberDevice
		devices, err = model.GetSidecarMemberDevices(ctx, settings, byJwt.NetworkId, &model.SidecarMemberDevicesOf{
			MemberId:     standing.memberId,
			EveryMember:  everyMember,
			Invited:      invited && standing.teamAdmin,
			InvitedByOwn: invited && !standing.teamAdmin,
		}, server.NowUtc())
		if invited && 0 < len(devices) {
			withDevices := sidecarMembersWithDevices(standing.state)
			devices = slices.DeleteFunc(devices, func(device *model.SidecarMemberDevice) bool {
				return device.MemberId != standing.memberId && withDevices[device.MemberId]
			})
		}
		for _, device := range devices {
			if device.SidecarId == caller.SidecarId || admitted(device.SidecarId) || settings.ListedDeviceCount <= len(named) {
				continue
			}
			named = append(named, &SidecarSyncCoreDeviceResult{SidecarId: device.SidecarId, MemberId: device.MemberId, InviteId: device.InviteId})
		}
	}); r != nil || err != nil {
		glog.Warningf("[sync]%s could not name its member's bound devices: %v %v\n", byJwt.NetworkId, err, r)
		return nil
	}
	return named
}

// POST /network/member-invite-join (model/network_invite_join_model.go), which prompts the devices that may let the new
// one in.
func NetworkMemberInviteJoin(args *model.NetworkMemberInviteJoinArgs, clientSession *session.ClientSession) (*model.NetworkMemberInviteJoinResult, error) {
	result, err := model.NetworkMemberInviteJoin(args, clientSession)
	if err == nil {
		hintSidecarMemberDevices(clientSession.Ctx, clientSession.ByJwt, args.SidecarId, true)
	}
	return result, err
}

// Prompts the devices that may let sidecarId in, once it is bound for the first time or asks to join by an invite
// (invited), to read the core topic: its member's, a team's Owners' and Admins' while self_admit is off or for one that
// asks to join, and then the inviter's too. A browser of theirs is prompted as their phone is, and a device however long
// ago it was set up. A device the listing leaves out, a tagged or ephemeral client's or a browser's, prompts none.
func hintSidecarMemberDevices(ctx context.Context, byJwt *session.ByJwt, sidecarId server.Id, invited bool) {
	settings := model.DefaultSidecarMemberDevicesSettings()
	ctx, cancel := context.WithTimeout(ctx, settings.ListTimeout)
	defer cancel()
	var err error
	if r := server.HandleError(func() {
		var standing *sidecarMemberStanding
		standing, err = readSidecarMemberStanding(ctx, byJwt)
		if err != nil || standing == nil {
			return
		}
		of := &model.SidecarMemberDevicesOf{
			MemberId: standing.memberId,
			Admins:   standing.state != nil && (invited || !standing.state.SelfAdmit()),
		}
		if invited {
			of.InviterOf = &sidecarId
		}
		var listed, told []*model.SidecarMemberDevice
		listed, err = model.GetSidecarMemberDevices(ctx, settings, byJwt.NetworkId, of, server.NowUtc())
		if err != nil || !slices.ContainsFunc(listed, func(device *model.SidecarMemberDevice) bool { return device.SidecarId == sidecarId }) {
			return
		}
		of.Told = true
		told, err = model.GetSidecarMemberDevices(ctx, settings, byJwt.NetworkId, of, server.NowUtc())
		if err != nil {
			return
		}
		clientIds := []server.Id{}
		for _, device := range told {
			if device.SidecarId != sidecarId {
				clientIds = append(clientIds, device.ClientId)
			}
		}
		if 0 < len(clientIds) {
			err = model.SidecarHint(ctx, clientIds, &sidecar.ClientHint{
				Topic:   sidecar.PushTopicCore,
				Version: sidecarSyncCoreClock(),
			})
		}
	}); r != nil || err != nil {
		glog.Warningf("[sync]%s could not prompt a new device's others: %v %v\n", byJwt.NetworkId, err, r)
	}
}
