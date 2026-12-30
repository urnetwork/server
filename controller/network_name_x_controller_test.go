//go:build sidecar_pending

package controller

// The sign-in at X for a claim, against a stand-in for X: whose it is, what a copied link is worth, and what an answer
// that isn't one does.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const testNetworkNameXId = "1200000000000000001"

// X, as far as a claim asks it.
type testNetworkNameX struct {
	userBody     string
	lookupStatus int
	lookupBody   string
	revoked      []string
	lookedUp     []string
}

func newTestNetworkNameX(t *testing.T) *testNetworkNameX {
	x := &testNetworkNameX{
		userBody:     `{"data":{"id":"` + testNetworkNameXId + `","username":"RavenWood","created_at":"2015-03-04T05:06:07.000Z","parody":false}}`,
		lookupStatus: http.StatusOK,
		lookupBody:   `{"data":{"id":"` + testNetworkNameXId + `","username":"RavenWood"}}`,
	}
	stand := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/2/oauth2/token":
			w.Write([]byte(`{"token_type":"bearer","access_token":"synthetic-access-token","expires_in":7200}`))
		case r.URL.Path == "/2/oauth2/revoke":
			if r.ParseForm() == nil {
				x.revoked = append(x.revoked, r.PostForm.Get("token"))
			}
			w.Write([]byte(`{"revoked":true}`))
		case r.URL.Path == "/2/users/me" && r.Header.Get("Authorization") == "Bearer synthetic-access-token":
			w.Write([]byte(x.userBody))
		case strings.HasPrefix(r.URL.Path, "/2/users/") && r.Header.Get("Authorization") == "Bearer synthetic-lookup-token":
			x.lookedUp = append(x.lookedUp, strings.TrimPrefix(r.URL.Path, "/2/users/"))
			w.WriteHeader(x.lookupStatus)
			w.Write([]byte(x.lookupBody))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(stand.Close)
	client := xOAuthTestClient()
	client.LookupToken = "synthetic-lookup-token"
	withXOAuthTestClient(t, nil, client)
	tokenUrl, userUrl, revokeUrl, lookupUrl := xOAuthTokenUrl, networkNameXUserUrl, networkNameXRevokeUrl, networkNameXLookupUrl
	xOAuthTokenUrl, networkNameXUserUrl = stand.URL+"/2/oauth2/token", stand.URL+"/2/users/me?user.fields=created_at,parody,username"
	networkNameXRevokeUrl, networkNameXLookupUrl = stand.URL+"/2/oauth2/revoke", stand.URL+"/2/users/"
	t.Cleanup(func() {
		xOAuthTokenUrl, networkNameXUserUrl, networkNameXRevokeUrl, networkNameXLookupUrl = tokenUrl, userUrl, revokeUrl, lookupUrl
	})
	return x
}

func newTestNetworkNameSession(ctx context.Context, name string) *session.ClientSession {
	networkId, userId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, userId)
	return session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: name})
}

const testNetworkNameSecret = "synthetic-secret-of-the-app"

// Starts an attempt and sends its browser back from X. Answers the flow and what came back to the app.
func signInTestNetworkNameX(t testing.TB, clientSession *session.ClientSession, answer url.Values) (*NetworkNameXStartResult, url.Values) {
	t.Helper()
	start, err := StartNetworkNameX(&NetworkNameXStartArgs{
		Platform: "ios", SecretSha256: networkNameXSha256(testNetworkNameSecret), Consent: true, DisclosureVersion: networkNameXDisclosureVersion,
	}, clientSession, microsoftOAuthTestRequest("/network/name/x-start", nil))
	if err != nil || start.Error != nil {
		t.Fatalf("start: %+v, %v", start, err)
	}
	answer.Set("state", start.State)
	recorder := httptest.NewRecorder()
	XOAuthCallback(recorder, microsoftOAuthTestRequest("/auth/x/callback", answer))
	location, err := url.Parse(recorder.Header().Get("Location"))
	if err != nil || recorder.Code != http.StatusFound || !strings.HasSuffix(location.Scheme+"://"+location.Host+location.Path, "://oauth/x-name") {
		t.Fatalf("the browser went to %q (%d)", location, recorder.Code)
	}
	return start, location.Query()
}

func TestNetworkNameXClaim(t *testing.T) {
	x := newTestNetworkNameX(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		holder := newTestNetworkNameSession(ctx, "ravenwood")
		claimant := newTestNetworkNameSession(ctx, "claimant-network")

		// nothing starts without the person's yes
		if start, err := StartNetworkNameX(&NetworkNameXStartArgs{Platform: "ios", SecretSha256: networkNameXSha256("x")}, claimant, microsoftOAuthTestRequest("/network/name/x-start", nil)); err != nil || start.Error == nil {
			t.Fatalf("started without consent: %+v, %v", start, err)
		}

		start, back := signInTestNetworkNameX(t, claimant, url.Values{"code": {"synthetic-x-code"}})
		if back.Get("state") != start.State || back.Get("code") == "" || strings.Contains(start.Url, testNetworkNameSecret) {
			t.Fatalf("came back with %v", back)
		}
		if len(x.revoked) != 1 || x.revoked[0] != "synthetic-access-token" {
			t.Fatalf("given back at X: %q", x.revoked)
		}
		finish := func(clientSession *session.ClientSession, secret string, code string) *NetworkNameOfferResult {
			t.Helper()
			result, err := FinishNetworkNameX(&NetworkNameXFinishArgs{FlowId: start.FlowId, Secret: secret, Code: code}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		// a copied link has the code and not the app's secret; a copied secret has no code; and both are worth nothing to
		// another network, the holder's included, or to another person of the network
		otherPerson := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: claimant.ByJwt.NetworkId, UserId: server.NewId()})
		for name, stolen := range map[string]*NetworkNameOfferResult{
			"the code alone":   finish(claimant, "", back.Get("code")),
			"the secret alone": finish(claimant, testNetworkNameSecret, ""),
			"another network":  finish(holder, testNetworkNameSecret, back.Get("code")),
			"another person":   finish(otherPerson, testNetworkNameSecret, back.Get("code")),
		} {
			if stolen.Error == nil || stolen.ProofId != "" {
				t.Fatalf("%s finished the sign-in: %+v", name, stolen)
			}
		}
		offer := finish(claimant, testNetworkNameSecret, back.Get("code"))
		if offer.Error != nil || offer.Name != "ravenwood" || offer.XHandle != "RavenWood" || offer.Outcome != model.NetworkNameOfferHeld {
			t.Fatalf("the offer is %+v (%+v)", offer, offer.Error)
		}
		// once
		if again := finish(claimant, testNetworkNameSecret, back.Get("code")); again.Error == nil {
			t.Fatal("a sign-in ended twice")
		}
		claim := func(clientSession *session.ClientSession) *NetworkNameClaimResult {
			t.Helper()
			result, err := ClaimNetworkNameWithX(&NetworkNameClaimArgs{ProofId: offer.ProofId, Name: offer.Name, Outcome: offer.Outcome, Reason: offer.Reason}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		if stolen := claim(holder); stolen.Error == nil {
			t.Fatal("another network claimed with the proof")
		}
		claimed := claim(claimant)
		if claimed.Error != nil || claimed.Claim == nil || claimed.Claim.State != model.NetworkNameClaimWaiting {
			t.Fatalf("claimed %+v (%+v)", claimed, claimed.Error)
		}
		// the seven days run from the claim, which comes after the offer that named them
		moveMs := claimed.Claim.MoveMs
		if moveMs != claimed.Claim.CreateMs+7*24*time.Hour.Milliseconds() || moveMs < offer.MoveMs {
			t.Fatalf("claimed at %d, the name moves at %d, offered for %d", claimed.Claim.CreateMs, moveMs, offer.MoveMs)
		}

		// the holder's page says that the name is claimed and when it goes, and not by which account of X: the handle is on
		// the claimant's page alone
		page, err := GetNetworkName(holder)
		if err != nil || page.Claim != nil || page.Notice == nil || page.Notice.ClaimId != claimed.Claim.ClaimId || page.Notice.State != model.NetworkNameClaimWaiting ||
			page.Notice.MoveMs != moveMs || page.Notice.XHandle != "" {
			t.Fatalf("the holder's page is %+v (%+v), %v", page, page.Notice, err)
		}
		own, err := GetNetworkName(claimant)
		if err != nil || own.Notice != nil || own.Claim == nil || own.Claim.ClaimId != claimed.Claim.ClaimId || own.Claim.MoveMs != moveMs || own.Claim.XHandle != "RavenWood" {
			t.Fatalf("the claimant's page is %+v (%+v), %v", own, own.Claim, err)
		}

		// the claimant's account is renamed at X before the holder gives the name away: it stays
		x.lookupBody = `{"data":{"id":"` + testNetworkNameXId + `","username":"somebody_else"}}`
		handOver, err := HandOverNetworkName(&NetworkNameHandOverArgs{ClaimId: claimed.Claim.ClaimId, Name: "ravenwood", NewName: "quietharbor"}, holder)
		if err != nil || handOver.Error == nil || len(x.lookedUp) == 0 || x.lookedUp[0] != testNetworkNameXId {
			t.Fatalf("handed over to an account without the handle: %+v, %v, looked up %q", handOver, err, x.lookedUp)
		}
		if page, err = GetNetworkName(holder); err != nil || page.NetworkName != "ravenwood" {
			t.Fatalf("the holder's network is %+v, %v", page, err)
		}
	})
}

// A person who says no at X, and an X that doesn't answer with an account, leave no proof. A callback works once.
func TestNetworkNameXWithoutAnAnswer(t *testing.T) {
	x := newTestNetworkNameX(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		claimant := newTestNetworkNameSession(ctx, "claimant-network")
		start, back := signInTestNetworkNameX(t, claimant, url.Values{"error": {"access_denied"}})
		if back.Get("error") != "access_denied" || back.Get("code") != "" {
			t.Fatalf("came back with %v", back)
		}
		recorder := httptest.NewRecorder()
		XOAuthCallback(recorder, microsoftOAuthTestRequest("/auth/x/callback", url.Values{"state": {start.State}, "code": {"synthetic-x-code"}}))
		if recorder.Code != http.StatusGone || recorder.Header().Get("Location") != "" {
			t.Fatalf("a state worked twice: %d", recorder.Code)
		}
		x.userBody = `{"errors":[{"type":"https://api.x.com/2/problems/not-authorized"}]}`
		start, back = signInTestNetworkNameX(t, claimant, url.Values{"code": {"synthetic-x-code"}})
		if back.Get("error") != "x_failed" || back.Get("code") != "" {
			t.Fatalf("came back with %v", back)
		}
		if result, err := FinishNetworkNameX(&NetworkNameXFinishArgs{FlowId: start.FlowId, Secret: testNetworkNameSecret}, claimant); err != nil || result.Error == nil {
			t.Fatalf("finished without an account: %+v, %v", result, err)
		}
	})
}

// Only X's word that there is no such account ends a claim. An error, a limit or another account's data says nothing.
func TestNetworkNameXReading(t *testing.T) {
	if !server.NetworkNamesLinked() {
		t.Fatal("the names' tables are not linked")
	}
	x := newTestNetworkNameX(t)
	for name, one := range map[string]struct {
		status int
		body   string
		want   model.NetworkNameXReading
	}{
		"there":           {200, x.lookupBody, model.NetworkNameXReading{Read: true, Handle: "RavenWood"}},
		"gone":            {200, `{"errors":[{"title":"Not Found Error","type":"https://api.twitter.com/2/problems/resource-not-found"}]}`, model.NetworkNameXReading{Read: true, Gone: true}},
		"another account": {200, `{"data":{"id":"42","username":"RavenWood"}}`, model.NetworkNameXReading{}},
		"a limit":         {429, `{}`, model.NetworkNameXReading{}},
		"out of order":    {503, ``, model.NetworkNameXReading{}},
		"no permission":   {200, `{"errors":[{"type":"https://api.twitter.com/2/problems/not-authorized-for-resource"}]}`, model.NetworkNameXReading{}},
	} {
		x.lookupStatus, x.lookupBody = one.status, one.body
		if got := networkNameXRead(context.Background(), testNetworkNameXId); *got != one.want {
			t.Errorf("%s: read %+v, want %+v", name, *got, one.want)
		}
	}
}

var networkNameUnfilled = regexp.MustCompile(`\{[a-z_]+\}`)

// Every notice has a subject, words, and a plain text that says the same, in every state a kind has.
func TestNetworkNameNoticesRender(t *testing.T) {
	defer model.Testing_SetDnsUserRoot("root.example")()
	date := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC).UnixMilli()
	caseId := server.NewId().String()
	kinds := []string{
		model.NetworkNameNoticeClaimed, model.NetworkNameNoticeClaimedPerson, model.NetworkNameNoticeRemind, model.NetworkNameNoticeClaimEnded,
		model.NetworkNameNoticeMovedFrom, model.NetworkNameNoticeMovedAddress, model.NetworkNameNoticeCaseNotice, model.NetworkNameNoticeRename,
		model.NetworkNameNoticeRenamed, model.NetworkNameNoticeHidden, model.NetworkNameNoticeMovedTo, model.NetworkNameNoticeLapsed,
		model.NetworkNameNoticeCaseOpened, model.NetworkNameNoticeCasePerson, model.NetworkNameNoticeAsk, model.NetworkNameNoticeIncomplete,
		model.NetworkNameNoticeTake, model.NetworkNameNoticeMessage, model.NetworkNameNoticeUpheld, model.NetworkNameNoticeRefused,
		model.NetworkNameNoticeAppealed, model.NetworkNameNoticeReversed, model.NetworkNameNoticeKept, model.NetworkNameNoticeReportDecided,
		model.NetworkNameNoticeCaseAgain, model.NetworkNameNoticeActed,
	}
	for _, kind := range kinds {
		grounds := []string{""}
		if kind == model.NetworkNameNoticeCaseNotice {
			grounds = []string{model.NetworkNameGroundRegistered, model.NetworkNameGroundUnregistered, model.NetworkNameGroundLikeness}
		}
		if kind == model.NetworkNameNoticeActed {
			// what a side does with the key of its mail, in place of a ground
			grounds = []string{"answer", "appeal", "withdraw", "take"}
		}
		for _, role := range []string{model.NetworkNameCaseRoleHolder, model.NetworkNameCaseRoleClaimant} {
			for _, ground := range grounds {
				notice := &model.NetworkNameNotice{
					Kind: kind, Role: role, Keyed: role == model.NetworkNameCaseRoleClaimant, Name: "ravenwood", NextName: "quietharbor", DateMs: date,
					CaseId: caseId, Text: "Synthetic words & <b>more</b>.", Ground: ground, Mark: "Synthetic Mark", MarkOffice: "Synthetic Office",
					MarkNumber: "SYN-1", AppealMs: date, Reason: model.NetworkNameReasonXRenamed,
				}
				if kind == model.NetworkNameNoticeActed {
					notice.Ground, notice.Reason = "", ground
				}
				noticeJson, err := json.Marshal(notice)
				if err != nil {
					t.Fatal(err)
				}
				template := &NetworkNameNoticeTemplate{lang: "en", timeZone: "UTC"}
				if err := json.Unmarshal(noticeJson, template); err != nil {
					t.Fatal(err)
				}
				subject, html, text, err := RenderEmailTemplate(template)
				if err != nil {
					t.Errorf("%s for the %s: %v", kind, role, err)
					continue
				}
				if strings.TrimSpace(subject) == "" || strings.Contains(html, "<b>more</b>") {
					t.Errorf("%s for the %s: the subject is %q, and markup in the words stands: %t", kind, role, subject, strings.Contains(html, "<b>more</b>"))
				}
				for part, body := range map[string]string{"subject": subject, "html": html, "text": text} {
					if networkNameUnfilled.MatchString(body) || strings.Contains(body, "<no value>") || strings.Contains(body, "%!") {
						t.Errorf("%s for the %s: the %s has an unfilled place", kind, role, part)
					}
				}
				paragraphs := template.Paragraphs()
				if len(paragraphs) == 0 {
					t.Errorf("%s for the %s says nothing", kind, role)
				}
				for _, paragraph := range paragraphs {
					if paragraph == "" || strings.Contains(paragraph, ".what") || !strings.Contains(strings.Join(strings.Fields(text), " "), strings.Join(strings.Fields(paragraph), " ")) {
						t.Errorf("%s for the %s: the plain text lacks %q", kind, role, paragraph)
					}
				}
				if link := template.CaseUrl(); (link != "") != strings.Contains(text, networkNameCaseUrl) || strings.Contains(link, "?") {
					t.Errorf("%s for the %s: the case's link is %q", kind, role, link)
				} else if strings.Contains(link, "take=") != (kind == model.NetworkNameNoticeTake && notice.Keyed) {
					t.Errorf("%s for the %s: only the mail about a name that waits has its key: %q", kind, role, link)
				}
			}
		}
	}
}
