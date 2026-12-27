//go:build sidecar_pending

package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server"
)

// DB-backed tests of the Services form's retention, on a build that links
// services_inquiry.

func insertServicesRequests(ctx context.Context, email string, createTime time.Time) (leadId server.Id, inquiryId server.Id) {
	leadId, inquiryId = server.NewId(), server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO services_lead (lead_id, create_time, name, email, company, monthly_active_users, monthly_data_budget_byte_count, message)
			VALUES ($1, $2, 'Ada Lovelace', $3, 'Analytical Engines', 1, 0, '')
		`, leadId, createTime.UTC(), email))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO services_inquiry (lead_id, create_time, inquiry_type, name, email, company, message)
			VALUES ($1, $2, 'other', 'Ada Lovelace', $3, 'Analytical Engines', 'Hello')
		`, inquiryId, createTime.UTC(), email))
	})
	return
}

func servicesRequestIds(ctx context.Context, table string) (ids []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT lead_id FROM `+table+` ORDER BY create_time, lead_id`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				ids = append(ids, id)
			}
		})
	})
	return
}

// A request stays through its 12th month and goes after it, from both tables; a
// second run finds nothing; the rows due before and after the deletes, and the
// deletes, are counted under their table.
func TestRemoveExpiredServicesRequestsKeepsTwelveMonths(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultServicesRetentionSettings()
		if settings.RetentionMonths != 12 {
			t.Fatalf("the form's requests stay %d months; the page says 12", settings.RetentionMonths)
		}
		now := time.Date(2027, 12, 23, 20, 0, 0, 0, time.UTC)
		boundary := now.AddDate(0, -12, 0)
		insertServicesRequests(ctx, "old@example.com", boundary.AddDate(0, 0, -1))
		insertServicesRequests(ctx, "just-past@example.com", boundary.Add(-time.Second))
		keptLeads, keptInquiries := []server.Id{}, []server.Id{}
		for _, createTime := range []time.Time{boundary, now.AddDate(0, -11, 0), now} {
			leadId, inquiryId := insertServicesRequests(ctx, "kept@example.com", createTime)
			keptLeads, keptInquiries = append(keptLeads, leadId), append(keptInquiries, inquiryId)
		}

		deleted := func(table string) float64 {
			return testutil.ToFloat64(retentionDeletedRowsCounter.WithLabelValues(table))
		}
		leadsBefore, inquiriesBefore := deleted(RetentionTableServicesLead), deleted(RetentionTableServicesInquiry)
		result, err := RemoveExpiredServicesRequests(ctx, now, settings)
		if err != nil || result != (ServicesRetentionResult{LeadDueCount: 2, LeadCount: 2, InquiryDueCount: 2, InquiryCount: 2}) {
			t.Fatalf("the run = %+v, %v; want 2 of each and caught up", result, err)
		}
		if leads, inquiries := servicesRequestIds(ctx, "services_lead"), servicesRequestIds(ctx, "services_inquiry"); !slices.Equal(leads, keptLeads) || !slices.Equal(inquiries, keptInquiries) {
			t.Fatalf("kept %v and %v, want %v and %v", leads, inquiries, keptLeads, keptInquiries)
		}
		if leads, inquiries := deleted(RetentionTableServicesLead)-leadsBefore, deleted(RetentionTableServicesInquiry)-inquiriesBefore; leads != 2 || inquiries != 2 {
			t.Fatalf("counted %v leads and %v inquiries, want 2 of each", leads, inquiries)
		}
		for _, table := range []string{RetentionTableServicesLead, RetentionTableServicesInquiry} {
			if due := testutil.ToFloat64(retentionDueRowsGauge.WithLabelValues(table)); due != 0 {
				t.Fatalf("%s: %v rows due after a run that caught up", table, due)
			}
		}

		result, err = RemoveExpiredServicesRequests(ctx, now, settings)
		if err != nil || result != (ServicesRetentionResult{}) {
			t.Fatalf("the second run = %+v, %v; want nothing removed", result, err)
		}
	})
}

// The run counts the whole backlog before its first batch, deletes a batch at a
// time, oldest first, and leaves the rest to its next run once its budget is
// spent.
func TestRemoveExpiredServicesRequestsInBatches(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := time.Date(2027, 12, 23, 20, 0, 0, 0, time.UTC)
		ids := []server.Id{}
		for i := range 5 {
			leadId, _ := insertServicesRequests(ctx, "old@example.com", now.AddDate(-2, 0, i))
			ids = append(ids, leadId)
		}
		settings := DefaultServicesRetentionSettings()
		settings.BatchSize = 2
		// a spent budget ends each run after its first batch
		settings.RunBudget = 0
		for _, want := range []struct {
			result ServicesRetentionResult
			kept   int
		}{
			{ServicesRetentionResult{LeadDueCount: 5, LeadCount: 2, InquiryDueCount: 5, InquiryCount: 2, More: true}, 3},
			{ServicesRetentionResult{LeadDueCount: 3, LeadCount: 2, InquiryDueCount: 3, InquiryCount: 2, More: true}, 1},
			{ServicesRetentionResult{LeadDueCount: 1, LeadCount: 1, InquiryDueCount: 1, InquiryCount: 1}, 0},
			{ServicesRetentionResult{}, 0},
		} {
			result, err := RemoveExpiredServicesRequests(ctx, now, settings)
			if err != nil || result != want.result {
				t.Fatalf("the run = %+v, %v; want %+v", result, err, want.result)
			}
			if kept := servicesRequestIds(ctx, "services_lead"); !slices.Equal(kept, ids[len(ids)-want.kept:]) {
				t.Fatalf("kept %v, want the newest %d", kept, want.kept)
			}
			if due := testutil.ToFloat64(retentionDueRowsGauge.WithLabelValues(RetentionTableServicesInquiry)); due != float64(want.kept) {
				t.Fatalf("%v inquiries due, want %d", due, want.kept)
			}
		}

		// one run with a budget takes several batches
		for i := range 5 {
			insertServicesRequests(ctx, "old@example.com", now.AddDate(-2, 0, i))
		}
		settings.RunBudget = 30 * time.Second
		result, err := RemoveExpiredServicesRequests(ctx, now, settings)
		if err != nil || result != (ServicesRetentionResult{LeadDueCount: 5, LeadCount: 5, InquiryDueCount: 5, InquiryCount: 5}) {
			t.Fatalf("one run over three batches = %+v, %v", result, err)
		}
	})
}

// A binary that doesn't link services_inquiry deletes the leads and never reads
// the other table.
func TestRemoveExpiredServicesRequestsWithoutTheInquiryTable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		linked := servicesInquiryLinked
		servicesInquiryLinked = func() bool { return false }
		defer func() { servicesInquiryLinked = linked }()
		now := server.NowUtc()
		insertServicesRequests(ctx, "ada@example.com", now.AddDate(-2, 0, 0))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE services_inquiry RENAME TO services_inquiry_gone`))
		})
		result, err := RemoveExpiredServicesRequests(ctx, now, DefaultServicesRetentionSettings())
		if err != nil || result != (ServicesRetentionResult{LeadDueCount: 1, LeadCount: 1}) {
			t.Fatalf("the run = %+v, %v; want the lead alone", result, err)
		}
		insertedAgain := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO services_lead (lead_id, create_time, name, email, company, monthly_active_users, monthly_data_budget_byte_count, message)
				VALUES ($1, $2, 'Ada Lovelace', 'ada@example.com', 'Analytical Engines', 1, 0, '')
			`, insertedAgain, now))
		})
		requests, err := RemoveServicesRequestsByEmail(ctx, "ada@example.com")
		if err != nil || len(requests) != 1 || requests[0].LeadId != insertedAgain {
			t.Fatalf("removed %+v, %v; want the lead alone", requests, err)
		}
	})
}

// One person's requests go at once, whatever their age and the case the address
// was typed in, and nobody else's do. The look before it changes nothing.
func TestRemoveServicesRequestsByEmail(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		firstLead, firstInquiry := insertServicesRequests(ctx, "Ada@Example.com", now.AddDate(0, -3, 0))
		secondLead, secondInquiry := insertServicesRequests(ctx, "ada@example.com", now)
		others := []server.Id{}
		for i, email := range []string{"ada@example.com.example", "not-ada@example.com", "a_a@example.com", "ada+work@example.com"} {
			leadId, _ := insertServicesRequests(ctx, email, now.AddDate(0, 0, i-10))
			others = append(others, leadId)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE services_lead SET notify_time = $2 WHERE lead_id = $1`, firstLead, now))
		})

		ids := func(requests []*ServicesRequest) map[server.Id]string {
			found := map[server.Id]string{}
			for _, request := range requests {
				found[request.LeadId] = request.InquiryType
			}
			return found
		}
		check := func(requests []*ServicesRequest, err error) {
			t.Helper()
			found := ids(requests)
			if err != nil || len(requests) != 4 || found[firstLead] != "embed" || found[secondLead] != "embed" || found[firstInquiry] != "other" || found[secondInquiry] != "other" {
				t.Fatalf("requests = %+v, %v", found, err)
			}
			if !slices.IsSortedFunc(requests, func(a *ServicesRequest, b *ServicesRequest) int { return a.CreateTime.Compare(b.CreateTime) }) {
				t.Fatal("not oldest first")
			}
			for _, request := range requests {
				if (request.NotifyTime != nil) != (request.LeadId == firstLead) {
					t.Fatalf("%s posted to Slack: %v", request.LeadId, request.NotifyTime)
				}
			}
		}
		check(GetServicesRequestsByEmail(ctx, "ADA@example.com"))
		if kept := servicesRequestIds(ctx, "services_lead"); len(kept) != 6 {
			t.Fatalf("the look left %d leads, want 6", len(kept))
		}
		check(RemoveServicesRequestsByEmail(ctx, " ADA@example.com "))
		if kept := servicesRequestIds(ctx, "services_lead"); !slices.Equal(kept, others) {
			t.Fatalf("kept %v, want the other addresses' %v", kept, others)
		}
		if kept := servicesRequestIds(ctx, "services_inquiry"); len(kept) != 4 {
			t.Fatalf("kept %d inquiries, want the other addresses' 4", len(kept))
		}
		if requests, err := RemoveServicesRequestsByEmail(ctx, "ada@example.com"); err != nil || len(requests) != 0 {
			t.Fatalf("a second removal = %+v, %v", requests, err)
		}

		for _, email := range []string{"", "%", "ada", "Ada <ada@example.com>", "a@example.com, b@example.com"} {
			if _, err := GetServicesRequestsByEmail(ctx, email); !errors.Is(err, ErrServicesRequestsEmail) {
				t.Errorf("%q was read as an address: %v", email, err)
			}
			if _, err := RemoveServicesRequestsByEmail(ctx, email); !errors.Is(err, ErrServicesRequestsEmail) {
				t.Errorf("%q was removed as an address: %v", email, err)
			}
		}
	})
}
