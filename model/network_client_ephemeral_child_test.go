//go:build sidecar_pending

package model

import (
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The ephemeral child that a sidecar mints for one run of a Go app (DESIGN-COMPUTE.md 58.6), which needs MG1.

func goAppChildArgs(sourceClientId *server.Id) *AuthNetworkClientArgs {
	return &AuthNetworkClientArgs{SourceClientId: sourceClientId, Description: "Go app", AdminRefused: true, StrictExp: true, DeclaresNoEgress: true, Ephemeral: true}
}

// The child has its own lease and close capability and its parent's owner, and closing it leaves the parent as it was.
func TestEphemeralChildOfASidecar(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newClientOwnerFixture(t)
		self.pushPreview(t)
		sidecar := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		child := self.mint(t, self.sessionOf(t, sidecar), goAppChildArgs(sidecar.ClientId))

		connect.AssertEqual(t, child.StrictExp, true)
		connect.AssertEqual(t, child.AdminRefused, true)
		connect.AssertEqual(t, child.DeclaresNoEgress, true)
		connect.AssertEqual(t, len(child.Close), clientCloseCapabilityTextLength)
		_, leased := testLeaseSeenTime(t, self.ctx, *child.ClientId)
		connect.AssertEqual(t, leased, true)
		_, leased = testLeaseSeenTime(t, self.ctx, *sidecar.ClientId)
		connect.AssertEqual(t, leased, false)
		parentRow, childRow := self.ownerRow(t, *sidecar.ClientId), self.ownerRow(t, *child.ClientId)
		connect.AssertEqual(t, childRow.ownerUserId, parentRow.ownerUserId)
		ephemeral, err := ClientTaggedOrEphemeral(self.ctx, *child.ClientId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, ephemeral, true)

		reaped, err := CloseEphemeralClient(self.ctx, child.Close)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, reaped, true)
		connect.AssertEqual(t, testClientActive(t, self.ctx, *child.ClientId), false)
		connect.AssertEqual(t, testClientActive(t, self.ctx, *sidecar.ClientId), true)
	})
}

// It ends with its parent, as every child does.
func TestEphemeralChildEndsWithItsParent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newClientOwnerFixture(t)
		self.pushPreview(t)
		sidecar := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		child := self.mint(t, self.sessionOf(t, sidecar), goAppChildArgs(sidecar.ClientId))
		result, err := RemoveNetworkClient(&RemoveNetworkClientArgs{ClientId: *sidecar.ClientId}, self.root)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Error == nil, true)
		connect.AssertEqual(t, testClientActive(t, self.ctx, *child.ClientId), false)
	})
}

// Nobody else gets one: not the person's own sign-in, another sidecar, an app device or a forwarding client, and no
// request without all three marks or with another one.
func TestEphemeralChildRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newClientOwnerFixture(t)
		self.pushPreview(t)
		sidecar := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		other := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "other", DeviceSpec: "test", StrictExp: true, DeclaresNoEgress: true})
		appDevice := self.mint(t, self.root, &AuthNetworkClientArgs{Description: "app", DeviceSpec: "test", AdminRefused: true})
		sidecarSession := self.sessionOf(t, sidecar)
		with := func(change func(args *AuthNetworkClientArgs)) *AuthNetworkClientArgs {
			args := goAppChildArgs(sidecar.ClientId)
			change(args)
			return args
		}
		for _, c := range []struct {
			name   string
			caller *session.ClientSession
			args   *AuthNetworkClientArgs
		}{
			{name: "the person's own sign-in", caller: self.root, args: goAppChildArgs(sidecar.ClientId)},
			{name: "another sidecar", caller: self.sessionOf(t, other), args: goAppChildArgs(sidecar.ClientId)},
			{name: "an app device", caller: self.sessionOf(t, appDevice), args: goAppChildArgs(appDevice.ClientId)},
			{name: "without admin_refused", caller: sidecarSession, args: with(func(args *AuthNetworkClientArgs) { args.AdminRefused = false })},
			{name: "without strict_exp", caller: sidecarSession, args: with(func(args *AuthNetworkClientArgs) { args.StrictExp = false })},
			{name: "without the no-egress declaration", caller: sidecarSession, args: with(func(args *AuthNetworkClientArgs) { args.DeclaresNoEgress = false })},
			{name: "a provider", caller: sidecarSession, args: with(func(args *AuthNetworkClientArgs) { args.ProvideIntent = true })},
			{name: "a proxy", caller: sidecarSession, args: with(func(args *AuthNetworkClientArgs) { args.ProxyConfig = &ProxyConfig{} })},
			{name: "a re-auth", caller: sidecarSession, args: with(func(args *AuthNetworkClientArgs) { args.SourceClientId, args.ClientId = nil, sidecar.ClientId })},
		} {
			result, err := AuthNetworkClient(c.args, c.caller)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if result.Error == nil || result.Error.Message != clientEphemeralNewMessage || result.ClientId != nil {
				t.Errorf("%s: %+v", c.name, result)
			}
		}
	})
}

// A forwarding client's token mints no such child either.
func TestEphemeralChildOfAForwardingClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newForwardOnlyFixture(t)
		Testing_ForgetClientForwardOnly()
		forwarding := self.mint(t, self.sidecarSession, self.forwardArgs(testSidecarKey(t)))
		result, err := AuthNetworkClient(goAppChildArgs(forwarding.ClientId), self.sessionOf(t, forwarding))
		connect.AssertEqual(t, err, nil)
		if result.Error == nil || result.Error.Message != clientEphemeralNewMessage || result.ClientId != nil {
			t.Fatalf("%+v", result)
		}
	})
}
