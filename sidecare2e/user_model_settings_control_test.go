//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The existing, confirmed Models settings surface on two admitted devices in a private hosted world.
package sidecare2e

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// A person's SDK change reaches the stock daemon and is verified from the same vault by a second device.
func TestE2eUserModel9SettingsControl(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-9", 1, "hosted")
	closing := newUserModelClose(t, "MODEL-9", "no model is called", "the settings are one signed file of the member's vault, whose version and writer the case reads after each change")
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: the settings name public models and public routes"
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 60
		settings.ProSidecarLimits["config_bases_per_min"] = 60
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()

		network, err := world.AddNetwork(ctx, "dana-model-settings", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		writer, reader := network.Owner(), network.Clients[1]
		writerId := writer.Sidecar().Identity().SidecarId
		if writer.MemberId != reader.MemberId || writerId == reader.Sidecar().Identity().SidecarId {
			t.Fatal("the settings control needs two independently admitted devices of one member")
		}
		for _, device := range network.Clients {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)

		writerApp, readerApp := net6SdkApp(t, ctx, writer.Sidecar(), sidecar.DaemonInferMethods(nil)), net6SdkApp(t, ctx, reader.Sidecar(), sidecar.DaemonInferMethods(nil))
		hearCaseApp(t, writerApp)
		hearCaseApp(t, readerApp)
		writerModels, readerModels := writerApp.Models(), readerApp.Models()
		readSettings := func(models *sdk.SidecarModels) *sidecar.InferModelsSettings {
			t.Helper()
			raw, err := models.Settings()
			if err != nil {
				t.Fatal(err)
			}
			var saved sidecar.InferModelsSettings
			if err := json.Unmarshal([]byte(raw), &saved); err != nil || saved.Unreadable {
				t.Fatalf("read the member's model settings: %v, %s", err, saved.Reason)
			}
			if models == readerModels {
				closing.Screens().Showed(reader.Name, "the model settings", raw)
			}
			return &saved
		}
		if before := readSettings(readerModels); before.Default != "" {
			t.Fatal("the new member already has a saved model default")
		}
		defaultModel := userLocalModel
		allow := []string{"local-*"}
		change, err := json.Marshal(&sidecar.InferModelsChange{Default: &defaultModel, Allow: &allow})
		if err != nil {
			t.Fatal(err)
		}
		if err := writerModels.SetSettings(string(change)); err != nil {
			t.Fatalf("save the person's confirmed model settings: %v", err)
		}
		for _, models := range []*sdk.SidecarModels{writerModels, readerModels} {
			if saved := readSettings(models); saved.Default != defaultModel || !slices.Equal(saved.Allow, allow) {
				t.Fatalf("the saved default and allow list differ: %q, %v", saved.Default, saved.Allow)
			}
		}

		config, err := reader.Sidecar().MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		stored, err := config.Read(ctx)
		if err != nil || stored == nil || stored.Source != sidecar.MemberHarnessConfigSourceFile ||
			stored.VaultId != vaultId || stored.Version == 0 || stored.WriterSidecarId != writerId {
			t.Fatalf("the member's second device did not verify the writer's signed settings version: %v", err)
		}
		qualification.at(t, ctx, &userPlanWorld{store: &userPlanHostedStore{world: world}}, 0, &userPlanDevice{T3Device: reader, Name: reader.Name, core: reader.Sidecar()})
		if saved := readSettings(readerModels); saved.Default != defaultModel || !slices.Equal(saved.Allow, allow) {
			t.Fatalf("the settings the second device reads at the end: %q, %v", saved.Default, saved.Allow)
		}
		closing.Screens().Says(reader.Name, "the model settings", defaultModel, "local-*")
		closing.finish(ctx, t)
		qualification.complete()
	})
}
