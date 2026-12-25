package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The plan response's experiments field in the answer's json, by the app that
// asks (X-UR-ClientInfo): absent for the Windows and Linux apps, not null and
// not an empty object, and the network's assignment by surface for every other
// device type and for a request that names none. The answer's other fields do
// not depend on the app.
//
// INTEGRATION: needs the local postgres/redis stack (WARP_ENV=local).
func TestPlanAnswerExperimentsByDeviceType(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		experiment := &model.OnboardingExperiment{
			Id:         "offer_screen_test",
			Surface:    model.ExperimentSurfaceOfferInApp,
			Status:     model.ExperimentStatusRunning,
			Allocation: map[string]float64{"control": 50, "holdout": 50},
			Variants:   map[string]map[string]any{"control": {}, "holdout": {}},
		}
		defer model.Testing_SetOnboardingConfig(&model.OnboardingConfig{Experiments: []*model.OnboardingExperiment{experiment}})()
		defer model.Testing_SetReengagementConfig(&model.ReengagementConfig{})()
		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-plan-experiments", userId)

		// deviceType is what the request's client info declares, "" for a
		// request without the header
		answer := func(deviceType string) map[string]json.RawMessage {
			t.Helper()
			header := http.Header{}
			if deviceType != "" {
				header.Set(session.ClientInfoHeader, session.ClientInfo{Version: 1, DeviceType: deviceType, AppVersion: "2026.12.20"}.Json())
			}
			clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
			clientSession.ClientInfo = session.ClientInfoFromHeader(header)
			result, err := SubscriptionBalanceForStorefront("", clientSession)
			if err != nil {
				t.Fatalf("%q: %s", deviceType, err)
			}
			b, err := json.Marshal(result)
			if err != nil {
				t.Fatalf("%q: %s", deviceType, err)
			}
			fields := map[string]json.RawMessage{}
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatalf("%q: %s", deviceType, err)
			}
			return fields
		}

		want, err := json.Marshal(map[string]*model.ExperimentAssignment{
			model.ExperimentSurfaceOfferInApp: {ExperimentId: experiment.Id, Variant: experiment.Assign(networkId)},
		})
		if err != nil {
			t.Fatal(err)
		}
		unnamed := answer("")
		for _, deviceType := range []string{"", "android", "ios", "macos", "web", "cli", "server", "unknown"} {
			if experiments := answer(deviceType)["experiments"]; string(experiments) != string(want) {
				t.Errorf("%q: experiments is %s, want %s", deviceType, experiments, want)
			}
		}
		for _, deviceType := range []string{"windows", "linux"} {
			fields := answer(deviceType)
			if experiments, ok := fields["experiments"]; ok {
				t.Errorf("%q: the answer carries experiments: %s", deviceType, experiments)
			}
			for name := range unnamed {
				if _, ok := fields[name]; !ok && name != "experiments" {
					t.Errorf("%q: the answer lost %s", deviceType, name)
				}
			}
		}
	})
}
