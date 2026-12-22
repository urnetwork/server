//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HUMAN-5's laptop with no enclave: the stock ur and its own daemon refuse ur bash and run nothing.
package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// On a laptop whose owner has no enclave, the stock ur and its own daemon refuse ur bash by name and run nothing.
func TestE2eUserHuman5NoEnclave(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-5")
	t.Cleanup(func() { stock.report(t) })
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("HUMAN-5's laptop leg requires the native ur in " + nativePublicTlsBinaryEnv)
	}
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range table.Hosts {
		if !strings.HasSuffix(host.Host, ".example") {
			t.Skip("HUMAN-5's laptop leg requires the test and ur built with testdata/store5's host table (e2e run --host-table store5)")
		}
	}
	requireLoopbackOnly(t, "HUMAN-5's native daemon")
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space, ingressProfile, _ := userStore5World(ctx, t, binary)
		defer world.Close()
		defer space.Close()
		native, _ := startUserStore3DiskDaemon(ctx, t, ingressProfile)
		defer native.close()
		network := userStoreNetwork(ctx, t, world, 1)
		ownerName, _, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
		if !ok {
			t.Fatal("Dana's network has no owner")
		}
		bearer := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, ownerName, false, false).Testing_Sign()
		binding := enrollUserStartSelectionNetwork(ctx, t, native, world, network, bearer)
		approveUserStartSelectionDevice(ctx, t, network.Owner(), binding, network.MemberId())
		awaitUserStartSelectionNetworks(ctx, t, native, binding)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)

		marker := filepath.Join(t.TempDir(), "ran")
		stock.outageOf(ctx, t, world, network.Owner().Sidecar(), vaultId, func() {
			for _, command := range []string{
				"echo hi > " + marker,
				"echo hi > " + marker + " && login --password-stdin < ⟦ask:password:Registry⟧",
			} {
				output, err := native.run(ctx, "bash", command)
				if err == nil || !strings.Contains(err.Error(), "ur bash runs only in your enclaves; start one in Harness › Enclaves") {
					t.Fatalf("ur bash with no enclave: %v\n%s", err, output)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("ur bash ran the command on Dana's laptop: %v", err)
				}
			}
		})
		stock.pass()
	})
}
