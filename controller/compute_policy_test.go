//go:build sidecar_testhooks

package controller

// The signed compute policy in api and the taskworker (compute_policy.go; DESIGN-COMPUTE §5.4, QD-1882; CACHE-20,
// TIER-20): followed from the serving paths, silent while compute is closed, and asked before each prices run.

import (
	"context"
	"errors"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
)

// A policy's serving path under test keys, on a clock the test holds.
type testPolicyWorld struct {
	fake  *computetest.FakeComputePolicy
	clock *sidecartest.FakeClock
	host  *computetest.FakeTicketHost
	args  *ComputePolicyArgs
}

// The follower over a fake policy source on a fake clock, with nothing published yet.
func newTestPolicyWorld(t *testing.T) *testPolicyWorld {
	t.Helper()
	clock := sidecartest.NewFakeClock(time.Date(2026, time.December, 22, 9, 0, 0, 0, time.UTC))
	fake, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := fake.FollowerSettings(false)
	if err != nil {
		t.Fatal(err)
	}
	host := fake.NewTicketHost()
	return &testPolicyWorld{fake: fake, clock: clock, host: host, args: &ComputePolicyArgs{
		Settings: settings, Sources: []sidecar.ComputePolicySource{host}, Clock: clock,
		Open: func(context.Context) bool { return true },
	}}
}

// Publishes version and a revocation's batch naming it, whose first ticket starts now.
func (self *testPolicyWorld) publish(t *testing.T, version uint64) {
	t.Helper()
	signed, err := self.fake.Sign(self.fake.NewPolicy(version), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := self.fake.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.host.Publish(signed)
	self.host.Sit(batch)
}

// The process lists by the policy it followed and no other, and stops when the part is removed.
func TestInstallComputePolicyFollowsTheServingPath(t *testing.T) {
	world := newTestPolicyWorld(t)
	world.publish(t, 1)
	if err := computePolicyKnown(); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) || InstalledComputePolicy() != nil {
		t.Fatalf("with nothing installed: %v", err)
	}
	remove := InstallComputePolicy(t.Context(), world.args)
	waitTestPolicy(t, func() bool { return InstalledComputePolicy() != nil })
	if policy := InstalledComputePolicy(); policy.Version != 1 || computePolicyKnown() != nil {
		t.Fatalf("followed version %d, %v", policy.Version, computePolicyKnown())
	}
	// no TEE provider's gate passes until a deployment installs one
	policy := InstalledComputePolicy()
	if until := installedComputeTeeEligibility(t.Context(), policy, policy.Providers[0]); !until.IsZero() {
		t.Fatalf("a TEE provider passes until %v with no gate installed", until)
	}
	// the policy's end is known, so a writer takes its models out
	world.clock.AdvanceTo(policy.NotAfter())
	if InstalledComputePolicy() != nil || computePolicyKnown() != nil {
		t.Fatalf("past not_after: %v, %v", InstalledComputePolicy(), computePolicyKnown())
	}
	remove()
	if err := computePolicyKnown(); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		t.Fatalf("after its removal: %v", err)
	}
}

// Waits for the follower's own goroutine to reach what the test published.
func waitTestPolicy(t *testing.T, reached func() bool) {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for !reached() {
		select {
		case <-deadline:
			t.Fatal("the follower did not reach the published policy")
		case <-time.After(time.Millisecond):
		}
	}
}

// With sidecar.yml's compute gate closed, as every env has it until the owner opens it, nothing is asked for.
func TestInstallComputePolicyIsSilentWhileComputeIsClosed(t *testing.T) {
	if computePolicyOpen(t.Context()) {
		t.Fatal("this env's sidecar.yml opens compute")
	}
	world := newTestPolicyWorld(t)
	world.publish(t, 1)
	asked := make(chan struct{}, 1)
	world.args.Sources = []sidecar.ComputePolicySource{&testPolicyAsked{ComputePolicySource: world.host, asked: asked}}
	world.args.Open = nil
	follower, stop, err := FollowComputePolicy(t.Context(), world.args)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := follower.Pass(t.Context()); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) || follower.Policy() != nil {
		t.Fatalf("a closed pass: %v", err)
	}
	select {
	case <-asked:
		t.Fatal("a closed service asked the serving path")
	default:
	}
}

// A source that says it was asked.
type testPolicyAsked struct {
	sidecar.ComputePolicySource
	asked chan struct{}
}

// Tells asked of the read, unless it was told and nobody has listened yet.
func (self *testPolicyAsked) Ticket(ctx context.Context, day time.Time) ([]byte, error) {
	select {
	case self.asked <- struct{}{}:
	default:
	}
	return self.ComputePolicySource.Ticket(ctx, day)
}

// The database refuses every read after the job is built, so a run that reaches it says so.
var errTestPolicyDb = errors.New("the test's database is not read")

// An environment whose stores refuse once built is set.
type testPolicyEnv struct {
	operator.Env
	built bool
}

// operator.Db's calls under another name, since a field Db would hide its method of that name.
type testPolicyDbCalls operator.Db

// A database the job is built over and never reads.
type testPolicyDb struct {
	testPolicyDbCalls
}

// See operator.Env.
func (self *testPolicyEnv) Db() (operator.Db, error) {
	if self.built {
		return nil, errTestPolicyDb
	}
	return &testPolicyDb{}, nil
}

// See operator.Env: the job runs without them.
func (self *testPolicyEnv) Metrics() (operator.Metrics, error) {
	return nil, errTestPolicyDb
}

// An hourly run writes nothing until the policy is known, then reads the providers.
func TestComputeProviderPricesRunWaitsForThePolicy(t *testing.T) {
	world := newTestPolicyWorld(t)
	env := &testPolicyEnv{}
	run, err := NewComputeProviderPricesRun(&ComputeProviderPricesArgs{Env: env, Clock: world.clock})
	if err != nil {
		t.Fatal(err)
	}
	env.built = true
	if err := run(t.Context()); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		t.Fatalf("a run with no policy followed: %v", err)
	}
	follower, err := sidecar.NewComputePolicyFollower(&sidecar.ComputePolicyFollowerArgs{Settings: world.args.Settings, Sources: world.args.Sources, Clock: world.clock})
	if err != nil {
		t.Fatal(err)
	}
	defer InstallComputeTierPolicy(&ComputeTierPolicy{Policy: follower.Policy, Current: follower.Current})()
	if err := run(t.Context()); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		t.Fatalf("a run before the first pass: %v", err)
	}
	world.publish(t, 1)
	if err := follower.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context()); !errors.Is(err, errTestPolicyDb) {
		t.Fatalf("a run under a known policy: %v", err)
	}
}

// CACHE-20: the check compute_provider_prices makes unless told otherwise takes each seller's bill from the file an
// operator writes, as it stands at that moment, and the month's charges from the process's own ledger.
func TestComputeProviderPricesReadsTheBillsAnOperatorFiles(t *testing.T) {
	env := &testPolicyEnv{built: true}
	check := computeSellerBillCheck(env)
	bill := check.Bills[computeservice.ComputeProviderIdChutes]
	if bill == nil {
		t.Fatal("Chutes' bill is never read")
	}
	month := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
	if _, err := bill.CachedBill(t.Context(), month); !errors.Is(err, computeservice.ErrComputeSellerBillUnfiled) {
		t.Errorf("an environment with no file: %v", err)
	}
	filed := server.Config.PushSimpleResource(computeservice.ComputeSellerBillFileName,
		[]byte("providers: {chutes: {2026-11: [{model: synthetic/m-tee, cached_tokens: 2000000, cached_usd: 0.18}]}}"))
	defer filed()
	lines, err := bill.CachedBill(t.Context(), month)
	if err != nil || len(lines) != 1 || *lines[0] != (computeservice.ComputeSellerBillLine{ModelId: "synthetic/m-tee", CachedTokens: 2_000_000, CachedNanoUsd: 180_000_000}) {
		t.Errorf("the bill filed since: %v, %v", lines, err)
	}
	if _, err := bill.CachedBill(t.Context(), month.AddDate(0, 1, 0)); err == nil || errors.Is(err, computeservice.ErrComputeSellerBillUnfiled) {
		t.Errorf("a month still to be filed: %v", err)
	}
	if _, err := check.Served(t.Context(), month, month.AddDate(0, 1, 0)); !errors.Is(err, errTestPolicyDb) {
		t.Errorf("the month's charges are not the process's own: %v", err)
	}
}
