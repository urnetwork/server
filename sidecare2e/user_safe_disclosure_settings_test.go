//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Two enrolled devices show the authored non-search disclosures through the
// SDK and the regular workspace ur binary without making a provider call.
func TestE2eUserSafe2SettingsDisclosureInventory(t *testing.T) {
	requireUserSdkFixture(t)
	disclosures := readSafetySettingsDisclosureFixture(t)
	executable := buildUserGatewayUr(t)

	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, _ := addSafetyDisclosurePair(ctx, t, world, "dana-disclosure-settings")
		laptop, phone := network.Owner().Sidecar(), network.Clients[1].Sidecar()
		laptopPolicy, laptopInfer := installUserModelRunnerPolicy(t, ctx, world, laptop, world.apiClient(), nil, world.clock)
		phonePolicy, phoneInfer := installUserModelRunnerPolicy(t, ctx, world, phone, world.apiClient(), nil, world.clock)

		const policyVersion = 2
		policy := world.fakePolicy.NewPolicy(policyVersion)
		policy.Disclosures = disclosures
		signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		publishSafetyRoutePolicy(ctx, t, world, signed, laptopPolicy, phonePolicy)

		devices := []struct {
			name      string
			core      *sidecar.Sidecar
			router    sidecar.InferRouter
			sdkLocale string
			cliLocale string
		}{
			{name: "laptop", core: laptop, router: laptopInfer.Router, sdkLocale: "en-US", cliLocale: "en_US.UTF-8"},
			{name: "phone", core: phone, router: phoneInfer.Router, sdkLocale: "de-DE", cliLocale: "de_DE.UTF-8"},
		}
		for _, device := range devices {
			app := net6SdkApp(t, ctx, device.core, sidecar.DaemonComputeDisclosureMethods(nil))
			app.SetDisclosureLocale(device.sdkLocale)
			sdkJSON, err := app.Disclosures()
			if err != nil {
				t.Fatalf("%s SDK disclosures: %v", device.name, err)
			}
			requireSafetySettingsDisclosures(t, device.name+" SDK", []byte(sdkJSON), policyVersion, device.sdkLocale, disclosures)

			cli := newUserGatewayCli(t, ctx, executable, device.core, device.router)
			cli.env = append(cli.env, "LC_ALL="+device.cliLocale)
			command := cli.command(ctx, cli.executable, "disclosures", "--json")
			var stderr bytes.Buffer
			command.Stderr = &stderr
			cliJSON, err := command.Output()
			if err != nil {
				t.Fatalf("%s ur disclosures --json: %v\n%s", device.name, err, stderr.String())
			}
			requireSafetySettingsDisclosures(t, device.name+" CLI", cliJSON, policyVersion, device.sdkLocale, disclosures)
		}
		requireUserDirectCalls(t, world, 0)
	})
}

// Use the checked-in text from the same module that supplies the SDK and CLI's
// Sidecar dependency. Keep the training recordings on that exact dependency too.
func safetyDisclosureModule(t *testing.T) string {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	directory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar disclosure fixture: %v", err)
	}
	return strings.TrimSpace(string(directory))
}

// The authored text of every disclosure, as the next policy signs it.
func readSafetyDisclosures(t *testing.T) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	path := filepath.Join(safetyDisclosureModule(t), "testdata", "disclosure", "disclosures.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fixture []*sidecar.ComputePolicyDisclosure
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("read the authored disclosure fixture: %v", err)
	}
	for _, entry := range fixture {
		if entry == nil || entry.English() == nil {
			t.Fatal("the authored disclosure fixture contains a null entry or one with no English text")
		}
	}
	return fixture
}

func readSafetySettingsDisclosureFixture(t *testing.T) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	var disclosures []*sidecar.ComputePolicyDisclosure
	var ids []string
	for _, entry := range readSafetyDisclosures(t) {
		if strings.HasPrefix(entry.Id, "search:") {
			continue
		}
		disclosures = append(disclosures, entry)
		ids = append(ids, entry.Id)
	}
	wantIDs := []string{
		"inference:local", "inference:chutes", "inference:engy", "inference:saygm",
		"harness:claude", "harness:codex", "harness:grok", "harness:agy", "harness:gemini", "harness:copilot",
		"enclave:hippius", "enclave:lium", "enclave:cathedral", "enclave:gcp", "enclave:aws",
		"connect:google", "connect:microsoft", "connect:custom",
		"listeners:publish", "approvals:auto", "support:urnetwork",
		"plan:chatgpt", "plan:grok",
	}
	// Pin the additional entry to the paired registry, independently of
	// the JSON. Without that entry the earlier registry must still match.
	if _, err := sidecar.ParseComputeDisclosureId("plan:google", sidecar.DefaultComputeDisclosureSettings()); err == nil {
		wantIDs = append(wantIDs, "plan:google")
	}
	// Importing a stored item into an enclave is a later entry of the same registry.
	if _, err := sidecar.ParseComputeDisclosureId("import:enclave", sidecar.DefaultComputeDisclosureSettings()); err == nil {
		wantIDs = append(wantIDs, "import:enclave")
	}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("authored non-search disclosure IDs: got %v, want %v", ids, wantIDs)
	}
	return disclosures
}

func requireSafetySettingsDisclosures(t testing.TB, surface string, data []byte, version uint64, locale string, disclosures []*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	var list sidecar.ComputeDisclosureList
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("%s disclosure JSON: %v", surface, err)
	}
	if list.PolicyVersion != version || list.Locale != locale || list.Unavailable != "" || len(list.Disclosures) != len(disclosures) {
		t.Fatalf("%s disclosures: got policy %d, locale %q, unavailable %q, count %d; want policy %d, locale %q, count %d",
			surface, list.PolicyVersion, list.Locale, list.Unavailable, len(list.Disclosures), version, locale, len(disclosures))
	}

	inferenceLabels := map[string]sidecar.ComputeLabel{
		"inference:local":  sidecar.ComputeLabelLocal,
		"inference:chutes": sidecar.ComputeLabelAp,
		"inference:engy":   sidecar.ComputeLabelNone,
		"inference:saygm":  sidecar.ComputeLabelNone,
	}
	for _, entry := range disclosures {
		if strings.HasPrefix(entry.Id, "harness:") || strings.HasPrefix(entry.Id, "plan:") {
			inferenceLabels[entry.Id] = sidecar.ComputeLabelNone
		}
	}
	for i, entry := range disclosures {
		view := list.Disclosures[i]
		if view == nil || view.Id != entry.Id {
			t.Fatalf("%s disclosure at position %d: got %+v, want %s", surface, i, view, entry.Id)
		}
		wantLocale := "en"
		if entry.Id == "inference:local" && locale == "de-DE" {
			wantLocale = "de"
		}
		textIndex := slices.IndexFunc(entry.Locales, func(text *sidecar.ComputePolicyDisclosureText) bool {
			return text.Locale == wantLocale
		})
		if textIndex < 0 {
			t.Fatalf("the authored fixture is missing %s text for %s", wantLocale, entry.Id)
		}
		want := entry.Locales[textIndex]
		if view.Version != entry.Version || view.Revision != entry.Revision || view.GraceDays != entry.GraceDays ||
			view.SinceMs != entry.SinceMs || view.Locale != wantLocale {
			t.Errorf("%s %s returned version %d revision %d with %d days of grace from %d and locale %q, want version %d revision %d with %d days of grace from %d and locale %q",
				surface, entry.Id, view.Version, view.Revision, view.GraceDays, view.SinceMs, view.Locale,
				entry.Version, entry.Revision, entry.GraceDays, entry.SinceMs, wantLocale)
		}
		if view.Summary != want.Summary {
			t.Errorf("%s %s summary: got %q, want %q", surface, entry.Id, view.Summary, want.Summary)
		}
		if !slices.Equal(view.Exposed, want.Exposed) {
			t.Errorf("%s %s exposure lines differ from the authored %s text", surface, entry.Id, wantLocale)
		}
		if !slices.Equal(view.Private, want.Private) {
			t.Errorf("%s %s privacy lines differ from the authored %s text", surface, entry.Id, wantLocale)
		}
		asks := entry.Id != "inference:local" && entry.Id != "inference:chutes"
		if view.Asks != asks || view.Acknowledged != 0 || view.Covered != !asks || (!asks && view.AsksText != "asks nothing") {
			t.Errorf("%s %s returned asks=%t (%q), acknowledged=%d, covered=%t, want asks=%t, acknowledged=0, covered=%t",
				surface, entry.Id, view.Asks, view.AsksText, view.Acknowledged, view.Covered, asks, !asks)
		}
		if label, ok := inferenceLabels[entry.Id]; ok && view.Label != label {
			t.Errorf("%s %s label: got %q, want %q", surface, entry.Id, view.Label, label)
		}
	}
}
