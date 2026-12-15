// FS-139's sockets half at T3 (§8.9, §8.10; D-ACL-26; owner decision 816): on server's host over the real Redis store,
// a network whose signed policy grants nothing. Its Pro twin refuses the listen and the Find at the gate; its Community
// twin, a local store as api's gate source marks it (AclGateDirectSource.LocalStore, the source's own seam), passes
// both on membership alone, the network's devices' AclEngine being what refuses there; and on Community a caller of
// another network is refused as any non-client.

package socketshost

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// A world whose network's policy grants nothing, its gate source marking it a local store when community.
func newT3CommunityTwin(t testing.TB, community bool) *t3World {
	t.Helper()
	return newT3WorldWith(t, nil, func(world *t3World, deps *HostDeps) {
		// the policy the twins share: no grant at all
		world.admission.SaveAclPolicy([]byte(`{"grants": []}`), sidecartest.AclSaveMembers{})
		if !community {
			return
		}
		source, ok := deps.Source.(*sidecar.AclGateDirectSource)
		if !ok {
			t.Fatal("the world's gate source is not the direct source")
		}
		networkId := sidecar.Id(world.networkId)
		source.LocalStore = func(ctx context.Context, id sidecar.Id) (bool, error) {
			return id == networkId, nil
		}
	})
}

// The Pro twin: a policy that grants nothing refuses the listen and the Find at the gate, with no lease to find. One
// twin a test, since a T3 world's Net holds the process's test hooks while it is open.
func TestT3ProGatesRefuseAPolicyThatGrantsNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3CommunityTwin(t, false)
		result := world.register(world.listener, 1, nil, nil, []*sidecar.SocketRegistration{world.registration(world.listener, "app/db")})
		if result.Error != nil || len(result.Statuses) != 1 {
			t.Fatalf("a page answered %+v", result.Error)
		}
		if result.Statuses[0] == sidecar.SocketRegistrationStatusOk {
			t.Fatalf("the listen answered %s", result.Statuses[0])
		}
		if code := world.find(world.dialer, "app/db"); code == "" {
			t.Fatal("the Pro twin's Find passed a policy that grants nothing")
		}
	})
}

// The Community twin: the same policy passes the listen and a member's Find on membership alone, and a caller of
// another network is refused as any non-client.
func TestT3CommunityGatesCheckMembershipAlone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3CommunityTwin(t, true)
		result := world.register(world.listener, 1, nil, nil, []*sidecar.SocketRegistration{world.registration(world.listener, "app/db")})
		if result.Error != nil || len(result.Statuses) != 1 {
			t.Fatalf("a page answered %+v", result.Error)
		}
		if result.Statuses[0] != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("the listen answered %s", result.Statuses[0])
		}
		if code := world.find(world.dialer, "app/db"); code != "" {
			t.Fatalf("the Community twin's member Find answered %s", code)
		}
		// a non-client of the network is refused on Community as before
		otherToken, _ := world.world.sidecarToken(connect.NewId())
		networkId := world.networkId
		nameToken, err := world.keys.TokenPath("app/db")
		if err != nil {
			t.Fatal(err)
		}
		recorder := hostTestServe(world.host, http.MethodPost, "/socket/find", otherToken, &sidecar.SocketFindArgs{NameToken: nameToken, NetworkId: &networkId}, "")
		answer := &sidecar.SocketFindResult{}
		if recorder.Code == http.StatusOK && (json.Unmarshal(recorder.Body.Bytes(), answer) != nil || answer.Error == nil) {
			t.Fatal("another network's caller found a Community network's listener")
		}
	})
}
