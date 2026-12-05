//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The public service definitions and the notices they reference come from the
// same verified policy on both devices. This exercises the disclosure settings.
func TestE2eUserSafe2PublicConnectorDisclosures(t *testing.T) {
	requireUserSdkFixture(t)
	services, definitions, disclosures := readSafetyPublicConnectorFixtures(t)
	executable := buildUserGatewayUr(t)

	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		network, _ := addSafetyDisclosurePair(ctx, t, world, "dana-public-connector-disclosures")
		laptop, phone := network.Owner().Sidecar(), network.Clients[1].Sidecar()
		laptopPolicy, laptopInfer := installUserModelRunnerPolicy(t, ctx, world, laptop, world.apiClient(), nil, world.clock)
		phonePolicy, phoneInfer := installUserModelRunnerPolicy(t, ctx, world, phone, world.apiClient(), nil, world.clock)

		devices := []struct {
			name   string
			core   *sidecar.Sidecar
			router sidecar.InferRouter
			source sidecar.ServiceDefinitionSource
		}{
			{name: "laptop", core: laptop, router: laptopInfer.Router},
			{name: "phone", core: phone, router: phoneInfer.Router},
		}
		for i := range devices {
			device := &devices[i]
			source, err := device.core.ServiceDefinitions()
			if err != nil {
				t.Fatalf("%s service definition source: %v", device.name, err)
			}
			device.source = source
			before, err := source.ServiceDefinitions()
			if err != nil || before == nil || before.PolicyVersion != world.policy.Version || len(before.List()) != 0 {
				t.Fatalf("%s release policy should have no services: %+v, %v", device.name, before, err)
			}
		}

		policy := world.fakePolicy.NewPolicy(world.policy.Version + 1)
		policy.Services, policy.Disclosures = services, disclosures
		signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		publishSafetyRoutePolicy(ctx, t, world, signed, laptopPolicy, phonePolicy)

		for _, device := range devices {
			store, err := device.core.ComputePolicyStore()
			if err != nil {
				t.Fatalf("%s attestation store: %v", device.name, err)
			}
			verified := store.Newest()
			if verified == nil || verified.Version != signed.Version || !bytes.Equal(verified.Document(), signed.Document) ||
				!bytes.Equal(verified.Signature(), signed.Signature) {
				t.Fatalf("%s did not verify the release containing both public definitions and notices", device.name)
			}
			current, err := device.source.ServiceDefinitions()
			if err != nil || current == nil || current.PolicyVersion != verified.Version || len(current.List()) != len(definitions) {
				t.Fatalf("%s service definitions from policy %d: %+v, %v", device.name, verified.Version, current, err)
			}
			check, err := device.core.ComputeDisclosureCheck()
			if err != nil {
				t.Fatalf("%s disclosure checker: %v", device.name, err)
			}
			var linked []*sidecar.ComputePolicyDisclosure
			for _, want := range definitions {
				got := current.Get(want.Id)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %s definition differs from the checked-in public definition", device.name, want.Id)
				}
				notice := policy.Disclosure(got.Disclosure)
				if notice == nil || notice.English() == nil || !reflect.DeepEqual(verified.Disclosure(got.Disclosure), notice) {
					t.Fatalf("%s %s did not resolve to the authored signed notice %q", device.name, got.Id, got.Disclosure)
				}
				var required *sidecar.DisclosureRequiredError
				if err := check.Require(ctx, got.Disclosure, "en-US"); !errors.As(err, &required) ||
					required.Id != got.Disclosure || required.Version != notice.Version || required.Summary != notice.English().Summary {
					t.Fatalf("%s %s did not require the linked signed notice: %v", device.name, got.Id, err)
				}
				linked = append(linked, notice)
			}

			app := net6SdkApp(t, ctx, device.core, sidecar.DaemonComputeDisclosureMethods(nil))
			app.SetDisclosureLocale("en-US")
			sdkJSON, err := app.Disclosures()
			if err != nil {
				t.Fatalf("%s SDK disclosures: %v", device.name, err)
			}
			requireSafetyPublicConnectorNotices(t, device.name+" SDK", []byte(sdkJSON), current.PolicyVersion, linked)

			cli := newUserGatewayCli(t, ctx, executable, device.core, device.router)
			cli.env = append(cli.env, "LC_ALL=en_US.UTF-8")
			command := cli.command(ctx, cli.executable, "disclosures", "--json")
			var stderr bytes.Buffer
			command.Stderr = &stderr
			cliJSON, err := command.Output()
			if err != nil {
				t.Fatalf("%s ur disclosures --json: %v\n%s", device.name, err, stderr.String())
			}
			requireSafetyPublicConnectorNotices(t, device.name+" CLI", cliJSON, current.PolicyVersion, linked)
		}
		requireUserDirectCalls(t, world, 0)
		t.Logf("both enrolled devices matched the Google and Microsoft definitions to their SDK and CLI notices in verified policy %d", signed.Version)
	})
}

func readSafetyPublicConnectorFixtures(t *testing.T) (json.RawMessage, []*sidecar.ServiceDefinition, []*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	directory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar fixtures: %v", err)
	}
	fixtures := filepath.Join(strings.TrimSpace(string(directory)), "testdata")
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fixtures, path))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var authored []*sidecar.ComputePolicyDisclosure
	if err := json.Unmarshal(read("disclosure/disclosures.json"), &authored); err != nil {
		t.Fatalf("decode the authored notices: %v", err)
	}
	var raw []json.RawMessage
	var definitions []*sidecar.ServiceDefinition
	var disclosures []*sidecar.ComputePolicyDisclosure
	for _, id := range []string{"google", "microsoft"} {
		data := read("oauth/definitions/" + id + ".json")
		definition, err := sidecar.ParseServiceDefinition(data, nil)
		if err != nil {
			t.Fatalf("decode the %s definition fixture: %v", id, err)
		}
		if definition.Id != id || definition.Disclosure != "connect:"+id {
			t.Fatalf("%s fixture names %s with notice %s", id, definition.Id, definition.Disclosure)
		}
		index := slices.IndexFunc(authored, func(notice *sidecar.ComputePolicyDisclosure) bool {
			return notice != nil && notice.Id == definition.Disclosure
		})
		if index < 0 {
			t.Fatalf("missing authored notice %s", definition.Disclosure)
		}
		raw = append(raw, data)
		definitions = append(definitions, definition)
		disclosures = append(disclosures, authored[index])
	}
	services, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("build the services policy line: %v", err)
	}
	return services, definitions, disclosures
}

func requireSafetyPublicConnectorNotices(t testing.TB, surface string, data []byte, policyVersion uint64, linked []*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	var list sidecar.ComputeDisclosureList
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("%s disclosure JSON: %v", surface, err)
	}
	if list.PolicyVersion != policyVersion || list.Locale != "en-US" || list.Unavailable != "" || len(list.Disclosures) != len(linked) {
		t.Fatalf("%s disclosures: policy %d, locale %q, status %q, count %d (want policy %d, locale en-US, count %d)",
			surface, list.PolicyVersion, list.Locale, list.Unavailable, len(list.Disclosures), policyVersion, len(linked))
	}
	for _, notice := range linked {
		index := slices.IndexFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool {
			return view != nil && view.Id == notice.Id
		})
		if index < 0 {
			t.Fatalf("%s omitted the notice named by the definition: %s", surface, notice.Id)
		}
		view, text := list.Disclosures[index], notice.English()
		if view.Version != notice.Version || view.Revision != notice.Revision || view.GraceDays != notice.GraceDays ||
			view.SinceMs != notice.SinceMs || view.Locale != text.Locale || view.Summary != text.Summary ||
			!slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) ||
			!view.Asks || view.Acknowledged != 0 || view.Covered {
			t.Fatalf("%s %s did not show the linked signed notice: %+v", surface, notice.Id, view)
		}
	}
}
