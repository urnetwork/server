//go:build sidecar_pending

// Every process-wide run compute's jobs reach is installed by the one start run.go calls. Four of them were once
// installed by no process, each with a passing test of its own installer.
package taskworker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"sync"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/operator-core/coretest"

	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computesign"
	"github.com/urnetwork/server/sidecarhost"
)

var errTestComputeStartNoStore = errors.New("this test has no database")

// An Env whose database refuses every read, and which grants nothing else.
type testComputeStartEnv struct {
	operator.Env
}

func (self *testComputeStartEnv) Db() (operator.Db, error) {
	return testComputeStartDb{}, nil
}

type testComputeStartDb struct{}

func (self testComputeStartDb) Db(context.Context, func(operator.DbConn) error, ...operator.DbOption) error {
	return errTestComputeStartNoStore
}

func (self testComputeStartDb) Tx(context.Context, func(operator.DbTx) error, ...operator.DbOption) error {
	return errTestComputeStartNoStore
}

// The start installs each run and the client of the compute block's signing route until its context ends, but for the
// direct settlement's, which waits for a provider that is called directly to be open here, as none is
// (TestTheDirectJobsWaitForAProvider). Under sidecar.yml's restore hold it starts no chain and no loop does anything, so
// nothing reaches a store by itself.
func TestStartComputeJobsInstallsEveryRun(t *testing.T) {
	defer server.Testing_PushSidecarConfig("sidecar:\n  restore_hold: true\n")()
	bearer := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	defer server.Vault.PushSimpleResource(server.InternalGateCredentialFileName(server.InternalGateCallerTaskworker), []byte("current: "+bearer+"\n"))()
	t.Setenv(sidecarhost.ComputeUrlEnvName, "https://compute.example")
	coretest.SetGlobalEnv(t, nil)
	coretest.SetGlobalEnv(t, &testComputeStartEnv{Env: operator.GlobalEnv()})
	names := []string{
		work.ComputeJobProviderPrices, work.ComputeJobReconcile, work.ComputeJobEnclaveMeter,
		work.ComputeJobSearchTickets, work.ComputeJobSearchPurge, work.ComputeJobSearchOutcomes,
	}
	requireInstalled := func(when string, want bool) {
		t.Helper()
		for _, name := range names {
			if err := runTestComputeJob(t.Context(), name); errors.Is(err, work.ErrComputeJobDepsNotInstalled) == want {
				t.Errorf("%s %s answers %v", when, name, err)
			}
		}
		if err := runTestComputeJob(t.Context(), work.ComputeJobDirectSettle); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
			t.Errorf("%s the direct settlement, with no provider open, answers %v", when, err)
		}
		if _, ok := installedComputeHotkeySigner().(*computesign.Client); ok != want {
			t.Errorf("%s the signer is %T", when, installedComputeHotkeySigner())
		}
	}
	requireInstalled("before the start", false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lifetime sync.WaitGroup
	startComputeJobsFromProcess(ctx, &lifetime)
	requireInstalled("after the start", true)
	cancel()
	lifetime.Wait()
	requireInstalled("after the end", false)
}
