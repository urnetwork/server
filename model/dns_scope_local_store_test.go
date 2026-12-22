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

// A gate source whose every read of a network ends with that network's error.
type dnsScopeErrorSource struct {
	networkErrs map[sidecar.Id]error
}

// See sidecar.AclGateSource.
func (self *dnsScopeErrorSource) Genesis(ctx context.Context, networkId sidecar.Id) ([]byte, error) {
	return nil, self.networkErrs[networkId]
}

// See sidecar.AclGateSource.
func (self *dnsScopeErrorSource) Entries(ctx context.Context, networkId sidecar.Id, after *bridge.AuthPin) ([][]byte, error) {
	return nil, self.networkErrs[networkId]
}

// See sidecar.AclGateSource.
func (self *dnsScopeErrorSource) Rows(ctx context.Context, networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
	return nil, self.networkErrs[networkId]
}

// A network whose log is in a local store is known to hold no Team scope, so its listen facts are read and its mail
// receiver can register (HOME-9); a network whose load failed, and one not loaded yet, stay unknown.
func TestDnsScopeLabelsOfALocalStoreAreKnownToBeNone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	localId, failedId := server.NewId(), server.NewId()
	source := &dnsScopeErrorSource{networkErrs: map[sidecar.Id]error{
		sidecar.Id(localId):  sidecar.ErrAclGateLocalStore,
		sidecar.Id(failedId): errors.New("the log does not read"),
	}}
	loads := make(chan sidecar.Id, 16)
	settings := sidecar.DefaultAclGateSettings()
	settings.PollInterval = 0
	settings.FailureBackoff = 0
	settings.Log = sidecar.NewNoopLogger()
	settings.OnLoad = func(networkId sidecar.Id, _ *bridge.AuthPin, _ error) {
		select {
		case loads <- networkId:
		default:
		}
	}
	cache := sidecar.NewAclGateCache(ctx, source, sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), settings)
	defer cache.Close()
	scopeLabels := DnsScopeLabelSourceOf(cache)

	for _, networkId := range []server.Id{localId, failedId} {
		if labels, known := scopeLabels(ctx, networkId); known || len(labels) != 0 {
			t.Errorf("before any load the scopes read %v, known %t", labels, known)
		}
	}
	deadline := time.After(time.Minute)
	for loaded := map[sidecar.Id]bool{}; len(loaded) < 2; {
		select {
		case networkId := <-loads:
			loaded[networkId] = true
		case <-deadline:
			t.Fatalf("%d of the two networks were loaded", len(loaded))
		}
	}
	if labels, known := scopeLabels(ctx, localId); !known || len(labels) != 0 {
		t.Errorf("a local store's scopes read %v, known %t; want none, known", labels, known)
	}
	if labels, known := scopeLabels(ctx, failedId); known || len(labels) != 0 {
		t.Errorf("a failed load's scopes read %v, known %t; want none, unknown", labels, known)
	}
}
