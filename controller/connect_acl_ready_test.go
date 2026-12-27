package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The networks with a head row, as a test sets them: an error until it stores some, and again once it stores nil.
type readyTestHeads struct {
	heads atomic.Pointer[map[sidecar.Id]uint64]
}

func (self *readyTestHeads) Heads(context.Context) (map[sidecar.Id]uint64, error) {
	if heads := self.heads.Load(); heads != nil {
		return *heads, nil
	}
	return nil, errors.New("the test's heads are unreadable")
}

func readyTestSwitch(t *testing.T, on string) {
	t.Helper()
	t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: " + on + "}\n"))
}

// A contract of a plain VPN client of networkId with a provider of another network.
func readyTestVerdict(networkId sidecar.Id) sidecar.AclContractVerdict {
	return ActiveAclContractGate().Decide(&sidecar.AclContractRequest{
		Source:      sidecar.AclContractEnd{Known: true, NetworkId: networkId, SubjectClientId: sidecar.NewId()},
		Destination: sidecar.AclContractEnd{Known: true, NetworkId: sidecar.NewId(), SubjectClientId: sidecar.NewId()},
	}, server.NowUtc())
}

// One ask, which waits for nothing.
var readyTestOnce = &AclContractGateReadySettings{PollInterval: time.Millisecond}

func TestConnectIsReadyAtOnceWithTheContractGateOff(t *testing.T) {
	defer SetAclContractGate(nil)()
	readyTestSwitch(t, "false")
	if err := WaitAclContractGateReady(t.Context(), readyTestOnce); err != nil {
		t.Fatal(err)
	}
	// nor does a gate that is installed and never read hold it up
	gate := sidecar.NewAclContractGate(t.Context(), sidecartest.NewFakeAclContractStates(), &readyTestHeads{}, nil, nil)
	defer gate.Close()
	defer SetAclContractGate(gate)()
	if err := WaitAclContractGateReady(t.Context(), readyTestOnce); err != nil {
		t.Fatal(err)
	}
}

func TestConnectIsNotReadyWithNoContractGateInstalled(t *testing.T) {
	defer SetAclContractGate(nil)()
	readyTestSwitch(t, "true")
	if err := WaitAclContractGateReady(t.Context(), readyTestOnce); err != ErrAclContractGateNotInstalled {
		t.Fatalf("a process with no gate installed: %v", err)
	}
	if verdict := readyTestVerdict(sidecar.NewId()); verdict.Allowed() || verdict.Reason != sidecar.AclContractReasonHeadsUnknown {
		t.Fatalf("a contract with no gate installed: %+v", verdict)
	}
}

// Not ready, and refusing, until the first read; then ready for good, on the last heads read.
func TestConnectIsReadyFromTheContractGatesFirstReadOn(t *testing.T) {
	readyTestSwitch(t, "true")
	loads := make(chan error)
	gateSettings := sidecar.DefaultAclContractGateSettings()
	gateSettings.HeadsInterval = time.Millisecond
	gateSettings.Log = sidecar.NewNoopLogger()
	gateSettings.OnHeads = func(_ int, err error) {
		select {
		case loads <- err:
		case <-t.Context().Done():
		}
	}
	// the outcome of a read that began after the heads were set as they are now
	nextLoad := func() error {
		<-loads
		return <-loads
	}
	heads := &readyTestHeads{}
	gate := sidecar.NewAclContractGate(t.Context(), sidecartest.NewFakeAclContractStates(), heads, nil, gateSettings)
	defer gate.Close()
	defer SetAclContractGate(gate)()
	networkId, headedNetworkId := sidecar.NewId(), sidecar.NewId()

	if err := nextLoad(); err == nil {
		t.Fatal("unreadable heads loaded")
	}
	if err := WaitAclContractGateReady(t.Context(), readyTestOnce); err != ErrAclContractGateHeadsUnread {
		t.Fatalf("before the first read: %v", err)
	}
	if verdict := readyTestVerdict(networkId); verdict.Allowed() || verdict.Reason != sidecar.AclContractReasonHeadsUnknown {
		t.Fatalf("a contract before the first read: %+v", verdict)
	}

	heads.heads.Store(&map[sidecar.Id]uint64{headedNetworkId: 1})
	if err := nextLoad(); err != nil {
		t.Fatal(err)
	}
	for _, readable := range []bool{true, false} {
		if !readable {
			heads.heads.Store(nil)
			if err := nextLoad(); err == nil {
				t.Fatal("unreadable heads loaded")
			}
		}
		if err := WaitAclContractGateReady(t.Context(), readyTestOnce); err != nil {
			t.Fatalf("after the first read, readable %t: %v", readable, err)
		}
		if verdict := readyTestVerdict(networkId); verdict.Outcome != sidecar.AclContractSkip || verdict.Reason != sidecar.AclContractReasonNoHead {
			t.Fatalf("a network with no head row, readable %t: %+v", readable, verdict)
		}
		// its state has never loaded, as while api does not answer: this network alone is refused
		if verdict := readyTestVerdict(headedNetworkId); verdict.Allowed() || verdict.Reason != sidecar.AclContractReasonNotLoaded {
			t.Fatalf("a network whose state is not loaded, readable %t: %+v", readable, verdict)
		}
	}
}

// The wait ends with the first read, however it comes: a gate installed later, or its heads read later.
func TestConnectsReadinessWaitsForTheContractGate(t *testing.T) {
	defer SetAclContractGate(nil)()
	readyTestSwitch(t, "true")
	waited := make(chan error, 1)
	go func() {
		waited <- WaitAclContractGateReady(t.Context(), &AclContractGateReadySettings{Timeout: time.Hour, PollInterval: time.Millisecond})
	}()
	heads := &readyTestHeads{}
	gateSettings := sidecar.DefaultAclContractGateSettings()
	gateSettings.HeadsInterval = time.Millisecond
	gateSettings.Log = sidecar.NewNoopLogger()
	gate := sidecar.NewAclContractGate(t.Context(), sidecartest.NewFakeAclContractStates(), heads, nil, gateSettings)
	defer gate.Close()
	defer SetAclContractGate(gate)()
	select {
	case err := <-waited:
		t.Fatalf("ready before the first read: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	heads.heads.Store(&map[sidecar.Id]uint64{})
	if err := <-waited; err != nil {
		t.Fatal(err)
	}

	// a stop ends it with the stop's own error
	heads.heads.Store(nil)
	defer SetAclContractGate(nil)()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WaitAclContractGateReady(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a wait that was stopped: %v", err)
	}
}
