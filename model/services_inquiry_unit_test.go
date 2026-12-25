package model

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// Pure tests: no database or redis.

func validServicesInquiryArgs(inquiryType string) *ServicesContactSalesArgs {
	args := &ServicesContactSalesArgs{
		InquiryType: inquiryType,
		Name:        "  Ada Lovelace ",
		Email:       " ada@example.com ",
		Company:     " Analytical Engines ",
		Message:     " We work from two offices.\nAnd from home. ",
	}
	if inquiryType == ServicesInquiryTeamNetwork {
		args.TeamSize = " about 12 "
		args.MachineLocations = " Two offices\nand one cloud region "
		args.OnlineServices = " A customer portal "
		args.CurrentTools = " A mesh we host "
	}
	return args
}

func TestNewServicesInquiryValidation(t *testing.T) {
	leadId := server.NewId()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	inquiry, refusal := newServicesInquiry(validServicesInquiryArgs(ServicesInquiryTeamNetwork), leadId, now)
	connect.AssertEqual(t, refusal, "")
	connect.AssertEqual(t, *inquiry, servicesInquiry{
		leadId:           leadId,
		createTime:       now,
		inquiryType:      ServicesInquiryTeamNetwork,
		name:             "Ada Lovelace",
		email:            "ada@example.com",
		company:          "Analytical Engines",
		teamSize:         "about 12",
		machineLocations: "Two offices\nand one cloud region",
		onlineServices:   "A customer portal",
		currentTools:     "A mesh we host",
		message:          "We work from two offices.\nAnd from home.",
	})

	// what another kind is asked is ignored, however wrong it is
	for _, inquiryType := range []string{ServicesInquiryTeamNetwork, ServicesInquirySelfHosted, ServicesInquiryOther} {
		args := validServicesInquiryArgs(inquiryType)
		args.MonthlyActiveUsers = -1
		args.MonthlyDataBudgetByteCount = -1
		if inquiryType != ServicesInquiryTeamNetwork {
			args.TeamSize = strings.Repeat("9", servicesInquiryMaxTeamSizeLength+1)
			args.MachineLocations = "\x07"
		}
		inquiry, refusal := newServicesInquiry(args, leadId, now)
		connect.AssertEqual(t, refusal, "")
		if inquiryType != ServicesInquiryTeamNetwork {
			connect.AssertEqual(t, inquiry.teamSize+inquiry.machineLocations+inquiry.onlineServices+inquiry.currentTools, "")
		}
	}

	// a team says its size or what it needs; the others what they need
	size := validServicesInquiryArgs(ServicesInquiryTeamNetwork)
	size.Message = "  "
	size.MachineLocations, size.OnlineServices, size.CurrentTools = "", "", ""
	_, refusal = newServicesInquiry(size, leadId, now)
	connect.AssertEqual(t, refusal, "")
	message := validServicesInquiryArgs(ServicesInquiryTeamNetwork)
	message.TeamSize = ""
	_, refusal = newServicesInquiry(message, leadId, now)
	connect.AssertEqual(t, refusal, "")
	message.Message = ""
	_, refusal = newServicesInquiry(message, leadId, now)
	connect.AssertEqual(t, refusal, "Please tell us how many people are on your team, or what you need.")
	for _, inquiryType := range []string{ServicesInquirySelfHosted, ServicesInquiryOther} {
		args := validServicesInquiryArgs(inquiryType)
		args.Message = " \n"
		args.TeamSize = "12"
		_, refusal = newServicesInquiry(args, leadId, now)
		connect.AssertEqual(t, refusal, "Please tell us what you need.")
	}

	// the lengths count characters, not bytes, and a control character is refused
	args := validServicesInquiryArgs(ServicesInquiryTeamNetwork)
	args.TeamSize = strings.Repeat("ü", servicesInquiryMaxTeamSizeLength)
	args.MachineLocations = strings.Repeat("机", servicesInquiryMaxAnswerLength)
	args.OnlineServices = strings.Repeat("机", servicesInquiryMaxAnswerLength)
	args.CurrentTools = strings.Repeat("机", servicesInquiryMaxAnswerLength)
	args.Message = strings.Repeat("机", servicesLeadMaxMessageLength)
	_, refusal = newServicesInquiry(args, leadId, now)
	connect.AssertEqual(t, refusal, "")
	for want, change := range map[string]func(*ServicesContactSalesArgs, string){
		"Please keep the size of your team under 64 characters.":     func(a *ServicesContactSalesArgs, bad string) { a.TeamSize = bad },
		"Please keep where your machines are under 1000 characters.": func(a *ServicesContactSalesArgs, bad string) { a.MachineLocations = bad },
		"Please keep what should be online under 1000 characters.":   func(a *ServicesContactSalesArgs, bad string) { a.OnlineServices = bad },
		"Please keep what you use today under 1000 characters.":      func(a *ServicesContactSalesArgs, bad string) { a.CurrentTools = bad },
		"Please keep your message under 4000 characters.":            func(a *ServicesContactSalesArgs, bad string) { a.Message = bad },
	} {
		for _, bad := range []string{strings.Repeat("n", servicesLeadMaxMessageLength+1), "a\x00b", "a\x1b[31mb"} {
			args := validServicesInquiryArgs(ServicesInquiryTeamNetwork)
			change(args, bad)
			_, refusal := newServicesInquiry(args, leadId, now)
			connect.AssertEqual(t, refusal, want)
		}
	}
	oneLine := validServicesInquiryArgs(ServicesInquiryTeamNetwork)
	oneLine.TeamSize = "12\n*Lead:* forged"
	_, refusal = newServicesInquiry(oneLine, leadId, now)
	connect.AssertEqual(t, refusal, "Please keep the size of your team under 64 characters.")

	// who is asking is held to a lead's own rules and words
	for want, change := range map[string]func(*ServicesContactSalesArgs){
		"Please enter your name.":             func(a *ServicesContactSalesArgs) { a.Name = " " },
		"Please enter a valid email address.": func(a *ServicesContactSalesArgs) { a.Email = "Ada <ada@example.com>" },
		"Please enter your company.":          func(a *ServicesContactSalesArgs) { a.Company = "" },
	} {
		args := validServicesInquiryArgs(ServicesInquiryOther)
		change(args)
		_, refusal := newServicesInquiry(args, leadId, now)
		connect.AssertEqual(t, refusal, want)
	}
}

// The post says the kind first and only that kind's answers, with everything a
// person wrote escaped, so nothing in it is a mention or a disguised link.
func TestServicesInquirySlackText(t *testing.T) {
	leadId, err := server.ParseId("01890f1e-8c7a-7b4e-9d4f-0a1b2c3d4e5f")
	connect.AssertEqual(t, err, nil)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	text := func(args *ServicesContactSalesArgs) string {
		inquiry, refusal := newServicesInquiry(args, leadId, now)
		connect.AssertEqual(t, refusal, "")
		return servicesInquirySlackText(inquiry)
	}

	args := validServicesInquiryArgs(ServicesInquiryTeamNetwork)
	args.Company = "<!channel> & <https://evil.example|Co>"
	args.MachineLocations = "<!here>"
	args.OnlineServices = ""
	connect.AssertEqual(t, text(args), `*New Services request: a team's network*
*Name:* Ada Lovelace
*Email:* ada@example.com
*Company:* &lt;!channel&gt; &amp; &lt;https://evil.example|Co&gt;
*People on the team:* about 12
*Where the machines are:* &lt;!here&gt;
*What should be online:* (none)
*What they use today:* A mesh we host
*Message:* We work from two offices.
And from home.
*Lead:* 01890f1e-8c7a-7b4e-9d4f-0a1b2c3d4e5f`)

	args = validServicesInquiryArgs(ServicesInquirySelfHosted)
	args.TeamSize = "12"
	connect.AssertEqual(t, text(args), `*New Services request: self-hosted or air-gapped*
*Name:* Ada Lovelace
*Email:* ada@example.com
*Company:* Analytical Engines
*Message:* We work from two offices.
And from home.
*Lead:* 01890f1e-8c7a-7b4e-9d4f-0a1b2c3d4e5f`)
	connect.AssertEqual(t, strings.HasPrefix(text(validServicesInquiryArgs(ServicesInquiryOther)), "*New Services request: something else*\n"), true)
}

// A binary without the table refuses the three newer kinds and asks the store
// for nothing, and a kind nobody knows is refused by every binary. Neither
// answers with a request id, so the page can't say it was sent.
func TestServicesInquiryRefusedWithoutItsTable(t *testing.T) {
	previous := servicesInquiryLinked
	defer func() { servicesInquiryLinked = previous }()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	servicesInquiryLinked = func() bool { return false }
	for _, inquiryType := range []string{ServicesInquiryTeamNetwork, ServicesInquirySelfHosted, ServicesInquiryOther} {
		result := servicesContactInquiry(context.Background(), validServicesInquiryArgs(inquiryType), server.NewId(), now)
		connect.AssertEqual(t, result.RequestId, (*server.Id)(nil))
		connect.AssertEqual(t, result.Error.Message, "We can't take this kind of request here yet. Please email support@ur.io.")
	}
	servicesInquiryLinked = func() bool { return true }
	for _, inquiryType := range []string{"Team_Network", "team network", "embed ", "x"} {
		result := servicesContactInquiry(context.Background(), validServicesInquiryArgs(inquiryType), server.NewId(), now)
		connect.AssertEqual(t, result.RequestId, (*server.Id)(nil))
		connect.AssertEqual(t, result.Error.Message, "Please choose what you need.")
	}
}

// The words the page sends are the ones the server reads.
func TestServicesContactSalesArgsJson(t *testing.T) {
	args := &ServicesContactSalesArgs{}
	err := json.Unmarshal([]byte(`{
		"inquiry_type": "team_network", "name": "a", "email": "b", "company": "c", "team_size": "d",
		"machine_locations": "e", "online_services": "f", "current_tools": "g", "message": "h", "website": "i"
	}`), args)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, *args, ServicesContactSalesArgs{
		InquiryType: ServicesInquiryTeamNetwork, Name: "a", Email: "b", Company: "c", TeamSize: "d",
		MachineLocations: "e", OnlineServices: "f", CurrentTools: "g", Message: "h", Website: "i",
	})
}
