package work

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/cloudwatch"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026/seswatch"
)

// Answers each query with the datapoints of the metric it names, or every
// call with err when set, counting the calls.
type testSesWatchApi struct {
	metricNameDatapoints map[string][]seswatch.Datapoint
	err                  error
	calls                int
}

func (self *testSesWatchApi) GetMetricDataWithContext(ctx aws.Context, input *cloudwatch.GetMetricDataInput, opts ...request.Option) (*cloudwatch.GetMetricDataOutput, error) {
	self.calls += 1
	if self.err != nil {
		return nil, self.err
	}
	output := &cloudwatch.GetMetricDataOutput{}
	for _, query := range input.MetricDataQueries {
		result := &cloudwatch.MetricDataResult{
			Id:         query.Id,
			StatusCode: aws.String(cloudwatch.StatusCodeComplete),
			Timestamps: []*time.Time{},
			Values:     []*float64{},
		}
		for _, datapoint := range self.metricNameDatapoints[aws.StringValue(query.MetricStat.Metric.MetricName)] {
			result.Timestamps = append(result.Timestamps, aws.Time(datapoint.Time))
			result.Values = append(result.Values, aws.Float64(datapoint.Value))
		}
		output.MetricDataResults = append(output.MetricDataResults, result)
	}
	return output, nil
}

// Pins the SES watch collector's clock for one test, from the test goroutine
// only, and starts the test without an observation.
func pinTestSesWatchClock(t testing.TB, now *time.Time) {
	t.Helper()
	sesWatchObservations.stateLock.Lock()
	previous := sesWatchObservations.nowForTest
	previousObservation := sesWatchObservations.observation
	sesWatchObservations.nowForTest = func() time.Time { return *now }
	sesWatchObservations.observation = nil
	sesWatchObservations.stateLock.Unlock()
	t.Cleanup(func() {
		sesWatchObservations.stateLock.Lock()
		defer sesWatchObservations.stateLock.Unlock()
		sesWatchObservations.nowForTest = previous
		sesWatchObservations.observation = previousObservation
	})
}

func newTestSesWatchDependencies(api *testSesWatchApi, now *time.Time) *sesWatchDependencies {
	return &sesWatchDependencies{
		env: func() string { return "main" },
		api: func() (seswatch.MetricDataApi, error) { return api, nil },
		now: func() time.Time { return *now },
	}
}

func requireTestSesWatchGaugeAbsent(t testing.TB, name string, labels map[string]string) {
	t.Helper()
	if value, ok := testGatheredExtenderDnsGauge(t, name, labels); ok {
		t.Fatalf("%s%v = %v is exported, want none", name, labels, value)
	}
}

func requireTestSesWatchDatapoint(t testing.TB, name string, got *seswatch.Datapoint, want seswatch.Datapoint) {
	t.Helper()
	if got == nil || !got.Time.Equal(want.Time) || got.Value != want.Value {
		t.Fatalf("%s = %+v, want %+v", name, got, want)
	}
}

// A run exports each rate's latest datapoint as the rate gauges, the
// datapoints' times, the success and the run, and carries the datapoints and
// the success to the next run in its arguments, through json as the task
// stores them.
func TestSesWatchExportsTheLatestRates(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSesWatchClock(t, &now)
	api := &testSesWatchApi{metricNameDatapoints: map[string][]seswatch.Datapoint{
		seswatch.MetricBounceRate: {
			{Time: now.Add(-35 * time.Minute), Value: 0.011},
			{Time: now.Add(-20 * time.Minute), Value: 0.012},
		},
		seswatch.MetricComplaintRate: {
			{Time: now.Add(-20 * time.Minute), Value: 0.0004},
		},
	}}
	readCount := testutil.ToFloat64(sesWatchReadsCounter.WithLabelValues(sesWatchOutcomeRead))

	result, err := runSesWatch(context.Background(), &SesWatchArgs{}, DefaultSesWatchSettings(), newTestSesWatchDependencies(api, &now))
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != sesWatchOutcomeRead || result.Skip != "" || !result.State.SucceededAt.Equal(now) || !result.State.WatchedSince.Equal(now) {
		t.Fatalf("result = %+v, state %+v", *result, *result.State)
	}
	requireTestSesWatchDatapoint(t, "bounce", result.State.Bounce, seswatch.Datapoint{Time: now.Add(-20 * time.Minute), Value: 0.012})
	requireTestSesWatchDatapoint(t, "complaint", result.State.Complaint, seswatch.Datapoint{Time: now.Add(-20 * time.Minute), Value: 0.0004})
	if got := testutil.ToFloat64(sesWatchReadsCounter.WithLabelValues(sesWatchOutcomeRead)); got != readCount+1 {
		t.Fatalf("read count = %v, want %v", got, readCount+1)
	}

	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_bounce_rate", map[string]string{}, 0.012)
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_complaint_rate", map[string]string{}, 0.0004)
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_datapoint_timestamp_seconds", map[string]string{"rate": "bounce"}, float64(now.Add(-20*time.Minute).Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_datapoint_timestamp_seconds", map[string]string{"rate": "complaint"}, float64(now.Add(-20*time.Minute).Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_success_timestamp_seconds", map[string]string{}, float64(now.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_run_timestamp_seconds", map[string]string{}, float64(now.Unix()))

	stateJson, err := json.Marshal(result.State)
	if err != nil {
		t.Fatal(err)
	}
	var carried SesWatchArgs
	if err := json.Unmarshal(stateJson, &carried); err != nil {
		t.Fatal(err)
	}
	requireTestSesWatchDatapoint(t, "carried bounce", carried.Bounce, *result.State.Bounce)
	requireTestSesWatchDatapoint(t, "carried complaint", carried.Complaint, *result.State.Complaint)
	if !carried.SucceededAt.Equal(now) || !carried.WatchedSince.Equal(now) {
		t.Fatalf("carried state = %s", stateJson)
	}
}

// A read that fails, whether CloudWatch refuses the call or the client
// cannot be made, leaves the last success where it was, so it ages towards
// SesWatchStale, and keeps exporting the rates last read.
func TestSesWatchFailedReadKeepsTheLastSuccess(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := start
	pinTestSesWatchClock(t, &now)
	api := &testSesWatchApi{metricNameDatapoints: map[string][]seswatch.Datapoint{
		seswatch.MetricBounceRate:    {{Time: start.Add(-15 * time.Minute), Value: 0.021}},
		seswatch.MetricComplaintRate: {{Time: start.Add(-15 * time.Minute), Value: 0.0003}},
	}}
	dependencies := newTestSesWatchDependencies(api, &now)
	settings := DefaultSesWatchSettings()
	first, err := runSesWatch(context.Background(), &SesWatchArgs{}, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if first.Outcome != sesWatchOutcomeRead || !first.State.SucceededAt.Equal(start) {
		t.Fatalf("first run = %+v", *first)
	}

	failedCount := testutil.ToFloat64(sesWatchReadsCounter.WithLabelValues(sesWatchOutcomeFailed))
	api.err = awserr.New("AccessDenied", "not authorized to perform cloudwatch:GetMetricData", nil)
	now = start.Add(settings.Cadence)
	refused, err := runSesWatch(context.Background(), first.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	dependencies.api = func() (seswatch.MetricDataApi, error) { return nil, errors.New("no credentials") }
	now = start.Add(2 * settings.Cadence)
	unmade, err := runSesWatch(context.Background(), refused.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range []*SesWatchResult{refused, unmade} {
		if result.Outcome != sesWatchOutcomeFailed || !result.State.SucceededAt.Equal(start) || !result.State.WatchedSince.Equal(start) {
			t.Fatalf("failed run = %+v, state %+v", *result, *result.State)
		}
		requireTestSesWatchDatapoint(t, "kept bounce", result.State.Bounce, seswatch.Datapoint{Time: start.Add(-15 * time.Minute), Value: 0.021})
		requireTestSesWatchDatapoint(t, "kept complaint", result.State.Complaint, seswatch.Datapoint{Time: start.Add(-15 * time.Minute), Value: 0.0003})
	}
	if got := testutil.ToFloat64(sesWatchReadsCounter.WithLabelValues(sesWatchOutcomeFailed)); got != failedCount+2 {
		t.Fatalf("failed count = %v, want %v", got, failedCount+2)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_success_timestamp_seconds", map[string]string{}, float64(start.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_run_timestamp_seconds", map[string]string{}, float64(now.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_bounce_rate", map[string]string{}, 0.021)
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_complaint_rate", map[string]string{}, 0.0003)
}

// A window with no datapoint is no success: the watch's first run exports no
// rate at all, never a zero, and the time the watch began stands for the last
// success. A later window missing one rate refreshes the other, keeps the
// missing one's last datapoint, and leaves the last success where it was.
func TestSesWatchWithoutDatapointsKeepsWhatItRead(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := start
	pinTestSesWatchClock(t, &now)
	api := &testSesWatchApi{metricNameDatapoints: map[string][]seswatch.Datapoint{}}
	dependencies := newTestSesWatchDependencies(api, &now)
	settings := DefaultSesWatchSettings()
	noDataCount := testutil.ToFloat64(sesWatchReadsCounter.WithLabelValues(sesWatchOutcomeNoData))

	empty, err := runSesWatch(context.Background(), &SesWatchArgs{}, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Outcome != sesWatchOutcomeNoData || empty.State.Bounce != nil || empty.State.Complaint != nil || !empty.State.SucceededAt.IsZero() || !empty.State.WatchedSince.Equal(start) {
		t.Fatalf("empty run = %+v, state %+v", *empty, *empty.State)
	}
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_bounce_rate", map[string]string{})
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_complaint_rate", map[string]string{})
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_datapoint_timestamp_seconds", map[string]string{"rate": "bounce"})
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_success_timestamp_seconds", map[string]string{}, float64(start.Unix()))
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_run_timestamp_seconds", map[string]string{}, float64(start.Unix()))

	now = start.Add(settings.Cadence)
	api.metricNameDatapoints = map[string][]seswatch.Datapoint{
		seswatch.MetricBounceRate:    {{Time: now.Add(-5 * time.Minute), Value: 0.031}},
		seswatch.MetricComplaintRate: {{Time: now.Add(-5 * time.Minute), Value: 0.0006}},
	}
	read, err := runSesWatch(context.Background(), empty.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if read.Outcome != sesWatchOutcomeRead || !read.State.SucceededAt.Equal(now) || !read.State.WatchedSince.Equal(start) {
		t.Fatalf("read run = %+v, state %+v", *read, *read.State)
	}
	succeededAt := now

	now = start.Add(2 * settings.Cadence)
	api.metricNameDatapoints = map[string][]seswatch.Datapoint{
		seswatch.MetricBounceRate: {{Time: now.Add(-5 * time.Minute), Value: 0.033}},
	}
	partial, err := runSesWatch(context.Background(), read.State, settings, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if partial.Outcome != sesWatchOutcomeNoData || !partial.State.SucceededAt.Equal(succeededAt) {
		t.Fatalf("partial run = %+v, state %+v", *partial, *partial.State)
	}
	requireTestSesWatchDatapoint(t, "refreshed bounce", partial.State.Bounce, seswatch.Datapoint{Time: now.Add(-5 * time.Minute), Value: 0.033})
	requireTestSesWatchDatapoint(t, "kept complaint", partial.State.Complaint, *read.State.Complaint)
	if got := testutil.ToFloat64(sesWatchReadsCounter.WithLabelValues(sesWatchOutcomeNoData)); got != noDataCount+2 {
		t.Fatalf("no data count = %v, want %v", got, noDataCount+2)
	}
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_bounce_rate", map[string]string{}, 0.033)
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_complaint_rate", map[string]string{}, 0.0006)
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_success_timestamp_seconds", map[string]string{}, float64(succeededAt.Unix()))
}

// A process exports a run's observation for ObservationTtl only, so a watch
// that stops leaves no gauge.
func TestSesWatchObservationExpires(t *testing.T) {
	start := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	now := start
	pinTestSesWatchClock(t, &now)
	api := &testSesWatchApi{metricNameDatapoints: map[string][]seswatch.Datapoint{
		seswatch.MetricBounceRate:    {{Time: start.Add(-15 * time.Minute), Value: 0.01}},
		seswatch.MetricComplaintRate: {{Time: start.Add(-15 * time.Minute), Value: 0.0001}},
	}}
	settings := DefaultSesWatchSettings()
	if _, err := runSesWatch(context.Background(), &SesWatchArgs{}, settings, newTestSesWatchDependencies(api, &now)); err != nil {
		t.Fatal(err)
	}
	now = start.Add(settings.ObservationTtl - time.Second)
	requireTestWatchGauge(t, "urnetwork_taskworker_ses_watch_run_timestamp_seconds", map[string]string{}, float64(start.Unix()))
	now = start.Add(settings.ObservationTtl)
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_run_timestamp_seconds", map[string]string{})
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_bounce_rate", map[string]string{})
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_success_timestamp_seconds", map[string]string{})
}

// Outside its envs the watch makes no client, reads nothing, exports nothing
// and keeps its state.
func TestSesWatchSkipsOutsideItsEnvs(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSesWatchClock(t, &now)
	api := &testSesWatchApi{}
	dependencies := newTestSesWatchDependencies(api, &now)
	dependencies.env = func() string { return "local" }
	made := 0
	dependencies.api = func() (seswatch.MetricDataApi, error) {
		made += 1
		return api, nil
	}
	args := &SesWatchArgs{Bounce: &seswatch.Datapoint{Time: now.Add(-time.Hour), Value: 0.01}}
	result, err := runSesWatch(context.Background(), args, DefaultSesWatchSettings(), dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != args || !strings.Contains(result.Skip, "main") || made != 0 || api.calls != 0 {
		t.Fatalf("result %+v made %d clients, asked %d times", *result, made, api.calls)
	}
	requireTestSesWatchGaugeAbsent(t, "urnetwork_taskworker_ses_watch_run_timestamp_seconds", map[string]string{})
}

// A canceled read fails the run, so the task retries it with the same state.
func TestSesWatchCanceledRunFails(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pinTestSesWatchClock(t, &now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	api := &testSesWatchApi{err: context.Canceled}
	if _, err := runSesWatch(ctx, &SesWatchArgs{}, DefaultSesWatchSettings(), newTestSesWatchDependencies(api, &now)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// The defaults read every 10 minutes from the region SES sends from, export
// a run for longer than two cadences, look back past SES's longest publishing
// gap, finish a read within a run, and run in main only.
func TestDefaultSesWatchSettings(t *testing.T) {
	settings := DefaultSesWatchSettings()
	if settings.Cadence != 10*time.Minute || settings.ObservationTtl <= 2*settings.Cadence || !slices.Equal(settings.Envs, []string{"main"}) || settings.Reader == nil {
		t.Fatalf("settings = %+v", *settings)
	}
	if settings.Reader.Region != "us-west-1" || settings.Reader.Lookback < 2*time.Hour || settings.MaxTime <= settings.Reader.RequestTimeout || settings.Reader.MaxPages <= 0 {
		t.Fatalf("reader settings = %+v", *settings.Reader)
	}
}
