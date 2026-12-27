package connect

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/router"
)

// With the contract gate on and never read, connect's own start answers /status with warpctl's not ready and the
// reason, and builds nothing that could take a client: no exchange, no metrics cohort. With the switch off it is ready.
func TestConnectRunIsNotReadyWithoutTheContractGatesFirstRead(t *testing.T) {
	setTestFrontRunEnv(t)
	t.Cleanup(controller.SetAclContractGate(nil))
	once := &controller.AclContractGateReadySettings{PollInterval: time.Millisecond}
	check := func(context.Context) error { return nil }

	popOff := server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: false}\n")
	off := &router.WarpStatusState{}
	if err := connectReadiness(off, check, once)(t.Context()); err != nil || off.Status() != "ok" {
		t.Fatalf("the switch is off: %v, status %q", err, off.Status())
	}
	popOff()

	t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: true}\n"))
	on := &router.WarpStatusState{}
	var result router.WarpStatusResult
	err := runWithDependencies(
		t.Context(),
		RunOptions{Port: 8081, WarpStatus: on, PrivateHeapProfileTarget: "disabled"},
		connectReadiness(on, check, once),
		func(context.Context) func() {
			t.Error("a start that is not ready published a metrics cohort")
			return func() {}
		},
		func(_ context.Context, _ string, handler http.Handler, _ bool, _ server.HttpServerOptions) error {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/status", nil))
			if recorder.Header().Get("X-UR-Connect-Listeners-Ready") != "" {
				t.Error("a start that is not ready says that its listeners are")
			}
			return json.Unmarshal(recorder.Body.Bytes(), &result)
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if want := "error not ready: " + controller.ErrAclContractGateNotInstalled.Error(); result.Status != want {
		t.Fatalf("/status = %q, want %q", result.Status, want)
	}

	// a failed check is told as it is, and the gate isn't asked
	failed := errors.New("the test's readiness failure")
	if err := connectReadiness(on, func(context.Context) error { return failed }, nil)(t.Context()); err != failed {
		t.Fatalf("a failed check: %v", err)
	}
}
