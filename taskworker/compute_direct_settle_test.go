package taskworker

// compute_direct_settle reaches its logic from taskworker, which no process installed: each minute's run failed with
// ErrComputeJobDepsNotInstalled, so a direct call whose receipt was lost kept its hold for a day whatever its provider
// would have answered (DESIGN-COMPUTE §14.5, §6.6).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/computesign"
)

// An Env over a fake clock, Redis and metrics. It counts what asked for Redis, and grants no database.
type testDirectSettleEnv struct {
	operator.Env
	clock      *sidecartest.FakeClock
	redis      *sidecartest.FakeRedis
	metrics    *sidecartest.FakeMetrics
	redisCount int
}

func (self *testDirectSettleEnv) Clock() (operator.Clock, error) { return self.clock, nil }

func (self *testDirectSettleEnv) Metrics() (operator.Metrics, error) { return self.metrics, nil }

func (self *testDirectSettleEnv) Db() (operator.Db, error) { return nil, operator.ErrNotGranted }

func (self *testDirectSettleEnv) Redis() (operator.Redis, error) {
	self.redisCount += 1
	return self.redis, nil
}

// A signer of one key for every provider.
type testDirectSettleSigner struct {
	publicKey []byte
}

func (self *testDirectSettleSigner) Hotkey(computeservice.ComputeProviderId) (*computeservice.ComputeHotkey, error) {
	return &computeservice.ComputeHotkey{Ss58: "synthetic", PublicKey: self.publicKey, Scheme: computeservice.ComputeBtauthSchemeSr25519}, nil
}

func (self *testDirectSettleSigner) Permit(context.Context, computeservice.ComputeProviderId, computeservice.ComputeHotkeySpend) error {
	return errors.New("a synthetic signer permits nothing")
}

func (self *testDirectSettleSigner) SignBtauth(context.Context, computeservice.ComputeProviderId, []byte, *computeservice.ComputeHotkeySpend) ([]byte, error) {
	return nil, errors.New("a synthetic signer signs nothing")
}

func newTestDirectSettleEnv(t *testing.T) *testDirectSettleEnv {
	t.Helper()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	redis := sidecartest.NewFakeRedis(t.Context(), clock, nil, nil, nil)
	t.Cleanup(func() { redis.Close() })
	return &testDirectSettleEnv{clock: clock, redis: redis, metrics: sidecartest.NewFakeMetrics(nil)}
}

// A run's args over text as compute_gamma.yml and a policy that pins a direct line for each of direct.
func testDirectSettleArgs(t *testing.T, env *testDirectSettleEnv, text string, enabled []computeservice.ComputeProviderId, direct ...string) *ComputeDirectSettleArgs {
	t.Helper()
	balance := testComputeProviderBalanceArgs(t, text, enabled...)
	policy := &sidecar.ComputePolicy{}
	for _, slug := range direct {
		policy.Direct.Providers = append(policy.Direct.Providers, &sidecar.ComputePolicyDirect{Slug: slug})
	}
	return &ComputeDirectSettleArgs{
		Env: func() operator.Env { return env }, Config: balance.Config, Providers: balance.Providers,
		Policy: func() *sidecar.ComputePolicy { return policy },
	}
}

// The file's engy entry, paid in gamma under the hotkey of 32 bytes of 3.
func testDirectSettleEngyGamma() string {
	return "mint_coldkey: " + testComputeGammaAccount(1) + "\nproviders:\n  engy:\n    method: gamma\n    netuid: 53\n    service_hotkey: " +
		testComputeGammaAccount(2) + "\n    api_key_hotkey: " + testComputeGammaAccount(3) + "\n    floor_usd: 1\n"
}

// While no provider that is called directly is enabled, the worker neither schedules the direct settlement nor the
// top-up of a provider's balance, so neither fails; a worker where one is enabled starts the settlement's chain.
func TestTheDirectJobsWaitForAProvider(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	queuedNames := func() map[string]int {
		runtime, tasks := newTestComputeJobRuntime(clock, testComputeGroupsLinked, map[string]*work.Job{})
		deps := &work.ComputeJobDeps{Settings: runtime.settings}
		installComputeDirectTopUpRun(deps)
		remove := work.InstallComputeJobDeps(deps)
		defer remove()
		ctx, cancel := context.WithCancel(t.Context())
		var lifetime sync.WaitGroup
		runtime.start(ctx, &lifetime)
		cancel()
		lifetime.Wait()
		names := map[string]int{}
		for _, request := range tasks.queued() {
			names[request.Name] += 1
		}
		return names
	}

	for _, env := range []string{"local", "canary", "main"} {
		providers := computeservice.DefaultComputeProviderSettings()
		providers.Environment = env
		remove := installComputeDirectSettleRun(testComputeGroupsLinked, NewComputeDirectSettleRun(&ComputeDirectSettleArgs{Providers: providers}))
		names := queuedNames()
		remove()
		if names[work.ComputeJobTaskName(work.ComputeJobDirectSettle)] != 0 || names[work.ComputeJobTaskName(work.ComputeJobDirectTopUp)] != 0 {
			t.Fatalf("in %s a direct job started with no provider open: %v", env, names)
		}
		if names[work.ComputeJobTaskName(work.ComputeJobOpRecover)] != 1 {
			t.Fatalf("in %s compute_op_recover, which releases holds left open, did not start: %v", env, names)
		}
	}

	engy := []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy}
	defer installComputeDirectSettleRun(testComputeGroupsLinked, NewComputeDirectSettleRun(testDirectSettleArgs(t, newTestDirectSettleEnv(t), "providers: {}\n", engy)))()
	if names := queuedNames(); names[work.ComputeJobTaskName(work.ComputeJobDirectSettle)] != 1 {
		t.Fatalf("the settlement did not start where a direct provider is open: %v", names)
	}
}

// Taskworker installs the run where it links the ledger and a direct provider is open, and one its policy names no
// line of has a quiet job, which asks for no store.
func TestComputeDirectSettleIsInstalledInTaskworker(t *testing.T) {
	env := newTestDirectSettleEnv(t)
	run := NewComputeDirectSettleRun(testDirectSettleArgs(t, env, "providers: {}\n", []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy}))
	remove := installComputeDirectSettleRun(func(string) bool { return false }, run)
	if err := runTestComputeJob(t.Context(), work.ComputeJobDirectSettle); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
		t.Fatalf("it ran in a binary without the ledger's tables: %v", err)
	}
	remove()
	remove = installComputeDirectSettleRun(func(group string) bool { return group == work.ComputeJobGroupLedger }, run)
	if err := runTestComputeJob(t.Context(), work.ComputeJobDirectSettle); err != nil {
		t.Fatalf("a policy that names no direct provider: %v", err)
	}
	if env.redisCount != 0 {
		t.Fatalf("a policy that names no direct provider asked for Redis %d times", env.redisCount)
	}
	remove()
	if err := runTestComputeJob(t.Context(), work.ComputeJobDirectSettle); !errors.Is(err, work.ErrComputeJobDepsNotInstalled) {
		t.Fatalf("it ran after its removal: %v", err)
	}
}

// A provider the policy pins and this release does not enable here, one paid in gamma that has no direct line, and a
// worker that follows no policy yet, are no fault while no call is due: their runs end quietly.
func TestComputeDirectSettleIsQuietForAProviderItDoesNotServe(t *testing.T) {
	engy := []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy}
	for name, args := range map[string]func(env *testDirectSettleEnv) *ComputeDirectSettleArgs{
		"not enabled here": func(env *testDirectSettleEnv) *ComputeDirectSettleArgs {
			return testDirectSettleArgs(t, env, testDirectSettleEngyGamma(), nil, "engy")
		},
		"no direct line": func(env *testDirectSettleEnv) *ComputeDirectSettleArgs {
			return testDirectSettleArgs(t, env, testDirectSettleEngyGamma(), engy)
		},
		"no policy yet": func(env *testDirectSettleEnv) *ComputeDirectSettleArgs {
			args := testDirectSettleArgs(t, env, testDirectSettleEngyGamma(), engy)
			args.Policy = func() *sidecar.ComputePolicy { return nil }
			return args
		},
	} {
		env := newTestDirectSettleEnv(t)
		if err := NewComputeDirectSettleRun(args(env)).Run(t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if count := env.metrics.Value("urnetwork_compute_alarms_total", computeservice.ComputeAlarmDirectSettleUnread); count != 0 {
			t.Fatalf("%s: %v alarms", name, count)
		}
	}
}

// A worker that follows no policy yet, as one that just restarted, leaves a call that is due for a later run and says
// that it waits for its policy, which is no fault of a deployment's: nobody is paged.
func TestComputeDirectSettleWaitsForItsPolicyWithACallDue(t *testing.T) {
	env := newTestDirectSettleEnv(t)
	args := testDirectSettleArgs(t, env, testDirectSettleEngyGamma(), []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy})
	args.Policy = func() *sidecar.ComputePolicy { return nil }
	// as the broker keeps a call whose lookup failed: a hash of nonce to record under the provider's hotkey
	record, err := json.Marshal(map[string]any{
		"op_key": sidecar.NewId().String(), "network_id": sidecar.NewId().String(), "sidecar_id": sidecar.NewId().String(),
		"request_id": sidecar.NewId().String(), "provider": string(computeservice.ComputeProviderIdEngy), "model": "engy/synthetic", "catalog_version": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pendingKey := computeservice.ComputeDirectPendingRedisKey(bytes.Repeat([]byte{3}, 32)) + ":p"
	nonce := strconv.FormatInt(env.clock.Now().UnixNano(), 10)
	if err := env.redis.HashSet(t.Context(), pendingKey, map[string][]byte{nonce: record}); err != nil {
		t.Fatal(err)
	}
	if err := NewComputeDirectSettleRun(args).Run(t.Context()); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		t.Fatalf("a call due before the policy is known: %v", err)
	}
	if count := env.metrics.Value("urnetwork_compute_alarms_total", computeservice.ComputeAlarmDirectSettleUnread); count != 0 {
		t.Fatalf("%v alarms while the worker waits for its policy", count)
	}
	if calls, err := env.redis.HashGetAll(t.Context(), pendingKey); err != nil || len(calls) != 1 {
		t.Fatalf("the call due stands as %v, %v", calls, err)
	}
}

// A direct provider this release serves here and this process cannot ask pages and fails each run, whatever stands
// in the way.
func TestComputeDirectSettleSaysWhatItCannotAsk(t *testing.T) {
	manual := "providers:\n  engy:\n    method: manual\n    floor_usd: 1\n"
	hotkey := make([]byte, 32)
	for name, step := range map[string]struct {
		text   string
		signer computeservice.ComputeHotkeySigner
		want   error
	}{
		"no entry":        {text: "providers: {}\n", signer: &testDirectSettleSigner{publicKey: hotkey}, want: errComputeDirectNoHotkey},
		"paid by hand":    {text: manual, signer: &testDirectSettleSigner{publicKey: hotkey}, want: errComputeDirectNoHotkey},
		"no signer":       {text: testDirectSettleEngyGamma(), want: errComputeDirectNoSigner},
		"another hotkey":  {text: testDirectSettleEngyGamma(), signer: &testDirectSettleSigner{publicKey: hotkey}, want: errComputeDirectOtherKey},
		"a signer's void": {text: testDirectSettleEngyGamma(), signer: &testDirectSettleSigner{}, want: errComputeDirectOtherKey},
	} {
		env := newTestDirectSettleEnv(t)
		args := testDirectSettleArgs(t, env, step.text, []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy}, "engy")
		args.Signer = step.signer
		if err := NewComputeDirectSettleRun(args).Run(t.Context()); !errors.Is(err, step.want) {
			t.Fatalf("%s: %v, want %v", name, err, step.want)
		}
		if count := env.metrics.Value("urnetwork_compute_alarms_total", computeservice.ComputeAlarmDirectSettleUnread); count != 1 {
			t.Fatalf("%s: %v alarms, want one", name, count)
		}
	}

	unreadable := errors.New("synthetic: the file does not read")
	args := testDirectSettleArgs(t, newTestDirectSettleEnv(t), "providers: {}\n", nil)
	args.Config = func() (*computeservice.GammaTreasuryConfig, error) { return nil, unreadable }
	if err := NewComputeDirectSettleRun(args).Run(t.Context()); !errors.Is(err, unreadable) {
		t.Fatalf("a file that does not read: %v", err)
	}
}

// The signer given to the process is the one its runs sign with, until it is taken away.
func TestComputeHotkeySignerIsGivenToTheRuns(t *testing.T) {
	defer InstallComputeHotkeySigner(nil)
	hotkey := make([]byte, 32)
	for i := range hotkey {
		hotkey[i] = 3
	}
	env := newTestDirectSettleEnv(t)
	run := NewComputeDirectSettleRun(testDirectSettleArgs(t, env, testDirectSettleEngyGamma(), []computeservice.ComputeProviderId{computeservice.ComputeProviderIdEngy}, "engy"))
	InstallComputeHotkeySigner(&testDirectSettleSigner{publicKey: hotkey})
	if err := run.Run(t.Context()); err != nil {
		t.Fatalf("with its signer and no call open: %v", err)
	}
	if env.redisCount == 0 {
		t.Fatal("the job never read the broker's calls")
	}
	InstallComputeHotkeySigner(nil)
	if err := run.Run(t.Context()); !errors.Is(err, errComputeDirectNoSigner) {
		t.Fatalf("with its signer taken away: %v", err)
	}
}

// The process's own signer is the compute block's route, given its URL and taskworker's bearer. It replaces none given
// before it, and with either missing the process has none, as before.
func TestComputeHotkeyClientNeedsTheBlockAndABearer(t *testing.T) {
	defer InstallComputeHotkeySigner(nil)
	bearer := func() (string, error) { return "a synthetic bearer", nil }
	for name, remove := range map[string]func(){
		"no url":     installComputeHotkeyClient("", bearer),
		"no bearer":  installComputeHotkeyClient("https://compute.example", func() (string, error) { return "", errors.New("no file") }),
		"a poor url": installComputeHotkeyClient("compute.example", bearer),
	} {
		if installedComputeHotkeySigner() != nil {
			t.Fatalf("%s gave a signer", name)
		}
		remove()
	}
	given := &testDirectSettleSigner{}
	InstallComputeHotkeySigner(given)
	installComputeHotkeyClient("https://compute.example", bearer)()
	if installedComputeHotkeySigner() != computeservice.ComputeHotkeySigner(given) {
		t.Fatal("the client replaced the signer the process was given")
	}
	InstallComputeHotkeySigner(nil)
	remove := installComputeHotkeyClient("https://compute.example", bearer)
	if _, ok := installedComputeHotkeySigner().(*computesign.Client); !ok {
		t.Fatalf("the installed signer is %T", installedComputeHotkeySigner())
	}
	remove()
	if installedComputeHotkeySigner() != nil {
		t.Fatal("the client was not taken away")
	}
}
