package model

import (
	"context"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Services contact-sales leads (POST /services/contact-sales, EMBED1.md).
//
// The endpoint is public: a prospect has no account. Every request counts
// against a per-address and a global rate limit before anything else (429 with
// the standard refusal); a filled honeypot field answers like a success and
// stores nothing; a validation failure answers 200 with `error.message`, the
// house style of auth-client. A valid lead is stored, then posted to the
// sales Slack channel through the incoming webhook in vault `sales.yml`
// (`slack_webhook_url`) without holding up the response. Without that key the
// lead is only stored.
//
// The form has four kinds of request (`inquiry_type`). A lead is the kind that
// embeds URnetwork in a product, and what a request without a kind is; the
// other three are services_inquiry_model.go's. All four share the rate limit
// and the honeypot, so another kind buys no more attempts.
//
// The webhook config, the post and its retries are the sales webhook helper
// (sales_webhook.go), shared with the payment notices; the names below are
// the lead's view of it.

const servicesSalesVaultResource = salesWebhookVaultResource

const servicesSalesConfigRefresh = salesWebhookConfigRefresh

const (
	servicesLeadMaxNameLength    = 256
	servicesLeadMaxEmailLength   = 256
	servicesLeadMaxCompanyLength = 256
	servicesLeadMaxMessageLength = 4000

	servicesLeadMaxMonthlyActiveUsers         = 1_000_000_000
	servicesLeadMaxMonthlyDataBudgetByteCount = ByteCount(1) << 60
)

const (
	servicesLeadAddressAttemptsPerHour  = 5
	servicesLeadGlobalAttemptsPerMinute = 60
)

// The attempt script admits an attempt while the count including it stays
// below the limit, so each limit is one more than the attempts it admits.
var servicesLeadRateLimitSettings = server.IpRateLimitAttemptSettings{
	KeyPrefix:       "services_contact_sales",
	AddressLookback: time.Hour,
	AddressLimit:    servicesLeadAddressAttemptsPerHour + 1,
	GlobalLookback:  time.Minute,
	GlobalLimit:     servicesLeadGlobalAttemptsPerMinute + 1,
}

// address and global histories share this tag, so the attempt script runs on
// one cluster slot
const servicesLeadRateLimitHashTag = "services_contact_sales"

const servicesLeadSlackAttemptCount = salesWebhookAttemptCount

var servicesLeadResults = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_services_lead_total",
	Help: "Services contact-sales requests, by result.",
}, []string{"result"})

var servicesLeadNotifyResults = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_services_lead_notify_total",
	Help: "Services lead Slack notifications, by result.",
}, []string{"result"})

func init() {
	prometheus.MustRegister(servicesLeadResults, servicesLeadNotifyResults)
}

type ServicesContactSalesArgs struct {
	Name                       string    `json:"name"`
	Email                      string    `json:"email"`
	Company                    string    `json:"company"`
	MonthlyActiveUsers         int64     `json:"monthly_active_users"`
	MonthlyDataBudgetByteCount ByteCount `json:"monthly_data_budget_byte_count"`
	// the use case
	Message string `json:"message,omitempty"`
	// honeypot: the form hides it, so a person leaves it empty
	Website string `json:"website,omitempty"`

	// which kind of request this is; none is ServicesInquiryEmbed
	InquiryType string `json:"inquiry_type,omitempty"`
	// ServicesInquiryTeamNetwork's own answers
	TeamSize         string `json:"team_size,omitempty"`
	MachineLocations string `json:"machine_locations,omitempty"`
	OnlineServices   string `json:"online_services,omitempty"`
	CurrentTools     string `json:"current_tools,omitempty"`
}

type ServicesContactSalesError struct {
	Message string `json:"message"`
}

type ServicesContactSalesResult struct {
	RequestId *server.Id                 `json:"request_id,omitempty"`
	Error     *ServicesContactSalesError `json:"error,omitempty"`
}

type servicesLead struct {
	leadId                     server.Id
	createTime                 time.Time
	name                       string
	email                      string
	company                    string
	monthlyActiveUsers         int64
	monthlyDataBudgetByteCount ByteCount
	message                    string
}

// servicesLeadText reports whether a field is free of control characters. A
// multi-line field may also hold line breaks and tabs.
func servicesLeadText(value string, multiline bool) bool {
	for _, r := range value {
		if multiline && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) {
			return false
		}
	}
	return utf8.ValidString(value)
}

// newServicesContact validates and normalizes who is asking, which every kind
// of request says. The last value is the refusal shown to the person filling in
// the form.
func newServicesContact(args *ServicesContactSalesArgs) (name string, email string, company string, refusal string) {
	name = strings.TrimSpace(args.Name)
	email = strings.TrimSpace(args.Email)
	company = strings.TrimSpace(args.Company)

	if name == "" || servicesLeadMaxNameLength < utf8.RuneCountInString(name) || !servicesLeadText(name, false) {
		return "", "", "", "Please enter your name."
	}
	if servicesLeadMaxEmailLength < utf8.RuneCountInString(email) || !servicesLeadText(email, false) {
		return "", "", "", "Please enter a valid email address."
	}
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Address != email || !strings.Contains(email, "@") {
		return "", "", "", "Please enter a valid email address."
	}
	if company == "" || servicesLeadMaxCompanyLength < utf8.RuneCountInString(company) || !servicesLeadText(company, false) {
		return "", "", "", "Please enter your company."
	}
	return name, email, company, ""
}

// newServicesLead validates and normalizes a request. The message is the
// refusal shown to the person filling in the form.
func newServicesLead(args *ServicesContactSalesArgs, leadId server.Id, createTime time.Time) (*servicesLead, string) {
	name, email, company, refusal := newServicesContact(args)
	if refusal != "" {
		return nil, refusal
	}
	message := strings.TrimSpace(args.Message)
	if args.MonthlyActiveUsers < 1 || servicesLeadMaxMonthlyActiveUsers < args.MonthlyActiveUsers {
		return nil, fmt.Sprintf("Monthly active users must be between 1 and %d.", servicesLeadMaxMonthlyActiveUsers)
	}
	if args.MonthlyDataBudgetByteCount < 0 || servicesLeadMaxMonthlyDataBudgetByteCount < args.MonthlyDataBudgetByteCount {
		return nil, "Please enter a monthly data budget of zero or more."
	}
	if servicesLeadMaxMessageLength < utf8.RuneCountInString(message) || !servicesLeadText(message, true) {
		return nil, fmt.Sprintf("Please keep the use case under %d characters.", servicesLeadMaxMessageLength)
	}

	return &servicesLead{
		leadId:                     leadId,
		createTime:                 createTime,
		name:                       name,
		email:                      email,
		company:                    company,
		monthlyActiveUsers:         args.MonthlyActiveUsers,
		monthlyDataBudgetByteCount: args.MonthlyDataBudgetByteCount,
		message:                    message,
	}, ""
}

// ServicesContactSales stores a contact-sales request and notifies sales.
func ServicesContactSales(contactSales *ServicesContactSalesArgs, clientSession *session.ClientSession) (*ServicesContactSalesResult, error) {
	ctx := clientSession.Ctx
	now := server.NowUtc()

	if err := checkServicesLeadRateLimit(ctx, clientSession, now); err != nil {
		return nil, err
	}

	leadId := server.NewId()
	if strings.TrimSpace(contactSales.Website) != "" {
		// answer like a success so a bot learns nothing
		servicesLeadResults.WithLabelValues("honeypot").Inc()
		return &ServicesContactSalesResult{RequestId: &leadId}, nil
	}

	if contactSales.InquiryType != "" && contactSales.InquiryType != ServicesInquiryEmbed {
		return servicesContactInquiry(ctx, contactSales, leadId, now), nil
	}

	lead, refusal := newServicesLead(contactSales, leadId, now)
	if refusal != "" {
		servicesLeadResults.WithLabelValues("invalid").Inc()
		return &ServicesContactSalesResult{Error: &ServicesContactSalesError{Message: refusal}}, nil
	}

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO services_lead (
					lead_id,
					create_time,
					name,
					email,
					company,
					monthly_active_users,
					monthly_data_budget_byte_count,
					message
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			`,
			lead.leadId,
			lead.createTime,
			lead.name,
			lead.email,
			lead.company,
			lead.monthlyActiveUsers,
			lead.monthlyDataBudgetByteCount,
			lead.message,
		))
	})
	servicesLeadResults.WithLabelValues("stored").Inc()

	go server.HandleError(func() {
		notifyServicesLead(lead)
	})

	return &ServicesContactSalesResult{RequestId: &leadId}, nil
}

// checkServicesLeadRateLimit counts every request. A session without a
// classifiable address, or a rate limit store error, is let through: the lead
// still faces the honeypot and validation, and the form must not fail because
// redis did.
func checkServicesLeadRateLimit(ctx context.Context, clientSession *session.ClientSession, now time.Time) error {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		return nil
	}
	_, allowed, err := server.CheckIpRateLimitAttempt(
		ctx,
		rateLimitClient,
		servicesLeadRateLimitHashTag,
		now,
		servicesLeadRateLimitSettings,
	)
	if err != nil {
		servicesLeadResults.WithLabelValues("rate_limit_error").Inc()
		glog.V(1).Infof("[sl]rate limit check failed: %s\n", err)
		return nil
	}
	if !allowed {
		servicesLeadResults.WithLabelValues("rate_limited").Inc()
		return &rateLimitError{
			message: "429 Too many requests. Please try again later.",
		}
	}
	return nil
}

// parseServicesSalesConfig returns the webhook url, or "" when the key is
// absent or is not an https url. The url is a credential: it is never logged.
func parseServicesSalesConfig(data []byte) string {
	return parseSalesWebhookConfig(data)
}

// servicesSalesConfigCache is the sales webhook's config snapshot, which the
// leads and the payment notices share.
var servicesSalesConfigCache = &salesWebhookConfigCache

// servicesSalesSlackWebhookUrl re-reads vault every
// `servicesSalesConfigRefresh`, so ops can add or rotate the webhook without
// a restart.
func servicesSalesSlackWebhookUrl(now time.Time) string {
	return salesWebhookUrl(now)
}

func formatServicesLeadByteCount(byteCount ByteCount) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB", "EB"}
	value := float64(byteCount)
	unit := 0
	for 1000 <= value && unit < len(units)-1 {
		value /= 1000
		unit += 1
	}
	if unit == 0 {
		return fmt.Sprintf("%d B", byteCount)
	}
	return fmt.Sprintf("%s %s", strconv.FormatFloat(value, 'f', -1, 64), units[unit])
}

func servicesLeadSlackText(lead *servicesLead) string {
	useCase := slackEscape(lead.message)
	if useCase == "" {
		useCase = "(none)"
	}
	return fmt.Sprintf(
		`*New Services lead*
*Name:* %s
*Email:* %s
*Company:* %s
*Monthly active users:* %d
*Monthly data budget:* %s (%d bytes)
*Use case:*
%s
*Lead:* %s`,
		slackEscape(lead.name),
		slackEscape(lead.email),
		slackEscape(lead.company),
		lead.monthlyActiveUsers,
		formatServicesLeadByteCount(lead.monthlyDataBudgetByteCount),
		lead.monthlyDataBudgetByteCount,
		useCase,
		lead.leadId,
	)
}

// errServicesLeadSlackStatus is a non-2xx webhook answer.
type errServicesLeadSlackStatus = errSalesWebhookStatus

// postServicesLeadToSlack posts one message. The returned error never contains
// the webhook url.
func postServicesLeadToSlack(ctx context.Context, httpClient *http.Client, webhookUrl string, text string) error {
	return postSalesWebhook(ctx, httpClient, webhookUrl, text)
}

// servicesLeadNotifier posts a lead with bounded retries. Replaceable in tests.
type servicesLeadNotifier = salesWebhookNotifier

// servicesLeadNotifierFactory builds the notifier notifyServicesLead posts
// with. Tests replace it to reach a local webhook.
var servicesLeadNotifierFactory = newServicesLeadNotifier

func newServicesLeadNotifier() *servicesLeadNotifier {
	return newSalesWebhookNotifier()
}

func sleepServicesLeadRetry(ctx context.Context, delay time.Duration) bool {
	return sleepSalesWebhookRetry(ctx, delay)
}

func notifyServicesLead(lead *servicesLead) {
	notifyServicesSales(lead.leadId, servicesLeadSlackText(lead), `UPDATE services_lead SET notify_time = $2 WHERE lead_id = $1`)
}

// notifyServicesSales posts a stored request to the sales channel, and records
// the time it was posted with `notified`, an update that takes the request's id
// and the time.
func notifyServicesSales(leadId server.Id, text string, notified string) {
	webhookUrl := servicesSalesSlackWebhookUrl(server.NowUtc())
	if webhookUrl == "" {
		servicesLeadNotifyResults.WithLabelValues("unconfigured").Inc()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	if err := servicesLeadNotifierFactory().Notify(ctx, webhookUrl, text); err != nil {
		servicesLeadNotifyResults.WithLabelValues("error").Inc()
		// an ops problem, not the prospect's: logged without the url or the lead
		glog.Infof("[sl]services lead %s slack notify failed: %s\n", leadId, err)
		return
	}
	servicesLeadNotifyResults.WithLabelValues("ok").Inc()

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, notified, leadId, server.NowUtc()))
	})
}
