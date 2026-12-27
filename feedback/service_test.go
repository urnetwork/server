package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The checks that need no database: a message's tier against its headers and its sender, the auto tier's closed
// schema, and the token's claims.

// A request carrying tier and approved beside a body.
func testFeedbackRequest(clientRef string, tier string, approved string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/entries", nil)
	request.Header.Set("Idempotency-Key", clientRef)
	request.Header.Set(feedbackHeaderTier, tier)
	request.Header.Set(feedbackHeaderApproved, approved)
	return request
}

func TestFeedbackMessageTiersAndHeaders(t *testing.T) {
	service := &FeedbackService{settings: DefaultFeedbackSettings()}
	device := &FeedbackCaller{scopes: []string{sidecar.AclFeedbackScopeSend}}
	taggedCaller := &FeedbackCaller{Tagged: true, scopes: []string{sidecar.AclFeedbackScopeSend}}
	parse := func(caller *FeedbackCaller, body *sidecar.SupportBody, tier string, approved string) *feedbackInvalid {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		_, invalid := service.parseMessage(caller, testFeedbackRequest(body.ClientRef, tier, approved), data, "")
		return invalid
	}
	clientRef := testFeedbackClientRef()

	if invalid := parse(device, testFeedbackBody(clientRef, "", "The person's words.", ""), "human", "none"); invalid != nil {
		t.Fatalf("the person's message refused: %v", invalid)
	}
	// a tagged sidecar has no person
	if invalid := parse(taggedCaller, testFeedbackBody(clientRef, "", "A person?", ""), "human", "none"); invalid == nil || invalid.Field != "tier" {
		t.Fatalf("a tagged human message: %v", invalid)
	}
	// an agent's message under the human tier, and the person's under the agent tier
	if invalid := parse(device, testFeedbackBody(clientRef, "", "An agent.", "helper"), "human", "none"); invalid == nil {
		t.Fatal("an agent's message passed as the person's")
	}
	agentBody := testFeedbackBody(clientRef, "", "An agent.", "helper")
	if invalid := parse(device, agentBody, "agent", "none"); invalid != nil {
		t.Fatalf("a clean run's message refused: %v", invalid)
	}
	agentBody.Sender.Approved = ""
	agentBody.Tier = ""
	if invalid := parse(device, agentBody, "agent", "classifier"); invalid != nil {
		t.Fatalf("a classifier-approved message refused: %v", invalid)
	}
	if invalid := parse(device, agentBody, "agent", "person"); invalid == nil {
		t.Fatal("an agent tier message passed with the person's approval, which is the released tier's")
	}
	if invalid := parse(device, agentBody, "released", "person"); invalid != nil {
		t.Fatalf("a released message refused: %v", invalid)
	}
	if invalid := parse(device, agentBody, "released", "classifier"); invalid == nil {
		t.Fatal("a released message passed without the person's approval")
	}
	if invalid := parse(device, agentBody, "auto", "none"); invalid == nil || invalid.Field != "tier" {
		t.Fatalf("a message under the auto tier: %v", invalid)
	}

	// fields the body may not carry, and those it must
	if invalid := parse(device, testFeedbackBody(clientRef, "", "", ""), "human", "none"); invalid == nil || invalid.Field != "text" {
		t.Fatalf("an empty text: %v", invalid)
	}
	otherProduct := testFeedbackBody(clientRef, "", "Elsewhere.", "")
	otherProduct.Product = "sidecar"
	if invalid := parse(device, otherProduct, "human", "none"); invalid == nil || invalid.Field != "product" {
		t.Fatalf("another product: %v", invalid)
	}
	noDisclosure := testFeedbackBody(clientRef, "", "Undisclosed.", "")
	noDisclosure.Disclosure = 0
	if invalid := parse(device, noDisclosure, "human", "none"); invalid == nil || invalid.Field != "disclosure" {
		t.Fatalf("no disclosure: %v", invalid)
	}
	data := []byte(`{"v":1,"product":"urnetwork","client_ref":"` + clientRef + `","tier":"human","text":"x","sender":{"person":true},"disclosure":1,"sig":"forged"}`)
	if _, invalid := service.parseMessage(device, testFeedbackRequest(clientRef, "human", "none"), data, ""); invalid == nil || invalid.Code != "field_not_allowed" || invalid.Field != "sig" {
		t.Fatalf("an unknown field: %v", invalid)
	}
}

// A review carries a rating from 1 to 5 and a fix check yes or no to the item it continues; neither field comes with
// any other kind (DESIGN-MCP.md §51.24).
func TestFeedbackRatingsAndFixChecks(t *testing.T) {
	service := &FeedbackService{settings: DefaultFeedbackSettings()}
	device := &FeedbackCaller{scopes: []string{sidecar.AclFeedbackScopeSend}}
	for _, want := range []struct {
		kind   string
		entry  string
		rating int
		worked string
		field  string
	}{
		{kind: "review", rating: 1},
		{kind: "review", rating: 5},
		{kind: "review", rating: 5, entry: "100001"},
		{kind: "review", field: "rating"},
		{kind: "review", rating: 6, field: "rating"},
		{kind: "review", rating: -1, field: "rating"},
		{kind: "review", rating: 4, worked: "yes", field: "worked"},
		{kind: "fix_check", entry: "100001", worked: "yes"},
		{kind: "fix_check", entry: "100001", worked: "no"},
		{kind: "fix_check", entry: "100001", field: "worked"},
		{kind: "fix_check", entry: "100001", worked: "maybe", field: "worked"},
		{kind: "fix_check", entry: "100001", worked: "yes", rating: 5, field: "rating"},
		{kind: "fix_check", worked: "yes", field: "entry"},
		{kind: "bug", rating: 5, field: "rating"},
		{kind: "", worked: "no", field: "worked"},
	} {
		body := testFeedbackBody(testFeedbackClientRef(), want.entry, "Text.", "helper")
		body.Kind, body.Rating, body.Worked = want.kind, want.rating, want.worked
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		message, invalid := service.parseMessage(device, testFeedbackRequest(body.ClientRef, "agent", "none"), data, want.entry)
		if want.field == "" {
			if invalid != nil || message.Kind != want.kind {
				t.Errorf("%+v: %v", want, invalid)
			}
		} else if invalid == nil || invalid.Field != want.field {
			t.Errorf("%+v: %v", want, invalid)
		}
	}
}

func TestFeedbackReportSchemaIsClosed(t *testing.T) {
	service := &FeedbackService{settings: DefaultFeedbackSettings()}
	memberId := server.NewId()
	device := &FeedbackCaller{MemberId: &memberId, scopes: []string{sidecar.AclFeedbackScopeAuto}}
	parse := func(mutate func(fields map[string]any)) *feedbackInvalid {
		report := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		data, _ := json.Marshal(report)
		fields := map[string]any{}
		json.Unmarshal(data, &fields)
		mutate(fields)
		data, _ = json.Marshal(fields)
		_, invalid := service.parseReport(device, testFeedbackRequest(report.ClientRef, "auto", "none"), data)
		return invalid
	}
	if invalid := parse(func(fields map[string]any) {}); invalid != nil {
		t.Fatalf("the device's report refused: %v", invalid)
	}
	cases := map[string]func(fields map[string]any){
		"text":             func(fields map[string]any) { fields["text"] = "free text" },
		"report.note":      func(fields map[string]any) { fields["report"].(map[string]any)["note"] = "free text" },
		"report.component": func(fields map[string]any) { fields["report"].(map[string]any)["component"] = "Storage Engine" },
		"report.code": func(fields map[string]any) {
			fields["report"].(map[string]any)["code"] = "it broke because of my secret"
		},
		"report.occurrences":    func(fields map[string]any) { fields["report"].(map[string]any)["occurrences"] = "7" },
		"report.first_seen_day": func(fields map[string]any) { fields["report"].(map[string]any)["first_seen_day"] = "yesterday" },
		"client.version":        func(fields map[string]any) { fields["client"].(map[string]any)["version"] = "my build" },
		"client.os":             func(fields map[string]any) { fields["client"].(map[string]any)["os"] = "Mac OS X" },
		"sender":                func(fields map[string]any) { fields["sender"] = map[string]any{} },
	}
	for name, mutate := range cases {
		if invalid := parse(mutate); invalid == nil {
			t.Errorf("%s passed", name)
		}
	}
	// the device's invalid version, which failed its own check, passes as that word
	if invalid := parse(func(fields map[string]any) { fields["client"].(map[string]any)["version"] = "invalid" }); invalid != nil {
		t.Fatalf("the device's invalid version refused: %v", invalid)
	}
}

// Who a principal is, per the token check's table.
func TestFeedbackCallerOfPrincipal(t *testing.T) {
	sidecarId, memberId := connect.Id(server.NewId()), connect.Id(server.NewId())
	principal := func(memberId *connect.Id, sidecarId *connect.Id, scopes ...string) *sidecar.Principal {
		return &sidecar.Principal{
			NetworkId: connect.Id(server.NewId()), ClientId: connect.Id(server.NewId()),
			SidecarId: sidecarId, MemberId: memberId, Audience: FeedbackAudience, Scopes: scopes,
		}
	}
	all := []string{sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeAuto, sidecar.AclFeedbackScopeReadOwn, sidecar.AclFeedbackScopeReadMember}
	caller, err := feedbackCallerOfPrincipal(principal(&memberId, &sidecarId, all...))
	if err != nil || caller.Tagged || caller.MemberId == nil || !caller.Has(sidecar.AclFeedbackScopeReadMember) {
		t.Fatalf("a device: %+v, %v", caller, err)
	}
	caller, err = feedbackCallerOfPrincipal(principal(&memberId, &sidecarId, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadOwn, "repo:x:r"))
	if err != nil || !caller.Tagged || caller.Has("repo:x:r") {
		t.Fatalf("a tagged sidecar: %+v, %v", caller, err)
	}
	if caller, err = feedbackCallerOfPrincipal(principal(nil, &sidecarId, sidecar.AclFeedbackScopeAuto)); err != nil || caller.MemberId != nil {
		t.Fatalf("the indexer: %+v, %v", caller, err)
	}
	refused := map[string]*sidecar.Principal{
		"no sidecar":         principal(&memberId, nil, all...),
		"no member":          principal(nil, &sidecarId, sidecar.AclFeedbackScopeSend),
		"no feedback scope":  principal(&memberId, &sidecarId, "repo:x:r"),
		"member without own": principal(&memberId, &sidecarId, sidecar.AclFeedbackScopeSend, sidecar.AclFeedbackScopeReadMember),
	}
	other := principal(&memberId, &sidecarId, all...)
	other.Audience = "gkm"
	refused["another audience"] = other
	for name, principal := range refused {
		if _, err := feedbackCallerOfPrincipal(principal); !errors.Is(err, errFeedbackUnauthorized) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A route answers 401 before it reads anything else: no token, a refused one, or another audience's.
func TestFeedbackRoutesRefuseWithoutAToken(t *testing.T) {
	sidecarId, memberId := connect.Id(server.NewId()), connect.Id(server.NewId())
	auth := &testFeedbackAuthenticator{principals: map[string]*sidecar.Principal{
		"gkm-token": {NetworkId: connect.Id(server.NewId()), ClientId: connect.Id(server.NewId()), SidecarId: &sidecarId, MemberId: &memberId, Audience: "gkm"},
	}}
	service, err := NewFeedbackService(context.Background(), nil, &FeedbackServiceDeps{Authenticator: auth})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	routes := [][2]string{
		{http.MethodPost, "/v1/entries"},
		{http.MethodGet, "/v1/entries?client_ref=" + strings.Repeat("a", 32)},
		{http.MethodPost, "/v1/entries/100001/followups"},
		{http.MethodPost, "/v1/entries/100001/attachments"},
		{http.MethodGet, "/v1/entries/100001/status"},
		{http.MethodDelete, "/v1/entries/100001"},
		{http.MethodGet, "/v1/events?scope=member"},
	}
	for _, route := range routes {
		for _, token := range []string{"", "unknown", "gkm-token"} {
			request := httptest.NewRequest(route[0], route[1], nil)
			if token != "" {
				request.Header.Set("Authorization", "Bearer "+token)
			}
			recorder := httptest.NewRecorder()
			service.Handler().ServeHTTP(recorder, request)
			if recorder.Code != http.StatusUnauthorized || recorder.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s %s with %q answered %d", route[0], route[1], token, recorder.Code)
			}
		}
	}
}

// Provider and store diagnostics can contain request content. Logs receive only fixed classes.
func TestFeedbackErrorsNeverExposeProviderDetails(t *testing.T) {
	detail := errors.New("CANARY provider response with a body and credentials")
	for _, row := range []struct {
		err   error
		class string
	}{
		{err: detail, class: "unavailable"},
		{err: errors.Join(detail, context.Canceled), class: "canceled"},
		{err: errors.Join(detail, context.DeadlineExceeded), class: "timeout"},
	} {
		if got := feedbackErrorClass(row.err); got != row.class {
			t.Fatal("unexpected error class")
		}
	}
}
