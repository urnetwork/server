package model

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// The Services form's kinds of request (POST /services/contact-sales,
// `inquiry_type`; sidecar DESIGN-UI.md, Q-SVC-8). A request without a kind is
// the embed one, which is services_lead_model.go's lead, unchanged. The other
// three are stored in services_inquiry, whose migration is pending until its
// release: a binary without it refuses them, so the page shows the failure and
// keeps what the person wrote.
//
// Nothing a person writes goes to a log or a metric. The kind may, since the
// code names it.

const (
	// Build URnetwork into my product
	ServicesInquiryEmbed = "embed"
	// Set up my team's network
	ServicesInquiryTeamNetwork = "team_network"
	// Self-hosted or air-gapped
	ServicesInquirySelfHosted = "self_hosted"
	// Something else
	ServicesInquiryOther = "other"
)

const (
	servicesInquiryMaxTeamSizeLength = 64
	// each of where the machines are, what should be online, and what is used today
	servicesInquiryMaxAnswerLength = 1000
)

// A kind's name in the sales channel. A kind not here is refused.
var servicesInquiryTitles = map[string]string{
	ServicesInquiryTeamNetwork: "a team's network",
	ServicesInquirySelfHosted:  "self-hosted or air-gapped",
	ServicesInquiryOther:       "something else",
}

// Whether this binary has the table. Replaceable in tests.
var servicesInquiryLinked = server.ServicesInquiryLinked

var servicesInquiryResults = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_services_inquiry_total",
	Help: "Services contact-sales requests of the kinds beside embed, by kind and result.",
}, []string{"type", "result"})

func init() {
	prometheus.MustRegister(servicesInquiryResults)
}

type servicesInquiry struct {
	leadId      server.Id
	createTime  time.Time
	inquiryType string
	name        string
	email       string
	company     string
	// ServicesInquiryTeamNetwork's alone; "" where it wasn't answered
	teamSize         string
	machineLocations string
	onlineServices   string
	currentTools     string
	message          string
}

// newServicesInquiry validates and normalizes a request of a known kind. The
// message is the refusal shown to the person filling in the form, in the
// page's own words (mmm ur.io/react/src/lib/servicesInquiry.js).
//
// What another kind is asked is ignored: the monthly users and data budget, and
// the team's answers outside a team's request. A team's request needs its size
// or a message, and the others a message: without them there is nothing to
// answer.
func newServicesInquiry(args *ServicesContactSalesArgs, leadId server.Id, createTime time.Time) (*servicesInquiry, string) {
	name, email, company, refusal := newServicesContact(args)
	if refusal != "" {
		return nil, refusal
	}
	inquiry := &servicesInquiry{
		leadId:      leadId,
		createTime:  createTime,
		inquiryType: args.InquiryType,
		name:        name,
		email:       email,
		company:     company,
		message:     strings.TrimSpace(args.Message),
	}

	type answer struct {
		value     string
		maxLength int
		multiline bool
		refusal   string
	}
	answers := []answer{}
	if inquiry.inquiryType == ServicesInquiryTeamNetwork {
		inquiry.teamSize = strings.TrimSpace(args.TeamSize)
		inquiry.machineLocations = strings.TrimSpace(args.MachineLocations)
		inquiry.onlineServices = strings.TrimSpace(args.OnlineServices)
		inquiry.currentTools = strings.TrimSpace(args.CurrentTools)
		answers = append(
			answers,
			answer{inquiry.teamSize, servicesInquiryMaxTeamSizeLength, false, "Please keep the size of your team under %d characters."},
			answer{inquiry.machineLocations, servicesInquiryMaxAnswerLength, true, "Please keep where your machines are under %d characters."},
			answer{inquiry.onlineServices, servicesInquiryMaxAnswerLength, true, "Please keep what should be online under %d characters."},
			answer{inquiry.currentTools, servicesInquiryMaxAnswerLength, true, "Please keep what you use today under %d characters."},
		)
	}
	answers = append(answers, answer{inquiry.message, servicesLeadMaxMessageLength, true, "Please keep your message under %d characters."})
	for _, answer := range answers {
		if answer.maxLength < utf8.RuneCountInString(answer.value) || !servicesLeadText(answer.value, answer.multiline) {
			return nil, fmt.Sprintf(answer.refusal, answer.maxLength)
		}
	}

	if inquiry.message == "" && inquiry.teamSize == "" {
		if inquiry.inquiryType == ServicesInquiryTeamNetwork {
			return nil, "Please tell us how many people are on your team, or what you need."
		}
		return nil, "Please tell us what you need."
	}
	return inquiry, ""
}

// servicesContactInquiry stores a request of a kind beside embed and notifies
// sales. ServicesContactSales has counted it against the rate limit and dropped
// a honeypot's.
func servicesContactInquiry(ctx context.Context, args *ServicesContactSalesArgs, leadId server.Id, now time.Time) *ServicesContactSalesResult {
	refuse := func(refusal string) *ServicesContactSalesResult {
		return &ServicesContactSalesResult{Error: &ServicesContactSalesError{Message: refusal}}
	}
	if _, ok := servicesInquiryTitles[args.InquiryType]; !ok {
		// a word the code doesn't name is no label
		servicesLeadResults.WithLabelValues("invalid").Inc()
		return refuse("Please choose what you need.")
	}
	results := servicesInquiryResults.MustCurryWith(prometheus.Labels{"type": args.InquiryType})
	if !servicesInquiryLinked() {
		results.WithLabelValues("unavailable").Inc()
		return refuse("We can't take this kind of request here yet. Please email support@ur.io.")
	}
	inquiry, refusal := newServicesInquiry(args, leadId, now)
	if refusal != "" {
		results.WithLabelValues("invalid").Inc()
		return refuse(refusal)
	}

	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO services_inquiry (
					lead_id,
					create_time,
					inquiry_type,
					name,
					email,
					company,
					team_size,
					machine_locations,
					online_services,
					current_tools,
					message
				)
				VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), NULLIF($9, ''), NULLIF($10, ''), NULLIF($11, ''))
			`,
			inquiry.leadId,
			inquiry.createTime,
			inquiry.inquiryType,
			inquiry.name,
			inquiry.email,
			inquiry.company,
			inquiry.teamSize,
			inquiry.machineLocations,
			inquiry.onlineServices,
			inquiry.currentTools,
			inquiry.message,
		))
	})
	results.WithLabelValues("stored").Inc()

	go server.HandleError(func() {
		notifyServicesSales(inquiry.leadId, servicesInquirySlackText(inquiry), `UPDATE services_inquiry SET notify_time = $2 WHERE lead_id = $1`)
	})

	return &ServicesContactSalesResult{RequestId: &leadId}
}

// servicesInquirySlackText is the sales channel's post: the kind first, then
// who is asking and that kind's own answers.
func servicesInquirySlackText(inquiry *servicesInquiry) string {
	lines := []string{fmt.Sprintf("*New Services request: %s*", servicesInquiryTitles[inquiry.inquiryType])}
	line := func(label string, value string) {
		if value == "" {
			value = "(none)"
		}
		lines = append(lines, fmt.Sprintf("*%s:* %s", label, slackEscape(value)))
	}
	line("Name", inquiry.name)
	line("Email", inquiry.email)
	line("Company", inquiry.company)
	if inquiry.inquiryType == ServicesInquiryTeamNetwork {
		line("People on the team", inquiry.teamSize)
		line("Where the machines are", inquiry.machineLocations)
		line("What should be online", inquiry.onlineServices)
		line("What they use today", inquiry.currentTools)
	}
	line("Message", inquiry.message)
	lines = append(lines, fmt.Sprintf("*Lead:* %s", inquiry.leadId))
	return strings.Join(lines, "\n")
}
