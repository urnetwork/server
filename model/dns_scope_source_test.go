package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// A gate source that holds no log: a network is local, or its log cannot be read.
type dnsScopeTestGateSource struct {
	localNetworkId sidecar.Id
}

var errDnsScopeTestLog = errors.New("the log cannot be read")

// What every read of networkId's log answers.
func (self *dnsScopeTestGateSource) read(networkId sidecar.Id) error {
	if networkId == self.localNetworkId {
		return sidecar.ErrAclGateLocalStore
	}
	return errDnsScopeTestLog
}

// See sidecar.AclGateSource.
func (self *dnsScopeTestGateSource) Genesis(ctx context.Context, networkId sidecar.Id) ([]byte, error) {
	return nil, self.read(networkId)
}

// See sidecar.AclGateSource.
func (self *dnsScopeTestGateSource) Entries(ctx context.Context, networkId sidecar.Id, after *bridge.AuthPin) ([][]byte, error) {
	return nil, self.read(networkId)
}

// See sidecar.AclGateSource.
func (self *dnsScopeTestGateSource) Rows(ctx context.Context, networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
	return nil, self.read(networkId)
}

// A Community network whose log is on a device of its own has no Team scope, and the process knows it, so what waits
// on the labels, its receiver's listen among them, does not wait for good. Before that answer, and where the log
// cannot be read, the labels stay unknown.
func TestDnsScopeLabelSourceOfALocalStoreIsNoScope(t *testing.T) {
	localNetworkId, unreadNetworkId := server.NewId(), server.NewId()
	loads := make(chan sidecar.Id, 16)
	gateSettings := sidecar.DefaultAclGateSettings()
	gateSettings.PollInterval = 0
	gateSettings.Log = sidecar.NewNoopLogger()
	gateSettings.OnLoad = func(networkId sidecar.Id, _ *bridge.AuthPin, _ error) {
		select {
		case loads <- networkId:
		default:
		}
	}
	source := &dnsScopeTestGateSource{localNetworkId: sidecar.Id(localNetworkId)}
	cache := sidecar.NewAclGateCache(t.Context(), source, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), gateSettings)
	defer cache.CloseAndWait()
	t.Cleanup(SetDnsScopeLabelSource(DnsScopeLabelSourceOf(cache)))

	for _, networkId := range []server.Id{localNetworkId, unreadNetworkId} {
		if labels, known := dnsNetworkScopeLabels(t.Context(), networkId); known {
			t.Fatalf("a network never loaded has the scopes %q", labels)
		}
		// the first ask queued the load
		deadline := time.After(time.Minute)
		for loaded := false; !loaded; {
			select {
			case id := <-loads:
				loaded = id == sidecar.Id(networkId)
			case <-deadline:
				t.Fatal("the cache never read the network")
			}
		}
	}
	if labels, known := dnsNetworkScopeLabels(t.Context(), localNetworkId); !known || len(labels) != 0 {
		t.Errorf("a local store's network has the scopes %q, known %t", labels, known)
	}
	if labels, known := dnsNetworkScopeLabels(t.Context(), unreadNetworkId); known {
		t.Errorf("a network whose log cannot be read has the scopes %q", labels)
	}
}
