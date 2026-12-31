package proxy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The level an exit was found at survives the stored snapshot, so a restored
// exit from the region or country is not taken for one in the location. An
// exit in the location, and one stored before levels were kept, reads exact,
// and adds nothing to the snapshot.
func TestWindowIdentityKeepsTheLocationMatch(t *testing.T) {
	stored := []byte{}
	store := &windowIdentityStore{
		ctx:     context.Background(),
		proxyId: server.NewId(),
		loadWindowIdentities: func(context.Context, server.Id) []*model.ProxyWindowClientIdentity {
			identities := []*model.ProxyWindowClientIdentity{}
			if err := json.Unmarshal(stored, &identities); err != nil {
				t.Fatal(err)
			}
			return identities
		},
		storeWindowIdentities: func(_ context.Context, _ server.Id, identities []*model.ProxyWindowClientIdentity) {
			identitiesJson, err := json.Marshal(identities)
			if err != nil {
				t.Fatal(err)
			}
			stored = identitiesJson
		},
	}
	for _, match := range []connect.LocationMatch{connect.LocationMatchExact, connect.LocationMatchRegion, connect.LocationMatchCountry} {
		identity := connectWindowIdentity(testWindowIdentity(server.NewId(), "level"))
		identity.LocationMatch = match
		store.StoreWindowClientIdentities([]*connect.WindowClientIdentity{identity})
		if named := strings.Contains(string(stored), "location_match"); named != (match != connect.LocationMatchExact) {
			t.Fatalf("a snapshot of an exit at %q names a level: %t", match, named)
		}
		restored := store.LoadWindowClientIdentities()
		if len(restored) != 1 || restored[0].LocationMatch != match {
			t.Fatalf("an exit at %q was restored as %+v", match, restored)
		}
	}
}
