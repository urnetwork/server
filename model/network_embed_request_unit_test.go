package model

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
)

// Self-serve Embed (network_embed_request_model.go, EMBED1.md §7), without a
// database: the accepted term, the status, the terms, a request's
// validation, the owner's decision and the decimal data units.

func testingEmbedRequestTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// An accepted term holds at least its months in full: it ends at the first
// start of a UTC month on or after the acceptance plus the months (the
// coordinator's Dec 10 ends Apr 1), where the ops command's term counts the
// acceptance's month as the first (Dec 10 ends Mar 1).
func TestNetworkEmbedAcceptedTermEndHoldsFullMonths(t *testing.T) {
	for _, c := range []struct {
		acceptTime string
		months     int
		end        string
		opsEnd     string
	}{
		{acceptTime: "2026-12-10T10:00:00Z", months: 3, end: "2027-04-01T00:00:00Z", opsEnd: "2027-03-01T00:00:00Z"},
		// at a month's start the boundary is on the acceptance plus the months
		{acceptTime: "2026-12-01T00:00:00Z", months: 3, end: "2027-03-01T00:00:00Z", opsEnd: "2027-03-01T00:00:00Z"},
		// a day past the later month's end is its last day
		{acceptTime: "2026-11-30T12:00:00Z", months: 3, end: "2027-03-01T00:00:00Z", opsEnd: "2027-02-01T00:00:00Z"},
		{acceptTime: "2027-01-31T08:00:00Z", months: 3, end: "2027-05-01T00:00:00Z", opsEnd: "2027-04-01T00:00:00Z"},
		{acceptTime: "2027-02-28T23:59:59Z", months: 3, end: "2027-06-01T00:00:00Z", opsEnd: "2027-05-01T00:00:00Z"},
		{acceptTime: "2026-12-10T10:00:00Z", months: 1, end: "2027-02-01T00:00:00Z", opsEnd: "2027-01-01T00:00:00Z"},
	} {
		acceptTime := testingEmbedRequestTime(t, c.acceptTime)
		end := NetworkEmbedAcceptedTermEnd(acceptTime, c.months)
		if !end.Equal(testingEmbedRequestTime(t, c.end)) {
			t.Errorf("accepted %s for %d months ends %s, want %s", c.acceptTime, c.months, end.Format(time.RFC3339), c.end)
		}
		if opsEnd := NetworkEmbedGrantTermEnd(acceptTime, c.months); !opsEnd.Equal(testingEmbedRequestTime(t, c.opsEnd)) {
			t.Errorf("the ops command's term from %s for %d months ends %s, want %s", c.acceptTime, c.months, opsEnd.Format(time.RFC3339), c.opsEnd)
		}
	}
}

// An accepted starter plan ends its new term by the accepted rule, and its
// digest differs from the ops command's for the same inputs; the ops
// command's plan keeps its rule.
func TestNetworkEmbedStarterPlanAcceptedTerm(t *testing.T) {
	now := testingEmbedRequestTime(t, "2026-12-10T10:00:00Z")
	args := NetworkEmbedStarterArgs{
		NetworkId:        server.NewId(),
		Action:           NetworkEmbedStarterSet,
		MonthlyByteCount: DefaultEmbedOfferMonthlyByteCount,
		Months:           3,
		ClientLimit:      DefaultEmbedOfferClientLimit,
	}
	opsPlan := &NetworkEmbedStarterPlan{Time: now, Args: args, NetworkExists: true}
	decideNetworkEmbedStarterPlan(opsPlan)
	args.AcceptedTerm = true
	acceptedPlan := &NetworkEmbedStarterPlan{Time: now, Args: args, NetworkExists: true}
	decideNetworkEmbedStarterPlan(acceptedPlan)
	connect.AssertEqual(t, len(opsPlan.Refusals), 0)
	connect.AssertEqual(t, len(acceptedPlan.Refusals), 0)
	connect.AssertEqual(t, opsPlan.NextGrant.EndTime, testingEmbedRequestTime(t, "2027-03-01T00:00:00Z"))
	connect.AssertEqual(t, acceptedPlan.NextGrant.EndTime, testingEmbedRequestTime(t, "2027-04-01T00:00:00Z"))
	connect.AssertEqual(t, acceptedPlan.GrantsMonth, true)
	if opsPlan.Digest == acceptedPlan.Digest {
		t.Fatal("the accepted term does not change the digest")
	}
}

// The status folds the Embed flag, the allowance row and the request.
func TestNetworkEmbedStatus(t *testing.T) {
	now := testingEmbedRequestTime(t, "2026-12-10T10:00:00Z")
	running := &NetworkEmbedGrant{StartTime: now.Add(-time.Hour), EndTime: now.Add(time.Hour)}
	ended := &NetworkEmbedGrant{StartTime: now.Add(-2 * time.Hour), EndTime: now.Add(-time.Hour)}
	for _, c := range []struct {
		enabled       bool
		everEnabled   bool
		grant         *NetworkEmbedGrant
		requestStatus string
		status        string
	}{
		{status: NetworkEmbedStatusNone},
		{requestStatus: EmbedRequestPending, status: NetworkEmbedStatusRequested},
		{requestStatus: EmbedRequestApproved, status: NetworkEmbedStatusApproved},
		{requestStatus: EmbedRequestDeclined, status: NetworkEmbedStatusDeclined},
		{enabled: true, everEnabled: true, grant: running, requestStatus: EmbedRequestAccepted, status: NetworkEmbedStatusActive},
		// enabled by the team before self-serve, with or without a request
		{enabled: true, everEnabled: true, status: NetworkEmbedStatusActive},
		{enabled: true, everEnabled: true, requestStatus: EmbedRequestPending, status: NetworkEmbedStatusActive},
		// the term ended, or Embed was disabled
		{enabled: true, everEnabled: true, grant: ended, requestStatus: EmbedRequestAccepted, status: NetworkEmbedStatusEnded},
		{everEnabled: true, grant: running, requestStatus: EmbedRequestAccepted, status: NetworkEmbedStatusEnded},
		{everEnabled: true, status: NetworkEmbedStatusEnded},
		// a new offer after an ended pack
		{everEnabled: true, grant: ended, requestStatus: EmbedRequestApproved, status: NetworkEmbedStatusApproved},
	} {
		status := networkEmbedStatus(c.enabled, c.everEnabled, c.grant, c.requestStatus, now)
		if status != c.status {
			t.Errorf("enabled=%t ever=%t grant=%v request=%q: %s, want %s", c.enabled, c.everEnabled, c.grant != nil, c.requestStatus, status, c.status)
		}
	}
}

// The terms an approval offers state the owner's pack in decimal units, and
// an acceptance records the hash of their exact text.
func TestEmbedTermsV1(t *testing.T) {
	markdown, ok := EmbedTermsMarkdown(EmbedTermsVersion)
	if !ok || EmbedTermsVersion != "v1" {
		t.Fatalf("the offered terms are %q (found %t)", EmbedTermsVersion, ok)
	}
	for _, want := range []string{
		"free while we work out the Embed agreement",
		"up to 100,000 monthly active users",
		"1 TB of data a month",
		"no billing and no cutoff up to 10 TB a month",
		"plus the daily 30 GiB",
		"3 months from activation",
		"no uptime or support guarantee",
		"https://ur.io/terms",
	} {
		if !strings.Contains(markdown, want) {
			t.Errorf("the terms lack %q", want)
		}
	}
	if strings.Contains(markdown, "TiB") {
		t.Error("the terms state binary units")
	}
	sum := EmbedTermsSha256(markdown)
	if len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
		t.Fatalf("terms sha256 %q", sum)
	}
	if EmbedTermsSha256(markdown+" ") == sum {
		t.Fatal("the hash does not bind the exact text")
	}
	if _, ok := EmbedTermsMarkdown("v0"); ok {
		t.Fatal("an unknown version has terms")
	}
}

func testingEmbedRequestArgs() *NetworkEmbedRequestArgs {
	return &NetworkEmbedRequestArgs{
		AppName:              "  Synthetic App  ",
		Website:              "https://app.synthetic.example",
		UseCase:              "Private browsing for the app's users.\nAbout 40,000 installations.",
		ExpectedMonthlyUsers: 40_000,
		ExpectedMonthlyBytes: 2_000_000_000_000,
		CountryCode:          "DE",
		ContactEmail:         "Owner@App.Synthetic.Example",
	}
}

// A request names its country and a contact email. Each is stored in one form,
// no country of the list is left out, and a request that sends neither, as a
// page loaded before the fields does, is told what to do.
func TestNewNetworkEmbedRequestNeedsACountryAndAContactEmail(t *testing.T) {
	request, refusal := newNetworkEmbedRequest(testingEmbedRequestArgs())
	connect.AssertEqual(t, refusal == nil, true)
	connect.AssertEqual(t, request.CountryCode, "de")
	connect.AssertEqual(t, request.ContactEmail, "owner@app.synthetic.example")

	countryCodes := []string{"xk", "XK"}
	for countryCode := range isoCountryNames {
		countryCodes = append(countryCodes, countryCode)
	}
	for _, countryCode := range countryCodes {
		args := testingEmbedRequestArgs()
		args.CountryCode = countryCode
		if _, refusal := newNetworkEmbedRequest(args); refusal != nil {
			t.Errorf("country %q is refused: %+v", countryCode, refusal)
		}
	}

	for _, c := range []struct {
		countryCode  string
		contactEmail string
		field        string
		message      string
	}{
		{countryCode: "", contactEmail: "", field: "country_code", message: networkEmbedCountryMessage},
		{countryCode: "zz", contactEmail: "a@synthetic.example", field: "country_code", message: networkEmbedCountryMessage},
		{countryCode: "Germany", contactEmail: "a@synthetic.example", field: "country_code", message: networkEmbedCountryMessage},
		{countryCode: "de", contactEmail: " ", field: "contact_email", message: networkEmbedContactEmailMessage},
		{countryCode: "de", contactEmail: "owner", field: "contact_email", message: networkEmbedInvalidEmailMessage},
		{countryCode: "de", contactEmail: "owner@localhost", field: "contact_email", message: networkEmbedInvalidEmailMessage},
		{countryCode: "de", contactEmail: "a@synthetic.example, b@synthetic.example", field: "contact_email", message: networkEmbedInvalidEmailMessage},
		{countryCode: "de", contactEmail: "a@synthetic.example\nb", field: "contact_email", message: networkEmbedInvalidEmailMessage},
		{countryCode: "de", contactEmail: strings.Repeat("a", 250) + "@synthetic.example", field: "contact_email", message: networkEmbedInvalidEmailMessage},
	} {
		args := testingEmbedRequestArgs()
		args.CountryCode = c.countryCode
		args.ContactEmail = c.contactEmail
		request, refusal := newNetworkEmbedRequest(args)
		if request != nil || refusal == nil || refusal.Code != NetworkEmbedErrorInvalidField || refusal.Field != c.field || refusal.Message != c.message {
			t.Errorf("%q %q: %+v %+v, want %s %q", c.countryCode, c.contactEmail, request, refusal, c.field, c.message)
		}
	}
}

func TestEmbedRequestCountryText(t *testing.T) {
	connect.AssertEqual(t, EmbedRequestCountryText("de"), "Germany (DE)")
	connect.AssertEqual(t, EmbedRequestCountryText("xk"), "Kosovo (XK)")
	connect.AssertEqual(t, EmbedRequestCountryText(""), "not given")
}

// A request from before the fields can be declined and not approved.
func TestNetworkEmbedApprovalNeedsACountry(t *testing.T) {
	for _, c := range []struct {
		action      NetworkEmbedDecisionAction
		countryCode string
		refusals    int
	}{
		{action: NetworkEmbedDecisionApprove, countryCode: "", refusals: 1},
		{action: NetworkEmbedDecisionApprove, countryCode: "de", refusals: 0},
		{action: NetworkEmbedDecisionDecline, countryCode: "", refusals: 0},
	} {
		plan := &NetworkEmbedDecisionPlan{
			Args: NetworkEmbedDecisionArgs{
				Action:           c.action,
				NetworkId:        server.NewId(),
				ClientLimit:      DefaultEmbedOfferClientLimit,
				MonthlyByteCount: DefaultEmbedOfferMonthlyByteCount,
				Months:           DefaultEmbedOfferMonths,
			},
			Status: NetworkEmbedStatusRequested,
			Request: &NetworkEmbedRequestRecord{
				Status:  EmbedRequestPending,
				Request: NetworkEmbedRequest{CountryCode: c.countryCode},
			},
		}
		decideNetworkEmbedDecisionPlan(plan)
		if len(plan.Refusals) != c.refusals || (plan.Digest == "") == (c.refusals == 0) {
			t.Errorf("%s with country %q: %v digest %q", c.action, c.countryCode, plan.Refusals, plan.Digest)
		}
	}
}

// A request is trimmed, and each field out of its bounds is refused with
// invalid_field, naming the field.
func TestNewNetworkEmbedRequestValidates(t *testing.T) {
	request, refusal := newNetworkEmbedRequest(testingEmbedRequestArgs())
	connect.AssertEqual(t, refusal == nil, true)
	connect.AssertEqual(t, request.AppName, "Synthetic App")
	connect.AssertEqual(t, request.ExpectedMonthlyBytes, ByteCount(2_000_000_000_000))
	for _, c := range []struct {
		name   string
		field  string
		change func(args *NetworkEmbedRequestArgs)
	}{
		{name: "empty app name", field: "app_name", change: func(args *NetworkEmbedRequestArgs) { args.AppName = " " }},
		{name: "long app name", field: "app_name", change: func(args *NetworkEmbedRequestArgs) { args.AppName = strings.Repeat("a", 129) }},
		{name: "control in app name", field: "app_name", change: func(args *NetworkEmbedRequestArgs) { args.AppName = "a\nb" }},
		{name: "empty website", field: "website", change: func(args *NetworkEmbedRequestArgs) { args.Website = "" }},
		{name: "website without host", field: "website", change: func(args *NetworkEmbedRequestArgs) { args.Website = "synthetic" }},
		{name: "website with a space", field: "website", change: func(args *NetworkEmbedRequestArgs) { args.Website = "app synthetic.example" }},
		{name: "long website", field: "website", change: func(args *NetworkEmbedRequestArgs) { args.Website = strings.Repeat("a", 250) + ".example" }},
		{name: "empty use case", field: "use_case", change: func(args *NetworkEmbedRequestArgs) { args.UseCase = "" }},
		{name: "long use case", field: "use_case", change: func(args *NetworkEmbedRequestArgs) { args.UseCase = strings.Repeat("a", 4001) }},
		{name: "no users", field: "expected_monthly_users", change: func(args *NetworkEmbedRequestArgs) { args.ExpectedMonthlyUsers = 0 }},
		{name: "too many users", field: "expected_monthly_users", change: func(args *NetworkEmbedRequestArgs) { args.ExpectedMonthlyUsers = 1_000_000_001 }},
		{name: "negative data", field: "expected_monthly_bytes", change: func(args *NetworkEmbedRequestArgs) { args.ExpectedMonthlyBytes = -1 }},
		{name: "too much data", field: "expected_monthly_bytes", change: func(args *NetworkEmbedRequestArgs) {
			args.ExpectedMonthlyBytes = ByteCount(1_000_000_000_000_000_001)
		}},
	} {
		args := testingEmbedRequestArgs()
		c.change(args)
		request, refusal := newNetworkEmbedRequest(args)
		if request != nil || refusal == nil || refusal.Code != NetworkEmbedErrorInvalidField || refusal.Field != c.field || refusal.Message == "" {
			t.Errorf("%s: %+v %+v, want invalid_field on %s", c.name, request, refusal, c.field)
		}
	}
}

// A request in a status that takes none is refused with the status's code,
// and a declined network's refusal says when it may request again.
func TestNetworkEmbedRequestRefusalCodes(t *testing.T) {
	requestAgainAt := testingEmbedRequestTime(t, "2030-02-14T11:00:00Z")
	for _, c := range []struct {
		status string
		code   string
	}{
		{status: NetworkEmbedStatusApproved, code: NetworkEmbedErrorAlreadyApproved},
		{status: NetworkEmbedStatusDeclined, code: NetworkEmbedErrorDeclineCooldown},
		{status: NetworkEmbedStatusActive, code: NetworkEmbedErrorAlreadyActive},
		{status: NetworkEmbedStatusEnded, code: NetworkEmbedErrorPackEnded},
	} {
		refusal := networkEmbedRequestRefusal(c.status, &requestAgainAt)
		if refusal.Code != c.code || refusal.Message == "" {
			t.Errorf("%s: %+v, want %s", c.status, refusal, c.code)
		}
	}
	if message := networkEmbedRequestRefusal(NetworkEmbedStatusDeclined, &requestAgainAt).Message; !strings.Contains(message, "February 14, 2030") {
		t.Errorf("the cooldown refusal does not say when: %q", message)
	}
}

// The decline's cooldown is 30 days by default (owner 2026-12-08), counted
// from the decline; zero or less is none.
func TestNetworkEmbedRequestSettingsCooldown(t *testing.T) {
	declineTime := testingEmbedRequestTime(t, "2030-01-15T11:00:00Z")
	connect.AssertEqual(t, DefaultNetworkEmbedRequestSettings().requestAgainTime(declineTime), declineTime.Add(30*24*time.Hour))
	connect.AssertEqual(t, (&NetworkEmbedRequestSettings{DeclineCooldown: time.Hour}).requestAgainTime(declineTime), declineTime.Add(time.Hour))
	connect.AssertEqual(t, (&NetworkEmbedRequestSettings{DeclineCooldown: -time.Hour}).requestAgainTime(declineTime), declineTime)
}

// The owner's decision refuses what it cannot write, and its digest binds the
// request's state, so a stale dry run writes nothing.
func TestDecideNetworkEmbedDecisionPlan(t *testing.T) {
	now := testingEmbedRequestTime(t, "2026-12-10T10:00:00Z")
	networkId := server.NewId()
	pending := &NetworkEmbedRequestRecord{
		NetworkId:  networkId,
		Status:     EmbedRequestPending,
		Request:    NetworkEmbedRequest{RequestedAt: now.Add(-time.Hour), CountryCode: "de"},
		UpdateTime: now.Add(-time.Hour),
	}
	approve := NetworkEmbedDecisionArgs{
		NetworkId:        networkId,
		Action:           NetworkEmbedDecisionApprove,
		ClientLimit:      DefaultEmbedOfferClientLimit,
		MonthlyByteCount: DefaultEmbedOfferMonthlyByteCount,
		Months:           DefaultEmbedOfferMonths,
	}
	plan := &NetworkEmbedDecisionPlan{Time: now, Args: approve, Request: pending, Status: NetworkEmbedStatusRequested}
	decideNetworkEmbedDecisionPlan(plan)
	connect.AssertEqual(t, len(plan.Refusals), 0)
	connect.AssertEqual(t, *plan.Offer, NetworkEmbedOffer{
		ClientLimit:   100_000,
		MonthlyBytes:  10_000_000_000_000,
		Months:        3,
		TermsVersion:  "v1",
		TermsMarkdown: embedTermsV1Markdown,
	})
	digest := plan.Digest

	edited := *pending
	edited.UpdateTime = now
	plan = &NetworkEmbedDecisionPlan{Time: now, Args: approve, Request: &edited, Status: NetworkEmbedStatusRequested}
	decideNetworkEmbedDecisionPlan(plan)
	if plan.Digest == digest {
		t.Fatal("an edit does not change the digest")
	}

	for name, plan := range map[string]*NetworkEmbedDecisionPlan{
		"no request": {Time: now, Args: approve, Status: NetworkEmbedStatusNone},
		"accepted": {Time: now, Args: approve, Status: NetworkEmbedStatusActive, Request: &NetworkEmbedRequestRecord{
			NetworkId: networkId,
			Status:    EmbedRequestAccepted,
		}},
		"active without a request decision": {Time: now, Args: approve, Request: pending, Status: NetworkEmbedStatusActive},
		"no client limit": {Time: now, Args: func() NetworkEmbedDecisionArgs {
			args := approve
			args.ClientLimit = 0
			return args
		}(), Request: pending, Status: NetworkEmbedStatusRequested},
		"no data": {Time: now, Args: func() NetworkEmbedDecisionArgs {
			args := approve
			args.MonthlyByteCount = 0
			return args
		}(), Request: pending, Status: NetworkEmbedStatusRequested},
		"too long a term": {Time: now, Args: func() NetworkEmbedDecisionArgs {
			args := approve
			args.Months = MaxNetworkEmbedGrantMonths + 1
			return args
		}(), Request: pending, Status: NetworkEmbedStatusRequested},
		"declined twice": {Time: now, Args: NetworkEmbedDecisionArgs{NetworkId: networkId, Action: NetworkEmbedDecisionDecline}, Status: NetworkEmbedStatusDeclined, Request: &NetworkEmbedRequestRecord{
			NetworkId: networkId,
			Status:    EmbedRequestDeclined,
		}},
	} {
		decideNetworkEmbedDecisionPlan(plan)
		if len(plan.Refusals) == 0 || plan.Digest != "" {
			t.Errorf("%s: not refused (%v, digest %q)", name, plan.Refusals, plan.Digest)
		}
	}
}

// Embed offers state data in decimal units.
func TestFormatDecimalByteCount(t *testing.T) {
	for _, c := range []struct {
		byteCount ByteCount
		text      string
	}{
		{byteCount: 10_000_000_000_000, text: "10 TB"},
		{byteCount: 1_000_000_000_000, text: "1 TB"},
		{byteCount: 1_500_000_000_000, text: "1.5 TB"},
		{byteCount: 500_000_000_000, text: "500 GB"},
		{byteCount: 30 * Gib, text: "32.21 GB"},
		{byteCount: 999, text: "999 B"},
		{byteCount: 0, text: "0 B"},
	} {
		connect.AssertEqual(t, FormatDecimalByteCount(c.byteCount), c.text)
	}
}
