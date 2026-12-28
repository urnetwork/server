//go:build sidecar_pending

package controller

// §8.11's share half of the contract gate through CreateContract on the private stack (ACL-M6-03; §6.10.1 item 4,
// D-ACL-10, owner decision 11): a Public pair whose two halves hold, each in its own network's state, toward a marked
// sidecar is FriendsAndFamily, escrowed from the dialer's network in both directions; an sdk device client never
// gets it, whatever it advertises; a share is never a Network contract; and either half missing leaves today's
// Public path, which a sidecar that provides no Public refuses. A share also needs both networks' plans and the
// sharing one's standing at each contract (decision 1438), and pauses without them. Each network's state is hand-made
// (sidecartest's fakes) and its head row network_acl_head's. Run under -tags sidecar_pending through
// .stack/server-test.sh.

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
	sidecarprotocol "github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// x shares its sidecar's client b with y, whose sidecar's client a dials it.
type aclShareTestPair struct {
	x, y       *aclGateTestNet
	sa, sb     sidecar.Id
	a, b       server.Id
	inbound    *sidecarprotocol.AclRule
	outbound   *sidecarprotocol.AclRule
	xNetworkOf *sidecarprotocol.AclAtom
}

func newAclShareTestPair(t testing.TB, ctx context.Context, states *sidecartest.FakeAclContractStates) *aclShareTestPair {
	t.Helper()
	// a process answers for a sharing network's standing, as api and connect each install it (decision 1438): with no
	// check installed every share is paused
	t.Cleanup(model.Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
		return true, nil
	}))
	self := &aclShareTestPair{
		x: newAclGateTestNet(t, ctx, states, true),
		y: newAclGateTestNet(t, ctx, states, true),
	}
	self.sa = self.y.view.AddDevice(self.y.owner)
	self.sb = self.x.view.AddDevice(self.x.owner)
	self.a = self.y.sidecarClient(self.sa)
	self.b = self.x.sidecarClient(self.sb)
	// a takes its replies on companion contracts
	model.SetProvide(ctx, self.a, map[model.ProvideMode][]byte{
		model.ProvideModeNetwork: bytes.Repeat([]byte{7}, 32),
		model.ProvideModeStream:  bytes.Repeat([]byte{6}, 32),
	})
	// b provides what a sidecar holding an inbound share provides (PROTO-M6-01's HoldProvideMode)
	model.SetProvide(ctx, self.b, map[model.ProvideMode][]byte{
		model.ProvideModeNetwork:          bytes.Repeat([]byte{7}, 32),
		model.ProvideModeFriendsAndFamily: bytes.Repeat([]byte{8}, 32),
	})
	// y's half: a dials network:x
	self.outbound = self.y.dial(self.sa, &sidecarprotocol.AclTarget{NetworkId: self.x.networkId.Bytes()})
	// x's half: network:y dials b
	self.xNetworkOf = &sidecarprotocol.AclAtom{
		Atom:       sidecar.AclDerivedAtom(sidecar.AclDerivedAtomNetwork, self.y.networkId.Bytes()).Bytes(),
		NetworkIds: [][]byte{self.y.networkId.Bytes()},
	}
	self.x.rows.Atoms = append(self.x.rows.Atoms, self.xNetworkOf)
	self.inbound = self.x.rule([][]byte{self.xNetworkOf.Atom}, &sidecarprotocol.AclTarget{SidecarId: self.sb.Bytes()})
	return self
}

// The network a contract's escrow is reserved from.
func testingAclContractPayer(t testing.TB, ctx context.Context, result *protocol.CreateContractResult) server.Id {
	t.Helper()
	storedContract := &protocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, storedContract); err != nil {
		t.Fatal(err)
	}
	var payerNetworkId server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT payer_network_id FROM transfer_contract WHERE contract_id = $1`,
			server.Id(storedContract.ContractId),
		).Scan(&payerNetworkId))
	})
	return payerNetworkId
}

// Both halves held: a's contract to b is FriendsAndFamily, never Network, escrowed from y, and b's companion back to a
// is escrowed from y too.
func TestCreateContractAclShareIsFriendsAndFamily(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		states := sidecartest.NewFakeAclContractStates()
		pair := newAclShareTestPair(t, ctx, states)
		pair.x.install()
		pair.y.install()
		gate := testingAclContractGate(t, ctx, states)

		verdict := testingAclVerdict(t, ctx, gate, pair.a, pair.b, false)
		if !verdict.Shared() || verdict.Decision.Rule.GetRuleId() == nil || verdict.ShareDecision.Rule.GetRuleId() == nil {
			t.Fatalf("a→b: %+v", verdict)
		}
		details := getProvideRelationshipDetailsFor(ctx, pair.a, pair.b, true)
		if !model.AclShareBetween(&details, verdict) || details.Mode != model.ProvideModePublic {
			t.Fatalf("the rule: %+v", details)
		}

		forward := testingAclCreateContract(t, ctx, pair.a, pair.b, false)
		if !testingAclContractCreated(forward) {
			t.Fatalf("a→b: %+v", forward)
		}
		if mode := forward.Contract.ProvideMode; mode != protocol.ProvideMode_FriendsAndFamily {
			t.Fatalf("a→b settled as %s", mode)
		}
		if payer := testingAclContractPayer(t, ctx, forward); payer != pair.y.networkId {
			t.Errorf("a→b escrowed from %s, want the dialer's %s", payer, pair.y.networkId)
		}

		companion := testingAclCreateContract(t, ctx, pair.b, pair.a, true)
		if !testingAclContractCreated(companion) {
			t.Fatalf("b's companion to a: %+v", companion)
		}
		if mode := companion.Contract.ProvideMode; mode == protocol.ProvideMode_Network {
			t.Fatalf("b's companion settled as Network")
		}
		if payer := testingAclContractPayer(t, ctx, companion); payer != pair.y.networkId {
			t.Errorf("b's companion escrowed from %s, want the dialer's %s", payer, pair.y.networkId)
		}
	})
}

// A lapsed plan on either side, a sharing network held or on probation, a standing that does not read and a process
// that installed no check each refuse a's next contract to b, though both networks' states still cover the pair, and
// the contract after the plan or the standing is back goes on with nothing granted again. The invited network's own
// standing pauses nothing, since it shares nothing outbound.
func TestCreateContractAclSharePausesWithEitherPlanAndResumes(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		states := sidecartest.NewFakeAclContractStates()
		pair := newAclShareTestPair(t, ctx, states)
		pair.x.install()
		pair.y.install()
		gate := testingAclContractGate(t, ctx, states)
		const limitKey = "acl_network_shares"
		t.Cleanup(model.Testing_SetEnforceSidecarLimits(true))
		t.Cleanup(model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{limitKey: 1}))

		lapse := func(networkId server.Id) func() func() {
			return func() func() {
				if err := model.SetNetworkSidecarLimit(ctx, networkId, limitKey, 0, "a lapsed plan"); err != nil {
					t.Fatal(err)
				}
				return func() {
					if _, err := model.ClearNetworkSidecarLimit(ctx, networkId, limitKey); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		standing := func(networkId server.Id, outbound bool, err error) func() func() {
			return func() func() {
				return model.Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, askedNetworkId server.Id) (bool, error) {
					if askedNetworkId == networkId {
						return outbound, err
					}
					return true, nil
				})
			}
		}
		carries := func(when string) {
			t.Helper()
			result := testingAclCreateContract(t, ctx, pair.a, pair.b, false)
			if !testingAclContractCreated(result) || result.Contract.ProvideMode != protocol.ProvideMode_FriendsAndFamily {
				t.Errorf("%s: %+v", when, result)
			}
		}
		carries("before any pause")
		for _, c := range []struct {
			name  string
			pause func() (restore func())
		}{
			{"the sharing network's plan lapsed", lapse(pair.x.networkId)},
			{"the invited network's plan lapsed", lapse(pair.y.networkId)},
			{"the sharing network's standing refuses", standing(pair.x.networkId, false, nil)},
			{"the sharing network's standing does not read", standing(pair.x.networkId, true, errors.New("unreadable"))},
			{"no check is installed", func() func() { return model.Testing_SetNetworkBridgeShareOutboundCheck(nil) }},
		} {
			restore := c.pause()
			if result := testingAclCreateContract(t, ctx, pair.a, pair.b, false); !testingAclContractRefused(result) {
				t.Errorf("%s: %+v", c.name, result)
			}
			if verdict := testingAclVerdict(t, ctx, gate, pair.a, pair.b, false); !verdict.Shared() {
				t.Errorf("%s: the grants went with the pause: %+v", c.name, verdict)
			}
			restore()
			carries("after " + c.name + " and came back")
		}
		restore := standing(pair.y.networkId, false, nil)()
		carries("with the invited network's standing refusing")
		restore()
	})
}

// An sdk device client that advertises FriendsAndFamily beside Public gets Public, whatever x's half names.
func TestCreateContractAclShareNeverForADeviceClient(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		states := sidecartest.NewFakeAclContractStates()
		pair := newAclShareTestPair(t, ctx, states)
		device := pair.x.appClient(false)
		model.SetProvide(ctx, device, map[model.ProvideMode][]byte{
			model.ProvideModePublic:           bytes.Repeat([]byte{9}, 32),
			model.ProvideModeFriendsAndFamily: bytes.Repeat([]byte{8}, 32),
		})
		pair.x.rule([][]byte{pair.xNetworkOf.Atom}, &sidecarprotocol.AclTarget{ClientId: device.Bytes()})
		pair.x.install()
		pair.y.install()
		gate := testingAclContractGate(t, ctx, states)

		if verdict := testingAclVerdict(t, ctx, gate, pair.a, device, false); verdict.Shared() {
			t.Fatalf("a→device: %+v", verdict)
		}
		result := testingAclCreateContract(t, ctx, pair.a, device, false)
		if !testingAclContractCreated(result) || result.Contract.ProvideMode != protocol.ProvideMode_Public {
			t.Fatalf("a→device: %+v", result)
		}
	})
}

// Either half missing leaves the pair Public, and b, a sidecar providing no Public, refuses it.
func TestCreateContractAclShareNeedsBothHalves(t *testing.T) {
	for _, missing := range []string{"x's", "y's"} {
		testingAclRun(t, func(t testing.TB, ctx context.Context) {
			states := sidecartest.NewFakeAclContractStates()
			pair := newAclShareTestPair(t, ctx, states)
			switch missing {
			case "x's":
				pair.x.rows.Rules = nil
			case "y's":
				pair.y.rows.Rules = nil
			}
			pair.x.install()
			pair.y.install()
			gate := testingAclContractGate(t, ctx, states)

			if verdict := testingAclVerdict(t, ctx, gate, pair.a, pair.b, false); verdict.Shared() || verdict.Reason != sidecar.AclContractReasonPublic {
				t.Fatalf("without %s half: %+v", missing, verdict)
			}
			if result := testingAclCreateContract(t, ctx, pair.a, pair.b, false); !testingAclContractRefused(result) {
				t.Errorf("without %s half: %+v", missing, result)
			}
		})
	}
}

// With no gate installed nothing is a share: the pair takes today's Public path.
func TestCreateContractAclShareNeedsTheGate(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		states := sidecartest.NewFakeAclContractStates()
		pair := newAclShareTestPair(t, ctx, states)
		pair.x.install()
		pair.y.install()
		if result := testingAclCreateContract(t, ctx, pair.a, pair.b, false); !testingAclContractRefused(result) {
			t.Errorf("with no gate: %+v", result)
		}
	})
}

// A share with a network whose policy is its own devices', of which api holds no head row (owner decisions 816, 1593;
// D-ACL-26): api's share row stands for that network's half, active and in the share's own direction, once an admin's
// device of the network has said so (connect_acl_share_statement_test.go), while the half of a network whose policy api
// holds is still its rows'. A share that ended carries no contract.
func TestCreateContractAclShareWithDevicesPolicyTakesTheShareRow(t *testing.T) {
	for _, c := range []struct {
		name           string
		xHeld, yHeld   bool
		dropHostedHalf bool
		want           bool
	}{
		{name: "the sharing network's devices hold its policy", yHeld: true, want: true},
		{name: "the invited network's devices hold its policy", xHeld: true, want: true},
		{name: "both networks' devices hold their policy", want: true},
		{name: "the invited network's rows grant nothing", yHeld: true, dropHostedHalf: true},
		{name: "the sharing network's rows grant nothing", xHeld: true, dropHostedHalf: true},
	} {
		testingAclRun(t, func(t testing.TB, ctx context.Context) {
			t.Cleanup(model.Testing_SetNetworkBridgeShareOutboundCheck(func(context.Context, server.Id) (bool, error) { return true, nil }))
			states := sidecartest.NewFakeAclContractStates()
			pair := newAclShareTestPair(t, ctx, states)
			for _, side := range []struct {
				net  *aclGateTestNet
				held bool
			}{{net: pair.x, held: c.xHeld}, {net: pair.y, held: c.yHeld}} {
				if side.held {
					if c.dropHostedHalf {
						side.net.rows.Rules = nil
					}
					side.net.install()
					continue
				}
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, side.net.networkId))
				})
			}
			testingAclContractGate(t, ctx, states)

			share := func(sharing server.Id, invited server.Id, status model.NetworkBridgeShareAcceptStatus) server.Id {
				t.Helper()
				shareId := server.NewId()
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(model.CreateNetworkBridgeShareInTx(ctx, tx, shareId, sharing, []byte("sealed targets"), 1))
					server.Raise(model.AcceptNetworkBridgeShareInTx(ctx, tx, shareId, invited, []byte("sealed aliases"), 1, status))
				})
				return shareId
			}
			refused := func(when string) {
				t.Helper()
				if result := testingAclCreateContract(t, ctx, pair.a, pair.b, false); !testingAclContractRefused(result) {
					t.Fatalf("%s, %s: %+v", c.name, when, result)
				}
			}
			refused("with no share")
			share(pair.y.networkId, pair.x.networkId, model.NetworkBridgeShareAcceptStatusActive)
			refused("with a share the other way")
			share(pair.x.networkId, pair.y.networkId, model.NetworkBridgeShareAcceptStatusRefusedNoSpace)
			refused("with a refused share")

			shareId := share(pair.x.networkId, pair.y.networkId, model.NetworkBridgeShareAcceptStatusActive)
			for _, side := range []struct {
				net    *aclGateTestNet
				held   bool
				device sidecar.Id
			}{{net: pair.x, held: c.xHeld, device: pair.sb}, {net: pair.y, held: c.yHeld, device: pair.sa}} {
				if side.held {
					continue
				}
				refused("with an active share that a network's devices have not signed")
				signer, _ := side.net.ownersDevice()
				side.net.says(shareId, side.net == pair.x, signer, side.device, server.NowUtc().Add(time.Hour))
			}
			if !c.want {
				refused("with an active share")
				return
			}
			forward := testingAclCreateContract(t, ctx, pair.a, pair.b, false)
			if !testingAclContractCreated(forward) || forward.Contract.ProvideMode != protocol.ProvideMode_FriendsAndFamily {
				t.Fatalf("%s: a→b: %+v", c.name, forward)
			}
			if payer := testingAclContractPayer(t, ctx, forward); payer != pair.y.networkId {
				t.Errorf("%s: a→b escrowed from %s, want the dialer's %s", c.name, payer, pair.y.networkId)
			}
			if err := model.EndNetworkBridgeShare(ctx, shareId, pair.x.networkId); err != nil {
				t.Fatal(err)
			}
			refused("once the share ended")
		})
	}
}
