// Amazon SES's account reputation, read from CloudWatch for the SES watch
// (taskworker/work/ses_watch.go).
//
// SES publishes the account's bounce and complaint rates as the AWS/SES
// metrics Reputation.BounceRate and Reputation.ComplaintRate: account-wide,
// with no dimensions, each a fraction. A datapoint comes about every 15 to 20
// minutes, one sample each; the longest gap in the two weeks to 2026-12-09 was
// 45 minutes. AWS reviews an account whose bounce rate reaches 5% or whose
// complaint rate reaches 0.1%. The lines that warn before those are the warp
// alert rules' (grafana/alerting/ses-watch.yml), not this package's.
//
// A read asks GetMetricData for both metrics over a lookback window and keeps
// each one's latest datapoint, whatever order CloudWatch answers in. A metric
// with no datapoint in the window reads nil, never zero: a missing datapoint
// is not a clean record.
package seswatch

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/cloudwatch"
)

// The metrics' namespace and names, AWS's.
const (
	Namespace           = "AWS/SES"
	MetricBounceRate    = "Reputation.BounceRate"
	MetricComplaintRate = "Reputation.ComplaintRate"
)

// The ids of a read's queries, which CloudWatch echoes in its results.
const (
	bounceQueryId    = "bounce"
	complaintQueryId = "complaint"
)

// The tunables of a read.
type ReaderSettings struct {
	// The region of the SES account, where the account mail is sent from
	// (controller.AWSMessageSender).
	Region string
	// How far back a read looks for each metric's latest datapoint: several of
	// SES's publishing intervals, so one late datapoint still leaves others.
	Lookback time.Duration
	// The period CloudWatch aggregates samples in, a whole number of minutes.
	Period time.Duration
	// The statistic of each period. A period holds one sample in practice;
	// Maximum reads the higher if it holds two.
	Stat string
	// The most pages one read asks for. Both metrics over the lookback fit in
	// one page; the bound keeps a read that keeps paging finite.
	MaxPages int
	// The longest a read may take, its calls and the SDK's retries together.
	// The CloudWatch client's http client stops each request there too.
	RequestTimeout time.Duration
}

func DefaultReaderSettings() *ReaderSettings {
	return &ReaderSettings{
		Region:         "us-west-1",
		Lookback:       3 * time.Hour,
		Period:         5 * time.Minute,
		Stat:           cloudwatch.StatisticMaximum,
		MaxPages:       4,
		RequestTimeout: 30 * time.Second,
	}
}

// A metric's datapoint: the start of its period and its value, a fraction.
type Datapoint struct {
	Time  time.Time `json:"time"`
	Value float64   `json:"value"`
}

// What a read found: each metric's latest datapoint in the window, nil when
// the window held none.
type Rates struct {
	Bounce    *Datapoint
	Complaint *Datapoint
}

// The CloudWatch question a read asks. *cloudwatch.CloudWatch answers it, and
// tests answer it with fakes.
type MetricDataApi interface {
	GetMetricDataWithContext(ctx aws.Context, input *cloudwatch.GetMetricDataInput, opts ...request.Option) (*cloudwatch.GetMetricDataOutput, error)
}

// A CloudWatch client of the settings' region. Its credentials come from the
// AWS SDK's default chain, as the account mail sender's do
// (controller.AWSMessageSender): in the service containers that is the
// vault's .aws, linked at /root/.aws. The identity needs
// cloudwatch:GetMetricData. The http client stops each request at the request
// timeout.
func NewCloudWatchApi(settings *ReaderSettings) (MetricDataApi, error) {
	awsSession, err := session.NewSession(&aws.Config{
		Region: aws.String(settings.Region),
		HTTPClient: &http.Client{
			Timeout: settings.RequestTimeout,
		},
	})
	if err != nil {
		return nil, err
	}
	return cloudwatch.New(awsSession), nil
}

// A query that CloudWatch answered without completing: InternalError, or
// Forbidden when the credentials may not read the metric. The read fails
// rather than take part of an answer for the whole.
type QueryError struct {
	QueryId    string
	StatusCode string
	Messages   []string
}

func (self *QueryError) Error() string {
	message := fmt.Sprintf("the %s query ended %s", self.QueryId, self.StatusCode)
	if 0 < len(self.Messages) {
		message += ": " + strings.Join(self.Messages, "; ")
	}
	return message
}

// Reads each metric's latest datapoint in the lookback window that ends at
// now, paging with CloudWatch's token up to MaxPages. A failed call, a query
// that did not complete, an answer whose timestamps and values do not pair up,
// or more pages than MaxPages fail the read. A value that is not a finite
// number is no datapoint, since the watch's state carries datapoints as json.
func ReadRates(ctx context.Context, api MetricDataApi, settings *ReaderSettings, now time.Time) (*Rates, error) {
	query := func(queryId string, metricName string) *cloudwatch.MetricDataQuery {
		return &cloudwatch.MetricDataQuery{
			Id: aws.String(queryId),
			MetricStat: &cloudwatch.MetricStat{
				Metric: &cloudwatch.Metric{
					Namespace:  aws.String(Namespace),
					MetricName: aws.String(metricName),
				},
				Period: aws.Int64(int64(settings.Period / time.Second)),
				Stat:   aws.String(settings.Stat),
			},
			ReturnData: aws.Bool(true),
		}
	}
	input := &cloudwatch.GetMetricDataInput{
		StartTime: aws.Time(now.Add(-settings.Lookback)),
		EndTime:   aws.Time(now),
		// the latest datapoints come first, though the read does not rely on it
		ScanBy: aws.String(cloudwatch.ScanByTimestampDescending),
		MetricDataQueries: []*cloudwatch.MetricDataQuery{
			query(bounceQueryId, MetricBounceRate),
			query(complaintQueryId, MetricComplaintRate),
		},
	}
	latestQueryIdDatapoints := map[string]*Datapoint{}
	for page := 1; ; page += 1 {
		output, err := api.GetMetricDataWithContext(ctx, input)
		if err != nil {
			return nil, err
		}
		for _, result := range output.MetricDataResults {
			queryId := aws.StringValue(result.Id)
			statusCode := aws.StringValue(result.StatusCode)
			// partial data is complete up to the next page
			if statusCode != cloudwatch.StatusCodeComplete && statusCode != cloudwatch.StatusCodePartialData {
				queryErr := &QueryError{QueryId: queryId, StatusCode: statusCode}
				for _, message := range result.Messages {
					queryErr.Messages = append(queryErr.Messages, strings.TrimSpace(aws.StringValue(message.Code)+" "+aws.StringValue(message.Value)))
				}
				return nil, queryErr
			}
			if len(result.Timestamps) != len(result.Values) {
				return nil, fmt.Errorf("the %s query answered %d timestamps and %d values", queryId, len(result.Timestamps), len(result.Values))
			}
			for i, timestamp := range result.Timestamps {
				value := result.Values[i]
				if timestamp == nil || value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) {
					continue
				}
				if latest := latestQueryIdDatapoints[queryId]; latest == nil || latest.Time.Before(*timestamp) {
					latestQueryIdDatapoints[queryId] = &Datapoint{Time: timestamp.UTC(), Value: *value}
				}
			}
		}
		nextToken := aws.StringValue(output.NextToken)
		if nextToken == "" {
			break
		}
		if settings.MaxPages <= page {
			return nil, fmt.Errorf("CloudWatch answered more than %d pages", settings.MaxPages)
		}
		input.NextToken = aws.String(nextToken)
	}
	return &Rates{
		Bounce:    latestQueryIdDatapoints[bounceQueryId],
		Complaint: latestQueryIdDatapoints[complaintQueryId],
	}, nil
}
