//go:build sidecar_pending

package controller

// POST /sidecar/removal-preview (sidecar_removal_preview_controller.go): who may ask, and that asking ends nothing. What it
// answers for each kind of removal is the model's to test, beside the removal itself.

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

func TestWhoAsksWhatARemovalSignsOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newSidecarRefuseFixture(t)
		member := self.members[model.NetworkMemberRoleMember]
		caller := self.callers[model.NetworkMemberRoleMember]
		phone, phoneId := self.device(t, member, "Own phone")
		args := &SidecarRemovalPreviewArgs{SidecarId: phoneId, Admitted: []server.Id{self.devices[model.NetworkMemberRoleMember]}}
		result, err := SidecarRemovalPreview(args, caller)
		if err != nil || result == nil {
			t.Fatalf("%+v, %v", result, err)
		}
		if !self.clientActive(t, phone) {
			t.Error("asking removed the device")
		}
		if result, err := SidecarRemovalPreview(&SidecarRemovalPreviewArgs{SidecarId: server.NewId()}, caller); err != nil || result.SignsOut || result.SignsOutCompromise {
			t.Errorf("a device nobody knows: %+v, %v", result, err)
		}

		signIn := session.Testing_CreateClientSession(self.ctx, session.NewByJwt(self.teamNetworkId, member.UserId, "preview", false, false))
		for name, one := range map[string]struct {
			args    *SidecarRemovalPreviewArgs
			session *session.ClientSession
			status  string
		}{
			"no body":               {nil, caller, "400 "},
			"no device":             {&SidecarRemovalPreviewArgs{}, caller, "400 "},
			"a caller of no client": {args, signIn, "403 "},
		} {
			if result, err := SidecarRemovalPreview(one.args, one.session); err == nil || result != nil || !strings.HasPrefix(err.Error(), one.status) {
				t.Errorf("%s: %+v, %v", name, result, err)
			}
		}
	})
}
