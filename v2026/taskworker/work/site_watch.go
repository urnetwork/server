package work

// The site watch (CLOUDFLARE.md G14 in the xops repo, its outside probe):
// every 5 minutes one taskworker checks the key URL of each of our public
// sites over HTTPS (sitewatch.DefaultTargets): ur.io and ur.xyz, the apt
// repository's InRelease and the AltStore source, the status page and the api
// front. A check passes when the URL answers its status, without a redirect,
// within the request timeout, and for the InRelease with a signed release
// file. Each check records the status, the latency and the expiry of the
// certificate the site presented.
//
// The checks run from our own hosts, so they catch a site, its vendor or
// Cloudflare failing, not our own network being down.
//
// What the watch has seen rides from run to run in the task's arguments: the
// run is claimed by whichever taskworker is free, and its post schedules the
// next run with them. Each target carries its last check, its last success
// and the expiry of the last certificate it presented, which a check that
// gets no certificate keeps. A chain that loses its arguments starts again:
// each target's last success becomes the time the watch began, and its next
// check restores the rest.
//
// What the state holds is exported as gauges by the process that ran the last
// run, for ObservationTtl only (site_watch_metrics.go), and read by the warp
// alert rules (grafana/alerting/site-watch.yml in the warp repo). How long a
// target has gone without a success is its last check's time less its last
// success's, which every process exporting the state agrees on, and which
// stops growing when the watch stops: a target with no success for 10
// minutes warns (SiteDown) and for 30 minutes pages (SiteDownCritical). A
// certificate within 14 days of its expiry warns (SiteCertExpiring), and so
// do a target left unchecked (SiteWatchStale) and a watch that stops running
// (SiteWatchStopped).

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/sitewatch"
	"github.com/urnetwork/server/v2026/task"
)

// One schedule fleet-wide.
const siteWatchTaskKey = "site_watch"

// The tunables of the site watch.
type SiteWatchSettings struct {
	// Time between runs.
	Cadence time.Duration
	// How long a run's observation is exported: six runs, so one late run
	// leaves no gap, and a target left unchecked for 15 minutes still exports
	// its last check's time for SiteWatchStale.
	ObservationTtl time.Duration
	// The longest one run may take. The checks run at once, each within the
	// check's request timeout.
	MaxTime time.Duration
	// The envs the watch runs in. It checks production's sites, so in any
	// other env a run only keeps the schedule.
	Envs []string
	// Each check's settings.
	Check *sitewatch.CheckSettings
}

func DefaultSiteWatchSettings() *SiteWatchSettings {
	return &SiteWatchSettings{
		Cadence:        5 * time.Minute,
		ObservationTtl: 30 * time.Minute,
		MaxTime:        2 * time.Minute,
		Envs:           []string{"main"},
		Check:          sitewatch.DefaultCheckSettings(),
	}
}

// Replaced by tests.
var siteWatchSettingsFunc = DefaultSiteWatchSettings

// The watch's state carried to the next run.
type SiteWatchArgs struct {
	// keyed by the target's name
	Targets map[string]*SiteWatchTargetState `json:"targets,omitempty"`
}

// One target's checks.
type SiteWatchTargetState struct {
	// the last check: when, its outcome, the status answered (0 for none) and
	// its latency
	CheckedAt  time.Time     `json:"checked_at,omitempty"`
	Outcome    string        `json:"outcome,omitempty"`
	StatusCode int           `json:"status_code,omitempty"`
	Latency    time.Duration `json:"latency,omitempty"`
	// when a check last passed
	SucceededAt time.Time `json:"succeeded_at,omitempty"`
	// when the watch began checking the target, which stands for SucceededAt
	// until the first pass, so a target that never passes goes down too
	WatchedSince time.Time `json:"watched_since,omitempty"`
	// the expiry of the last certificate the target presented, kept while its
	// checks get none
	CertificateNotAfter time.Time `json:"certificate_not_after,omitempty"`
}

// What one run did.
type SiteWatchResult struct {
	Checks int `json:"checks"`
	// checks that did not pass
	Failed int `json:"failed"`
	// why the run checked nothing
	Skip string `json:"skip,omitempty"`
	// the next run's state
	State *SiteWatchArgs `json:"state,omitempty"`
}

// Schedules the first run one cadence from now, at startup. A pending run
// keeps its earlier time and its state, so a fleet restart neither moves nor
// resets the chain.
func ScheduleSiteWatch(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleSiteWatchAt(clientSession, tx, &SiteWatchArgs{}, server.NowUtc().Add(siteWatchSettingsFunc().Cadence))
}

func scheduleSiteWatchAt(clientSession *session.ClientSession, tx server.PgTx, args *SiteWatchArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		SiteWatch,
		args,
		clientSession,
		task.RunOnce(siteWatchTaskKey),
		task.RunAt(runAt),
		task.MaxTime(siteWatchSettingsFunc().MaxTime),
	)
}

// Checks every target once.
func SiteWatch(args *SiteWatchArgs, clientSession *session.ClientSession) (*SiteWatchResult, error) {
	return runSiteWatch(clientSession.Ctx, args, siteWatchSettingsFunc(), defaultSiteWatchDependencies())
}

// Schedules the next run one cadence after this one, with this run's state.
func SiteWatchPost(
	args *SiteWatchArgs,
	result *SiteWatchResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := result.State
	if next == nil {
		next = args
	}
	scheduleSiteWatchAt(clientSession, tx, next, server.NowUtc().Add(siteWatchSettingsFunc().Cadence))
	return nil
}

// What a run reads from where it runs. Tests replace each.
type siteWatchDependencies struct {
	env     func() string
	targets func() []*sitewatch.Target
	// the transport of the run's client, made only in a run that checks
	transport func() *http.Transport
	// the time stamped on the state
	now func() time.Time
	// the clock latencies are measured with
	clock func() time.Time
}

func defaultSiteWatchDependencies() *siteWatchDependencies {
	return &siteWatchDependencies{
		env: func() string {
			env, _ := server.Env()
			return env
		},
		targets:   sitewatch.DefaultTargets,
		transport: server.NewHttpTransport,
		now:       server.NowUtc,
		clock:     time.Now,
	}
}

func runSiteWatch(ctx context.Context, args *SiteWatchArgs, settings *SiteWatchSettings, dependencies *siteWatchDependencies) (*SiteWatchResult, error) {
	if args == nil {
		args = &SiteWatchArgs{}
	}
	if env := dependencies.env(); !slices.Contains(settings.Envs, env) {
		return &SiteWatchResult{
			Skip:  "the watch runs in " + strings.Join(settings.Envs, ", ") + ", not " + env,
			State: args,
		}, nil
	}
	now := dependencies.now()
	targets := dependencies.targets()
	client := sitewatch.NewHttpClient(settings.Check, dependencies.transport())
	defer client.CloseIdleConnections()

	checkResults := make([]*sitewatch.Result, len(targets))
	checkErrs := make([]error, len(targets))
	var wait sync.WaitGroup
	for index, target := range targets {
		wait.Add(1)
		go func() {
			defer wait.Done()
			checkResults[index], checkErrs[index] = sitewatch.Check(ctx, client, target, settings.Check, dependencies.clock)
		}()
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		// the task retries a canceled run with its arguments
		return nil, err
	}
	for index, err := range checkErrs {
		if err != nil {
			// a URL that makes no request is the code's error, not the site's
			return nil, fmt.Errorf("%s: %w", targets[index].Name, err)
		}
	}

	state := &SiteWatchArgs{Targets: map[string]*SiteWatchTargetState{}}
	result := &SiteWatchResult{State: state}
	for index, target := range targets {
		checkResult := checkResults[index]
		targetState := &SiteWatchTargetState{}
		if previous := args.Targets[target.Name]; previous != nil {
			*targetState = *previous
		}
		if targetState.WatchedSince.IsZero() {
			targetState.WatchedSince = now
		}
		targetState.CheckedAt = now
		targetState.Outcome = checkResult.Outcome
		targetState.StatusCode = checkResult.StatusCode
		targetState.Latency = checkResult.Latency
		if !checkResult.CertificateNotAfter.IsZero() {
			targetState.CertificateNotAfter = checkResult.CertificateNotAfter.UTC()
		}
		result.Checks += 1
		if checkResult.Ok() {
			targetState.SucceededAt = now
		} else {
			result.Failed += 1
			lastSuccess := "none since " + targetState.WatchedSince.Format(time.RFC3339)
			if !targetState.SucceededAt.IsZero() {
				lastSuccess = targetState.SucceededAt.Format(time.RFC3339)
			}
			glog.Warningf(
				"[sitewatch]%s: %s %s after %s (status %d): %s; last success %s\n",
				target.Name, target.Url, checkResult.Outcome, checkResult.Latency, checkResult.StatusCode, checkResult.Detail, lastSuccess,
			)
		}
		siteWatchChecksCounter.WithLabelValues(target.Name, checkResult.Outcome).Inc()
		state.Targets[target.Name] = targetState
	}
	observeSiteWatch(targets, state, settings.ObservationTtl)
	glog.Infof("[sitewatch]%d checks, %d failed\n", result.Checks, result.Failed)
	return result, nil
}
