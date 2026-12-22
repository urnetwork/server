package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A gate source that holds no log: the network's is in a local store.
type testDnsScopeLocalSource struct{}

// See sidecar.AclGateSource.
func (self *testDnsScopeLocalSource) Genesis(ctx context.Context, networkId sidecar.Id) ([]byte, error) {
	return nil, sidecar.ErrAclGateLocalStore
}

// See sidecar.AclGateSource.
func (self *testDnsScopeLocalSource) Entries(ctx context.Context, networkId sidecar.Id, after *bridge.AuthPin) ([][]byte, error) {
	return nil, sidecar.ErrAclGateLocalStore
}

// See sidecar.AclGateSource.
func (self *testDnsScopeLocalSource) Rows(ctx context.Context, networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
	return nil, sidecar.ErrAclGateLocalStore
}

// A Community network's log is in its own store, so api knows that it has no scope. Until the gate has asked, nothing is
// known, and the first question has it ask. With no answer the network's listen facts were never read, and a home that
// holds its own store could register neither its mail receiver nor its store.
func TestDnsScopeLabelsOfALocalStoreAreKnownToBeNone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	loads := make(chan error, 1)
	settings := sidecar.DefaultAclGateSettings()
	settings.OnLoad = func(networkId sidecar.Id, pin *bridge.AuthPin, err error) {
		select {
		case loads <- err:
		default:
		}
	}
	cache := sidecar.NewAclGateCache(ctx, &testDnsScopeLocalSource{}, nil, settings)
	defer cache.CloseAndWait()
	source := DnsScopeLabelSourceOf(cache)
	networkId := server.NewId()
	if labels, known := source(ctx, networkId); known || len(labels) != 0 {
		t.Fatalf("before the gate asked: %v, %t", labels, known)
	}
	select {
	case err := <-loads:
		if err != nil {
			t.Fatalf("the gate's load: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the first question had the gate load nothing")
	}
	if labels, known := source(ctx, networkId); !known || len(labels) != 0 {
		t.Fatalf("a network with its log at home: %v, %t", labels, known)
	}
	if labels, known := DnsScopeLabelSourceOf(nil)(ctx, networkId); known || len(labels) != 0 {
		t.Fatalf("a process with no gate: %v, %t", labels, known)
	}
}
