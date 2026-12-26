//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// TestE2eUserPay2MockCampaignSdkCli exercises a single-use private promotion
// through the desktop SDK and stock CLI on an independently admitted Team device.
func TestE2eUserPay2MockCampaignSdkCli(t *testing.T) {
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's stock ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&(net.FlagLoopback|net.FlagUp) != net.FlagLoopback|net.FlagUp {
		t.Fatal("the native payment fixture requires a namespace with only loopback up")
	}
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range hosts.Hosts {
		if !strings.HasSuffix(host.Host, ".example") {
			t.Fatal("build the test and stock ur with the same synthetic .example host table")
		}
	}
	clientSettings := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	// ur takes the broker's address from the table by itself too
	clientSettings.Infer.ComputeServiceUrl = hosts.ComputeUrl()
	api, err := url.Parse(clientSettings.ApiUrl)
	// the table may name an unprivileged port, which the world's origins then carry
	if err != nil || !strings.HasPrefix(api.Host, "api.") || !strings.HasSuffix(api.Hostname(), ".example") {
		t.Fatal("the native payment fixture requires a synthetic API origin")
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, strings.TrimPrefix(api.Host, "api."))
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		world.installLedgerKeys()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "pay2-campaign-sdk-cli"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("enroll the campaign team: %v", err)
		}
		owner := team.Owner.Devices()[0]
		profile := newUserStartSelectionProfile(t, binary, world.World, clientSettings, t.TempDir())
		native := startUserStartSelectionDaemon(ctx, t, profile)
		defer native.close()
		if err := native.waitReady(ctx); err != nil {
			t.Fatalf("start the stock payment daemon: %v", err)
		}
		runUserStartSelectionTerminal(ctx, t, native, profile.dir, "unlock", "pass: ", "pay2-fixture-passphrase")
		binding := enrollUserStartSelectionNetwork(ctx, t, native, world.World, team.WorldNetwork, team.Owner.Root)
		approveUserStartSelectionDevice(ctx, t, owner, binding, team.Owner.MemberId)
		awaitUserStartSelectionNetworks(ctx, t, native, binding)
		if err := owner.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatalf("read the signed native admission: %v", err)
		}
		world.awaitApiProjection(ctx, owner)

		t.Setenv("XDG_RUNTIME_DIR", native.dir)
		desktopSettings := sdk.DefaultSidecarSettings()
		desktopSettings.Instance = "s5"
		app, err := sdk.NewSidecarRemote(nil, desktopSettings)
		if err != nil {
			t.Fatalf("open the desktop SDK on the stock daemon: %v", err)
		}
		defer closeUserStartSelectionRemote(t, app)
		if err := s5Wait(ctx, func() error {
			if id := app.GetSidecarId(); id == nil || id.String() != binding.SidecarId.String() {
				return fmt.Errorf("the SDK has not read the enrolled daemon identity")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		compute := app.Compute()
		balanceJSON, err := compute.Balance()
		var balance sidecar.ComputeBalance
		if err != nil || json.Unmarshal([]byte(balanceJSON), &balance) != nil || !balance.MayBuy || balance.Version != 0 {
			t.Fatalf("the admitted Owner's SDK balance should allow buying from a fresh wallet: %+v, %v", balance, err)
		}
		witness := world.client(owner)
		world.checkPromoCredit(ctx, witness, nil, 0)
		const amount = 3 * computeLedgerCredit
		code := world.promo(ctx, amount)
		redemptionJSON, err := compute.Redeem(code.Code)
		if err != nil {
			t.Fatalf("redeem the private campaign from the Owner's desktop SDK: %v", err)
		}
		var answer struct {
			sidecar.ComputeRedemption
			sidecar.DaemonComputeRefusalReply
		}
		if err := json.Unmarshal([]byte(redemptionJSON), &answer); err != nil {
			t.Fatal("the SDK returned invalid promotion JSON")
		}
		if answer.Refusal != nil {
			t.Fatalf("the SDK refused the Owner's campaign: %s", answer.Refusal.Code)
		}
		redemption := &answer.ComputeRedemption
		if !redemption.ExpireTime.Equal(world.clock.Now().Add(30 * 24 * time.Hour)) {
			t.Fatalf("the campaign lot expires at %s, want 30 days", redemption.ExpireTime)
		}
		world.checkPromoCredit(ctx, witness, redemption, amount)

		// This code is generated on the isolated ledger for this test alone.
		callCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		cmd := native.command(callCtx, "compute", "redeem", code.Code)
		prompt := "Redeem the promotion code …" + code.Code[len(code.Code)-4:]
		output, err := answerUserCliPrompt(t, cmd, prompt, "for this network? [y/N] ", "yes", nil)
		if err != nil {
			t.Fatalf("replay the private campaign from the Owner's terminal: %v", err)
		}
		wantLot := fmt.Sprintf("redeemed   %s of promotional credit, lot %s", sidecar.ComputeMoneyText(amount), redemption.LotId)
		wantExpiry := "lapses     " + redemption.ExpireTime.UTC().Format(time.RFC3339)
		if printed := string(output); !strings.Contains(printed, wantLot) || !strings.Contains(printed, wantExpiry) || strings.Contains(printed, code.Code) {
			t.Fatal("CLI stdout must show the original lot, credit and expiry without printing the promotion code")
		}
		world.checkPromoCredit(ctx, witness, redemption, amount)
		statement, err := witness.Statement(ctx, world.clock.Now().UTC().Format("2006-01"))
		if err != nil || statement == nil || len(statement.Lots) != 1 || statement.Lots[0] == nil {
			t.Fatalf("the independent statement must retain the original promotion after CLI replay: %v", err)
		}
		lot := statement.Lots[0]
		if lot.LotId != redemption.LotId || lot.Kind != sidecar.ComputeLotKindPromotion || lot.ExpireTime == nil || !lot.ExpireTime.Equal(redemption.ExpireTime) {
			t.Fatalf("the independent statement should retain the campaign lot and its 30-day expiry: %+v", lot)
		}
		t.Logf("the admitted Owner redeemed in the SDK, replayed the same code at the stock CLI prompt, and retained one campaign lot %s with %s through %s",
			lot.LotId, sidecar.ComputeMoneyText(lot.RemainingNanoUsd), lot.ExpireTime.UTC().Format(time.RFC3339))
	})
}
