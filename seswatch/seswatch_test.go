package seswatch

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/cloudwatch"
)

// Answers each call with the next output, or err when set, recording a copy
// of each input as it was asked. A call past the outputs answers an empty
// page.
type testMetricDataApi struct {
	outputs []*cloudwatch.GetMetricDataOutput
	err     error
	inputs  []cloudwatch.GetMetricDataInput
}

func (self *testMetricDataApi) GetMetricDataWithContext(ctx aws.Context, input *cloudwatch.GetMetricDataInput, opts ...request.Option) (*cloudwatch.GetMetricDataOutput, error) {
	self.inputs = append(self.inputs, *input)
	if self.err != nil {
		return nil, self.err
	}
	if len(self.outputs) == 0 {
		return &cloudwatch.GetMetricDataOutput{}, nil
	}
	output := self.outputs[0]
	self.outputs = self.outputs[1:]
	return output, nil
}

// A query's result with the datapoints in the order given.
func testMetricDataResult(queryId string, statusCode string, datapoints ...Datapoint) *cloudwatch.MetricDataResult {
	result := &cloudwatch.MetricDataResult{
		Id:         aws.String(queryId),
		StatusCode: aws.String(statusCode),
		Timestamps: []*time.Time{},
		Values:     []*float64{},
	}
	for _, datapoint := range datapoints {
		result.Timestamps = append(result.Timestamps, aws.Time(datapoint.Time))
		result.Values = append(result.Values, aws.Float64(datapoint.Value))
	}
	return result
}

func requireTestDatapoint(t *testing.T, name string, got *Datapoint, want Datapoint) {
	t.Helper()
	if got == nil || !got.Time.Equal(want.Time) || got.Value != want.Value || got.Time.Location() != time.UTC {
		t.Fatalf("%s = %+v, want %+v in UTC", name, got, want)
	}
}

// Each metric's datapoint with the latest timestamp is read, wherever it sits:
// out of order within a result, in a later page, and past a value json cannot
// carry. The query names both account-wide metrics over the lookback that
// ends now, and the second page is asked for with the first page's token.
func TestReadRatesTakesTheLatestDatapointOfEachMetric(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	at := func(minutes int) time.Time {
		return now.Add(time.Duration(minutes) * time.Minute)
	}
	api := &testMetricDataApi{outputs: []*cloudwatch.GetMetricDataOutput{
		{
			MetricDataResults: []*cloudwatch.MetricDataResult{
				testMetricDataResult(bounceQueryId, cloudwatch.StatusCodeComplete,
					Datapoint{Time: at(-30), Value: 0.011},
					Datapoint{Time: at(-15), Value: 0.012},
					Datapoint{Time: at(-10), Value: math.NaN()},
					Datapoint{Time: at(-45), Value: 0.019},
				),
				testMetricDataResult(complaintQueryId, cloudwatch.StatusCodePartialData,
					Datapoint{Time: at(-60), Value: 0.0002},
				),
			},
			NextToken: aws.String("page-2"),
		},
		{
			MetricDataResults: []*cloudwatch.MetricDataResult{
				testMetricDataResult(complaintQueryId, cloudwatch.StatusCodeComplete,
					Datapoint{Time: at(-80), Value: 0.0009},
					Datapoint{Time: at(-20), Value: 0.0004},
				),
				testMetricDataResult(bounceQueryId, cloudwatch.StatusCodeComplete,
					Datapoint{Time: at(-120), Value: 0.05},
				),
			},
		},
	}}
	settings := DefaultReaderSettings()

	rates, err := ReadRates(context.Background(), api, settings, now)
	if err != nil {
		t.Fatal(err)
	}
	requireTestDatapoint(t, "bounce", rates.Bounce, Datapoint{Time: at(-15), Value: 0.012})
	requireTestDatapoint(t, "complaint", rates.Complaint, Datapoint{Time: at(-20), Value: 0.0004})

	if len(api.inputs) != 2 {
		t.Fatalf("asked %d pages, want 2", len(api.inputs))
	}
	first := api.inputs[0]
	if !aws.TimeValue(first.StartTime).Equal(now.Add(-settings.Lookback)) || !aws.TimeValue(first.EndTime).Equal(now) || first.NextToken != nil {
		t.Fatalf("first page asks %v to %v with token %v", first.StartTime, first.EndTime, first.NextToken)
	}
	if aws.StringValue(first.ScanBy) != cloudwatch.ScanByTimestampDescending || len(first.MetricDataQueries) != 2 {
		t.Fatalf("first page scans %s with %d queries", aws.StringValue(first.ScanBy), len(first.MetricDataQueries))
	}
	for i, want := range []struct {
		queryId    string
		metricName string
	}{
		{queryId: bounceQueryId, metricName: MetricBounceRate},
		{queryId: complaintQueryId, metricName: MetricComplaintRate},
	} {
		query := first.MetricDataQueries[i]
		metric := query.MetricStat.Metric
		if aws.StringValue(query.Id) != want.queryId || aws.StringValue(metric.Namespace) != Namespace || aws.StringValue(metric.MetricName) != want.metricName {
			t.Errorf("query %d is %s on %s %s", i, aws.StringValue(query.Id), aws.StringValue(metric.Namespace), aws.StringValue(metric.MetricName))
		}
		// the metrics are account-wide: a dimension would select nothing
		if len(metric.Dimensions) != 0 || aws.Int64Value(query.MetricStat.Period) != 300 || aws.StringValue(query.MetricStat.Stat) != cloudwatch.StatisticMaximum || !aws.BoolValue(query.ReturnData) {
			t.Errorf("query %d has dimensions %v, period %d, stat %s, return data %t", i, metric.Dimensions, aws.Int64Value(query.MetricStat.Period), aws.StringValue(query.MetricStat.Stat), aws.BoolValue(query.ReturnData))
		}
	}
	if aws.StringValue(api.inputs[1].NextToken) != "page-2" {
		t.Fatalf("second page asked with token %v", api.inputs[1].NextToken)
	}
}

// A window with no datapoint reads nil, not a zero rate: whether CloudWatch
// answers empty results or no results at all.
func TestReadRatesWithoutDatapointsReadsNil(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, output := range []*cloudwatch.GetMetricDataOutput{
		{MetricDataResults: []*cloudwatch.MetricDataResult{
			testMetricDataResult(bounceQueryId, cloudwatch.StatusCodeComplete),
			testMetricDataResult(complaintQueryId, cloudwatch.StatusCodeComplete),
		}},
		{MetricDataResults: []*cloudwatch.MetricDataResult{}},
	} {
		api := &testMetricDataApi{outputs: []*cloudwatch.GetMetricDataOutput{output}}
		rates, err := ReadRates(context.Background(), api, DefaultReaderSettings(), now)
		if err != nil {
			t.Fatal(err)
		}
		if rates.Bounce != nil || rates.Complaint != nil {
			t.Fatalf("an empty window read bounce %+v and complaint %+v", rates.Bounce, rates.Complaint)
		}
	}
}

// A refused or failed call fails the read with the SDK's error, so the caller
// can log what CloudWatch said.
func TestReadRatesFailsOnAnApiError(t *testing.T) {
	api := &testMetricDataApi{err: awserr.New("AccessDenied", "not authorized to perform cloudwatch:GetMetricData", nil)}
	rates, err := ReadRates(context.Background(), api, DefaultReaderSettings(), time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	var awsErr awserr.Error
	if rates != nil || !errors.As(err, &awsErr) || awsErr.Code() != "AccessDenied" {
		t.Fatalf("read = %+v, %v; want the AccessDenied error", rates, err)
	}
}

// A query CloudWatch did not complete fails the whole read, even when the
// other query answered datapoints.
func TestReadRatesFailsOnAnIncompleteQuery(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, statusCode := range []string{cloudwatch.StatusCodeForbidden, cloudwatch.StatusCodeInternalError} {
		failed := testMetricDataResult(complaintQueryId, statusCode)
		failed.Messages = []*cloudwatch.MessageData{{Code: aws.String(statusCode), Value: aws.String("the query was not run")}}
		api := &testMetricDataApi{outputs: []*cloudwatch.GetMetricDataOutput{{MetricDataResults: []*cloudwatch.MetricDataResult{
			testMetricDataResult(bounceQueryId, cloudwatch.StatusCodeComplete, Datapoint{Time: now.Add(-15 * time.Minute), Value: 0.01}),
			failed,
		}}}}
		rates, err := ReadRates(context.Background(), api, DefaultReaderSettings(), now)
		var queryErr *QueryError
		if rates != nil || !errors.As(err, &queryErr) || queryErr.QueryId != complaintQueryId || queryErr.StatusCode != statusCode || !strings.Contains(err.Error(), "the query was not run") {
			t.Fatalf("read with a %s query = %+v, %v", statusCode, rates, err)
		}
	}
}

// A result whose timestamps and values do not pair up fails the read rather
// than pair a value with the wrong time.
func TestReadRatesRefusesUnpairedDatapoints(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	unpaired := testMetricDataResult(bounceQueryId, cloudwatch.StatusCodeComplete,
		Datapoint{Time: now.Add(-15 * time.Minute), Value: 0.01},
		Datapoint{Time: now.Add(-30 * time.Minute), Value: 0.02},
	)
	unpaired.Values = unpaired.Values[:1]
	api := &testMetricDataApi{outputs: []*cloudwatch.GetMetricDataOutput{{MetricDataResults: []*cloudwatch.MetricDataResult{unpaired}}}}
	if rates, err := ReadRates(context.Background(), api, DefaultReaderSettings(), now); rates != nil || err == nil {
		t.Fatalf("unpaired datapoints read %+v, %v", rates, err)
	}
}

// An answer that keeps paging fails after MaxPages questions instead of
// asking forever.
func TestReadRatesBoundsItsPages(t *testing.T) {
	settings := DefaultReaderSettings()
	settings.MaxPages = 3
	api := &testMetricDataApi{}
	for range 10 {
		api.outputs = append(api.outputs, &cloudwatch.GetMetricDataOutput{
			MetricDataResults: []*cloudwatch.MetricDataResult{testMetricDataResult(bounceQueryId, cloudwatch.StatusCodePartialData)},
			NextToken:         aws.String("more"),
		})
	}
	rates, err := ReadRates(context.Background(), api, settings, time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
	if rates != nil || err == nil || len(api.inputs) != settings.MaxPages {
		t.Fatalf("an endless answer read %+v, %v after %d pages, want an error after %d", rates, err, len(api.inputs), settings.MaxPages)
	}
}
