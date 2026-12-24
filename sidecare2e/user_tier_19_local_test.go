//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TIER-19 on a plan with no hosted storage (INTEGRATION.md section 7.10): the network's own devices keep its repos.
package sidecare2e

import (
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
)

// TIER-19, Pro. Sam's Pro network keeps its repos on his own devices. His NAS holds the network's store. His phone
// makes a repo there and writes to it, his laptop reads the file, the plan sheet says "local islands", and the hosted
// store holds nothing of his. He redeems a code, reads his statement and buys credits there with his own sign-in, one yes
// for each. In a fault run the NAS goes away and comes back between the write and the read.
func TestE2eUserTier19Local(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "TIER-19", nil)
	qualification := readTierQualification(t, "TIER-19", "default", 1)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.KeepsSignIn = true
		settings.Configure = append(settings.Configure, func(worldSettings *WorldSettings) {
			// the plan sheet's routes, which api serves where compute is on
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
			closing.join(worldSettings)
		})
		world := newUserVariantBase(t, settings)
		defer installSite1DeviceGrant(t)()
		stripe := installTier19Money(t)
		ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
		defer cancel()
		// api's environment, as its main sets it, and what its plan sheet prices from: a seller's shapes and a catalog.
		env, err := core.NewProcessEnv("api", world.World.T3().Host())
		if err != nil {
			t.Fatal(err)
		}
		previousEnv := operator.GlobalEnv()
		operator.SetGlobalEnv(env)
		t.Cleanup(func() { operator.SetGlobalEnv(previousEnv) })
		prices := &computeLedgerWorld{World: world.World, env: env}
		prices.publishTierCatalog(ctx)
		prices.priceTierShapes(ctx, map[string]int64{"cpu-1": tier11SellerHour, "cpu-2s": 2 * tier11SellerHour})

		// Sam signs up and takes Pro, and then sets his devices up: every one enrolls on Pro, whose log is his own
		// devices' from the first on (the owner, 2026-12-22).
		world.SignUp(ctx, t)
		networkId, now := world.Network.NetworkId, server.NowUtc()
		reference := "fixture-pro-" + networkId.String()
		if granted, err := controller.ComputeTierGrantPro(ctx, nil, &controller.ComputeTierProPeriod{
			NetworkId: networkId, Tier: sidecar.ComputeTierPro, StartTime: now, PaidEndTime: now.Add(30 * 24 * time.Hour),
			TransactionId: reference, PurchaseToken: reference,
		}); err != nil || !granted {
			t.Fatalf("put Sam's network on Pro: %t, %v", granted, err)
		}
		model.Testing_ExpireNetworkTierCache(ctx, networkId)
		if plan := model.GetNetworkStoragePlan(ctx, networkId); plan.Tier != model.NetworkTierPro || plan.Hosted || plan.OnCredits {
			t.Fatalf("Sam's Pro network stores as %+v", plan)
		}
		world.OpenDevices(ctx, t)

		// 2. Sam's phone makes a repo and writes to it.
		const path, text = "set-list.txt", "Open with the slow one, close with the loud one.\n"
		capture := closing.currentCapture()
		closing.Plant(capture, "file name", path)
		closing.Plant(capture, "file", text)
		evs := world.Phone.app.GetEvs()
		appId, err := sdk.ParseId(userVariantResult(ctx, t, "create Sam's repo", func(callback sdk.SidecarResultCallback) {
			evs.CreateRepo("general", "Rehearsals", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, appId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		repoId, err := sidecar.ParseId(appId.String())
		if err != nil {
			t.Fatal(err)
		}
		phone := world.Phone.app.Core()
		repo := phone.EvsClient().Repo(repoId)
		written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
		if err != nil || written == nil {
			t.Fatalf("write %s on the phone: %+v, %v", path, written, err)
		}
		world.Laptop.AwaitConfig(ctx, t, phone.ConfigFollower().Client().Pin().GetVersion())
		if qualification.chaos {
			world.Nas.Stop()
			world.Nas.Start(ctx, t)
			world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			tierStoreBack(ctx, t, world, "laptop", func(ctx context.Context) error {
				_, err := world.Laptop.run(ctx, "evs", "ls", repoId.String())
				return err
			})
			tierStoreBack(ctx, t, world, "phone", func(ctx context.Context) error {
				_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard)
				return err
			})
			qualification.faults++
		}
		exported := filepath.Join(t.TempDir(), "rehearsals.git")
		if report, err := world.Laptop.run(ctx, "evs", "export", repoId.String(), exported); err != nil {
			t.Fatalf("export the repo on the laptop: %v\n%s\n%s", err, report, world.Laptop.recentLogs())
		}
		if got, err := exec.CommandContext(ctx, "git", "-C", exported, "show", sidecar.EvsGitRefOfName(sidecar.EvsMainRefName)+":"+path).Output(); err != nil || string(got) != text {
			t.Fatalf("the laptop read %q from Sam's NAS: %v", got, err)
		}
		screens := closing.Screens()
		screens.Showed("laptop", "the exported repo", path+"\n"+text)
		screens.Says("laptop", "the exported repo", path, strings.TrimSpace(text))

		// evs holds nothing hosted for him: no byte, no log.
		nightly, err := newWorldNightlyCount(world.World)
		if err != nil {
			t.Fatal(err)
		}
		defer nightly.close()
		if stored, err := nightly.storedByteCount(ctx, networkId); err != nil || stored != 0 {
			t.Fatalf("the hosted store holds %d bytes of Sam's: %v", stored, err)
		}
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("the hosted store keeps Sam's log at %d", tip)
		}

		// The plan sheet, on the laptop and in the app.
		sheet, err := world.Laptop.run(ctx, "compute", "plan")
		if err != nil {
			t.Fatalf("ur compute plan: %v\n%s", err, sheet)
		}
		own := ""
		for line := range strings.SplitSeq(sheet, "\n") {
			if strings.HasPrefix(line, "* ") {
				own = line
			}
		}
		if !strings.HasPrefix(own, "* Pro ") || !strings.HasSuffix(own, "local islands") {
			t.Fatalf("Sam's plan reads %q in\n%s", own, sheet)
		}
		screens.Showed("laptop", "plan", own)
		screens.Says("laptop", "plan", "Pro", "local islands")
		word, err := world.Phone.app.Compute().Tiers()
		if app := tierDecode[sidecar.ComputeTiers](t, "the app's plan sheet", word, err); app.NetworkPlan != "network_pro" {
			t.Fatalf("the app puts Sam's network on %q", app.NetworkPlan)
		}

		// What his money does takes his own sign-in, since api knows none of his devices.
		checkTier19OwnersMoney(ctx, t, world, env, stripe)
		// PAY-2's clause, on a Pro network that keeps its own log
		checkUserPay2OwnersTerms(ctx, t, world)
		// and the app's views there, with the sign-in the app keeps
		checkUserPay2AppViews(t, world)

		// Each device was admitted once, the write is one version, his log holds what his devices signed and no more, his
		// balance paid for no transfer, and URnetwork's stores hold no object, log, repo or key of his.
		closing.expect(&caseNetwork{
			network: world.Network, client: phone.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{
				world.Nas.Binding.SidecarId: "nas", world.Laptop.Binding.SidecarId: "laptop", phone.Identity().SidecarId: "phone",
			},
			files: []*caseRepoFile{{repo: repo, path: path, versions: []*caseFileWrite{{"phone", len(text)}}}},
			statements: []string{
				"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by phone", "repo_grant by phone",
			},
		})
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// Reads the repo on a device until the store that just came back answers, within the time the design gives that: a
// stream from before the store went away ends once its peer was silent for PeerSilenceTimeout (§6.7), and a device
// that took the store for away asks for it again after HolderRetryInterval. No read is cut short here, so one that
// hangs on such a stream fails the case.
func tierStoreBack(ctx context.Context, t testing.TB, world *userVariantWorld, device string, read func(ctx context.Context) error) {
	t.Helper()
	limit := sidecar.DefaultSidecarProtocolSettings().PeerSilenceTimeout + sidecar.DefaultSidecarStorageSettings().HolderRetryInterval
	backCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	if err := s5Wait(backCtx, func() error { return read(backCtx) }); err != nil {
		t.Fatalf("the %s does not reach the store %s after it came back: %v\n%s", device, limit, err, world.Laptop.recentLogs())
	}
	t.Logf("TIER-19 the %s read from the store %s after it came back", device, time.Since(start).Round(time.Millisecond))
}
