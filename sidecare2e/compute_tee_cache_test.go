//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// The tagged runner keeps a gateway run's salt in memory. A Harness run
// instead takes its salt from its recorded system text, even after restart.
func TestComputeTeeTaggedDeviceKeepsSeparateCacheSalt(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.OwnerDeviceCount = 1
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		owner := team.Owner.Devices()[0]
		tagged, err := team.AddTagged(ctx, owner, settings.Tags[0], 1)
		if err != nil {
			t.Fatal(err)
		}
		runner := tagged[0]
		tagId, exists := team.TagId(settings.Tags[0])
		admission := runner.Follower().Client().Authority().Admission(runner.Sidecar().Identity().SidecarId)
		if !exists || admission == nil || len(admission.TagIds) != 1 || admission.TagIds[0] != tagId || admission.MemberId != (sidecar.Id{}) {
			t.Fatal("the runner does not have the team's tagged admission")
		}
		recorded, err := sidecar.NewInferCacheSalt(nil)
		if err != nil {
			t.Fatal(err)
		}
		const instructions = "Check model readiness."
		system := recorded + "\n" + instructions
		harnessRun, gatewayRun := sidecar.NewId(), sidecar.NewId()
		harness := sidecar.InferRequest{RunId: &harnessRun}
		gateway := sidecar.InferRequest{RunId: &gatewayRun, Binding: &sidecar.InferBinding{GrantId: sidecar.NewId()}}
		// The same first line in an external harness's instructions is ordinary text.
		readGateway := func(device *sidecart3.T3Device) string {
			t.Helper()
			line := computeFixtureCacheSalt(t, device, gateway, system, system)
			if line == recorded {
				t.Fatal("the gateway took its salt from the external instructions")
			}
			return line
		}
		if computeFixtureCacheSalt(t, runner, harness, system, instructions) != recorded {
			t.Fatal("the tagged runner lost the Harness run's recorded salt")
		}
		ownerLine, runnerLine := readGateway(owner), readGateway(runner)
		if runnerLine == ownerLine || readGateway(runner) != runnerLine {
			t.Fatal("the tagged runner did not keep a separate salt for its gateway run")
		}
		if err := runner.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		if computeFixtureCacheSalt(t, runner, harness, system, instructions) != recorded {
			t.Fatal("the restarted runner lost the Harness run's recorded salt")
		}
		continued := sidecar.NewId()
		if computeFixtureCacheSalt(t, runner, sidecar.InferRequest{RunId: &continued}, system, instructions) != recorded {
			t.Fatal("the continuation lost the salt in its inherited system text")
		}
		if fresh := readGateway(runner); fresh == runnerLine || fresh == ownerLine || fresh != readGateway(runner) {
			t.Fatal("the restarted runner did not draw and keep a fresh gateway salt")
		}
	})
}

// Exercise the enrolled device's salt keeper at the request boundary shared
// by direct and TEE calls. Keep salts and system text out of failure reports.
func computeFixtureCacheSalt(t testing.TB, device *sidecart3.T3Device, request sidecar.InferRequest, system, wantSystem string) string {
	t.Helper()
	salts, err := device.Sidecar().InferRunSalts()
	if err != nil {
		t.Fatal(err)
	}
	request.Messages = []*sidecar.InferMessage{
		{Role: sidecar.InferRoleSystem, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: system}}},
	}
	line, prepared, err := salts.SaltRequest(&request)
	if err != nil || prepared == nil {
		t.Fatal("the device could not salt the request")
	}
	if cut, _ := sidecar.InferCacheSaltCut(line); cut != line || len(line) != len("[ur:]")+64 {
		t.Fatal("the device did not return a complete 32-byte salt line")
	}
	checkSystem := func(messages []*sidecar.InferMessage, want string) {
		t.Helper()
		if len(messages) != 1 || messages[0] == nil || messages[0].Role != sidecar.InferRoleSystem || messages[0].Text() != want {
			t.Fatal("salting changed the original instructions or prepared the wrong system text")
		}
	}
	checkSystem(request.Messages, system)
	checkSystem(prepared.Messages, wantSystem)
	return line
}
