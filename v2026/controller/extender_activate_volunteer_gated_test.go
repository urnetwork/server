package controller

// The activation route's half of the volunteer share of the gated tier
// (connect/EXTENDER.md R1; owner 2026-12-12, "Half gated, then more"): the
// share in extender.yml and the run an activation names reach the store, end
// to end through the probes of an in-process extender. Which activations the
// store gates is pinned in model/network_extender_volunteer_gated_test.go.

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Installs the fixture's extender.yml, as installTestExtenderConfig does, with
// a directory block.
func installTestExtenderConfigWithDirectory(t testing.TB, api *testExtenderApi, directoryLines ...string) {
	t.Helper()
	// the forward probe's roots, and their restore
	installTestExtenderConfig(t, api)
	rootKeySeed, err := connect.NewExtenderKeySeed()
	if err != nil {
		t.Fatal(err)
	}
	rootPrivateKey, err := connect.ExtenderPrivateKeyFromSeed(rootKeySeed)
	if err != nil {
		t.Fatal(err)
	}
	rootPublicKey := rootPrivateKey.Public().(ed25519.PublicKey)
	lines := []string{
		fmt.Sprintf("root_private_key_hex: %s", connect.ExtenderKeySeedHex(rootKeySeed)),
		"root_public_keys_hex:",
		fmt.Sprintf("  - %s", hex.EncodeToString(rootPublicKey)),
		fmt.Sprintf("network_host: %s", testExtenderNetworkHost),
		"network_hosts:",
		fmt.Sprintf("  - %s", testExtenderNetworkHost),
		fmt.Sprintf("  - %s", testExtenderApiHost),
		fmt.Sprintf("api_url: https://%s", testExtenderApiHost),
		"dns:",
		"  enabled: false",
		"directory:",
	}
	installTestExtenderConfigYaml(t, strings.Join(append(lines, directoryLines...), "\n"))
}

// A run id as every extender since connect a90821a0 (2026-11-02) names its
// run: 16 bytes in lower case hex.
const testVolunteerGatedRunId = "0123456789abcdef0123456789abcdef"

// The record rows an extender has on the publish queue, the mesh's.
func testVolunteerGatedPublishRows(ctx context.Context, extenderId server.Id) int {
	count := 0
	for _, publish := range model.Testing_GetNetworkExtenderPublishes(ctx) {
		if publish.ExtenderId == extenderId && publish.Kind == model.NetworkExtenderPublishKindRecord {
			count += 1
		}
	}
	return count
}

// Activates the fixture's key from loopback under the directory block and run
// given, and returns the tier the store keeps, the records it queued, and
// whether the open sample (the activation bootstrap's) lists the extender.
func testVolunteerGatedActivate(t testing.TB, ctx context.Context, runId string, directoryLines ...string) (int, int, bool) {
	t.Helper()
	fixture := newTestExtenderFixture(t)
	installTestExtenderConfigWithDirectory(t, fixture.api, directoryLines...)
	clientSession := newTestExtenderSession(t, ctx, fixture.clientAddress("127.0.0.1"))
	args := fixture.activateArgs()
	args.RunId = runId
	result, err := ExtenderActivate(args, clientSession)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Activated {
		t.Fatalf("the activation was refused: %s", result.Error)
	}
	if result.ExtenderId == nil {
		t.Fatal("the activation names no extender")
	}
	extenderId := *result.ExtenderId
	// the tier as the store keeps it; Testing_GetNetworkExtender does not read it
	tier := -1
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT directory_tier FROM network_extender WHERE extender_id = $1`, extenderId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&tier))
			}
		})
	})
	sampled := false
	for _, entry := range model.GetRandomActiveNetworkExtenders(ctx, 64, server.Id{}) {
		if entry.Extender.ExtenderId == extenderId {
			sampled = true
		}
	}
	return tier, testVolunteerGatedPublishRows(ctx, extenderId), sampled
}

// With a share that selects every key, a new key from a build that names its
// run is signed into the gated tier, queued for no open channel, and left out
// of the open sample an activation hands out.
func TestExtenderActivateVolunteerShareGatesABuildThatNamesItsRun(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		tier, rows, sampled := testVolunteerGatedActivate(t, context.Background(), testVolunteerGatedRunId, "  volunteer_gated_share: 1")
		if tier != connect.ExtenderDirectoryTierGated || rows != 0 || sampled {
			t.Fatalf("tier %d with %d records queued, sampled %v; want the gated tier, none and not sampled", tier, rows, sampled)
		}
	})
}

// The same share and a build that names no run, an older one that would serve
// its own gated record in its feed sample: the key is signed open.
func TestExtenderActivateVolunteerShareLeavesAnOlderBuildOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		tier, rows, sampled := testVolunteerGatedActivate(t, context.Background(), "", "  volunteer_gated_share: 1")
		if tier != connect.ExtenderDirectoryTierOpen || rows != 1 || !sampled {
			t.Fatalf("tier %d with %d records queued, sampled %v; want the open tier, one and sampled", tier, rows, sampled)
		}
	})
}

// No share, the default, gates nothing: the directory as it was.
func TestExtenderActivateWithoutAVolunteerShareIsOpen(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		tier, rows, sampled := testVolunteerGatedActivate(t, context.Background(), testVolunteerGatedRunId)
		if tier != connect.ExtenderDirectoryTierOpen || rows != 1 || !sampled {
			t.Fatalf("tier %d with %d records queued, sampled %v; want the open tier, one and sampled", tier, rows, sampled)
		}
	})
}
