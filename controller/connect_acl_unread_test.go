//go:build sidecar_pending

package controller

// A network that keeps no policy passes the contract gate however early or wrongly its switch opens
// (connect_acl_unread.go; owner decision 1593). The networks here are of the released kind: plain VPN clients, with no
// sidecar, no owner row, no subject and no head row.

import (
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

type unreadTestHeads struct{}

func (unreadTestHeads) Heads(context.Context) (map[sidecar.Id]uint64, error) {
	return nil, errors.New("the heads don't read")
}

// Forgets which networks were read to have no head row, which other tests' networks fill.
func unreadTestForget() {
	aclHeadless.stateLock.Lock()
	defer aclHeadless.stateLock.Unlock()
	clear(aclHeadless.readTimes)
}

// With the switch on, a customer's connection is made while no gate is installed, and while the gate's heads don't read;
// a network with a policy waits. So it is with peer lists.
func TestAContractGateOpenedTooEarlyRefusesNoCustomer(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		states := sidecartest.NewFakeAclContractStates()
		customer, provider := newAclGateTestNet(t, ctx, states, false), newAclGateTestNet(t, ctx, states, false)
		headed := newAclGateTestNet(t, ctx, states, true)
		a, a2 := customer.client(nil), customer.client(nil)
		b := provider.client(nil)
		model.SetProvide(ctx, b, map[model.ProvideMode][]byte{model.ProvideModePublic: make([]byte, 32)})
		h, h2 := headed.appClient(true), headed.appClient(true)
		t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: true}\n"))

		unread := sidecar.NewAclContractGate(ctx, states, unreadTestHeads{}, nil, nil)
		t.Cleanup(unread.Close)
		for name, gate := range map[string]*sidecar.AclContractGate{"no gate installed": nil, "a gate whose heads don't read": unread} {
			unreadTestForget()
			restore := SetAclContractGate(gate)
			for pair, result := range map[string]*protocol.CreateContractResult{
				"to a provider":          testingAclCreateContract(t, ctx, a, b, false),
				"between one's devices":  testingAclCreateContract(t, ctx, a, a2, false),
				"to a provider, again":   testingAclCreateContract(t, ctx, a, b, false),
				"between them, reversed": testingAclCreateContract(t, ctx, a2, a, false),
			} {
				if !testingAclContractCreated(result) {
					t.Errorf("%s, a customer's connection %s: %+v", name, pair, result)
				}
			}
			for _, destination := range []server.Id{b, h2} {
				if result := testingAclCreateContract(t, ctx, h, destination, false); !testingAclContractRefused(result) {
					t.Errorf("%s: a network with a policy nobody could read: %+v", name, result)
				}
			}
			if view := NetworkPeerAclView(ctx, customer.networkId); view.Listing != sidecar.AclPeerListingUnfiltered {
				t.Errorf("%s: a customer's peer list: %+v", name, view)
			}
			if view := NetworkPeerAclView(ctx, headed.networkId); view.Listing != sidecar.AclPeerListingUnavailable {
				t.Errorf("%s: the peer list of a network with a policy: %+v", name, view)
			}
			restore()
		}
	})
}

// The relationship's query reads no facts of either end where the groups that hold them are not all linked, or of a
// client it does not find: a network without a policy takes today's path then too, and one with a policy is refused.
func TestAContractGateWithoutFactsRefusesNoCustomer(t *testing.T) {
	testingAclRun(t, func(t testing.TB, ctx context.Context) {
		states := sidecartest.NewFakeAclContractStates()
		customer, headed := newAclGateTestNet(t, ctx, states, false), newAclGateTestNet(t, ctx, states, true)
		headed.install()
		gate := testingAclContractGate(t, ctx, states)
		config := server.CurrentSidecarConfig()
		unreadTestForget()
		step := func(networkId *server.Id) sidecar.AclContractVerdict {
			source, destination := server.NewId(), server.NewId()
			verdict, refusal, err := contractAclGate(ctx, gate, config, nil, source, destination, &protocol.CreateContract{DestinationId: destination.Bytes()},
				&model.ProvideRelationshipDetails{Mode: model.ProvideModePublic, SourceNetworkId: networkId}, connect.DefaultContractManagerSettings())
			if err != nil {
				t.Fatal(err)
			}
			if verdict.Allowed() != (refusal == nil) {
				t.Errorf("the verdict %+v and its refusal differ", verdict)
			}
			returnConnectControlFrames(refusal)
			return verdict
		}
		if verdict := step(&customer.networkId); verdict.Outcome != sidecar.AclContractSkip || verdict.Class != sidecar.AclContractClassData {
			t.Errorf("a customer: %+v", verdict)
		}
		if verdict := step(&headed.networkId); verdict.Allowed() {
			t.Errorf("a network with a policy: %+v", verdict)
		}
		if verdict := step(nil); verdict.Allowed() {
			t.Errorf("a client the server does not have: %+v", verdict)
		}
	})
}
