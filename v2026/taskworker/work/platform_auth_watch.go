package work

// The watch of the fronts' post-quantum server keys (G2; platformauth, connect
// PLATFORM-AUTH.md §7). Every Cadence one taskworker reads the issue log
// (model/platform_auth_model.go) and exports, for ObservationTtl only, as the
// DNS and CT watches do:
//   - urnetwork_taskworker_platform_auth_unscheduled_issues: issues in the
//     last Lookback the daily schedule did not make, by hand or outside its
//     window (platformauth.IssueSettings); any one alerts at once;
//   - urnetwork_taskworker_platform_auth_key_end_timestamp_seconds{front_host}: when
//     each front host's newest key ends, 0 for a host with none; a key that
//     ends within a day alerts, a missed daily issue;
//   - urnetwork_taskworker_platform_auth_watch_run_timestamp_seconds.
// The rules are the warp repo's grafana/alerting/platform-auth.yml. Each
// unscheduled issue is also logged with its host, time, issuer and schedule:
// no key, no seed and no certificate bytes.
//
// The watch holds no secret: it reads hosts, times and schedules.

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/platformauth"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// One schedule fleet-wide.
const platformAuthWatchTaskKey = "platform_auth_watch"

func DefaultPlatformAuthWatchSettings() *PlatformAuthWatchSettings {
	return &PlatformAuthWatchSettings{
		Cadence:        10 * time.Minute,
		Lookback:       6 * time.Hour,
		ObservationTtl: 30 * time.Minute,
		MaxTime:        2 * time.Minute,
	}
}

// The tunables of the watch.
type PlatformAuthWatchSettings struct {
	// Time between runs. 10 minutes: an unscheduled issue alerts within it.
	Cadence time.Duration
	// How far back an issue is judged. 6 hours: an unscheduled issue is seen
	// through a watch outage of a few hours, and the alert of an expected
	// manual issue clears the same morning.
	Lookback time.Duration
	// How long a run's gauges are exported: three runs.
	ObservationTtl time.Duration
	// The longest a run may take.
	MaxTime time.Duration
}

var platformAuthWatchSettingsFunc = DefaultPlatformAuthWatchSettings

type PlatformAuthWatchArgs struct {
}

type PlatformAuthWatchResult struct {
	Issues      int `json:"issues"`
	Unscheduled int `json:"unscheduled"`
	Hosts       int `json:"hosts"`
}

// Schedules the first run one cadence from now, at startup. A pending run
// keeps its time.
func SchedulePlatformAuthWatch(clientSession *session.ClientSession, tx server.PgTx) {
	schedulePlatformAuthWatchAt(clientSession, tx, server.NowUtc().Add(platformAuthWatchSettingsFunc().Cadence))
}

func schedulePlatformAuthWatchAt(clientSession *session.ClientSession, tx server.PgTx, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		PlatformAuthWatch,
		&PlatformAuthWatchArgs{},
		clientSession,
		task.RunOnce(platformAuthWatchTaskKey),
		task.RunAt(runAt),
		task.MaxTime(platformAuthWatchSettingsFunc().MaxTime),
	)
}

// Reads the issue log and exports what the alerts read.
func PlatformAuthWatch(args *PlatformAuthWatchArgs, clientSession *session.ClientSession) (*PlatformAuthWatchResult, error) {
	return runPlatformAuthWatch(clientSession.Ctx, platformAuthWatchSettingsFunc(), platformauth.DefaultIssueSettings(), defaultPlatformAuthWatchDependencies())
}

// Schedules the next run one cadence after this one.
func PlatformAuthWatchPost(
	args *PlatformAuthWatchArgs,
	result *PlatformAuthWatchResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	schedulePlatformAuthWatchAt(clientSession, tx, server.NowUtc().Add(platformAuthWatchSettingsFunc().Cadence))
	return nil
}

// What a run reads. Tests replace each.
type platformAuthWatchDependencies struct {
	issues      func(ctx context.Context, since time.Time) []*model.PlatformAuthIssue
	hostKeyEnds func(ctx context.Context) map[string]time.Time
	// the front hosts of the edge inventory; an error leaves them out
	hosts func() ([]string, error)
	now   func() time.Time
}

func defaultPlatformAuthWatchDependencies() *platformAuthWatchDependencies {
	return &platformAuthWatchDependencies{
		issues: model.GetPlatformAuthIssues,
		hostKeyEnds: func(ctx context.Context) map[string]time.Time {
			return model.GetPlatformAuthHostKeyEnds(ctx, int(protocol.PlatformKeyPurposeServer))
		},
		hosts: func() ([]string, error) {
			resource, err := server.Vault.SimpleResource("services.yml")
			if err != nil {
				return nil, err
			}
			servicesYamlBytes, err := resource.BytesE()
			if err != nil {
				return nil, err
			}
			return platformauth.InventoryHosts(servicesYamlBytes)
		},
		now: time.Now,
	}
}

func runPlatformAuthWatch(
	ctx context.Context,
	settings *PlatformAuthWatchSettings,
	issueSettings *platformauth.IssueSettings,
	dependencies *platformAuthWatchDependencies,
) (*PlatformAuthWatchResult, error) {
	now := dependencies.now()
	issues := dependencies.issues(ctx, now.Add(-settings.Lookback))
	unscheduled := 0
	for _, issue := range issues {
		if issueSettings.Scheduled(issue) {
			continue
		}
		unscheduled += 1
		glog.Warningf(
			"[platformauth]an unscheduled issue: a key for %s at %s by %s (%s)\n",
			issue.Host,
			issue.IssueTime.UTC().Format(time.RFC3339),
			issue.IssuerHost,
			issue.Schedule,
		)
	}
	hostEnds := map[string]time.Time{}
	if hosts, err := dependencies.hosts(); err == nil {
		for _, host := range hosts {
			hostEnds[host] = time.Time{}
		}
	} else {
		glog.Infof("[platformauth]the front hosts did not load: %s\n", err)
	}
	for host, end := range dependencies.hostKeyEnds(ctx) {
		hostEnds[host] = end
	}
	observePlatformAuthWatch(unscheduled, hostEnds, now, settings.ObservationTtl)
	return &PlatformAuthWatchResult{
		Issues:      len(issues),
		Unscheduled: unscheduled,
		Hosts:       len(hostEnds),
	}, nil
}

var (
	platformAuthUnscheduledIssuesDesc = prometheus.NewDesc(
		"urnetwork_taskworker_platform_auth_unscheduled_issues",
		"Post-quantum server keys issued for the fronts in the last 6 hours that the daily schedule did not make: by hand, or outside the daily window (platformauth)",
		nil, nil,
	)
	platformAuthKeyEndDesc = prometheus.NewDesc(
		"urnetwork_taskworker_platform_auth_key_end_timestamp_seconds",
		"When the newest post-quantum server key of a front host ends, unix seconds; 0 for a host of the edge inventory with none. The label is front_host: host is the metrics push's own (server.StatsPushReservedLabelNames)",
		[]string{"front_host"}, nil,
	)
	platformAuthWatchRunDesc = prometheus.NewDesc(
		"urnetwork_taskworker_platform_auth_watch_run_timestamp_seconds",
		"When the last platform-auth watch run finished, unix seconds",
		nil, nil,
	)
)

// One run's reading.
type platformAuthWatchObservation struct {
	observedAt  time.Time
	ttl         time.Duration
	unscheduled int
	hostEnds    map[string]time.Time
}

type platformAuthWatchCollector struct {
	stateLock   sync.Mutex
	observation *platformAuthWatchObservation
	nowForTest  func() time.Time
}

var platformAuthWatchObservations = &platformAuthWatchCollector{}

func init() {
	prometheus.MustRegister(platformAuthWatchObservations)
}

func (self *platformAuthWatchCollector) now() time.Time {
	if self.nowForTest != nil {
		return self.nowForTest()
	}
	return time.Now()
}

func observePlatformAuthWatch(unscheduled int, hostEnds map[string]time.Time, observedAt time.Time, ttl time.Duration) {
	platformAuthWatchObservations.stateLock.Lock()
	defer platformAuthWatchObservations.stateLock.Unlock()
	platformAuthWatchObservations.observation = &platformAuthWatchObservation{
		observedAt:  observedAt,
		ttl:         ttl,
		unscheduled: unscheduled,
		hostEnds:    hostEnds,
	}
}

// See prometheus.Collector.
func (self *platformAuthWatchCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- platformAuthUnscheduledIssuesDesc
	ch <- platformAuthKeyEndDesc
	ch <- platformAuthWatchRunDesc
}

// See prometheus.Collector. Nothing once the last run is older than its TTL.
func (self *platformAuthWatchCollector) Collect(ch chan<- prometheus.Metric) {
	observation := func() *platformAuthWatchObservation {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.observation
	}()
	if observation == nil || observation.ttl <= self.now().Sub(observation.observedAt) {
		return
	}
	ch <- prometheus.MustNewConstMetric(platformAuthUnscheduledIssuesDesc, prometheus.GaugeValue, float64(observation.unscheduled))
	hosts := []string{}
	for host := range observation.hostEnds {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	for _, host := range hosts {
		end := observation.hostEnds[host]
		value := 0.0
		if !end.IsZero() {
			value = float64(end.Unix())
		}
		ch <- prometheus.MustNewConstMetric(platformAuthKeyEndDesc, prometheus.GaugeValue, value, host)
	}
	ch <- prometheus.MustNewConstMetric(platformAuthWatchRunDesc, prometheus.GaugeValue, float64(observation.observedAt.Unix()))
}
