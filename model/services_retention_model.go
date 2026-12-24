package model

import (
	"context"
	"errors"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// How long the Services form's requests stay: 12 months (owner decision 1140,
// 2026-12-23), and the page says so beside the form. It covers both tables of
// the form, services_lead (services_lead_model.go) and services_inquiry
// (services_inquiry_model.go). They hold what a person typed: a name, a mail
// address, a company and a message.
//
// A row goes at its create_time plus 12 months, whether or not anyone answered
// it, oldest first through the create_time index, one batch to a maintenance
// transaction. A run first counts what is due and logs it, so that whoever
// deploys this sees how much the first run takes. Deletes are
// urnetwork_retention_deleted_rows_total{table="services_lead"} and
// {table="services_inquiry"}, and the rows due, before a run's first batch and
// after its last one, are urnetwork_retention_due_rows.
//
// A legal hold (abuse_hold_model.go) can't apply to them. It names a network and
// keeps that network's rows, and these name no network, user or client: the form
// is public, and an address someone typed there proves no account.
//
// NOT reached by any of this: the copy of each request that was posted to the
// sales Slack channel (sales_webhook.go). The webhook can only post, so that
// message stays until someone deletes it there or the channel's own retention
// does.
var (
	servicesLeadRetention    = newIndexedRetention(RetentionTableServicesLead, "lead_id", "create_time")
	servicesInquiryRetention = newIndexedRetention(RetentionTableServicesInquiry, "lead_id", "create_time")
)

// Tunables of the retention and of its taskworker chain
// (taskworker/work/services_retention_work.go).
type ServicesRetentionSettings struct {
	// A request goes this many months after it was sent. The page names it
	// (mmm ur.io, services.form.kept), so the two change together. Positive.
	RetentionMonths int
	// Rows one maintenance transaction deletes. Positive.
	BatchSize int
	// How long one run deletes from each table before it leaves the rest of a
	// backlog to its next run, MoreInterval later. Positive.
	RunBudget time.Duration
	// The chain's schedule: a run that caught up starts again after
	// RunInterval, one that left due rows after MoreInterval. The chain starts
	// StartDelay after a taskworker starts, and one run holds its claim at most
	// TaskMaxTime.
	RunInterval  time.Duration
	MoreInterval time.Duration
	StartDelay   time.Duration
	TaskMaxTime  time.Duration
}

// A new instance on every call.
func DefaultServicesRetentionSettings() *ServicesRetentionSettings {
	return &ServicesRetentionSettings{
		RetentionMonths: 12,
		BatchSize:       1000,
		RunBudget:       30 * time.Second,
		RunInterval:     24 * time.Hour,
		MoreInterval:    time.Minute,
		StartDelay:      15 * time.Minute,
		TaskMaxTime:     5 * time.Minute,
	}
}

// What one run found due before its first batch and what it deleted, by table,
// and whether its budget ended it with rows left.
type ServicesRetentionResult struct {
	LeadDueCount    int64
	LeadCount       int64
	InquiryDueCount int64
	InquiryCount    int64
	More            bool
}

// Deletes the requests sent more than the settings' months before now. Each
// table is counted before its first batch, and one that can't be counted loses
// nothing in that run. One table's failure doesn't keep the other's rows:
// returnErr joins both, and every batch before a failed one has committed. A
// binary that doesn't link services_inquiry leaves that table alone, since it
// may not exist.
func RemoveExpiredServicesRequests(
	ctx context.Context,
	now time.Time,
	settings *ServicesRetentionSettings,
) (result ServicesRetentionResult, returnErr error) {
	minTime := now.UTC().AddDate(0, -settings.RetentionMonths, 0)
	remove := func(retention *indexedRetention, dueSql string, dueCount *int64, removedCount *int64) {
		countDue := func() (count int64) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, dueSql, minTime).Scan(&count))
			})
			recordRetentionDueRows(retention.table, count, time.Now())
			return
		}
		server.HandleError(func() {
			*dueCount = countDue()
			if *dueCount == 0 {
				return
			}
			glog.Infof(
				"[services]deleting %d rows of %s, sent before %s (%d months)\n",
				*dueCount,
				retention.table,
				minTime.Format(time.RFC3339),
				settings.RetentionMonths,
			)
			count, more := retention.RemoveBefore(ctx, minTime, settings.BatchSize, time.Now().Add(settings.RunBudget))
			*removedCount = count
			result.More = result.More || more
			countDue()
		}, func(err error) {
			returnErr = errors.Join(returnErr, err)
		})
	}
	remove(
		servicesLeadRetention,
		`SELECT count(*) FROM services_lead WHERE create_time < $1`,
		&result.LeadDueCount,
		&result.LeadCount,
	)
	if servicesInquiryLinked() {
		remove(
			servicesInquiryRetention,
			`SELECT count(*) FROM services_inquiry WHERE create_time < $1`,
			&result.InquiryDueCount,
			&result.InquiryCount,
		)
	}
	return
}

// One stored request, as the removal of a person's requests names it: nothing
// the person typed. When it was posted to the sales Slack channel says which
// message there is its copy; nil means it wasn't.
type ServicesRequest struct {
	LeadId      server.Id
	InquiryType string
	CreateTime  time.Time
	NotifyTime  *time.Time
}

var ErrServicesRequestsEmail = errors.New("not one bare mail address")

// The requests a mail address sent, oldest first, for a look before
// RemoveServicesRequestsByEmail. An address matches whole, in any case.
func GetServicesRequestsByEmail(ctx context.Context, email string) (requests []*ServicesRequest, returnErr error) {
	email, returnErr = servicesRequestsEmail(email)
	if returnErr != nil {
		return nil, returnErr
	}
	server.Db(ctx, func(conn server.PgConn) {
		requests = readServicesRequestsByEmail(
			ctx,
			conn,
			email,
			`SELECT lead_id, 'embed', create_time, notify_time FROM services_lead WHERE lower(email) = lower($1)`,
			`SELECT lead_id, inquiry_type, create_time, notify_time FROM services_inquiry WHERE lower(email) = lower($1)`,
		)
	})
	return
}

// Deletes every request a mail address sent, from both tables in one
// transaction, for a person who asks for it, and returns what it deleted, oldest
// first. It waits for no age. What it can't reach is the sales Slack channel's
// copy, which someone deletes there by hand (see the file's first comment).
//
// Neither table has an index on the address: this runs by hand, and the form's
// rate limit keeps both small.
func RemoveServicesRequestsByEmail(ctx context.Context, email string) (requests []*ServicesRequest, returnErr error) {
	email, returnErr = servicesRequestsEmail(email)
	if returnErr != nil {
		return nil, returnErr
	}
	server.Tx(ctx, func(tx server.PgTx) {
		// a retried transaction starts over
		requests = readServicesRequestsByEmail(
			ctx,
			tx,
			email,
			`DELETE FROM services_lead WHERE lower(email) = lower($1) RETURNING lead_id, 'embed', create_time, notify_time`,
			`DELETE FROM services_inquiry WHERE lower(email) = lower($1) RETURNING lead_id, inquiry_type, create_time, notify_time`,
		)
	})
	return
}

// The address as the form would have stored it (newServicesContact), so that a
// typing mistake is refused and not read as an address nobody used.
func servicesRequestsEmail(email string) (string, error) {
	email = strings.TrimSpace(email)
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email {
		return "", ErrServicesRequestsEmail
	}
	return email, nil
}

func readServicesRequestsByEmail(ctx context.Context, conn server.PgQuerier, email string, leadSql string, inquirySql string) []*ServicesRequest {
	requests := []*ServicesRequest{}
	read := func(sql string) {
		result, err := conn.Query(ctx, sql, email)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				request := &ServicesRequest{}
				server.Raise(result.Scan(&request.LeadId, &request.InquiryType, &request.CreateTime, &request.NotifyTime))
				requests = append(requests, request)
			}
		})
	}
	read(leadSql)
	if servicesInquiryLinked() {
		read(inquirySql)
	}
	slices.SortStableFunc(requests, func(a *ServicesRequest, b *ServicesRequest) int {
		return a.CreateTime.Compare(b.CreateTime)
	})
	return requests
}
