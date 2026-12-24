//go:build sidecar_pending

package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// DB-backed tests (postgres + redis), on a build that links services_inquiry.

type servicesInquiryRow struct {
	inquiryType      string
	name             string
	email            string
	company          string
	teamSize         *string
	machineLocations *string
	onlineServices   *string
	currentTools     *string
	message          *string
	notifyTime       *time.Time
}

func readServicesInquiry(ctx context.Context, leadId server.Id) (row *servicesInquiryRow) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT inquiry_type, name, email, company, team_size, machine_locations, online_services, current_tools, message, notify_time
			FROM services_inquiry
			WHERE lead_id = $1
		`, leadId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				row = &servicesInquiryRow{}
				server.Raise(result.Scan(
					&row.inquiryType, &row.name, &row.email, &row.company, &row.teamSize, &row.machineLocations,
					&row.onlineServices, &row.currentTools, &row.message, &row.notifyTime,
				))
			}
		})
	})
	return
}

func TestServicesContactInquiryStoresEachKind(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// never reach a real webhook from a test
		defer server.Vault.PushSimpleResource(servicesSalesVaultResource, []byte("slack_webhook_url: \"\"\n"))()
		servicesSalesConfigCache.Store(nil)

		clientSession := session.Testing_CreateClientSession(ctx, nil)
		clientSession.ClientAddress = "203.0.113.70:40000"
		text := func(value string) *string { return &value }

		// what a kind isn't asked is NULL, not empty and not 0
		wants := map[string]*servicesInquiryRow{
			ServicesInquiryTeamNetwork: {
				inquiryType: ServicesInquiryTeamNetwork, name: "Ada Lovelace", email: "ada@example.com", company: "Analytical Engines",
				teamSize: text("about 12"), machineLocations: text("Two offices\nand one cloud region"), currentTools: text("A mesh we host"),
			},
			ServicesInquirySelfHosted: {
				inquiryType: ServicesInquirySelfHosted, name: "Ada Lovelace", email: "ada@example.com", company: "Analytical Engines",
				message: text("We work from two offices.\nAnd from home."),
			},
		}
		for inquiryType, want := range wants {
			args := validServicesInquiryArgs(inquiryType)
			args.MonthlyActiveUsers = 7
			if inquiryType == ServicesInquiryTeamNetwork {
				args.OnlineServices = " "
				args.Message = ""
			}
			result, err := ServicesContactSales(args, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, result.Error, (*ServicesContactSalesError)(nil))
			connect.AssertEqual(t, readServicesInquiry(ctx, *result.RequestId), want)
			connect.AssertEqual(t, countServicesLeads(ctx, *result.RequestId), 0)
		}

		// a request that names the embed kind, and one from today's page that names
		// none, are leads as before
		for _, inquiryType := range []string{"", ServicesInquiryEmbed} {
			args := validServicesContactSalesArgs()
			args.InquiryType = inquiryType
			result, err := ServicesContactSales(args, clientSession)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, countServicesLeads(ctx, *result.RequestId), 1)
			connect.AssertEqual(t, readServicesInquiry(ctx, *result.RequestId), (*servicesInquiryRow)(nil))
		}

		// the fifth of the address's attempts is dropped as a honeypot's, and
		// another kind buys no sixth
		honeypot := validServicesInquiryArgs(ServicesInquiryOther)
		honeypot.Website = "https://spam.example"
		result, err := ServicesContactSales(honeypot, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, readServicesInquiry(ctx, *result.RequestId), (*servicesInquiryRow)(nil))
		_, err = ServicesContactSales(validServicesInquiryArgs(ServicesInquiryOther), clientSession)
		var rateLimit *rateLimitError
		if !errors.As(err, &rateLimit) || !strings.HasPrefix(rateLimit.Error(), "429 ") {
			t.Fatalf("expected a 429 refusal, got %v", err)
		}
	})
}

// A binary from before the inquiries keeps writing leads while the new table is
// there: its insert, as that release wrote it, still lands.
func TestServicesLeadInsertOfTheReleaseBefore(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		leadId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO services_lead (lead_id, create_time, name, email, company, monthly_active_users, monthly_data_budget_byte_count, message)
				VALUES ($1, $2, 'a', 'b', 'c', 1, 1, '')
			`, leadId, server.NowUtc()))
		})
		connect.AssertEqual(t, countServicesLeads(ctx, leadId), 1)
	})
}

// A stored request is posted once, the kind first, and marked with the time it
// was posted.
func TestServicesContactInquiryPostsToSlack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bodies := make(chan string, 8)
		slack := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			bodies <- string(body)
			w.WriteHeader(http.StatusOK)
		}))
		defer slack.Close()

		defer server.Vault.PushSimpleResource(servicesSalesVaultResource, []byte("slack_webhook_url: "+slack.URL+"/services/T0/B0/x\n"))()
		servicesSalesConfigCache.Store(nil)
		defer servicesSalesConfigCache.Store(nil)
		previousFactory := servicesLeadNotifierFactory
		servicesLeadNotifierFactory = func() *servicesLeadNotifier {
			return &servicesLeadNotifier{
				httpClient:  slack.Client(),
				retryDelays: []time.Duration{0},
				sleep:       func(context.Context, time.Duration) bool { return true },
			}
		}
		defer func() { servicesLeadNotifierFactory = previousFactory }()

		clientSession := session.Testing_CreateClientSession(ctx, nil)
		clientSession.ClientAddress = "203.0.113.80:40000"
		result, err := ServicesContactSales(validServicesInquiryArgs(ServicesInquiryTeamNetwork), clientSession)
		connect.AssertEqual(t, err, nil)

		deadline := time.Now().Add(30 * time.Second)
		for readServicesInquiry(ctx, *result.RequestId).notifyTime == nil {
			if deadline.Before(time.Now()) {
				t.Fatal("the request was not marked notified")
			}
			time.Sleep(100 * time.Millisecond)
		}
		connect.AssertEqual(t, len(bodies), 1)
		var message struct {
			Text string `json:"text"`
		}
		connect.AssertEqual(t, json.Unmarshal([]byte(<-bodies), &message), nil)
		connect.AssertEqual(t, strings.HasPrefix(message.Text, "*New Services request: a team's network*\n"), true)
	})
}
