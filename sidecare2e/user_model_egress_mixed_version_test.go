//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A mixed-version settings companion for the hosted member vault, without opening a model route.
package sidecare2e

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The current app can read and edit its known settings without discarding a newer writer's opaque field.
func TestE2eUserModel9MixedVersionSignedVault(t *testing.T) {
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

		network, err := world.AddNetwork(ctx, "dana-model-settings-mixed-version", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, phone := network.Owner(), network.Clients[1]
		laptopCore, phoneCore := laptop.Sidecar(), phone.Sidecar()
		if !laptopCore.Admitted() || !phoneCore.Admitted() || laptop.MemberId == (sidecar.Id{}) || laptop.MemberId != phone.MemberId {
			t.Fatal("the settings need two admitted devices of the same member")
		}
		laptopId, phoneId := laptopCore.Identity().SidecarId, phoneCore.Identity().SidecarId
		if laptopId == phoneId {
			t.Fatal("the laptop and phone must have distinct signing identities")
		}
		laptopEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		phoneEvs, err := phone.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)

		laptopConfig, err := laptopCore.MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		phoneConfig, err := phoneCore.MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		if empty, err := phoneConfig.Read(ctx); err != nil || empty == nil ||
			empty.Source != sidecar.MemberHarnessConfigSourceMissing || empty.VaultId != vaultId || empty.Version != 0 {
			t.Fatalf("the phone did not see an empty, available member config: %v", err)
		}

		// Only the input format stands in for a newer client, down to the field order, whitespace and escape.
		const hints = `{ "chutes" : "near", "default" : "n\u0065ar" }`
		const seededModels = `{"route_hints" : ` + hints + `, "tee_only" : false, "allow" : [ "local-*" ]}`
		seed, err := laptopConfig.Update(ctx, &sidecar.MemberHarnessConfigUpdateArgs{Origin: sidecar.SidecarActConfirmed},
			func(*sidecar.MemberHarnessConfigRead) ([]*sidecar.MemberHarnessConfigEdit, error) {
				return []*sidecar.MemberHarnessConfigEdit{{Path: []string{"models"}, Value: json.RawMessage(seededModels)}}, nil
			})
		if err != nil || seed == nil {
			t.Fatalf("seed the signed member config on the laptop: %v", err)
		}
		if raw, held := seed.Key("models"); !held || !bytes.Equal(raw, []byte(seededModels)) {
			t.Fatal("the future-shaped input did not reach the writer byte for byte")
		}
		seedBytes := seed.Bytes()

		readSignedHead := func(phase string, config *sidecar.MemberHarnessConfig, repo *sidecar.EvsRepo, signerId sidecar.Id, wantBytes []byte) *sidecar.EvsFileInfo {
			t.Helper()
			var body bytes.Buffer
			head, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{
				Path: sidecar.MemberHarnessConfigPath, Fresh: true,
				MaxByteCount: int64(sidecar.DefaultModelsKeySettings().ConfigMaxByteCount),
			}, &body)
			if err != nil || head == nil || head.Path != sidecar.MemberHarnessConfigPath ||
				head.RefId == (sidecar.Id{}) || head.PushId == (sidecar.Id{}) || head.Version == 0 ||
				head.CommitVersion == 0 || head.HeadVersion < head.CommitVersion || head.SignerSidecarId != signerId ||
				head.IgnoredAbove != 0 || head.RuleState != "" || !bytes.Equal(body.Bytes(), wantBytes) {
				t.Fatalf("%s did not return the exact signed EVS file from the expected device: %v", phase, err)
			}
			read, err := config.Read(ctx)
			if err != nil || read == nil || read.Source != sidecar.MemberHarnessConfigSourceFile || read.Gap != "" ||
				read.VaultId != vaultId || read.Version != head.Version || read.WriterSidecarId != signerId ||
				len(read.PassedOver) != 0 || !bytes.Equal(read.Bytes(), body.Bytes()) {
				t.Fatalf("%s did not accept the same member config and writer: %v", phase, err)
			}
			raw, held := read.Key("models", "route_hints")
			if !held || !bytes.Equal(raw, []byte(hints)) {
				t.Fatalf("%s did not preserve the newer field's original bytes", phase)
			}
			return head
		}
		laptopRepo, phoneRepo := laptopEvs.Repo(vaultId), phoneEvs.Repo(vaultId)
		before := readSignedHead("read the laptop's seed from the phone", phoneConfig, phoneRepo, laptopId, seedBytes)
		if before.Version != seed.Version {
			t.Fatal("the phone did not verify the version the laptop committed")
		}

		phoneApp := net6SdkApp(t, ctx, phoneCore, sidecar.DaemonInferMethods(nil))
		hearCaseApp(t, phoneApp)
		models := phoneApp.Models()
		requireSettings := func(phase string, teeOnly bool) {
			t.Helper()
			raw, err := models.Settings()
			if err != nil {
				t.Fatalf("%s could not read model settings through the phone's app: %v", phase, err)
			}
			var view struct {
				sidecar.InferModelsSettings
				RouteHints json.RawMessage `json:"route_hints"`
			}
			if err := json.Unmarshal([]byte(raw), &view); err != nil {
				t.Fatalf("%s could not decode the app's model settings: %v", phase, err)
			}
			if view.Unreadable || view.TeeOnly != teeOnly || !slices.Equal(view.Allow, []string{"local-*"}) ||
				len(view.RouteHints) != 0 || !slices.Equal(view.Warnings, []string{"models.route_hints is not known to this build"}) {
				t.Fatalf("%s did not show the known settings and the compatibility warning: %+v", phase, view)
			}
			closing.Screens().Showed(phone.Name, "the model settings", raw)
		}
		requireSettings("before the supported edit", false)
		qualification.at(t, ctx, &userPlanWorld{store: &userPlanHostedStore{world: world}}, 0, &userPlanDevice{Name: laptop.Name, core: laptopCore})
		if err := models.SetSettings(`{"tee_only":true}`); err != nil {
			t.Fatalf("save tee_only through the phone's app: %v", err)
		}

		// Nothing but the known field's value may differ, including whitespace outside the opaque field.
		wantBytes := bytes.Replace(seedBytes, []byte(`"tee_only" : false`), []byte(`"tee_only" : true`), 1)
		saved := readSignedHead("read the phone's edit from the laptop", laptopConfig, laptopRepo, phoneId, wantBytes)
		if saved.RefId != before.RefId || saved.Version != before.Version+1 ||
			saved.CommitVersion <= before.CommitVersion || saved.PushId == before.PushId {
			t.Fatal("the app's edit did not create the next signed version on the same ref")
		}
		requireSettings("after the supported edit", true)

		// Include a supported field that would change the head if the app silently dropped the unknown one.
		const unsupported = `{"tee_only":false,"route_hints":{"default":"far"}}`
		const refusal = `models: the request is malformed: json: unknown field "route_hints"`
		if err := models.SetSettings(unsupported); err == nil || err.Error() != refusal {
			t.Fatalf("the app did not refuse the unsupported setting: %v", err)
		}
		after := readSignedHead("reopen the same head after refusal", laptopConfig, laptopRepo, phoneId, wantBytes)
		if after.RefId != saved.RefId || after.HeadVersion != saved.HeadVersion || after.Version != saved.Version ||
			after.CommitVersion != saved.CommitVersion || after.PushId != saved.PushId {
			t.Fatal("the refused change moved the signed member-vault head")
		}
		requireSettings("after the refused edit", true)
		closing.Screens().Says(phone.Name, "the model settings", "local-*", "models.route_hints is not known to this build")
		closing.finish(ctx, t)
		qualification.complete()
	})
}
