// This file runs provider egress measurement as host-independent, durable
// taskworker shards rather than as one service assigned to each edge.
package work

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/glog/v2026"
	"github.com/urnetwork/server/v2026/qualityprobe/bandwidth"
	"github.com/urnetwork/server/v2026/qualityprobe/controlplane"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
	"github.com/urnetwork/server/v2026/qualityprobe/fleetprobe"
	"github.com/urnetwork/server/v2026/qualityprobe/ingest"
	"github.com/urnetwork/server/v2026/qualityprobe/prober"
	"github.com/urnetwork/server/v2026/qualityprobe/providertunnel"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/localoperator"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

const (
	defaultProviderEgressProbeShardCount = 4
	// The prober shard registry's slots (model.BeginProberShard).
	maxProviderEgressProbeShardCount = 256
	// The most URL probe shards. They take slots [0, shard_count); the
	// registry's second to last slot is the bandwidth probe's and its last the
	// capability probe's.
	maxProviderUrlProbeShardCount        = maxProviderEgressProbeShardCount - 2
	providerEgressBlackholeSubmitTimeout = 30 * time.Second
	// In-process operator calls one pass runs at once (operator_concurrency).
	// Two 64-worker passes per taskworker, Main's geometry, then run at most 16
	// probe ingest calls against its database pool at once.
	defaultProviderEgressOperatorConcurrency = 8
)

// Admission refusal is not task cancellation or a successful empty pass.
var errProviderEgressBlackholeAdmissionBudget = errors.New("insufficient remaining task budget for blackhole admission")

// ProviderEgressProbeBatchArgs bounds one URL worker pool. Deprecated fields
// remain decodable while pending task snapshots are replaced.
type ProviderEgressProbeBatchArgs struct {
	Limit int `json:"limit" yaml:"limit"`
	// Concurrency bounds providers with open tunnels. Every URL turn releases
	// its worker before durable success/failure pacing begins.
	Concurrency         int  `json:"concurrency" yaml:"concurrency"`
	ProbeTimeoutSeconds int  `json:"probe_timeout_seconds" yaml:"probe_timeout_seconds"`
	AllDestinations     bool `json:"all_destinations,omitempty" yaml:"all_destinations"`
	// Legacy durable spelling for a blackhole tunnel's shared cold-start
	// window. It adds no echo request. Full uses ProbeTimeoutSeconds instead.
	IpEchoTimeoutSeconds    int  `json:"ip_echo_timeout_seconds,omitempty" yaml:"ip_echo_timeout_seconds"`
	Bandwidth               bool `json:"bandwidth,omitempty" yaml:"bandwidth"`
	BandwidthTimeoutSeconds int  `json:"bandwidth_timeout_seconds,omitempty" yaml:"bandwidth_timeout_seconds"`
	// Both zero copy default limit values into a fresh task/probe-kind owner.
	// A positive pair selects explicit limits for that same private owner.
	TransportBudgetByteCount connect.ByteCount `json:"transport_budget_byte_count,omitempty" yaml:"transport_budget_byte_count"`
	TransportBudgetCount     int               `json:"transport_budget_count,omitempty" yaml:"transport_budget_count"`
}

// ProviderEgressProbeArgs is the complete, durable description of one shard
// pass. The task system is the deployment unit: any taskworker can claim these
// arguments, and no edge host owns a shard.
type ProviderEgressProbeArgs struct {
	ShardIndex       int                           `json:"shard_index"`
	ShardCount       int                           `json:"shard_count"`
	IdleDelaySeconds int                           `json:"idle_delay_seconds"`
	MaxTimeSeconds   int                           `json:"max_time_seconds"`
	UrlProbe         *ProviderEgressProbeBatchArgs `json:"url_probe,omitempty"`
	// Deprecated task snapshots; the production runner only uses UrlProbe.
	Full            ProviderEgressProbeBatchArgs `json:"full"`
	Blackhole       ProviderEgressProbeBatchArgs `json:"blackhole"`
	APIURL          string                       `json:"api_url"`
	PlatformURL     string                       `json:"platform_url"`
	PublicAPIURL    string                       `json:"public_api_url,omitempty"`
	BandwidthCDNURL string                       `json:"bandwidth_cdn_url,omitempty"`
	// LoadAttempts, LoadRetryMeanIntervalSeconds and TunnelRecreateAttempts
	// are the load rules of GEOMAP §11.3, passed through to every run and
	// check: how many tries a load gets, the mean of the random spacing
	// between them, and how often one run may re-create a tunnel that died
	// under it.
	LoadAttempts                 int `json:"load_attempts"`
	LoadRetryMeanIntervalSeconds int `json:"load_retry_mean_interval_seconds"`
	TunnelRecreateAttempts       int `json:"tunnel_recreate_attempts"`
	// The config version that wrote this snapshot, and when. It is not pass
	// geometry; it orders snapshots written by taskworkers on different
	// configs (provider_url_probe_geometry.go).
	ConfigStamp
	// The dark and batch-guard rules, snapshotted with the rest; the api
	// reads the same keys from the same file at ingest.
	model.ProviderEgressRules
}

// ProviderEgressProbeResult records enough of the pass to drive its successor
// and diagnose whether useful work happened.
type ProviderEgressProbeResult struct {
	Backlog        bool `json:"backlog"`
	UrlDue         int  `json:"url_due"`
	UrlNotMeasured int  `json:"url_not_measured"`
	// An older config left a newer geometry to newer instances: the post-step
	// reschedules the same arguments.
	HandedBack bool `json:"handed_back,omitempty"`
	// Deprecated result fields for existing task snapshots and diagnostics.
	Full                  bool `json:"full"`
	Stale                 bool `json:"stale"`
	FullDue               int  `json:"full_due"`
	BlackholeDue          int  `json:"blackhole_due"`
	Attempted             int  `json:"attempted"`
	Submitted             int  `json:"submitted"`
	Failed                int  `json:"failed"`
	FullNotMeasured       int  `json:"full_not_measured"`
	FullGuardTripped      bool `json:"full_guard_tripped"`
	Checked               int  `json:"checked"`
	Dark                  int  `json:"dark"`
	TunnelFailed          int  `json:"tunnel_failed"`
	BlackholeNotMeasured  int  `json:"blackhole_not_measured"`
	BlackholeGuardTripped int  `json:"blackhole_guard_tripped"`
}

// Deployment settings are snapshotted into each task's durable arguments.
type providerEgressProbeSettings struct {
	Enabled          bool                          `yaml:"enabled"`
	ShardCount       int                           `yaml:"shard_count"`
	IdleDelaySeconds int                           `yaml:"idle_delay_seconds"`
	MaxTimeSeconds   int                           `yaml:"max_time_seconds"`
	APIURL           string                        `yaml:"api_url"`
	PlatformURL      string                        `yaml:"platform_url"`
	PublicAPIURL     string                        `yaml:"public_api_url"`
	BandwidthCDNURL  string                        `yaml:"bandwidth_cdn_url"`
	UrlProbe         *ProviderEgressProbeBatchArgs `yaml:"url_probe"`
	// Placement only, never a task argument: URL workers one taskworker
	// instance may run across all of its shard passes. A change does not make
	// pending pass snapshots stale.
	InstanceUrlConcurrency int `yaml:"instance_url_concurrency"`
	// Placement only, never a task argument: how this instance reaches the
	// operator ingest (due claims, attempts, health, blackhole checks, pins and
	// the destination pool). Empty, the default, or "http" uses the public
	// operator API with its vault ingest secret, as the taskworker always has;
	// "local" opts in to calling the controller in-process, with no API
	// request. Read at each pass's start.
	OperatorTransport string `yaml:"operator_transport"`
	// Placement only, never a task argument: how many operator calls one pass
	// runs at once in-process (operator_transport: local). Over the API those
	// calls held the API fleet's database connections; in-process they hold
	// this taskworker's, which every other task shares, so the pass's workers
	// must not be able to take the pool. Each pass owns its own slots, and a
	// call beyond them waits for one within its 30-second call bound. Read at
	// each pass's start.
	OperatorConcurrency int `yaml:"operator_concurrency"`
	// Deprecated config inputs retained while old task snapshots retire.
	Full                         ProviderEgressProbeBatchArgs `yaml:"full"`
	Blackhole                    ProviderEgressProbeBatchArgs `yaml:"blackhole"`
	LoadAttempts                 int                          `yaml:"load_attempts"`
	LoadRetryMeanIntervalSeconds int                          `yaml:"load_retry_mean_interval_seconds"`
	TunnelRecreateAttempts       int                          `yaml:"tunnel_recreate_attempts"`
	model.ProviderEgressRules    `yaml:",inline"`
}

// Built-in values keep non-main environments usable when no override exists.
// The load rules are the prober module's own defaults, so the two cannot
// drift apart unnoticed.
func defaultProviderEgressProbeSettings(domain string) providerEgressProbeSettings {
	apiURL := "https://api." + domain
	return providerEgressProbeSettings{
		Enabled:          true,
		ShardCount:       defaultProviderEgressProbeShardCount,
		IdleDelaySeconds: 5,
		MaxTimeSeconds:   15 * 60,
		APIURL:           apiURL,
		PlatformURL:      "wss://connect." + domain,
		PublicAPIURL:     apiURL,
		BandwidthCDNURL:  bandwidth.CdnTestUrl,
		UrlProbe: &ProviderEgressProbeBatchArgs{
			Limit:               8,
			Concurrency:         8,
			ProbeTimeoutSeconds: 60,
		},
		InstanceUrlConcurrency: defaultProviderUrlProbeInstanceConcurrency,
		OperatorConcurrency:    defaultProviderEgressOperatorConcurrency,
		Full: ProviderEgressProbeBatchArgs{
			Limit: 8,
			// one round: every provider of a batch waits out its retries
			// at the same time rather than in turn
			Concurrency:             8,
			ProbeTimeoutSeconds:     60,
			AllDestinations:         false,
			Bandwidth:               true,
			BandwidthTimeoutSeconds: int(bandwidth.DefaultTimeout / time.Second),
		},
		Blackhole: ProviderEgressProbeBatchArgs{
			Limit:                250,
			Concurrency:          fleetprobe.DefaultBlackholeConcurrency,
			ProbeTimeoutSeconds:  15,
			IpEchoTimeoutSeconds: int(egresshealth.DefaultIpEchoTimeout / time.Second),
		},
		LoadAttempts:                 egresshealth.DefaultLoadAttempts,
		LoadRetryMeanIntervalSeconds: int(egresshealth.DefaultLoadRetryMeanInterval / time.Second),
		TunnelRecreateAttempts:       egresshealth.DefaultTunnelRecreateAttempts,
		ProviderEgressRules:          model.DefaultProviderEgressRules(),
	}
}

// Batch bounds prevent an invalid worker pool or unbounded request deadline.
func validateProviderEgressProbeBatchArgs(name string, args ProviderEgressProbeBatchArgs) error {
	if args.Limit < 1 {
		return fmt.Errorf("provider egress probe %s limit must be positive", name)
	}
	if args.Concurrency < 1 {
		return fmt.Errorf("provider egress probe %s concurrency must be positive", name)
	}
	if name == "blackhole" {
		// Keep the original sixteen-cohort worker bound independent of result
		// retention: allowing more slow-tail metadata does not authorize more
		// simultaneous tunnels or change the probe's credit geometry.
		// Divide instead of multiplying to keep malformed large settings from
		// overflowing the bound.
		if (args.Concurrency-1)/providerEgressBlackholeWorkerCohorts >= args.Limit {
			return fmt.Errorf("provider egress probe blackhole concurrency exceeds %d worker cohorts", providerEgressBlackholeWorkerCohorts)
		}
	} else if args.Limit < args.Concurrency {
		return fmt.Errorf("provider egress probe %s concurrency must be in [1,limit]", name)
	}
	if args.ProbeTimeoutSeconds < 1 {
		return fmt.Errorf("provider egress probe %s timeout must be positive", name)
	}
	if args.Bandwidth && args.BandwidthTimeoutSeconds < 1 {
		return fmt.Errorf("provider egress probe %s bandwidth timeout must be positive when bandwidth is enabled", name)
	}
	if args.TransportBudgetByteCount < 0 || args.TransportBudgetCount < 0 ||
		(args.TransportBudgetByteCount == 0) != (args.TransportBudgetCount == 0) {
		return fmt.Errorf("provider egress probe %s transport budget byte/count limits must both be zero or both be positive", name)
	}
	return nil
}

// A full run's health geometry: the shared cold window is its probe timeout, each load
// attempt the smaller of that and the module's per-request floor, with the
// load rules the arguments carry.
func providerEgressFullHealthOptions(args *ProviderEgressProbeArgs) egresshealth.Options {
	probeTimeout := time.Duration(args.Full.ProbeTimeoutSeconds) * time.Second
	options := fleetprobe.EgressHealthOptions(probeTimeout, args.Full.AllDestinations)
	options.LoadAttempts = args.LoadAttempts
	options.LoadRetryMeanInterval = time.Duration(args.LoadRetryMeanIntervalSeconds) * time.Second
	options.TunnelRecreateAttempts = args.TunnelRecreateAttempts
	return options
}

// One full provider's bounded sampled work, cold generations and tunnel open.
func providerEgressFullRunBudget(args *ProviderEgressProbeArgs) time.Duration {
	fullOptions := providerEgressFullHealthOptions(args)
	loads := egresshealth.SampleTargetPerRun() + egresshealth.MaxSampledCanaries
	probeTimeout := time.Duration(args.Full.ProbeTimeoutSeconds) * time.Second
	full := fullOptions.RunBudget(loads) + probeTimeout

	return full
}

// One blackhole provider's retry schedule, shared cold windows and tunnel open.
func providerEgressBlackholeCheckBudget(args *ProviderEgressProbeArgs) time.Duration {
	checkOptions := egresshealth.Options{
		PerRequestTimeout:      time.Duration(args.Blackhole.ProbeTimeoutSeconds) * time.Second,
		ColdStartTimeout:       time.Duration(args.Blackhole.IpEchoTimeoutSeconds) * time.Second,
		LoadAttempts:           args.LoadAttempts,
		LoadRetryMeanInterval:  time.Duration(args.LoadRetryMeanIntervalSeconds) * time.Second,
		TunnelRecreateAttempts: args.TunnelRecreateAttempts,
	}
	return checkOptions.RunBudget(egresshealth.BlackholeSampleSize) +
		max(checkOptions.PerRequestTimeout, checkOptions.ColdStartTimeout)
}

// The argument floor covers one full provider and one check, not an entire
// selected multi-wave batch. Serial/no-full admission also reserves publication
// and any selected serial full waves against the actual remaining task lease.
func providerEgressProbeMinMaxTime(args *ProviderEgressProbeArgs) time.Duration {
	return providerEgressFullRunBudget(args) + providerEgressBlackholeCheckBudget(args)
}

// Every invariant of one argument snapshot, whether it came from settings or a
// durable row: shard geometry, deadlines, endpoints, the load and dark rules,
// the health sampler's per-request floor, and a max time that covers a run.
func validateProviderEgressProbeArgsConfig(args *ProviderEgressProbeArgs) error {
	if args.UrlProbe != nil {
		return validateProviderUrlProbeArgs(args)
	}
	if args.ShardCount < 1 || maxProviderUrlProbeShardCount < args.ShardCount {
		return fmt.Errorf("provider egress probe shard_count must be in [1,%d] (got %d)", maxProviderUrlProbeShardCount, args.ShardCount)
	}
	if args.IdleDelaySeconds < 1 || args.MaxTimeSeconds < 1 {
		return fmt.Errorf("provider egress probe idle delay and max time must be positive")
	}
	if strings.TrimSpace(args.APIURL) == "" || strings.TrimSpace(args.PlatformURL) == "" {
		return fmt.Errorf("provider egress probe api_url and platform_url are required")
	}
	if err := validateProviderEgressProbeBatchArgs("full", args.Full); err != nil {
		return err
	}
	if err := validateProviderEgressProbeBatchArgs("blackhole", args.Blackhole); err != nil {
		return err
	}
	if args.Full.IpEchoTimeoutSeconds != 0 {
		return fmt.Errorf("provider egress probe full.ip_echo_timeout_seconds must be unset: a full run's warm-up is its probe timeout")
	}
	if args.Blackhole.IpEchoTimeoutSeconds < 1 {
		return fmt.Errorf("provider egress probe blackhole.ip_echo_timeout_seconds must be positive")
	}
	if args.LoadAttempts < 1 || args.LoadRetryMeanIntervalSeconds < 1 || args.TunnelRecreateAttempts < 1 {
		return fmt.Errorf("provider egress probe load_attempts, load_retry_mean_interval_seconds and tunnel_recreate_attempts must be positive")
	}
	if err := args.ProviderEgressRules.Validate(); err != nil {
		return err
	}
	if options := providerEgressFullHealthOptions(args); options.PerRequestTimeout < egresshealth.DefaultPerRequestTimeout {
		return fmt.Errorf(
			"provider egress probe full timeout %s leaves %s per health request, below the %s minimum",
			time.Duration(args.Full.ProbeTimeoutSeconds)*time.Second,
			options.PerRequestTimeout,
			egresshealth.DefaultPerRequestTimeout,
		)
	}
	if minMaxTime := providerEgressProbeMinMaxTime(args); time.Duration(args.MaxTimeSeconds)*time.Second < minMaxTime {
		return fmt.Errorf(
			"provider egress probe max_time_seconds %d is shorter than one full run and one blackhole check at these load rules (%d)",
			args.MaxTimeSeconds,
			int64((minMaxTime+time.Second-1)/time.Second),
		)
	}
	return nil
}

// Every deployment-level invariant is applied to one settings snapshot.
func (self providerEgressProbeSettings) validate() error {
	if !self.Enabled {
		return nil
	}
	if self.UrlProbe != nil && self.InstanceUrlConcurrency < 1 {
		return fmt.Errorf("URL probe instance_url_concurrency must be positive")
	}
	switch self.OperatorTransport {
	case "", providerEgressOperatorLocal, providerEgressOperatorHttp:
	default:
		return fmt.Errorf("provider egress probe operator_transport must be %q or %q", providerEgressOperatorLocal, providerEgressOperatorHttp)
	}
	// whatever the transport, so switching to local cannot meet a bound that
	// was never checked
	if self.OperatorConcurrency < 1 {
		return fmt.Errorf("provider egress probe operator_concurrency must be positive")
	}
	return validateProviderEgressProbeArgsConfig(providerEgressProbeArgs(self, 0))
}

// The optional environment resource overlays defaults and is validated before
// any task is scheduled from it.
func loadProviderEgressProbeSettings() (providerEgressProbeSettings, error) {
	domain, err := server.Domain()
	if err != nil {
		return providerEgressProbeSettings{}, err
	}
	settings := defaultProviderEgressProbeSettings(domain)
	resource, err := server.Config.SimpleResource(model.ProviderEgressProbeResourceName)
	if err != nil && !errors.Is(err, server.ErrResourceNotFound) {
		return providerEgressProbeSettings{}, err
	}
	if err == nil {
		if err := resource.UnmarshalYamlE(&settings); err != nil {
			return providerEgressProbeSettings{}, err
		}
	}
	if err := settings.validate(); err != nil {
		return providerEgressProbeSettings{}, err
	}
	return settings, nil
}

// Package-level seams keep scheduling and lifecycle tests deterministic. They
// are immutable in production; tests replace and restore them without running
// real provider tunnels.
var getProviderEgressProbeSettings = loadProviderEgressProbeSettings
var executeProviderEgressProbe = runProviderEgressProbe

// One task argument snapshot contains everything needed to repeat its index.
func providerEgressProbeArgs(
	settings providerEgressProbeSettings,
	shardIndex int,
) *ProviderEgressProbeArgs {
	rules := settings.ProviderEgressRules
	rules.DarkBackoffSeconds = append([]int(nil), settings.DarkBackoffSeconds...)
	var urlProbe *ProviderEgressProbeBatchArgs
	if settings.UrlProbe != nil {
		batch := *settings.UrlProbe
		urlProbe = &batch
	}
	return &ProviderEgressProbeArgs{
		ShardIndex:                   shardIndex,
		ShardCount:                   settings.ShardCount,
		IdleDelaySeconds:             settings.IdleDelaySeconds,
		MaxTimeSeconds:               settings.MaxTimeSeconds,
		UrlProbe:                     urlProbe,
		Full:                         settings.Full,
		Blackhole:                    settings.Blackhole,
		APIURL:                       settings.APIURL,
		PlatformURL:                  settings.PlatformURL,
		PublicAPIURL:                 settings.PublicAPIURL,
		BandwidthCDNURL:              settings.BandwidthCDNURL,
		LoadAttempts:                 settings.LoadAttempts,
		LoadRetryMeanIntervalSeconds: settings.LoadRetryMeanIntervalSeconds,
		TunnelRecreateAttempts:       settings.TunnelRecreateAttempts,
		ProviderEgressRules:          rules,
	}
}

// Every index in the configured geometry receives one argument snapshot.
func allProviderEgressProbeArgs(settings providerEgressProbeSettings) []*ProviderEgressProbeArgs {
	args := make([]*ProviderEgressProbeArgs, 0, settings.ShardCount)
	for shardIndex := range settings.ShardCount {
		args = append(args, providerEgressProbeArgs(settings, shardIndex))
	}
	return args
}

// ScheduleProviderEgressProbeTasks ensures every configured shard has exactly
// one pending task. RunOnce makes repeated initialization idempotent, and an
// existing row keeps its arguments. While a newer config's geometry is live in
// a configured shard, the shard set is that config's and nothing is scheduled.
// A config that disables probing schedules no shard and seeds its disabled
// marker instead (provider_url_probe_disabled.go).
func ScheduleProviderEgressProbeTasks(clientSession *session.ClientSession, tx server.PgTx) {
	settings, err := getProviderEgressProbeSettings()
	server.Raise(err)
	now := server.NowUtc()
	if !settings.Enabled {
		scheduleProviderEgressProbeDisabledAt(clientSession, tx, &ProviderEgressProbeDisabledArgs{ConfigStamp: newConfigStamp(now)}, now)
		return
	}
	if _, newerGenerationLive := readProviderEgressProbeShardRowsInTx(clientSession.Ctx, tx, settings.ShardCount, now); newerGenerationLive {
		return
	}
	for _, args := range allProviderEgressProbeArgs(settings) {
		scheduleProviderEgressProbeAt(clientSession, tx, stampProviderEgressProbeArgs(args, now), now)
	}
}

// Recreates each configured shard that has no pending row, stamped from this
// instance's settings and due at once, so a shard lost since the last
// taskworker start returns after the next pass of any other shard. A row that
// exists, claimed or waiting, keeps its arguments, run time and backoff.
//
// It runs in a read committed transaction of its own after a pass's
// finishing transaction commits, so it holds no shard's key but the ones it
// inserts. Rows are found by a plain snapshot read first, so a row that a
// pass is finishing counts as present and is never waited on. Only keys
// missing from the snapshot are inserted, in shard order; an insert can wait
// only for another writer inserting the same key, the startup schedule or
// another recreation, and those take keys in shard order too, so the waits
// form no cycle. While a newer config's geometry is live in a configured
// shard, the shard set is that config's and nothing is recreated.
func ensureProviderEgressProbeShardsInTx(
	clientSession *session.ClientSession,
	tx server.PgTx,
	settings providerEgressProbeSettings,
	now time.Time,
) {
	presentShardIndexes, newerGenerationLive := readProviderEgressProbeShardRowsInTx(clientSession.Ctx, tx, settings.ShardCount, now)
	if newerGenerationLive {
		return
	}
	for _, args := range allProviderEgressProbeArgs(settings) {
		if presentShardIndexes[args.ShardIndex] {
			continue
		}
		scheduled, _ := task.ScheduleTaskInTxIfAbsent(
			tx,
			ProviderEgressProbe,
			stampProviderEgressProbeArgs(args, now),
			clientSession,
			providerEgressProbeRunOnce(args.ShardIndex),
			task.RunAt(now),
			task.MaxTime(time.Duration(args.MaxTimeSeconds)*time.Second),
		)
		if scheduled {
			glog.Infof("[egress]recreated missing provider egress probe shard %d/%d\n", args.ShardIndex, args.ShardCount)
		}
	}
}

// ProviderEgressProbeTaskFunctionNames is the canonical pending-task surface
// owned by the probe subsystem. Deriving the name from the registered function
// prevents disabled cleanup from drifting away from task serialization.
func ProviderEgressProbeTaskFunctionNames() []string {
	return []string{
		task.NewTaskTarget(ProviderEgressProbe).TargetFunctionName(),
	}
}

// RemoveDisabledProviderEgressProbeTasks removes recurring rows left by an
// enabled deployment after probing is disabled. Claims are deliberately not a
// barrier: the task reaper deletes every matching row, so stale and actively
// leased generations cannot perpetuate themselves through their post hook.
// An older config does not disable a newer config's live geometry: while one
// is pending, every row stays, and this config's own rows retire as their
// passes are claimed.
func RemoveDisabledProviderEgressProbeTasks(ctx context.Context, tx server.PgTx) int64 {
	settings, err := getProviderEgressProbeSettings()
	server.Raise(err)
	if settings.Enabled {
		return 0
	}
	if _, newerGenerationLive := readProviderEgressProbeShardRowsInTx(ctx, tx, maxProviderEgressProbeShardCount, server.NowUtc()); newerGenerationLive {
		return 0
	}
	var removedCount int64
	for _, functionName := range ProviderEgressProbeTaskFunctionNames() {
		removedCount += task.RemovePendingTasksForFunctionInTx(ctx, tx, functionName)
	}
	return removedCount
}

// The run-once key is shard-index stable so initialization and post scheduling
// cannot create duplicate owners for one slice.
func providerEgressProbeRunOnce(shardIndex int) *task.RunOnceOption {
	return task.RunOnce("provider_egress_probe", shardIndex)
}

// Schedules one shard's pass, merging into a pending row of its key.
func scheduleProviderEgressProbeAt(
	clientSession *session.ClientSession,
	tx server.PgTx,
	args *ProviderEgressProbeArgs,
	runAt time.Time,
) {
	task.ScheduleTaskInTx(
		tx,
		ProviderEgressProbe,
		args,
		clientSession,
		providerEgressProbeRunOnce(args.ShardIndex),
		task.RunAt(runAt),
		task.MaxTime(time.Duration(args.MaxTimeSeconds)*time.Second),
	)
}

// Persisted arguments are revalidated before any network work begins.
func validateProviderEgressProbeArgs(args *ProviderEgressProbeArgs) error {
	if args == nil {
		return fmt.Errorf("provider egress probe args are required")
	}
	if args.ShardIndex < 0 || args.ShardCount <= args.ShardIndex {
		return fmt.Errorf("provider egress probe shard %d/%d is invalid", args.ShardIndex, args.ShardCount)
	}
	return validateProviderEgressProbeArgsConfig(args)
}

// Current settings are read once at task entry. A failed immutable snapshot
// otherwise never reaches Post and can keep retrying an obsolete capacity,
// endpoint or guard configuration forever. This comparison does not mutate or
// cancel in-flight work; Stale success lets the existing same-key Post retire it.
func providerEgressProbeArgsMatchSettings(args *ProviderEgressProbeArgs, settings providerEgressProbeSettings) bool {
	return args.ShardCount == settings.ShardCount &&
		args.IdleDelaySeconds == settings.IdleDelaySeconds &&
		args.MaxTimeSeconds == settings.MaxTimeSeconds &&
		providerUrlProbeBatchMatches(args.UrlProbe, settings.UrlProbe) &&
		args.Full == settings.Full && args.Blackhole == settings.Blackhole &&
		args.APIURL == settings.APIURL && args.PlatformURL == settings.PlatformURL &&
		args.PublicAPIURL == settings.PublicAPIURL && args.BandwidthCDNURL == settings.BandwidthCDNURL &&
		args.LoadAttempts == settings.LoadAttempts &&
		args.LoadRetryMeanIntervalSeconds == settings.LoadRetryMeanIntervalSeconds &&
		args.TunnelRecreateAttempts == settings.TunnelRecreateAttempts &&
		args.UrlProbeResultVersion == settings.UrlProbeResultVersion &&
		args.UrlSuccessIntervalSeconds == settings.UrlSuccessIntervalSeconds &&
		args.UrlFailureIntervalSeconds == settings.UrlFailureIntervalSeconds &&
		args.DarkConsecutiveFailures == settings.DarkConsecutiveFailures &&
		args.DarkMinimumSpanSeconds == settings.DarkMinimumSpanSeconds &&
		slices.Equal(args.DarkBackoffSeconds, settings.DarkBackoffSeconds) &&
		args.DarkBatchGuard == settings.DarkBatchGuard &&
		args.DarkBatchGuardMinChecks == settings.DarkBatchGuardMinChecks &&
		args.RunBatchGuard == settings.RunBatchGuard &&
		args.RunBatchGuardMinRuns == settings.RunBatchGuardMinRuns &&
		args.CityConfidentRadiusKm == settings.CityConfidentRadiusKm
}

// ProviderEgressProbe runs one bounded shard batch. A configuration snapshot
// change makes an old task a no-op; its post-step replaces it with current args.
func ProviderEgressProbe(
	args *ProviderEgressProbeArgs,
	clientSession *session.ClientSession,
) (*ProviderEgressProbeResult, error) {
	settings, err := getProviderEgressProbeSettings()
	if err != nil {
		return nil, err
	}
	// An older config does not judge a newer config's live geometry, including
	// its enablement: the post-step reschedules it unchanged for the instances
	// configured with it.
	if providerEgressProbeHandsBack(clientSession.Ctx, args, settings, server.NowUtc()) {
		configHandbacks.WithLabelValues("provider_egress_probe").Inc()
		return &ProviderEgressProbeResult{HandedBack: true}, nil
	}
	// A disabled deployment may still have an old claimed row in a worker's
	// input batch. Retire it before touching its arguments or the execution
	// path, which is where identity, Vault credentials, and network clients are
	// acquired.
	if !settings.Enabled {
		return &ProviderEgressProbeResult{Stale: true}, nil
	}
	// Old persisted snapshots never enter either their former worker geometry
	// or a retry loop caused by the new policy validator. Post replaces the
	// same logical shard owner with the current explicit URL arguments.
	if args != nil && ((settings.UrlProbe != nil && args.UrlProbe == nil) ||
		args.UrlProbeResultVersion != settings.UrlProbeResultVersion) {
		return &ProviderEgressProbeResult{Stale: true}, nil
	}
	// a durable snapshot written before the load and dark rules were part of
	// the arguments is a stale generation, not an invalid configuration:
	// retiring it lets its post-step write the current snapshot, where
	// failing it would retry the old arguments forever
	if args != nil && args.LoadAttempts == 0 && args.DarkConsecutiveFailures == 0 {
		return &ProviderEgressProbeResult{Stale: true}, nil
	}
	if err := validateProviderEgressProbeArgs(args); err != nil {
		return nil, err
	}
	if settings.ShardCount <= args.ShardIndex || !providerEgressProbeArgsMatchSettings(args, settings) {
		return &ProviderEgressProbeResult{Stale: true}, nil
	}
	// Task MaxTime cancels the session with a timer but does not set a
	// context deadline. The probe's bounded cohort admission needs the
	// deadline to reserve check and publication time; an earlier parent
	// deadline or cancellation still wins.
	probeCtx, cancelProbe := context.WithTimeout(clientSession.Ctx, time.Duration(args.MaxTimeSeconds)*time.Second)
	defer cancelProbe()
	result, err := executeProviderEgressProbe(probeCtx, args)
	if providerEgressProbeUnfundedOnly(err) {
		err = task.WithRetryDelay(err, time.Duration(args.IdleDelaySeconds)*time.Second)
	}
	return result, err
}

// ProviderEgressProbePost checkpoints one batch before scheduling its
// successor. Backlog drains immediately; a partial batch waits its idle cadence.
// A handed-back pass keeps its newer arguments; otherwise the successor takes
// this instance's settings, stamped with its config version. It writes only
// its own shard's key, whose claimed row the finishing transaction deleted.
func ProviderEgressProbePost(
	args *ProviderEgressProbeArgs,
	result *ProviderEgressProbeResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	settings, err := getProviderEgressProbeSettings()
	if err != nil {
		return err
	}
	now := server.NowUtc()
	// The handed-back arguments wait their own idle cadence, so an instance
	// configured with them can claim the shard, and keep the fields this
	// build does not decode.
	if result != nil && result.HandedBack && args != nil {
		runAt := now.Add(time.Duration(max(1, args.IdleDelaySeconds)) * time.Second)
		rescheduleHandedBackTaskInTx(clientSession, tx, providerEgressProbeRunOnce(args.ShardIndex), runAt, func() {
			scheduleProviderEgressProbeAt(clientSession, tx, args, runAt)
		})
		return nil
	}
	if !settings.Enabled {
		return nil
	}
	if args == nil || args.ShardIndex < 0 || settings.ShardCount <= args.ShardIndex {
		return nil
	}

	nextArgs := stampProviderEgressProbeArgs(providerEgressProbeArgs(settings, args.ShardIndex), now)
	runAt := now
	if !result.Stale && !result.Backlog && !result.Full {
		runAt = runAt.Add(time.Duration(nextArgs.IdleDelaySeconds) * time.Second)
	}
	scheduleProviderEgressProbeAt(clientSession, tx, nextArgs, runAt)
	return nil
}

// The registered post-step: ProviderEgressProbePost in the finishing
// transaction, then, once that commits, the startup schedule again for missing
// rows only, so a shard lost since the last taskworker start returns without
// a restart. A handed-back pass recreates nothing. A recreation that fails or
// never runs loses nothing that the next pass's post-step does not repeat.
func ProviderEgressProbeCommitPost(
	args *ProviderEgressProbeArgs,
	result *ProviderEgressProbeResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) ([]server.PostFunction, error) {
	if err := ProviderEgressProbePost(args, result, clientSession, tx); err != nil {
		return nil, err
	}
	if result != nil && result.HandedBack {
		return nil, nil
	}
	// The post's session ends with the post; the recreation keeps only its values.
	ctx := context.WithoutCancel(clientSession.Ctx)
	return []server.PostFunction{func() any {
		recreateMissingProviderEgressProbeShards(ctx)
		return nil
	}}, nil
}

// The probe's task target as the taskworker registers it.
func NewProviderEgressProbeTaskTarget() *task.TaskTarget[*ProviderEgressProbeArgs, *ProviderEgressProbeResult] {
	return task.NewTaskTargetWithCommitPost(ProviderEgressProbe, ProviderEgressProbeCommitPost)
}

// One bounded recreation, after a finishing transaction committed.
func recreateMissingProviderEgressProbeShards(ctx context.Context) {
	settings, err := getProviderEgressProbeSettings()
	if err != nil || !settings.Enabled {
		return
	}
	recreateCtx, cancel := context.WithTimeout(ctx, task.DefaultTaskFinalizeTimeout)
	defer cancel()
	clientSession := session.NewLocalClientSession(recreateCtx, "0.0.0.0:0", nil)
	defer clientSession.Cancel()
	server.Tx(recreateCtx, func(tx server.PgTx) {
		ensureProviderEgressProbeShardsInTx(clientSession, tx, settings, server.NowUtc())
	}, server.TxReadCommitted)
}

// The transports a pass's operator calls may take (operator_transport).
const (
	providerEgressOperatorLocal = "local"
	providerEgressOperatorHttp  = "http"
)

// A pass's operator calls use the public operator API, authenticated with the
// vault's ingest secret, unless operator_transport opts in to "local": the
// taskworker already holds the database the API handlers write, so it can run
// them in-process through the same controller code (server/localoperator),
// with the HTTP client's 30-second request bound per call, at most
// operator_concurrency at once, and no API request, secret or encoding. Empty
// is "http", so a deployment without the key keeps the API; the standalone
// egress-prober always uses it.
func newProviderEgressOperatorForSettings(args *ProviderEgressProbeArgs, settings providerEgressProbeSettings) (ingest.Operator, error) {
	switch transport := settings.OperatorTransport; transport {
	case providerEgressOperatorLocal:
		// this pass's own slots, never shared with another pass
		operator, err := newLocalProviderEgressOperator(args.ShardIndex, args.ShardCount, providerEgressControlPlaneTimeout, settings.OperatorConcurrency)
		if err != nil {
			return nil, err
		}
		return operator, nil
	case "", providerEgressOperatorHttp:
		operatorSecret, err := readProviderEgressOperatorSecret()
		if err != nil {
			return nil, err
		}
		return &ingest.Client{
			ServerUrl:      args.APIURL,
			OperatorSecret: operatorSecret,
			ShardIndex:     args.ShardIndex,
			ShardCount:     args.ShardCount,
			Http:           controlplane.NewHTTPClient(providerEgressControlPlaneTimeout),
		}, nil
	default:
		return nil, fmt.Errorf("provider egress probe operator_transport %q is not %q or %q", transport, providerEgressOperatorLocal, providerEgressOperatorHttp)
	}
}

// Package-level seams like executeProviderEgressProbe: immutable in
// production, replaced by tests that must observe every operator call or what
// a pass's settings give the in-process operator.
var newProviderEgressOperator = newProviderEgressOperatorForSettings
var newLocalProviderEgressOperator = localoperator.New

// The ingest credential stays in Vault and is never copied into task JSON.
func readProviderEgressOperatorSecret() (string, error) {
	resource, err := server.Vault.SimpleResource("provider_egress.yml")
	if err != nil {
		return "", err
	}
	values := resource.String("ingest_secret")
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", fmt.Errorf("provider_egress.yml must contain one non-empty ingest_secret")
	}
	return values[0], nil
}

// Legacy URL derivation for the ignored FullOptions compatibility field. This
// never adds an operator request to the randomized sample.
func providerEgressIpEchoUrl(args *ProviderEgressProbeArgs) string {
	if strings.TrimSpace(args.PublicAPIURL) != "" {
		return fleetprobe.IpEchoUrl(args.PublicAPIURL)
	}
	return fleetprobe.IpEchoUrl(args.APIURL)
}

// One immutable pass owns the API operations and bounded batch runners used by
// a shard task. The explicit boundaries make it deterministic to prove that
// the two independent probe schedules cannot starve each other when one fails.
// It is safe for concurrent use after construction.
type providerEgressProbePass struct {
	// Production uses one paced URL scheduler; legacy diagnostic lanes remain
	// available only to compatibility callers.
	urlProbes    bool
	readiness    *providerEgressProbeReadiness
	blackholeDue func(context.Context, int) ([]ingest.DueProvider, error)
	fullDue      func(context.Context, int) ([]ingest.DueProvider, error)
	loadPins     func(context.Context) (map[string][]string, error)
	// loadPool fetches the pass's destination pool: one the prober can run, or
	// an error saying why there is none. There is no built-in table to fall
	// back to: a pass without a pool measures no destination, and every fetch
	// is counted by result in urnetwork_egress_probe_pool_fetches_total.
	loadPool func(context.Context) (*egresshealth.Pool, error)
	// loadScoring reads which pooled sites may count in a provider's run (see
	// model.ProviderEgressHealthScoring) and the refresh's settings, for the
	// full batch's scoring and site tally. Nil scores every load and records
	// no tally.
	loadScoring           func(context.Context) (*model.ProviderEgressHealthScoring, *model.ProviderEgressSiteSettings)
	submitBlackholeChecks func(context.Context, []ingest.BlackholeCheck) error
	blackholeOptions      fleetprobe.BlackholeOptions
	// Production streams only guard-independent evidence before a slow batch
	// tail. Tests of the original atomic publication path leave this disabled.
	publishSafeBlackholeEarly bool
	// A speculative successor may legitimately stop before its first check;
	// count that as empty admission, not a measured healthy/error batch.
	blackholeSuccessor bool
	fullOptions        fleetprobe.FullOptions
	// fullSink is where a full batch's submissions go once the run guard has
	// passed the batch; the prober's reporters only collect into the batch.
	fullSink *egressProbeMetricsReporter
	// Only additional full batches retain the task deadline when detaching
	// cancellation for publication. Zero preserves the original first batch.
	fullReleaseDeadline time.Time
	// Judges each URL turn against the latest turns of the pass's other
	// providers. Every URL pass owns a new one; nil holds no turn back.
	urlCommonMode *providerUrlProbeCommonMode
	// The observation of a longer DNS limit a URL turn makes, nil for most
	// turns (provider_url_probe_dns_long_limit.go); nil observes none.
	urlDnsLongLimit func(ingest.DueProvider, *egresshealth.Pool) *providertunnel.UrlDnsLongLimit
	// When a URL pass claims again after its turns end. Every URL pass sets it.
	urlClaimGroup *providerUrlProbeClaimGroupSettings
	// recordTally records one submitted run in the site tally the pool
	// refresh judges sites by. Nil records nothing.
	recordTally  func(context.Context, time.Time, model.ProviderEgressRunTally, []model.ProviderEgressSiteLoad)
	runBlackhole func(context.Context, []prober.Provider, fleetprobe.BlackholeOptions) (fleetprobe.BlackholeSummary, error)
	runFull      func(context.Context, []prober.Provider, fleetprobe.FullOptions) (prober.Summary, error)
	// refreshFleet re-counts the fleet gauges after every non-canceled pass,
	// including idle and failed passes. A process-local snapshot that is not
	// refreshed must age out visibly rather than be pushed forever as current.
	// Nil skips it in focused tests.
	refreshFleet func(context.Context)
}

type providerEgressBlackholeOutcome struct {
	due          int
	checked      int
	dark         int
	tunnelFailed int
	notMeasured  int
	guardTripped int
	full         bool
	err          error
}

type providerEgressFullOutcome struct {
	due          int
	full         bool
	summary      prober.Summary
	guardTripped bool
	err          error
}

// The dark batch guard of GEOMAP §11.3 over one batch's checks: when more than
// DarkBatchGuard of the measured checks are dark, the batch is the prober's
// fault until proven otherwise -- a check that fails everyone at once is a
// prober host, a request profile or a route, not a fifth of the fleet going
// dark together. Its negative results are then discarded: each becomes a check
// that measured nothing, which the server stores as not measured and
// reschedules after the backoff, so the batch's providers are re-checked soon
// without a failure counted against them. Passes and TLS-authentication
// failures are kept, as the admission-failure path keeps them: a pass is
// evidence whatever the prober's state, and a forged certificate is not
// something a prober fault produces.
//
// A check that measured nothing counts toward neither side of the share, and
// a batch with fewer than DarkBatchGuardMinChecks measured checks is not
// judged: one dark provider in a three-provider tail batch is a provider.
func providerEgressBlackholeGuard(
	summary fleetprobe.BlackholeSummary,
	rules model.ProviderEgressRules,
) (guarded fleetprobe.BlackholeSummary, share float64, tripped bool) {
	measured := len(summary.Checks) - summary.NotMeasured
	if measured < 1 {
		return summary, 0, false
	}
	share = float64(summary.Dark) / float64(measured)
	if measured < rules.DarkBatchGuardMinChecks || share <= rules.DarkBatchGuard {
		return summary, share, false
	}
	return providerEgressBlackholeHoldNegatives(summary), share, true
}

// Preserve independent pass/TLS evidence while withholding ordinary negatives
// from an unsafe sample. Return a copy: the measured input stays diagnostic.
func providerEgressBlackholeHoldNegatives(summary fleetprobe.BlackholeSummary) fleetprobe.BlackholeSummary {
	guarded := fleetprobe.BlackholeSummary{
		Checks: make([]ingest.BlackholeCheck, 0, len(summary.Checks)),
	}
	for _, check := range summary.Checks {
		switch {
		case check.Ok || check.NotMeasured:
		case check.Failure == egresshealth.FailureTlsAuthentication:
			guarded.Dark++
		default:
			check = ingest.BlackholeCheck{
				ClientId:    check.ClientId,
				Ok:          false,
				Failure:     egresshealth.FailureNotMeasured,
				NotMeasured: true,
				CheckedAt:   check.CheckedAt,
			}
		}
		if check.NotMeasured {
			guarded.NotMeasured++
		}
		guarded.Checks = append(guarded.Checks, check)
	}
	return guarded
}

// runBlackholeBatch owns the accounting and submission for one due batch.
// Returning the summary with a submission error preserves the work that was
// actually measured while preventing the caller from immediately measuring the
// same still-due rows again.
func (self *providerEgressProbePass) runBlackholeBatch(
	ctx context.Context,
	args *ProviderEgressProbeArgs,
	pinSource fleetprobe.PinSource,
	poolSource fleetprobe.PoolSource,
	concurrency int,
	providers []prober.Provider,
) (fleetprobe.BlackholeSummary, bool, error) {
	if err := self.readiness.check(ctx); err != nil {
		egressProbePassesTotal.WithLabelValues("blackhole", "error").Inc()
		return fleetprobe.BlackholeSummary{}, false, err
	}
	options := self.blackholeOptions
	options.Pins = pinSource
	options.Pool = poolSource
	options.Timeout = time.Duration(args.Blackhole.ProbeTimeoutSeconds) * time.Second
	options.IpEchoTimeout = time.Duration(args.Blackhole.IpEchoTimeoutSeconds) * time.Second
	options.LoadAttempts = args.LoadAttempts
	options.LoadRetryMeanInterval = time.Duration(args.LoadRetryMeanIntervalSeconds) * time.Second
	retryWaitObserver := options.ObserveRetryWait
	options.ObserveRetryWait = func(waiting bool) {
		egressProbeBlackholeRetryWait.observe(waiting)
		if retryWaitObserver != nil {
			retryWaitObserver(waiting)
		}
	}
	options.TunnelRecreateAttempts = args.TunnelRecreateAttempts
	options.Concurrency = concurrency
	progress := egressProbeBlackholeProgress.begin(len(providers))
	defer progress.close()
	results := egressProbeBlackholeResults.begin()
	defer results.close()
	observer := options.ObserveProgress
	options.ObserveProgress = func(event fleetprobe.BlackholeProgress) {
		progress.observe(event)
		if observer != nil {
			observer(event)
		}
	}
	var early *providerEgressBlackholeEarlyPublisher
	if self.publishSafeBlackholeEarly {
		early = newProviderEgressBlackholeEarlyPublisher(ctx, len(providers), self.submitBlackholeChecks)
		defer early.finish()
	}
	completedObserver := options.OnCompleted
	options.OnCompleted = func(result fleetprobe.BlackholeResult) {
		results.observe(result.Check)
		if early != nil {
			early.observe(result)
		}
		if completedObserver != nil {
			completedObserver(result)
		}
	}
	startTime := time.Now()
	summary, runErr := self.runBlackhole(ctx, providers, options)
	var earlyAcknowledged map[string]bool
	if early != nil {
		earlyAcknowledged = early.finish()
	}
	egressProbePassSeconds.WithLabelValues("blackhole").Observe(time.Since(startTime).Seconds())
	if runErr == nil && len(summary.Checks) == 0 && ctx.Err() == nil && options.MinimumAdmission == 0 {
		// Readiness can consume a strict admission window. No measured work
		// must not become a successful saturated pass and immediate successor.
		stopped := false
		select {
		case <-options.AdmissionDone:
			stopped = true
		case <-options.AdditionalAdmissionDone:
			stopped = true
		default:
		}
		if stopped {
			if self.blackholeSuccessor {
				egressProbePassesTotal.WithLabelValues("blackhole", "empty").Inc()
				return summary, false, nil
			}
			runErr = errProviderEgressBlackholeAdmissionBudget
		}
	}
	if runErr != nil {
		egressProbePassesTotal.WithLabelValues("blackhole", "error").Inc()
		egressProbePassErrorsTotal.WithLabelValues("blackhole_run").Inc()
		return fleetprobe.BlackholeSummary{}, false, fmt.Errorf("run blackhole batch: %w", runErr)
	}

	// The fleet retains only checks completed before cancellation. Keep that
	// lifecycle failure even when every retained check is passing or absent.
	measurementErr := ctx.Err()
	for _, check := range summary.Checks {
		if measurementErr != nil {
			break
		}
		if !check.Ok && !check.NotMeasured && check.Failure != egresshealth.FailureTlsAuthentication {
			measurementErr = self.readiness.check(ctx)
			break
		}
	}
	if measurementErr != nil {
		disposition := blackholeNegativeReadiness
		if ctx.Err() != nil {
			disposition = blackholeNegativeCanceled
		}
		results.resolve(disposition)
		// Credit can run out during a batch. Keep successful traffic,
		// authenticated TLS failures and checks that measured nothing, but
		// retain previous provider state for negative reachability measured
		// across this shared admission failure.
		checks := make([]ingest.BlackholeCheck, 0, len(summary.Checks))
		summary.Dark = 0
		summary.TunnelFailed = 0
		summary.NotMeasured = 0
		for _, check := range summary.Checks {
			if check.Ok || check.NotMeasured || check.Failure == egresshealth.FailureTlsAuthentication {
				checks = append(checks, check)
				if check.NotMeasured {
					summary.NotMeasured++
				} else if !check.Ok {
					summary.Dark++
				}
			}
		}
		summary.Checks = checks
		egressProbePassesTotal.WithLabelValues("blackhole", "error").Inc()
	} else {
		egressProbePassesTotal.WithLabelValues("blackhole", "ok").Inc()
	}

	guarded, share, tripped := providerEgressBlackholeGuard(summary, args.ProviderEgressRules)
	egressProbeBatchShare.WithLabelValues("blackhole").Set(share)
	if tripped {
		results.resolve(blackholeNegativeDarkGuard)
		egressProbeBatchGuardTripsTotal.WithLabelValues("blackhole").Inc()
		// alert class: a fifth of a batch dark at once is the prober until
		// proven otherwise (GEOMAP §11.3), and the negatives are gone
		glog.Errorf(
			"[egress]dark batch guard tripped: shard=%d/%d dark_share=%.3f guard=%.3f measured=%d discarded=%d; the negatives were resubmitted as not measured and are re-checked after the backoff\n",
			args.ShardIndex,
			args.ShardCount,
			share,
			args.DarkBatchGuard,
			len(summary.Checks)-summary.NotMeasured,
			guarded.NotMeasured-summary.NotMeasured,
		)
		summary = guarded
	} else if len(summary.Checks) < len(providers) && len(summary.Checks)-summary.NotMeasured < args.DarkBatchGuardMinChecks {
		results.resolve(blackholeNegativeIncomplete)
		// Admission can stop part-way through a selected batch. Its truncated
		// sample is not an ordinary small due tail: do not bypass the minimum
		// sample guard just because the full lane finished early.
		guarded = providerEgressBlackholeHoldNegatives(summary)
		if held := guarded.NotMeasured - summary.NotMeasured; 0 < held {
			glog.Infof(
				"[egress]incomplete blackhole sample: shard=%d/%d selected=%d completed=%d measured=%d minimum=%d ordinary_negatives_held=%d; passes and TLS evidence remain, held negatives are not measured\n",
				args.ShardIndex, args.ShardCount, len(providers), len(summary.Checks),
				len(summary.Checks)-summary.NotMeasured, args.DarkBatchGuardMinChecks, held,
			)
		}
		summary = guarded
	} else {
		results.resolve(blackholeNegativeEligible)
	}

	egressProbePassProvidersTotal.WithLabelValues("blackhole", "checked").Add(float64(len(summary.Checks)))
	egressProbePassProvidersTotal.WithLabelValues("blackhole", "dark").Add(float64(summary.Dark))
	egressProbePassProvidersTotal.WithLabelValues("blackhole", "tunnel_failed").Add(float64(summary.TunnelFailed))
	egressProbePassNotMeasuredTotal.WithLabelValues("blackhole").Add(float64(summary.NotMeasured))
	toSubmit := make([]ingest.BlackholeCheck, 0, len(summary.Checks))
	for _, check := range summary.Checks {
		if !earlyAcknowledged[check.ClientId] {
			toSubmit = append(toSubmit, check)
		}
	}
	if 0 < len(toSubmit) {
		// Finalize completed evidence independently of task drain/max-time.
		// Ordinary negatives have already passed the live-readiness boundary;
		// one bounded request retains completed passing/TLS/unknown evidence.
		submitCtx, cancelSubmit := context.WithTimeout(context.WithoutCancel(ctx), providerEgressBlackholeSubmitTimeout)
		defer cancelSubmit()
		if submitErr := self.submitBlackholeChecks(submitCtx, toSubmit); submitErr != nil {
			egressProbePassErrorsTotal.WithLabelValues("blackhole_submit").Inc()
			return summary, tripped, errors.Join(measurementErr, fmt.Errorf("submit blackhole batch: %w", submitErr))
		}
	}
	return summary, tripped, measurementErr
}

// One buffered location submission.
type providerEgressFullBatchExit struct {
	exitIp     string
	observedAt time.Time
}

// Everything one provider's probe submitted.
type providerEgressFullBatchEntry struct {
	health     *egresshealth.Result
	exit       *providerEgressFullBatchExit
	attempt    *string
	completion *providerUrlProbeCompletion
}

// Holds one full batch's submissions until the run guard has judged the batch
// (GEOMAP §11.3): a batch that fails too much at once is a CDN outage, a
// broken request profile or a saturated prober host, and submitting it would
// stamp every provider in it with a bad index for days. It stands where the
// prober's submitter, attempt reporter and health reporter would, answers
// every call as accepted, and hands each provider's calls on, in the order
// they were made, only when the batch is released. Bandwidth reservations and
// samples pass straight through: they are a diagnostic the guard does not
// judge.
type providerEgressFullBatch struct {
	sink *egressProbeMetricsReporter
	// release is called once after all workers join. Attempt-report failures
	// must not turn a batch into a successful task with no durable attempt row.
	releaseAttemptFailures int
	releaseHealthFailures  int

	stateLock  sync.Mutex
	order      []string
	byProvider map[string]*providerEgressFullBatchEntry
}

// An empty batch whose release goes to sink.
func newProviderEgressFullBatch(sink *egressProbeMetricsReporter) *providerEgressFullBatch {
	return &providerEgressFullBatch{
		sink:       sink,
		byProvider: map[string]*providerEgressFullBatchEntry{},
	}
}

// The provider's entry, created in submission order. Held under stateLock.
func (self *providerEgressFullBatch) entryWithLock(providerClientId string) *providerEgressFullBatchEntry {
	entry, ok := self.byProvider[providerClientId]
	if !ok {
		entry = &providerEgressFullBatchEntry{}
		self.byProvider[providerClientId] = entry
		self.order = append(self.order, providerClientId)
	}
	return entry
}

// Implements prober.Submitter: the exit is held for the release.
func (self *providerEgressFullBatch) Submit(_ context.Context, providerClientId string, exitIp string, observedAt time.Time) error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.entryWithLock(providerClientId).exit = &providerEgressFullBatchExit{exitIp: exitIp, observedAt: observedAt}
	}()
	return nil
}

// Implements prober.AttemptReporter: the attempt is held for the release.
func (self *providerEgressFullBatch) ReportAttempt(_ context.Context, providerClientId string, probeFailure string) error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.entryWithLock(providerClientId).attempt = &probeFailure
	}()
	return nil
}

// Implements prober.HealthReporter: the run is held for the release.
func (self *providerEgressFullBatch) SubmitEgressHealth(_ context.Context, providerClientId string, res *egresshealth.Result) error {
	if res == nil {
		return nil
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.entryWithLock(providerClientId).health = res
	}()
	return nil
}

// Passes a bandwidth reservation straight to the sink.
func (self *providerEgressFullBatch) ReserveBandwidth(ctx context.Context, providerClientId string, byteCount int64) error {
	return self.sink.ReserveBandwidth(ctx, providerClientId, byteCount)
}

// Passes a bandwidth sample straight to the sink.
func (self *providerEgressFullBatch) SubmitBandwidth(ctx context.Context, providerClientId string, source string, bytesPerSecond float64, sampleByteCount int64) error {
	return self.sink.SubmitBandwidth(ctx, providerClientId, source, bytesPerSecond, sampleByteCount)
}

// Passes blackhole checks straight to the sink.
func (self *providerEgressFullBatch) SubmitBlackholeChecks(ctx context.Context, checks []ingest.BlackholeCheck) error {
	return self.sink.SubmitBlackholeChecks(ctx, checks)
}

// The run batch guard of GEOMAP §11.3 over one batch's scored runs: the failed
// share of their scored loads, and whether it is above RunBatchGuard. Loads
// that were not measured are in no run's total already, and a batch with fewer
// than RunBatchGuardMinRuns runs is not judged.
func providerEgressRunGuard(runs []*egresshealth.Result, rules model.ProviderEgressRules) (share float64, tripped bool) {
	measuredRuns, loads, failures := 0, 0, 0
	for _, run := range runs {
		if run == nil || run.Total < 1 {
			continue
		}
		measuredRuns++
		loads += run.Total
		failures += run.Total - run.OkCount
	}
	if loads < 1 {
		return 0, false
	}
	share = float64(failures) / float64(loads)
	return share, rules.RunBatchGuardMinRuns <= measuredRuns && rules.RunBatchGuard < share
}

// A run as it may count: every load of a site the pool has on probation, or
// marked incompatible with the provider's place, taken out of the counts, the
// class tallies and the checks, so neither the egress index nor the 90 % rule
// sees it pass or fail (GEOMAP §11.3, §11.4). The server can only take out
// what a run says failed; this task holds every load, so it takes out the
// passes too. Canaries and loads that were not measured are already in no
// count and are left as they are.
func scoreEgressHealthResult(
	res *egresshealth.Result,
	place model.ProviderEgressPlace,
	scoring *model.ProviderEgressHealthScoring,
) *egresshealth.Result {
	if res == nil || scoring == nil {
		return res
	}
	scored := *res
	scored.Checks = make([]egresshealth.CheckResult, 0, len(res.Checks))
	scored.ByClass = map[egresshealth.Class]egresshealth.ClassSummary{}
	for class, summary := range res.ByClass {
		scored.ByClass[class] = summary
	}
	for _, check := range res.Checks {
		if check.Canary || check.NotMeasured || scoring.Scores(check.Name, place) {
			scored.Checks = append(scored.Checks, check)
			continue
		}
		summary := scored.ByClass[check.Class]
		summary.Total--
		scored.Total--
		if check.Ok {
			summary.Ok--
			scored.OkCount--
		}
		scored.ByClass[check.Class] = summary
	}
	for class, summary := range scored.ByClass {
		if summary.Total < 1 {
			delete(scored.ByClass, class)
		}
	}
	return &scored
}

// One run's loads as the site tally counts them, and whether the run was
// healthy. Only a run that reached its provider is tallied: when every
// measured load failed before any destination answered
// (egresshealth.CheckResult.NoContactFailure), the exit was offline or
// unreachable, which says nothing about the sites it was sent to, so the run
// has no loads. A run of one URL reaches its provider or not with its one
// load; in a longer run that reached it, a site that could not be resolved or
// connected from that exit failed there. A load's exit is healthy when it
// passed at least healthyShare of the other scored sites of the same run -- so
// a site that fails everyone is still judged on exits that work, not on the
// exits it drags under the line itself. Probationary and incompatible loads
// are tallied against the run's scored sites without being among them; a
// canary is tallied as a canary; a load that was not measured is not tallied
// at all.
//
// The tally judges sites, so a load counts its HTTPS leg (CheckResult.HttpsOk):
// a URL that declares HTTP/3 and failed only its HTTP/3 leg says the provider
// does not carry UDP, not that the site does not work at the provider's place,
// and must not move the site toward retirement or a place mark.
func egressHealthSiteLoads(
	res *egresshealth.Result,
	place model.ProviderEgressPlace,
	scoring *model.ProviderEgressHealthScoring,
	healthyShare float64,
) (loads []model.ProviderEgressSiteLoad, runHealthy bool) {
	scoredOk, scoredTotal := 0, 0
	scores := func(check egresshealth.CheckResult) bool {
		return !check.Canary && !check.NotMeasured && scoring.Scores(check.Name, place)
	}
	contacted := false
	for _, check := range res.Checks {
		if scores(check) {
			scoredTotal++
			if check.HttpsOk() {
				scoredOk++
			}
		}
		if !check.NotMeasured && !check.NoContactFailure() {
			contacted = true
		}
	}
	healthy := func(ok int, total int) bool {
		return 0 < total && healthyShare*float64(total) <= float64(ok)
	}
	runHealthy = healthy(scoredOk, scoredTotal)
	if !contacted {
		return nil, runHealthy
	}
	for _, check := range res.Checks {
		if check.NotMeasured {
			continue
		}
		if check.Canary {
			loads = append(loads, model.ProviderEgressSiteLoad{Name: check.Name, Ok: check.HttpsOk(), Canary: true})
			continue
		}
		othersOk, othersTotal := scoredOk, scoredTotal
		if scores(check) {
			othersTotal--
			if check.HttpsOk() {
				othersOk--
			}
		}
		loads = append(loads, model.ProviderEgressSiteLoad{
			Name:    check.Name,
			Ok:      check.HttpsOk(),
			Healthy: healthy(othersOk, othersTotal),
		})
	}
	return loads, runHealthy
}

// Hands the batch on. A batch the guard held back submits nothing but
// its attempts, each as the run guard's class, so its providers come round
// again after the first backoff step rather than the ordinary attempt backoff
// (model.ProbeRunBatchGuardClass). Otherwise every provider's health run goes
// on scored (scoreEgressHealthResult) and is tallied after acknowledgment.
// Missing/empty health or failed health acknowledgment revokes provisional
// success. Optional sampled location is independent and cannot revoke it.
// It returns the count of provisional successes that lost health publication.
func (self *providerEgressFullBatch) release(
	ctx context.Context,
	tripped bool,
	places map[string]model.ProviderEgressPlace,
	scoring *model.ProviderEgressHealthScoring,
	healthyShare float64,
	recordTally func(context.Context, time.Time, model.ProviderEgressRunTally, []model.ProviderEgressSiteLoad),
) (submitFailures int) {
	// the release calls the sink, so it works on a copy taken under the lock
	var order []string
	var entries map[string]*providerEgressFullBatchEntry
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		order = append([]string(nil), self.order...)
		entries = make(map[string]*providerEgressFullBatchEntry, len(self.byProvider))
		for providerClientId, entry := range self.byProvider {
			entries[providerClientId] = entry
		}
	}()

	for _, providerClientId := range order {
		entry := entries[providerClientId]
		if tripped {
			if entry.attempt != nil {
				if self.publishAttempt(ctx, providerClientId, model.ProbeRunBatchGuardClass, entry) != nil {
					self.releaseAttemptFailures++
				}
			}
			continue
		}
		place := places[providerClientId]
		failure := ""
		if entry.attempt != nil {
			failure = *entry.attempt
		}
		publicationFailed := false
		if entry.health != nil {
			scored := scoreEgressHealthResult(entry.health, place, scoring)
			// No scored load means no quality trial. Independently validated
			// per-URL authentication still reaches its security projection;
			// a zero denominator cannot acquire quality or quota credit.
			submitted := false
			if 0 < scored.Total || providerUrlProbeHasSecurityEvidence(scored) {
				submitted = self.sink.submitEgressHealthScored(ctx, providerClientId, entry.health, scored) == nil
				if !submitted {
					self.releaseHealthFailures++
					publicationFailed = true
					failure = prober.FailureSubmit
				}
			} else if failure == "" {
				failure = prober.FailureNotMeasured
				publicationFailed = true
			}
			// A security recheck is aimed at a URL the provider already failed,
			// not drawn at random, so it is no evidence of how the site does at
			// the provider's place. The TLS judge reads the place's tally to
			// tell a site that does not work there from a provider that
			// intercepts it; an intercepting provider's own rechecks would
			// otherwise fill its place's tally with its failures.
			if (submitted || scored.Total < 1) && recordTally != nil && entry.health.UrlSource != egresshealth.UrlSourceSecurityRecheck {
				loads, runHealthy := egressHealthSiteLoads(entry.health, place, scoring, healthyShare)
				recordTally(ctx, server.NowUtc(), model.ProviderEgressRunTally{
					Place:      place,
					Healthy:    runHealthy,
					EchoFailed: false,
				}, loads)
			}
		} else if failure == "" {
			failure = prober.FailureNotMeasured
			publicationFailed = true
		}
		if entry.exit != nil {
			// Location has its own acknowledged metric and retry/freshness
			// semantics. Its failure cannot revoke accepted website quality.
			_ = self.sink.Submit(ctx, providerClientId, entry.exit.exitIp, entry.exit.observedAt)
		}
		if publicationFailed && entry.attempt != nil && *entry.attempt == "" {
			submitFailures++
		}
		if entry.attempt != nil {
			if self.publishAttempt(ctx, providerClientId, failure, entry) != nil {
				self.releaseAttemptFailures++
			}
		}
	}
	return submitFailures
}

// Snapshots health runs with their provider identity so the guard uses the
// same per-provider place as publication. Guard totals do not depend on order.
func (self *providerEgressFullBatch) resultsByProvider() map[string]*egresshealth.Result {
	results := map[string]*egresshealth.Result{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for _, providerClientId := range self.order {
			if health := self.byProvider[providerClientId].health; health != nil {
				results[providerClientId] = health
			}
		}
	}()
	return results
}

func (self *providerEgressProbePass) runFullBatch(
	ctx context.Context,
	args *ProviderEgressProbeArgs,
	pinSource fleetprobe.PinSource,
	poolSource fleetprobe.PoolSource,
	due []ingest.DueProvider,
) providerEgressFullOutcome {
	var timing *providerUrlProbeStageOwner
	if self.urlProbes && len(due) == 1 {
		timing = newProviderUrlProbeStageOwner(urlProbeStageMetrics)
	}
	outcome := self.runFullBatchObserved(ctx, args, pinSource, poolSource, due, timing)
	if timing != nil {
		timing.finish()
	}
	return outcome
}

func (self *providerEgressProbePass) runFullBatchObserved(
	ctx context.Context,
	args *ProviderEgressProbeArgs,
	pinSource fleetprobe.PinSource,
	poolSource fleetprobe.PoolSource,
	due []ingest.DueProvider,
	timing *providerUrlProbeStageOwner,
) providerEgressFullOutcome {
	if self.urlProbes && len(due) == 1 {
		ctx = withProviderEgressClaimCountry(ctx, due[0].ClientId, due[0].CountryCode)
	}
	progress := egressProbeFullProgress.begin(len(due))
	defer progress.close()
	readinessStarted := timing.now()
	readinessErr := self.readiness.check(ctx)
	timing.finishReadiness(readinessStarted)
	if err := readinessErr; err != nil {
		egressProbePassesTotal.WithLabelValues("full", "error").Inc()
		return providerEgressFullOutcome{due: len(due), full: len(due) == args.Full.Limit, err: err}
	}
	var scoring *model.ProviderEgressHealthScoring
	siteSettings := model.DefaultProviderEgressSiteSettings()
	// A URL turn submits its one load as measured: cut here it would be no
	// outcome at all, and the rolling quota would turn the provider again for
	// it. The operator ingest records the load's catalog source and keeps one
	// on probation, a country site or a general site the refresh has not
	// graduated, out of every score (model/provider_egress_url_source.go).
	if self.loadScoring != nil && !self.urlProbes {
		scoring, siteSettings = self.loadScoring(ctx)
	}
	places := map[string]model.ProviderEgressPlace{}
	// only the URL common-mode guard reads these
	providerClientIdNetworkIds := map[string]string{}
	for _, provider := range due {
		places[provider.ClientId] = model.ProviderEgressPlace{
			CountryCode: strings.ToLower(strings.TrimSpace(provider.CountryCode)),
			Region:      strings.TrimSpace(provider.Region),
		}
		providerClientIdNetworkIds[provider.ClientId] = provider.NetworkId
	}

	batch := newProviderEgressFullBatch(self.fullSink)
	guarded := &providerEgressProbeReadinessReporter{
		egressProbeIngest: batch,
		readiness:         self.readiness,
	}
	options := self.fullOptions
	options.UrlProbe = self.urlProbes
	if self.urlDnsLongLimit != nil && len(due) == 1 {
		// a URL turn is a batch of one provider
		options.TunnelConfig.DnsLongLimit = self.urlDnsLongLimit(due[0], poolSource())
	}
	if timing != nil {
		options.TunnelConfig.SetupObservations = timing.setup
		observer := options.ObserveTiming
		options.ObserveTiming = func(value prober.ProbeTiming) {
			timing.observe(value)
			if observer != nil {
				observer(value)
			}
		}
	}
	observer := options.ObserveProgress
	options.ObserveProgress = func(event prober.Progress) {
		progress.observe(event)
		if observer != nil {
			observer(event)
		}
	}
	options.Pins = pinSource
	options.Pool = poolSource
	options.ProbeTimeout = time.Duration(args.Full.ProbeTimeoutSeconds) * time.Second
	options.Concurrency = args.Full.Concurrency
	options.AllDestinations = args.Full.AllDestinations
	options.IpEchoUrl = providerEgressIpEchoUrl(args)
	options.LoadAttempts = args.LoadAttempts
	options.LoadRetryMeanInterval = time.Duration(args.LoadRetryMeanIntervalSeconds) * time.Second
	options.TunnelRecreateAttempts = args.TunnelRecreateAttempts
	options.Submit = batch
	options.Attempts = guarded
	options.HealthResults = guarded
	startTime := time.Now()
	summary, runErr := self.runFull(ctx, fleetprobe.ProvidersFromDue(due), options)
	egressProbePassSeconds.WithLabelValues("full").Observe(time.Since(startTime).Seconds())
	if runErr != nil {
		egressProbePassesTotal.WithLabelValues("full", "error").Inc()
		egressProbePassErrorsTotal.WithLabelValues("full_run").Inc()
		return providerEgressFullOutcome{due: len(due), full: len(due) == args.Full.Limit, err: fmt.Errorf("run full-probe batch: %w", runErr)}
	}

	// the guard and publication score the same provider/place: neither
	// probationary nor incompatible loads may trip or dilute the guard
	providerClientIdScoredRuns := map[string]*egresshealth.Result{}
	for providerClientId, run := range batch.resultsByProvider() {
		if self.urlProbes && run.Total > 0 && run.UrlSource != "" {
			urlProbeSources.WithLabelValues(run.UrlSource).Inc()
		}
		providerClientIdScoredRuns[providerClientId] = scoreEgressHealthResult(run, places[providerClientId], scoring)
	}
	share, tripped := providerEgressRunGuard(slices.Collect(maps.Values(providerClientIdScoredRuns)), args.ProviderEgressRules)
	if self.urlProbes {
		// A URL turn is a batch of one provider, and an individual accepted
		// URL error belongs in the history denominator. Only a pre-response
		// failure the pass's latest networks all share is held back.
		tripped = false
		if self.urlCommonMode != nil {
			share, tripped = self.urlCommonMode.judge(providerClientIdScoredRuns, providerClientIdNetworkIds)
		}
	}
	egressProbeBatchShare.WithLabelValues("full").Set(share)
	if tripped {
		egressProbeBatchGuardTripsTotal.WithLabelValues("full").Inc()
	}
	if tripped && !self.urlProbes {
		// alert class: a batch failing this much at once is the prober until
		// proven otherwise, and nothing it measured is submitted. The URL
		// guard logs once per episode instead of once per held turn.
		glog.Errorf(
			"[egress]run batch guard tripped: shard=%d/%d failure_share=%.3f guard=%.3f runs=%d; the batch was not submitted and its providers are re-queued after the backoff\n",
			args.ShardIndex,
			args.ShardCount,
			share,
			args.RunBatchGuard,
			len(providerClientIdScoredRuns),
		)
	}

	// The original first batch keeps its detached release: at most three
	// requests per provider, each bounded by the control-plane client's timeout.
	// An additional full batch reserves those requests before admission and
	// keeps the existing task deadline on release. Cancellation alone does not
	// discard completed evidence while its publication reserve remains.
	releaseCtx := context.WithoutCancel(ctx)
	if !self.fullReleaseDeadline.IsZero() {
		var cancelRelease context.CancelFunc
		releaseCtx, cancelRelease = context.WithDeadline(releaseCtx, self.fullReleaseDeadline)
		defer cancelRelease()
	}
	publicationStarted := timing.now()
	submitFailures := batch.release(releaseCtx, tripped, places, scoring, siteSettings.SiteHealthyExitShare, self.recordTally)
	timing.finishPublication(publicationStarted)
	if tripped {
		summary.Failed += summary.Submitted
		summary.Submitted = 0
	} else {
		summary.Submitted -= submitFailures
		summary.Failed += submitFailures
	}

	measurementErr := self.readiness.err()
	if batch.releaseAttemptFailures > 0 {
		measurementErr = errors.Join(measurementErr,
			fmt.Errorf("full-probe attempt publication failed for %d providers", batch.releaseAttemptFailures))
	}
	if batch.releaseHealthFailures > 0 {
		measurementErr = errors.Join(measurementErr,
			fmt.Errorf("full-probe health publication failed for %d providers", batch.releaseHealthFailures))
	}
	if err := releaseCtx.Err(); err != nil {
		measurementErr = errors.Join(measurementErr, fmt.Errorf("full-probe successor publication: %w", err))
	}
	if measurementErr != nil {
		egressProbePassesTotal.WithLabelValues("full", "error").Inc()
	} else {
		egressProbePassesTotal.WithLabelValues("full", "ok").Inc()
	}
	egressProbePassProvidersTotal.WithLabelValues("full", "attempted").Add(float64(summary.Attempted))
	egressProbePassProvidersTotal.WithLabelValues("full", "submitted").Add(float64(summary.Submitted))
	egressProbePassProvidersTotal.WithLabelValues("full", "skipped").Add(float64(summary.Skipped))
	egressProbePassProvidersTotal.WithLabelValues("full", "failed").Add(float64(summary.Failed))
	egressProbePassNotMeasuredTotal.WithLabelValues("full").Add(float64(summary.NotMeasured))
	return providerEgressFullOutcome{due: len(due), full: len(due) == args.Full.Limit, summary: summary, guardTripped: tripped, err: measurementErr}
}

// drainBlackhole runs the already-selected batch and, while a concurrent full
// batch remains in flight, keeps selecting saturated successor batches. It
// stops on the first error, partial batch, cancellation, or full completion.
// The initial guard-sized cohort is independent of the full lane's outcome.
// Full completion stops successor admission; already-started checks keep
// their own budgets and are joined before return.
func (self *providerEgressProbePass) drainBlackholeSerial(
	ctx context.Context,
	args *ProviderEgressProbeArgs,
	pinSource fleetprobe.PinSource,
	poolSource fleetprobe.PoolSource,
	concurrency int,
	initialDue []ingest.DueProvider,
	fullFinished <-chan struct{},
) providerEgressBlackholeOutcome {
	outcome := providerEgressBlackholeOutcome{}
	batchPass := *self
	if fullFinished != nil {
		batchPass.blackholeOptions.AdmissionDone = fullFinished
		batchPass.blackholeOptions.MinimumAdmission = min(args.DarkBatchGuardMinChecks, len(initialDue))
	}
	due := initialDue
	for 0 < len(due) {
		outcome.due += len(due)
		outcome.full = outcome.full || len(due) == args.Blackhole.Limit
		summary, tripped, err := batchPass.runBlackholeBatch(ctx, args, pinSource, poolSource, concurrency, fleetprobe.ProvidersFromDue(due))
		outcome.checked += len(summary.Checks)
		outcome.dark += summary.Dark
		outcome.tunnelFailed += summary.TunnelFailed
		outcome.notMeasured += summary.NotMeasured
		if tripped {
			outcome.guardTripped++
		}
		if err != nil {
			outcome.err = err
			break
		}
		if ctx.Err() != nil || len(due) < args.Blackhole.Limit || fullFinished == nil {
			break
		}
		select {
		case <-fullFinished:
			egressProbeBlackholePipelineDecisions.WithLabelValues("full_finished").Inc()
			return outcome
		default:
		}

		due, err = self.blackholeDueWithRetry(ctx, args.Blackhole.Limit, fullFinished)
		egressProbePassDue.WithLabelValues("blackhole").Set(float64(len(due)))
		if err != nil {
			egressProbePassErrorsTotal.WithLabelValues("blackhole_due").Inc()
			outcome.err = fmt.Errorf("get blackhole due providers: %w", err)
			break
		}
		// A full batch can finish during the bounded due lookup. Do not admit
		// another tunnel batch after that closure boundary.
		select {
		case <-fullFinished:
			egressProbeBlackholePipelineDecisions.WithLabelValues("full_finished").Inc()
			return outcome
		default:
		}
	}
	return outcome
}

// run executes both independently due schedules with one certificate-pin and
// one destination-pool snapshot. When both queues have work and the configured
// blackhole pool is larger than the full pool, both independently configured
// pools run together. Bounded blackhole admission continues independently of
// healthy full completion; explicit full failure still aborts fresh work.
// While blackhole checks drain, bounded full successors can also advance.
// A failure in one lane is retained but does not suppress the other; task retry
// revisits only work whose server-side due state remains stale.
func (self *providerEgressProbePass) run(
	ctx context.Context,
	args *ProviderEgressProbeArgs,
) (*ProviderEgressProbeResult, error) {
	if self.urlProbes {
		return self.runUrlProbes(ctx, args)
	}
	if _, bounded := ctx.Deadline(); bounded {
		args = providerEgressProbeExecutionArgs(args)
	}
	if self.refreshFleet != nil {
		defer func() {
			if ctx.Err() == nil {
				self.refreshFleet(ctx)
			}
		}()
	}
	if err := self.readiness.check(ctx); err != nil {
		return &ProviderEgressProbeResult{}, err
	}
	errList := []error{}
	blackholeDue, err := self.blackholeDueWithRetry(ctx, args.Blackhole.Limit, nil)
	if err != nil {
		egressProbePassErrorsTotal.WithLabelValues("blackhole_due").Inc()
		errList = append(errList, fmt.Errorf("get blackhole due providers: %w", err))
	}
	fullDue, err := self.fullDue(ctx, args.Full.Limit)
	if err != nil {
		egressProbePassErrorsTotal.WithLabelValues("full_due").Inc()
		errList = append(errList, fmt.Errorf("get full-probe due providers: %w", err))
	}
	egressProbePassDue.WithLabelValues("blackhole").Set(float64(len(blackholeDue)))
	egressProbePassDue.WithLabelValues("full").Set(float64(len(fullDue)))
	result := &ProviderEgressProbeResult{
		Full:         len(blackholeDue) == args.Blackhole.Limit || len(fullDue) == args.Full.Limit,
		FullDue:      len(fullDue),
		BlackholeDue: len(blackholeDue),
	}
	if len(blackholeDue) == 0 && len(fullDue) == 0 {
		egressProbePassesTotal.WithLabelValues("blackhole", "empty").Inc()
		egressProbePassesTotal.WithLabelValues("full", "empty").Inc()
		return result, errors.Join(errList...)
	}

	pins, err := self.loadPins(ctx)
	if err != nil {
		egressProbePassErrorsTotal.WithLabelValues("pins").Inc()
		errList = append(errList, fmt.Errorf("load certificate pins: %w", err))
		return result, errors.Join(errList...)
	}
	pinSource := func() map[string][]string {
		return pins
	}
	// One pool snapshot for every batch of the pass, like the pins. There is
	// no built-in table: without a pool every provider of the pass opens with
	// egresshealth.ErrNoDestinations and nothing is measured, which the metric
	// and the log say.
	var pool *egresshealth.Pool
	if self.loadPool != nil {
		var poolErr error
		pool, poolErr = self.loadPool(ctx)
		if poolErr != nil {
			egressProbePoolFetchesTotal.WithLabelValues(egressProbePoolUnavailable).Inc()
			log.Printf("provider-egress task: shard=%d/%d destination pool unavailable, this pass measures no destination: %s", args.ShardIndex, args.ShardCount, poolErr)
		} else {
			egressProbePoolFetchesTotal.WithLabelValues(egressProbePoolServed).Inc()
		}
	}
	poolSource := func() *egresshealth.Pool {
		return pool
	}
	if err := ctx.Err(); err != nil {
		egressProbePassErrorsTotal.WithLabelValues("canceled").Inc()
		errList = append(errList, err)
		return result, errors.Join(errList...)
	}

	blackholeConcurrency := args.Blackhole.Concurrency
	// Both lanes have independent worker pools. A peer-sized or larger full
	// batch must not serialize behind blackhole merely because it owns at
	// least as many workers as the blackhole batch.
	// Retain the bounded serial reservation for a smaller full selection with
	// an equal-size worker pool; its lease/guard behavior is distinct.
	parallel := 0 < len(blackholeDue) && 0 < len(fullDue) &&
		(args.Full.Concurrency < args.Blackhole.Concurrency || args.Full.Limit >= args.Blackhole.Limit)
	applyBlackhole := func(outcome providerEgressBlackholeOutcome) {
		result.BlackholeDue = outcome.due
		result.Checked = outcome.checked
		result.Dark = outcome.dark
		result.TunnelFailed = outcome.tunnelFailed
		result.BlackholeNotMeasured = outcome.notMeasured
		result.BlackholeGuardTripped = outcome.guardTripped
		result.Full = result.Full || outcome.full
	}
	applyFull := func(outcome providerEgressFullOutcome) {
		result.FullDue = outcome.due
		result.Full = result.Full || outcome.full
		result.Attempted = outcome.summary.Attempted
		result.Submitted = outcome.summary.Submitted
		result.Failed = outcome.summary.Failed
		result.FullNotMeasured = outcome.summary.NotMeasured
		result.FullGuardTripped = outcome.guardTripped
	}
	if parallel {
		// Each lane owns its configured worker pool and each provider owns its
		// own transport budget. Subtracting the full pool would create an
		// artificial second blackhole wave even when concurrency == limit.
		start := make(chan struct{})
		fullFinished := make(chan struct{})
		fullFailed := make(chan struct{})
		blackholeFinished := make(chan struct{})
		blackholeOutcomeCh := make(chan providerEgressBlackholeOutcome, 1)
		fullOutcomeCh := make(chan providerEgressFullOutcome, 1)
		go func() {
			<-start
			defer close(blackholeFinished)
			blackholeOutcomeCh <- self.drainBlackhole(
				ctx, args, pinSource, poolSource, blackholeConcurrency, blackholeDue, fullFinished, fullFailed,
			)
		}()
		go func() {
			<-start
			outcome := self.drainFull(ctx, args, pinSource, poolSource, fullDue, fullFinished, blackholeFinished)
			if outcome.err != nil {
				close(fullFailed)
			}
			fullOutcomeCh <- outcome
		}()
		close(start)

		blackholeOutcome := <-blackholeOutcomeCh
		fullOutcome := <-fullOutcomeCh
		applyBlackhole(blackholeOutcome)
		applyFull(fullOutcome)
		errList = append(errList, blackholeOutcome.err, fullOutcome.err)
	} else {
		// Without a concurrent full owner, selected checks may span many
		// waves. Stop only admission early enough to retain the started wave,
		// its publication and any serial full work inside the modeled lease.
		if 0 < len(blackholeDue) {
			blackholeOutcome := func() providerEgressBlackholeOutcome {
				batchPass := *self
				if deadline, ok := ctx.Deadline(); ok {
					remaining := time.Until(deadline)
					reserve := providerEgressBlackholeSubmitTimeout
					checkBudget := providerEgressBlackholeCheckBudget(args)
					fits := 0 < checkBudget && reserve < remaining && checkBudget < remaining-reserve
					if fits {
						reserve += checkBudget
					}
					if fits && 0 < len(fullDue) {
						fullBudget := providerEgressFullRunBudget(args)
						fullWaves := 1 + (len(fullDue)-1)/args.Full.Concurrency
						// Divide before multiplying; an oversized full selection
						// must not wrap the reservation into apparent spare time.
						fits = 0 < fullBudget && time.Duration(fullWaves) <= (remaining-reserve-1)/fullBudget
						if fits {
							reserve += time.Duration(fullWaves) * fullBudget
						}
					}
					if !fits {
						egressProbePassesTotal.WithLabelValues("blackhole", "error").Inc()
						egressProbePassErrorsTotal.WithLabelValues("blackhole_run").Inc()
						return providerEgressBlackholeOutcome{
							due:  len(blackholeDue),
							full: len(blackholeDue) == args.Blackhole.Limit,
							err:  fmt.Errorf("run blackhole batch: %w", errProviderEgressBlackholeAdmissionBudget),
						}
					}
					admissionCtx, cancelAdmission := context.WithDeadline(ctx, deadline.Add(-reserve))
					defer cancelAdmission()
					batchPass.blackholeOptions.AdmissionDone = admissionCtx.Done()
					batchPass.blackholeOptions.MinimumAdmission = 0
				}
				// Checks retain ctx, not admissionCtx. A ready worker admits its
				// successor immediately until the cutoff; started work is joined.
				return batchPass.drainBlackhole(
					ctx, args, pinSource, poolSource, blackholeConcurrency, blackholeDue, nil, nil,
				)
			}()
			applyBlackhole(blackholeOutcome)
			errList = append(errList, blackholeOutcome.err)
		}
		// Cancellation is different from an isolated batch failure: starting
		// more tunnels after task drain would extend shutdown and duplicate
		// work after the lease is recovered by another worker.
		if ctx.Err() == nil && 0 < len(fullDue) {
			fullOutcome := self.runFullCohorts(ctx, args, pinSource, poolSource, fullDue)
			applyFull(fullOutcome)
			errList = append(errList, fullOutcome.err)
		}
	}
	if err := ctx.Err(); err != nil {
		egressProbePassErrorsTotal.WithLabelValues("canceled").Inc()
		errList = append(errList, err)
	}

	return result, errors.Join(errList...)
}

// One fresh task/probe-kind owner follows all drained batches. No unrelated
// task or full/blackhole sibling inherits this mutable admission budget.
func providerEgressProbeTunnelConfig(
	base providertunnel.Config,
	args ProviderEgressProbeBatchArgs,
) providertunnel.Config {
	byteCount, transportCount := args.TransportBudgetByteCount, args.TransportBudgetCount
	if byteCount == 0 && transportCount == 0 {
		limits := connect.DefaultPlatformTransportSettings().PlatformTransportBudget.Stats()
		byteCount, transportCount = limits.TotalByteCount, limits.MaxTransportCount
	}
	base.PlatformTransportBudget = connect.NewPlatformTransportBudget(byteCount, transportCount)
	return base
}

// Large check pools need independent publication cohorts; a single slow
// check must not hold every completed result in a 1000-check guard. Keep the
// durable task/config unchanged and preserve smaller configured cohorts, the
// guard minimum, and enough selected work for every configured worker.
func providerEgressProbeExecutionArgs(args *ProviderEgressProbeArgs) *ProviderEgressProbeArgs {
	if args == nil {
		return nil
	}
	execution := *args
	const preferredCohort = 250
	if preferredCohort < args.Blackhole.Limit && preferredCohort < args.Blackhole.Concurrency {
		minimumCohort := 1 + (args.Blackhole.Concurrency-1)/providerEgressBlackholeWorkerCohorts
		execution.Blackhole.Limit = min(args.Blackhole.Limit,
			max(preferredCohort, minimumCohort, args.DarkBatchGuardMinChecks))
	}
	return &execution
}

// The prober has one shared account, not exclusive per-shard reservations.
// Plan for every selected cohort and tunnel generation, allowing current,
// announced-ahead and prefetched contracts in both directions. The floor adds
// overlap headroom, not an exact bound on all lanes, renewals or later full
// successors; periodic replenishment and live available-credit checks remain
// necessary. This is accounting headroom, never a traffic or worker limit.
func providerEgressProbeCreditMinimum(args *ProviderEgressProbeArgs) (model.ByteCount, error) {
	args = providerEgressProbeExecutionArgs(args)
	if args == nil || args.ShardCount < 1 || args.Full.Limit < 1 || args.Blackhole.Limit < 1 ||
		args.Full.Concurrency < 1 || args.Blackhole.Concurrency < 1 || args.TunnelRecreateAttempts < 1 {
		return 0, fmt.Errorf("invalid provider egress probe credit geometry")
	}
	fullContract := int64(connect.DefaultContractManagerSettings().StandardContractTransferByteCount)
	const blackholeContract = int64(1024 * 1024) // qualityprobe/fleetprobe.blackholeTunnelConfig
	if int64(args.TunnelRecreateAttempts) == math.MaxInt64 {
		return 0, fmt.Errorf("provider egress probe credit geometry overflows")
	}
	// Check every product before multiplication, including the selected
	// cohort count and tunnel recreations. Do not wrap an underfunded minimum.
	reserve := func(contract, selected, cohorts int64) (int64, error) {
		amount := contract
		for _, factor := range []int64{selected, cohorts, 2, 3, int64(args.TunnelRecreateAttempts) + 1} {
			if amount <= 0 || factor <= 0 || amount > math.MaxInt64/factor {
				return 0, fmt.Errorf("provider egress probe credit geometry overflows")
			}
			amount *= factor
		}
		return amount, nil
	}
	full, err := reserve(fullContract, int64(max(args.Full.Limit, args.Full.Concurrency)), 1)
	if err != nil {
		return 0, err
	}
	if int64(args.Blackhole.Limit) > math.MaxInt64/providerEgressBlackholeSelectedCohorts {
		return 0, fmt.Errorf("provider egress probe credit geometry overflows")
	}
	blackholeSelected := max(int64(args.Blackhole.Limit)*providerEgressBlackholeSelectedCohorts, int64(args.Blackhole.Concurrency))
	blackhole, err := reserve(blackholeContract, blackholeSelected, 1)
	if err != nil {
		return 0, err
	}
	if full > math.MaxInt64-blackhole {
		return 0, fmt.Errorf("provider egress probe credit geometry overflows")
	}
	perShard := max(full+blackhole, int64(model.ProberShardTransferHeadroom))
	if perShard > math.MaxInt64/int64(args.ShardCount) {
		return 0, fmt.Errorf("provider egress probe credit geometry overflows")
	}
	return model.ByteCount(perShard * int64(args.ShardCount)), nil
}

// The production scoring read: the pool as it stands, and the settings of the
// served catalog, the refresh's. A pool that cannot be read scores every load --
// the stored counts are then the prober's, which is what they were before the
// pool existed -- and without a catalog the tally keeps the default settings,
// since the refresh itself does not run without one.
func loadProviderEgressHealthScoring(ctx context.Context) (scoring *model.ProviderEgressHealthScoring, settings *model.ProviderEgressSiteSettings) {
	settings = model.DefaultProviderEgressSiteSettings()
	if sites, err := controller.LoadServedProviderEgressSites(ctx); err == nil {
		settings = sites.Settings
	} else {
		glog.Errorf("[egress]there is no usable destination catalog (%s); the site tally uses the default settings\n", err)
	}
	if r := server.HandleError(func() {
		scoring = model.GetProviderEgressHealthScoring(ctx)
	}); r != nil {
		glog.Errorf("[egress]the destination pool could not be read for scoring (%v); every load of this batch counts\n", r)
		scoring = nil
	}
	return scoring, settings
}

// The production tally handoff. Accepted health and terminal ownership do not
// wait for destination aggregation in PostgreSQL. Refusals remain observable
// auxiliary loss; retained records are projected by the durable rollup owner.
func recordProviderEgressRunTally(ctx context.Context, measuredAt time.Time, run model.ProviderEgressRunTally, loads []model.ProviderEgressSiteLoad) {
	recordProviderEgressTallyWithWriter(ctx, model.NewProviderEgressTallyWriter(), measuredAt, run, loads)
}

// A bounded optional handoff cannot revoke accepted health. The pass-owned
// writer carries an error forward into the destination-refresh loss marker.
func recordProviderEgressTallyWithWriter(ctx context.Context, writer *model.ProviderEgressTallyWriter, measuredAt time.Time, run model.ProviderEgressRunTally, loads []model.ProviderEgressSiteLoad) {
	if err := writer.Record(ctx, measuredAt, run, loads); err != nil {
		glog.Errorf("[egress]could not hand off a run to the site tally: %v\n", err)
	}
}

// Runtime-only identity, credentials, and clients are joined to the durable
// arguments immediately before the bounded pass begins.
func runProviderEgressProbe(
	ctx context.Context,
	args *ProviderEgressProbeArgs,
) (result *ProviderEgressProbeResult, returnErr error) {
	execution, ok := task.ExecutionIdentityFromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("provider egress probe requires a durable task execution owner")
	}
	settings, err := getProviderEgressProbeSettings()
	if err != nil {
		return nil, err
	}
	// Before any durable shard state: an unusable transport (the operator API
	// without its vault secret) fails the pass without allocating a shard.
	operator, err := newProviderEgressOperator(args, settings)
	if err != nil {
		return nil, err
	}
	key := model.ProberShardKey{TaskId: execution.TaskId, Epoch: execution.Epoch, ShardIndex: args.ShardIndex, ShardCount: args.ShardCount}
	return runWithProviderEgressShard(ctx, key, args, func(identity *model.ProberIdentity) (*ProviderEgressProbeResult, error) {
		credentials, err := newProviderEgressCredentials(identity)
		if err != nil {
			return nil, err
		}
		return runWithProviderEgressControl(ctx, credentials, func(localControl connect.NetworkClientControl) (*ProviderEgressProbeResult, error) {
			placement := newProbeEdgePlacement(ctx)
			defer placement.Close()
			tunnelConfig := providertunnel.Config{
				ApiUrl:                  args.APIURL,
				PlatformUrl:             args.PlatformURL,
				ByJwt:                   identity.ByClientJwt,
				ClientId:                connect.Id(*identity.ClientId),
				DeviceDescription:       model.ProberClientDescription,
				DeviceSpec:              model.ProberClientDeviceSpec,
				Version:                 server.RequireVersion(),
				DnsObservations:         &egressProbeDns.observations,
				AuthObservations:        &egressProbeAuth.observations,
				InitialPingObservations: &egressProbeInitialPing.observations,
				ClientCredentials:       credentials,
				ClientControl:           localControl,
				PlatformPlacement:       placement,
			}

			pass := newProviderUrlProbePass(args, operator, tunnelConfig, *identity.NetworkId)
			result, err := runWithProviderUrlProbeFleetHeartbeat(ctx, args,
				pass.refreshFleet, func() (*ProviderEgressProbeResult, error) { return pass.run(ctx, args) })
			outcome := "ok"
			if err != nil {
				outcome = "error"
			}
			urlProbeShardPasses.WithLabelValues(strconv.Itoa(args.ShardIndex), outcome).Inc()
			if result == nil {
				return nil, err
			}

			log.Printf(
				"provider-url-probe task: shard=%d/%d due=%d attempted=%d accepted=%d local_failure=%d not_measured=%d backlog=%t",
				args.ShardIndex,
				args.ShardCount,
				result.UrlDue,
				result.Attempted,
				result.Submitted,
				result.Failed,
				result.UrlNotMeasured,
				result.Backlog,
			)
			return result, err
		})
	})
}

// The production URL pass over one operator. Every operator call -- due
// claims, the catalogs, and through the metrics reporter (see
// provider_egress_probe_metrics.go) every finding -- goes through operator, so
// with the in-process operator (operator_transport: local) the pass makes no
// API request.
//
// Its tunnels opt in to KeepClientKeysLocal: each URL probe mints a derived
// client whose identity key nothing reads, and only this pass may skip
// publishing it. A turn the claim marks for post-quantum reads its key, so
// its clients publish (fleetprobe url_e2e.go): its session resolves the
// provider's key from the platform's own store when no contract carried one.
func newProviderUrlProbePass(
	args *ProviderEgressProbeArgs,
	operator ingest.Operator,
	tunnelConfig providertunnel.Config,
	networkId server.Id,
) *providerEgressProbePass {
	tunnelConfig.KeepClientKeysLocal = true
	return &providerEgressProbePass{
		urlProbes: true,
		readiness: newProviderEgressProbeReadiness(networkId),
		fullDue:   operator.Due,
		loadPins: func(ctx context.Context) (map[string][]string, error) {
			servedPins, err := operator.GeolocationPins(ctx)
			if err != nil {
				return nil, err
			}
			return fleetprobe.ValidatePins(servedPins)
		},
		loadPool: operator.DestinationPool,
		fullOptions: fleetprobe.FullOptions{
			UrlProbe:                      true,
			TunnelConfig:                  providerEgressProbeTunnelConfig(tunnelConfig, providerUrlProbeBatch(args)),
			NewPeerClientPublicKeyFetcher: newProviderUrlProbePeerClientPublicKeyFetcher,
		},
		fullSink:     newEgressProbeMetricsReporter(operator, lookupProviderEgressCountry),
		recordTally:  newProviderEgressTallyRecorder(),
		runFull:      fleetprobe.RunUrlProbes,
		refreshFleet: providerUrlProbeFleetHeartbeat(args),

		urlDnsLongLimit: newProviderUrlProbeDnsLongLimit,
	}
}

// The callback owns and joins its tunnels/control client before returning. This
// boundary persists cleanup even when the caller cancels or a callback fails.
func runWithProviderEgressShard(ctx context.Context, key model.ProberShardKey, args *ProviderEgressProbeArgs, run func(*model.ProberIdentity) (*ProviderEgressProbeResult, error)) (*ProviderEgressProbeResult, error) {
	credit, err := providerUrlProbeShardCredit(args)
	if err != nil {
		return nil, err
	}
	return runWithProberShard(ctx, "provider egress", key, credit, time.Duration(args.MaxTimeSeconds)*time.Second, run)
}

// A prober shard's drain or settle failure after its pass, joined to whatever
// the pass returned. The recurring prober bootstrap retries the cleanup, so a
// caller can tell it from the pass's own failure. Its text is the cleanup
// step's.
type proberShardCleanupError struct {
	err error
}

func (self *proberShardCleanupError) Error() string {
	return self.err.Error()
}

func (self *proberShardCleanupError) Unwrap() error {
	return self.err
}

// One prober shard's whole lifetime around run: allocation with credit, the
// identity, and the drain and settle after run returns, which the probe named
// by label owns. The callback owns and joins its tunnels/control client
// before returning; this boundary persists cleanup even when the caller
// cancels or a callback fails, and joins a cleanup failure to run's result
// as a proberShardCleanupError. The drain fences the shard's identity at
// once; its rows stay with its generation until the retention drops it
// (model.RemoveProberShardGenerations). The URL probe and the capability
// probe each run their passes in one, in shard slots of their own.
func runWithProberShard[R any](ctx context.Context, label string, key model.ProberShardKey, credit model.ByteCount, lifetime time.Duration, run func(*model.ProberIdentity) (R, error)) (result R, returnErr error) {
	owner, err := model.BeginProberShard(ctx, key, credit, lifetime)
	if err != nil {
		return result, fmt.Errorf("%s shard allocation: %w", label, err)
	}
	defer func() {
		// runWithProviderEgressControl and its tunnel owners have joined before
		// this cleanup runs. Cancellation still records draining durably; the
		// recurring bootstrap owns any unsettled or interrupted remainder.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := model.DrainProberShard(cleanupCtx, key); err != nil {
			returnErr = errors.Join(returnErr, &proberShardCleanupError{err: fmt.Errorf("%s shard drain: %w", label, err)})
			return
		}
		if err := model.SettleProberShard(cleanupCtx, key); err != nil {
			returnErr = errors.Join(returnErr, &proberShardCleanupError{err: fmt.Errorf("%s shard cleanup: %w", label, err)})
		}
	}()
	identity, err := model.ProberShardIdentity(ctx, owner)
	if err != nil {
		return result, err
	}
	return run(identity)
}
