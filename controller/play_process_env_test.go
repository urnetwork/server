package controller

import (
	"testing"

	"github.com/urnetwork/operator-core/coretest"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecarhost"
)

// Sets the process's Env for one test, as api's main sets it before it serves (core.SetProcessEnv): where the binary
// links the compute ledger, PlayWebhook looks for a voided order there before Pro's own path takes it.
func setPlayTestProcessEnv(t testing.TB) {
	t.Helper()
	env, err := core.NewProcessEnv("api", &sidecar.ServiceHost{Redis: sidecarhost.NewRedis(nil), Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	coretest.SetGlobalEnv(t, env)
}
