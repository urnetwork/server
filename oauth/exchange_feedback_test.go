package oauth

import (
	"context"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The feedback audience (grantFeedback; DESIGN-COMPUTE §28.10, §28.11; SUP-M13-08): an admitted member device gets
// every feedback scope it asks, in its member's thread; a revoked sidecar, a client bound to none and a forwarding
// client get no token; a repo scope at feedback is granted nothing; and a Community network's exchange issues none.
func TestExchangeScopesGrantFeedbackByItsTable(t *testing.T) {
	self := newExchangeScopesWorld(t)
	setExchangeScopeClientTaggedOrEphemeral(t, untaggedExchangeClient)
	revokedSidecarId := server.NewId()
	self.admitOwnerDevice(revokedSidecarId, false, 0, 0)
	self.revoke(revokedSidecarId)
	repoId := self.createGeneralRepo()
	snapshot := self.load()
	source := self.source()
	scopes := []string{
		sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember,
	}

	grant, err := source.Grant(self.ctx, self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience, scopes...))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, grant.Scopes, scopes)
	connect.AssertEqual(t, grant.ProjVersion, snapshot.Pin.GetVersion())
	if grant.MemberId == nil || *grant.MemberId != self.ownerMemberId || grant.SidecarId != nil {
		t.Fatalf("the device's grant names member %v, sidecar %v", grant.MemberId, grant.SidecarId)
	}
	// each scope judged alone: a repo scope beside them is not granted
	grant, err = source.Grant(self.ctx, self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience, sidecar.AclFeedbackScopeSend, repoScope(repoId, "r")))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, grant.Scopes, []string{sidecar.AclFeedbackScopeSend})
	_, err = source.Grant(self.ctx, self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience, repoScope(repoId, "r")))
	requireExchangeRefused(t, "a repo scope alone at feedback", err, ErrInvalidScope)

	_, err = source.Grant(self.ctx, self.request(&revokedSidecarId, self.ownerMemberId, exchangeFeedbackAudience, scopes...))
	requireExchangeRefused(t, "a revoked sidecar", err, ErrInvalidGrant)
	unboundSidecarId := server.NewId()
	for name, sidecarId := range map[string]*server.Id{"no sidecar": nil, "a sidecar the state does not hold": &unboundSidecarId} {
		_, err := source.Grant(self.ctx, self.request(sidecarId, self.ownerMemberId, exchangeFeedbackAudience, scopes...))
		requireExchangeRefused(t, name, err, ErrInvalidGrant)
	}

	forwardingClientId := server.NewId()
	setExchangeScopeForwarding(t, map[server.Id]*server.Id{forwardingClientId: &self.ownerSidecarId})
	forwarding := self.request(nil, self.ownerMemberId, exchangeFeedbackAudience, scopes...)
	forwarding.ClientId = forwardingClientId
	_, err = source.Grant(self.ctx, forwarding)
	requireExchangeRefused(t, "a forwarding client", err, ErrInvalidGrant)

	// a Community network issues no feedback token
	_, err = exchangeCommunityGrant(context.Background(), self.request(&self.ownerSidecarId, self.ownerMemberId, exchangeFeedbackAudience))
	requireExchangeRefused(t, "a Community network's feedback token", err, ErrInvalidTarget)
	if !IsServiceTokenAudience(exchangeFeedbackAudience) {
		t.Fatal("feedback is no service audience")
	}
}
