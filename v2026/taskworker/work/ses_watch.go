package work

// The SES reputation watch: every 10 minutes one taskworker reads the SES
// account's bounce and complaint rates as SES publishes them to CloudWatch
// (seswatch.ReadRates), so the warp alert rules
// (grafana/alerting/ses-watch.yml in the warp repo) warn at 4% bounces or
// 0.08% complaints, before AWS's review lines at 5% and 0.1%.
//
// What the watch has read rides from run to run in the task's arguments: the
// run is claimed by whichever taskworker is free, and its post schedules the
// next run with them. A run that reads a datapoint of each rate moves the last
// success to now. A run whose read fails, or whose window holds no datapoint
// of a rate, keeps each rate's latest datapoint and the last success as they
// were: the gauges keep the last rates read, and the last success ages, which
// is what SesWatchStale alerts on. A chain that loses its arguments starts
// again with no datapoint, and its next read restores them.
//
// What the state holds is exported as gauges by the process that ran the last
// run, for ObservationTtl only (ses_watch_metrics.go): a watch that stops
// running leaves no gauge, which is what SesWatchStopped alerts on.
//
// The read uses the account mail sender's AWS credentials
// (seswatch.NewCloudWatchApi), whose identity needs cloudwatch:GetMetricData.

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/seswatch"
	"github.com/urnetwork/server/v2026/task"
)

// One schedule fleet-wide.
const sesWatchTaskKey = "ses_watch"

// The outcomes of a read, the counter's label values.
const (
	// a datapoint of each rate
	sesWatchOutcomeRead = "read"
	// CloudWatch answered with no datapoint of one rate or both in the lookback
	sesWatchOutcomeNoData = "no_data"
	sesWatchOutcomeFailed = "failed"
)

func sesWatchReadOutcomes() []string {
	return []string{sesWatchOutcomeRead, sesWatchOutcomeNoData, sesWatchOutcomeFailed}
}

// The tunables of the SES watch.
type SesWatchSettings struct {
	// Time between runs. SES publishes a datapoint of each rate about every 15
	// to 20 minutes, so a run reads each one within 10 minutes of it.
	Cadence time.Duration
	// How long a run's observation is exported: three runs, so one late run
	// leaves no gap.
	ObservationTtl time.Duration
	// The longest one run may take.
	MaxTime time.Duration
	// The envs the watch runs in. It reads production's SES account, with
	// credentials only production's vault holds, so in any other env a run
	// only keeps the schedule.
	Envs []string
	// The CloudWatch read's settings.
	Reader *seswatch.ReaderSettings
}

func DefaultSesWatchSettings() *SesWatchSettings {
	return &SesWatchSettings{
		Cadence:        10 * time.Minute,
		ObservationTtl: 30 * time.Minute,
		MaxTime:        2 * time.Minute,
		Envs:           []string{"main"},
		Reader:         seswatch.DefaultReaderSettings(),
	}
}

// Replaced by tests.
var sesWatchSettingsFunc = DefaultSesWatchSettings

// The watch's state carried to the next run.
type SesWatchArgs struct {
	// each rate's latest datapoint read, nil until one is
	Bounce    *seswatch.Datapoint `json:"bounce,omitempty"`
	Complaint *seswatch.Datapoint `json:"complaint,omitempty"`
	// when a run last read a datapoint of each rate
	SucceededAt time.Time `json:"succeeded_at,omitempty"`
	// when the watch began, which stands for SucceededAt until the first
	// success, so a watch that never succeeds goes stale too
	WatchedSince time.Time `json:"watched_since,omitempty"`
}

// What one run did.
type SesWatchResult struct {
	Outcome string `json:"outcome,omitempty"`
	// why the run read nothing
	Skip string `json:"skip,omitempty"`
	// the next run's state
	State *SesWatchArgs `json:"state,omitempty"`
}

// Schedules the first run one cadence from now, at startup. A pending run
// keeps its earlier time and its state, so a fleet restart neither moves nor
// resets the chain.
func ScheduleSesWatch(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleSesWatchAt(clientSession, tx, &SesWatchArgs{}, server.NowUtc().Add(sesWatchSettingsFunc().Cadence))
}

func scheduleSesWatchAt(clientSession *session.ClientSession, tx server.PgTx, args *SesWatchArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		SesWatch,
		args,
		clientSession,
		task.RunOnce(sesWatchTaskKey),
		task.RunAt(runAt),
		task.MaxTime(sesWatchSettingsFunc().MaxTime),
	)
}

// Reads the latest bounce and complaint rates.
func SesWatch(args *SesWatchArgs, clientSession *session.ClientSession) (*SesWatchResult, error) {
	settings := sesWatchSettingsFunc()
	return runSesWatch(clientSession.Ctx, args, settings, defaultSesWatchDependencies(settings))
}

// Schedules the next run one cadence after this one, with this run's state.
func SesWatchPost(
	args *SesWatchArgs,
	result *SesWatchResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := result.State
	if next == nil {
		next = args
	}
	scheduleSesWatchAt(clientSession, tx, next, server.NowUtc().Add(sesWatchSettingsFunc().Cadence))
	return nil
}

// What a run reads from where it runs. Tests replace each.
type sesWatchDependencies struct {
	env func() string
	// made only in a run that reads
	api func() (seswatch.MetricDataApi, error)
	now func() time.Time
}

func defaultSesWatchDependencies(settings *SesWatchSettings) *sesWatchDependencies {
	return &sesWatchDependencies{
		env: func() string {
			env, _ := server.Env()
			return env
		},
		api: func() (seswatch.MetricDataApi, error) {
			return seswatch.NewCloudWatchApi(settings.Reader)
		},
		now: server.NowUtc,
	}
}

func runSesWatch(ctx context.Context, args *SesWatchArgs, settings *SesWatchSettings, dependencies *sesWatchDependencies) (*SesWatchResult, error) {
	if args == nil {
		args = &SesWatchArgs{}
	}
	if env := dependencies.env(); !slices.Contains(settings.Envs, env) {
		return &SesWatchResult{
			Skip:  "the watch runs in " + strings.Join(settings.Envs, ", ") + ", not " + env,
			State: args,
		}, nil
	}
	now := dependencies.now()
	state := &SesWatchArgs{}
	*state = *args
	if state.WatchedSince.IsZero() {
		state.WatchedSince = now
	}
	result := &SesWatchResult{State: state}

	rates, err := func() (*seswatch.Rates, error) {
		api, err := dependencies.api()
		if err != nil {
			return nil, err
		}
		readCtx, readCancel := context.WithTimeout(ctx, settings.Reader.RequestTimeout)
		defer readCancel()
		return seswatch.ReadRates(readCtx, api, settings.Reader, now)
	}()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// the task retries a canceled run with its arguments
			return nil, ctxErr
		}
		result.Outcome = sesWatchOutcomeFailed
		glog.Warningf("[seswatch]the CloudWatch read failed: %s\n", err)
	} else {
		// a datapoint read replaces the one kept unless it is older
		latest := func(kept *seswatch.Datapoint, read *seswatch.Datapoint) *seswatch.Datapoint {
			if read == nil || (kept != nil && read.Time.Before(kept.Time)) {
				return kept
			}
			return read
		}
		state.Bounce = latest(state.Bounce, rates.Bounce)
		state.Complaint = latest(state.Complaint, rates.Complaint)
		missing := []string{}
		if rates.Bounce == nil {
			missing = append(missing, seswatch.MetricBounceRate)
		}
		if rates.Complaint == nil {
			missing = append(missing, seswatch.MetricComplaintRate)
		}
		if len(missing) == 0 {
			result.Outcome = sesWatchOutcomeRead
			state.SucceededAt = now
		} else {
			result.Outcome = sesWatchOutcomeNoData
			glog.Warningf("[seswatch]CloudWatch holds no datapoint of %s in the last %s\n", strings.Join(missing, " or "), settings.Reader.Lookback)
		}
	}
	sesWatchReadsCounter.WithLabelValues(result.Outcome).Inc()
	observeSesWatch(state, settings.ObservationTtl)

	describe := func(datapoint *seswatch.Datapoint) string {
		if datapoint == nil {
			return "unknown"
		}
		return strconv.FormatFloat(datapoint.Value, 'g', 6, 64) + " at " + datapoint.Time.Format(time.RFC3339)
	}
	glog.Infof("[seswatch]%s: bounce rate %s, complaint rate %s\n", result.Outcome, describe(state.Bounce), describe(state.Complaint))
	return result, nil
}
