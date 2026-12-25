package controller

// The signed compute policy in the processes that list models by it (DESIGN-COMPUTE §5.4's Community builds, QD-1882;
// §48.12, §14.5): the broker's block, the api and the taskworker each follow the newest verified policy with
// sidecar.ComputePolicyFollower, over the store, verifier and serving paths a device uses, and read it from memory.
//
//	api          the price list and the tiers' renewals (ComputeTierPriceListSource)
//	taskworker   compute_provider_prices' build, prune and publication (NewComputeProviderPricesRun)
//	compute      GET /v1/catalog's filter and each TEE call's admission (computehost.HostDeps.Policy)
//
// A process follows only while sidecar.yml's compute gate is enabled, read before each pass and each answer: with the
// gate closed, as it is in every env until the owner opens it, nothing is fetched and no policy is answered. Until a pass confirms the
// policy the price list names no private model, and compute_provider_prices leaves the published catalog as it stands.
//
// No process here installs a TEE provider's production gate (ComputePolicyArgs.TeeEligibility): each waits for its own
// approved verifiers, K-112's two for Chutes, and until one is installed a production policy lists no TEE model.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
)

// The policy's part, which api's route set and taskworker's tasks both name, so a process that runs both follows it
// once.
const InstallPartComputePolicy ProcessInstallPartName = "compute-policy"

// What a process follows the policy with. Each nil takes the process's own.
type ComputePolicyArgs struct {
	// nil: sidecar.DefaultAttestSettings, whose FetchBaseUrls are ur.io's serving paths.
	Settings *sidecar.AttestSettings
	// nil: the settings' serving paths.
	Sources []sidecar.ComputePolicySource
	// nil: sidecar.yml's compute gate.
	Open func(ctx context.Context) bool
	// Under a production policy, until when each TEE provider's own gate passes. nil passes none.
	TeeEligibility computeservice.ComputeCatalogTeeEligibility
	// nil: real time.
	Clock sidecar.Clock
}

// Whether sidecar.yml opens compute here.
func computePolicyOpen(context.Context) bool {
	return server.CurrentSidecarConfig().Service(server.SidecarGateCompute).Enabled()
}

// Follows the policy until ctx ends or the returned stop, which waits for the pass in flight. args may be nil.
func FollowComputePolicy(ctx context.Context, args *ComputePolicyArgs) (*sidecar.ComputePolicyFollower, func(), error) {
	if args == nil {
		args = &ComputePolicyArgs{}
	}
	open := args.Open
	if open == nil {
		open = computePolicyOpen
	}
	follower, err := sidecar.NewComputePolicyFollower(&sidecar.ComputePolicyFollowerArgs{
		Settings: args.Settings,
		Sources:  args.Sources,
		Open:     open,
		Clock:    args.Clock,
		Log:      computePolicyLogger{},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("the compute policy: %w", err)
	}
	followCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.HandleError(func() {
			follower.Run(followCtx)
		})
	}()
	return follower, func() {
		cancel()
		<-done
	}, nil
}

// Follows the policy and installs it for what this process lists private models by (InstallComputeTierPolicy). A
// follower that cannot be built is logged and leaves none installed, so no private model is listed. Answers what
// removes it. args may be nil.
func InstallComputePolicy(ctx context.Context, args *ComputePolicyArgs) func() {
	if args == nil {
		args = &ComputePolicyArgs{}
	}
	follower, stop, err := FollowComputePolicy(ctx, args)
	if err != nil {
		glog.Errorf("[compute]no private model is listed: %v\n", err)
		return func() {}
	}
	remove := InstallComputeTierPolicy(&ComputeTierPolicy{
		Policy:         follower.Policy,
		Current:        follower.Current,
		TeeEligibility: args.TeeEligibility,
	})
	return func() {
		remove()
		stop()
	}
}

// The policy as a part of api's list and of taskworker's.
func ComputePolicyInstallPart() ProcessInstallPart {
	return ProcessInstallPart{Name: InstallPartComputePolicy, Install: func(ctx context.Context) func() {
		return InstallComputePolicy(ctx, nil)
	}}
}

// What compute_provider_prices is built over in the taskworker. Each nil takes the process's own.
type ComputeProviderPricesArgs struct {
	// The process's Env, whose Postgres holds the providers and the catalog. nil: operator's global one.
	Env operator.Env
	// Changes the registry's args before it is built: a test stands its sellers in. nil changes nothing.
	Registry func(args *computeservice.ComputeProviderRegistryArgs) error
	// D-CACHE-25's monthly check of each TEE seller's bill. nil checks the bills an operator files (computeSellerBillCheck).
	CachedPriceCheck *computeservice.ComputeCachedPriceCheckArgs
	// nil: real time.
	Clock sidecar.Clock
	// nil: glog.
	Log sidecar.Logger
}

// compute_provider_prices' run in this process (DESIGN-COMPUTE §14.5), for work.InstallComputeProviderPrices: the
// providers this deployment enables, judged by the policy and gates installed here (InstallComputePolicy), read at each
// run. The registry is given no credentials file: a catalog is read without a provider's key, and the keys stay the
// compute block's alone. A run before the policy is confirmed, or during which it stops being, fails and waits, so a
// taskworker that restarts while the serving path is away takes no model out of the published catalog. args may be nil.
func NewComputeProviderPricesRun(args *ComputeProviderPricesArgs) (work.ComputeProviderPricesRun, error) {
	if args == nil {
		args = &ComputeProviderPricesArgs{}
	}
	env := args.Env
	if env == nil {
		env = operator.GlobalEnv()
	}
	db, err := env.Db()
	if err != nil {
		return nil, fmt.Errorf("compute_provider_prices: %w", err)
	}
	log := args.Log
	if log == nil {
		log = computePolicyLogger{}
	}
	registryArgs := &computeservice.ComputeProviderRegistryArgs{
		Settings: computeTierProviderSettings(),
		Db:       env.Db,
		Policy:   InstalledComputePolicy,
		Clock:    args.Clock,
		Log:      log,
	}
	if args.Registry != nil {
		if err := args.Registry(registryArgs); err != nil {
			return nil, fmt.Errorf("compute_provider_prices: %w", err)
		}
	}
	registry, err := computeservice.NewComputeProviderRegistry(registryArgs)
	if err != nil {
		return nil, fmt.Errorf("compute_provider_prices: %w", err)
	}
	// a process with no metrics still reads prices
	metrics, err := env.Metrics()
	if err != nil {
		metrics = nil
	}
	cachedPriceCheck := args.CachedPriceCheck
	if cachedPriceCheck == nil {
		cachedPriceCheck = computeSellerBillCheck(env)
	}
	job, err := computeservice.NewComputeProviderPricesJob(&computeservice.ComputeProviderPricesJobArgs{
		Registry:         registry,
		Db:               db,
		Policy:           InstalledComputePolicy,
		CurrentPolicy:    installedComputePolicyCurrent,
		TeeEligibility:   installedComputeTeeEligibility,
		Metrics:          metrics,
		Clock:            args.Clock,
		Log:              log,
		CachedPriceCheck: cachedPriceCheck,
	})
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		if err := computePolicyKnown(); err != nil {
			return fmt.Errorf("compute_provider_prices waits, and the published catalog stands: %w", err)
		}
		return job.Run(ctx)
	}, nil
}

// The monthly check over the bills filed in compute_seller_bills.yml, against env's charges. An environment without the
// file checks none.
func computeSellerBillCheck(env operator.Env) *computeservice.ComputeCachedPriceCheckArgs {
	return &computeservice.ComputeCachedPriceCheckArgs{
		Bills: computeservice.ComputeSellerBillsFiled(readComputeSellerBills, nil),
		Served: func(ctx context.Context, start time.Time, end time.Time) ([]*sidecarmodel.ComputeServedCachedTokens, error) {
			return sidecarmodel.ComputeServedCachedTokenSums(env, ctx, start, end)
		},
	}
}

// compute_seller_bills.yml as it is now, so a bill filed since the last run is read at this one.
func readComputeSellerBills(context.Context) ([]byte, error) {
	resource, err := server.Config.SimpleResource(computeservice.ComputeSellerBillFileName)
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, computeservice.ErrComputeSellerBillUnfiled
		}
		return nil, err
	}
	return resource.BytesE()
}

// glog as the follower's and the job's sidecar.Logger.
type computePolicyLogger struct{}

func (self computePolicyLogger) Info(args ...any) {
	glog.Info(args...)
}

func (self computePolicyLogger) Infof(format string, args ...any) {
	glog.Infof(format, args...)
}

func (self computePolicyLogger) Warningf(format string, args ...any) {
	glog.Warningf(format, args...)
}

func (self computePolicyLogger) Errorf(format string, args ...any) {
	glog.Errorf(format, args...)
}

func (self computePolicyLogger) V(level int32) sidecar.Verbose {
	return computePolicyVerbose(glog.V(glog.Level(level)))
}

// glog's verbose level as the logger's sidecar.Verbose.
type computePolicyVerbose glog.Verbose

func (self computePolicyVerbose) Enabled() bool {
	return bool(self)
}

func (self computePolicyVerbose) Info(args ...any) {
	glog.Verbose(self).Info(args...)
}

func (self computePolicyVerbose) Infof(format string, args ...any) {
	glog.Verbose(self).Infof(format, args...)
}
