// Startup must leave TEE recovery off until the group and its authority are present.
package taskworker

import (
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"
)

// Registration needs the host and the linked group. Neither alone enables an
// account or causes an unconfigured host to read the primary.
func TestComputeTeeRecoveryRequiresInstallation(t *testing.T) {
	deps := &work.ComputeJobDeps{}
	linked := func(group string) bool { return group == work.ComputeJobGroupProviders }
	installComputeTeeRecoveryRun(deps, linked)
	if deps.TeeRecoverRun != nil {
		t.Fatal("no host installed")
	}
	host, err := computeservice.NewComputeEngine(t.Context(), sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	InstallComputeTeeRecovery(host)
	defer InstallComputeTeeRecovery(nil)
	installComputeTeeRecoveryRun(deps, func(string) bool { return false })
	if deps.TeeRecoverRun != nil {
		t.Fatal("unlinked recovery")
	}
	installComputeTeeRecoveryRun(deps, linked)
	if deps.TeeRecoverRun == nil || deps.TeeRecoverRun(t.Context()) == nil {
		t.Fatal("the default installation must refuse recovery")
	}
}
