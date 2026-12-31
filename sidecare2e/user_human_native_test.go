//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HUMAN-5's laptop with no enclave: the stock ur and its own daemon refuse ur bash --enclave, and ur bash without it starts
// no program and takes no value that only the person types.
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

// On a laptop whose owner has no enclave, the stock ur and its own daemon refuse ur bash --enclave and say what it is for. A
// script here (DESIGN-COMPUTE §61) starts no program of the laptop's, and one that asks for a value is refused whole.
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
	closing := newCaseClose(t, "HUMAN-5", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything of their own: ur bash --enclave refuses the command before it asks for a value"
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space, ingressProfile, _ := userStore5World(ctx, t, binary, closing.join)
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
		// her laptop makes her vault as it stands
		vaultId := awaitWorldMemberVault(ctx, t, network.Owner().Follower(), network.MemberId())
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)

		marker, refusals := filepath.Join(t.TempDir(), "ran"), []string{}
		stock.outageOf(ctx, t, world, network.Owner().Sidecar(), vaultId, func() {
			const noEnclave = "a value that you type goes only to a command in your enclave, with ur bash --enclave; start an enclave in Harness › Enclaves"
			for _, refused := range []struct {
				arguments []string
				says      string
			}{
				{arguments: []string{"--enclave", "echo hi > " + marker}, says: noEnclave},
				{arguments: []string{"--enclave", "echo hi > " + marker + " && login --password-stdin < ⟦ask:password:Registry⟧"}, says: noEnclave},
				{arguments: []string{"echo hi > " + marker + "; read < ⟦ask:text:Demo⟧"}, says: "ur bash: a value that only you type goes to an enclave; use ur bash --enclave"},
				{arguments: []string{`python3 -c 'open("` + marker + `", "w")'`}, says: "ur bash starts no program; ur bash --enclave runs one on a machine of yours"},
			} {
				output, err := native.run(ctx, append([]string{"bash"}, refused.arguments...)...)
				if err == nil || !strings.Contains(err.Error(), refused.says) {
					t.Fatalf("ur bash %q with no enclave, want %q: %v\n%s", refused.arguments, refused.says, err, output)
				}
				refusals = append(refusals, err.Error()+"\n"+output)
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("ur bash ran the command on Dana's laptop: %v", err)
				}
			}
		})
		// what her laptop says, and that neither command ran
		const ranEffect = "command that ran on her laptop"
		closing.Effects().Refused(ranEffect, "echo hi")
		closing.Effects().Read(ranEffect, func(context.Context) ([]string, error) {
			if _, err := os.Stat(marker); os.IsNotExist(err) {
				return nil, nil
			} else if err != nil {
				return nil, err
			}
			return []string{"echo hi"}, nil
		})
		closing.Screens().Showed("laptop", "ur bash", strings.Join(refusals, "\n"))
		closing.Screens().SaysError("laptop", "ur bash", "a value that you type goes only to a command in your enclave", "start an enclave in Harness › Enclaves")
		closing.expect(&caseNetwork{
			network: network.T3Network, client: network.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{network.Owner().Sidecar().Identity().SidecarId: "first device", binding.SidecarId: "laptop"},
			draws:       map[string]int64{sidecar.QuotaMeterEvs: 1}, statements: []string{"sidecar_admit by first device"},
		})
		closing.finish(ctx, t)
		stock.pass()
	})
}
