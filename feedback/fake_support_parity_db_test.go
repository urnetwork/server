//go:build sidecar_pending

package feedback

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// The one script both answer: sidecartest's FakeSupport, which hosted cases stand on, and the service itself, on one
// clock and one Authenticator.
type testSupportParity struct {
	t     testing.TB
	world *testFeedbackWorld
	fake  *sidecartest.FakeSupport
	// the people at each
	worldDesk *sidecartest.SupportDesk
	fakeDesk  *sidecartest.SupportDesk

	stateLock sync.Mutex
	fakeHints []string
}

func newTestSupportParity(t testing.TB) *testSupportParity {
	t.Helper()
	parity := &testSupportParity{t: t, world: newTestFeedbackWorld(t, nil, true)}
	fake, err := sidecartest.NewFakeSupport(&sidecartest.FakeSupportArgs{
		Clock:         parity.world.clock,
		Authenticator: parity.world.auth,
		Hint: func(hint *sidecartest.FakeSupportHint) {
			parity.stateLock.Lock()
			defer parity.stateLock.Unlock()
			parity.fakeHints = append(parity.fakeHints, fmt.Sprintf("%s/%d", hint.Entry, hint.Seq))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	parity.fake = fake
	parity.fakeDesk = fake.Desk("Rae Fixture")
	parity.worldDesk = sidecartest.NewSupportDesk(&sidecartest.SupportDeskArgs{
		HttpClient: parity.world.server.Client(),
		Origin:     parity.world.server.URL,
		Credential: strings.TrimPrefix(parity.world.triageCredential, TriageAuthorizationPrefix),
		Author:     "Rae Fixture",
	})
	return parity
}

// Sends one request to both and holds the fake's status, headers and body to the service's, answering the service's.
func (self *testSupportParity) call(what string, sender *testFeedbackSender, method string, path string, headers map[string]string, body []byte) *testFeedbackResponse {
	self.t.Helper()
	want := self.world.call(sender, method, path, headers, body)
	request, err := http.NewRequestWithContext(self.t.Context(), method, "https://"+self.fake.Host()+path, bytes.NewReader(body))
	if err != nil {
		self.t.Fatal(err)
	}
	if sender != nil {
		request.Header.Set("Authorization", "Bearer "+sender.Token)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := self.fake.HttpClient().Do(request)
	if err != nil {
		self.t.Fatal(err)
	}
	defer response.Body.Close()
	got, err := io.ReadAll(response.Body)
	if err != nil {
		self.t.Fatal(err)
	}
	if response.StatusCode != want.Status || !testSupportSameBody(got, want.Body) {
		self.t.Errorf("%s: the fake answered %d %s, the service %d %s", what, response.StatusCode, got, want.Status, want.Body)
	}
	for _, name := range []string{"Content-Type", "Cache-Control", "X-Content-Type-Options", "ETag"} {
		if gotValue, wantValue := response.Header.Get(name), want.Header.Get(name); gotValue != wantValue {
			self.t.Errorf("%s: the fake's %s is %q, the service's %q", what, name, gotValue, wantValue)
		}
	}
	return want
}

// The same JSON, or for a stream the same bytes.
func testSupportSameBody(got []byte, want []byte) bool {
	var gotValue, wantValue any
	if json.Unmarshal(got, &gotValue) == nil && json.Unmarshal(want, &wantValue) == nil {
		return reflect.DeepEqual(gotValue, wantValue)
	}
	return bytes.Equal(bytes.TrimSpace(got), bytes.TrimSpace(want))
}

func (self *testSupportParity) post(what string, sender *testFeedbackSender, entry string, body *sidecar.SupportBody, change func(headers map[string]string)) *testFeedbackResponse {
	self.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		self.t.Fatal(err)
	}
	path := "/v1/entries"
	if entry != "" {
		path += "/" + entry + "/followups"
	}
	headers := map[string]string{
		"Idempotency-Key": body.ClientRef, "Content-Type": "application/json",
		feedbackHeaderTier: string(body.Tier), feedbackHeaderApproved: sidecar.SupportApprovedNone,
	}
	if change != nil {
		change(headers)
	}
	return self.call(what, sender, http.MethodPost, path, headers, data)
}

// One act of a person at each, held to one answer or one refusal.
func (self *testSupportParity) work(what string, act func(desk *sidecartest.SupportDesk) (any, error)) {
	self.t.Helper()
	want, wantErr := act(self.worldDesk)
	got, gotErr := act(self.fakeDesk)
	wantRefusal, gotRefusal := &sidecartest.SupportDeskError{}, &sidecartest.SupportDeskError{}
	if errors.As(wantErr, &wantRefusal) != errors.As(gotErr, &gotRefusal) || *wantRefusal != *gotRefusal || (wantErr == nil) != (gotErr == nil) {
		self.t.Errorf("%s: the fake refuses with %v, the service with %v", what, gotErr, wantErr)
		return
	}
	if wantErr == nil && !reflect.DeepEqual(got, want) {
		gotText, _ := json.Marshal(got)
		wantText, _ := json.Marshal(want)
		self.t.Errorf("%s: the fake answers %s, the service %s", what, gotText, wantText)
	}
}

// Hosted cases read a customer's whole conversation from FakeSupport, so every answer a device or a person at support
// gets from it is the service's own: each route, each refusal, the events and the wakes.
func TestFakeSupportAnswersAsTheService(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		parity := newTestSupportParity(t)
		world := parity.world
		networkId, memberId := server.NewId(), server.NewId()
		server.Tx(t.Context(), func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(t.Context(), `
				INSERT INTO network (network_id, network_name, admin_user_id) VALUES ($1, $2, $3)
			`, networkId, "support-"+networkId.String(), server.NewId()))
		})
		phone, laptop := world.device(networkId, memberId), world.device(networkId, memberId)
		tagged := world.tagged(networkId, memberId)
		colleagueId := server.NewId()
		colleague := world.device(networkId, colleagueId)
		stranger := world.device(server.NewId(), server.NewId())
		reader := world.senderOf(FeedbackAudience, networkId, &memberId, false, sidecar.AclFeedbackScopeReadOwn)
		elsewhere := world.senderOf("urnetwork:other", networkId, &memberId, false, sidecar.AclFeedbackScopeSend)

		// the tokens
		person := testFeedbackBody(testFeedbackClientRef(), "", "The panel stops at the last step.", "")
		for what, sender := range map[string]*testFeedbackSender{"no token": nil, "another audience": elsewhere, "a scope short": reader, "an unknown token": {Token: "guess"}} {
			parity.post(what, sender, "", person, nil)
		}

		// a person's message, its replay, another body under its key, and an agent's follow-up
		created := parity.post("a message", phone, "", person, nil)
		if created.Status != http.StatusCreated {
			t.Fatalf("the service answered a message %d: %s", created.Status, created.Body)
		}
		entry := created.entry(t).Id
		parity.post("a replay", phone, "", person, nil)
		changed := *person
		changed.Text = "Something else."
		parity.post("another body under one key", phone, "", &changed, nil)
		bundle, file := []byte("synthetic bundle"), []byte("a synthetic file")
		agent := testFeedbackBody(testFeedbackClientRef(), entry, "The build failed.", "builder")
		testFeedbackDeclareBundle(agent, bundle)
		parity.post("an agent's follow-up", laptop, entry, agent, nil)
		withFile := testFeedbackBody(testFeedbackClientRef(), entry, "With a file.", "builder")
		testFeedbackDeclareFile(withFile, "notes.txt", file)
		parity.post("an agent's file nobody approved", laptop, entry, withFile, nil)
		withFile.Tier = sidecar.SupportTierReleased
		withFile.Sender.Approved = sidecar.SupportApprovedPerson
		if response := parity.post("an agent's file a person approved", laptop, entry, withFile, func(headers map[string]string) {
			headers[feedbackHeaderApproved] = sidecar.SupportApprovedPerson
		}); response.Status != http.StatusCreated {
			t.Fatalf("the service answered an approved file %d: %s", response.Status, response.Body)
		}
		parity.post("a stranger's follow-up", stranger, entry, testFeedbackBody(testFeedbackClientRef(), entry, "Mine too.", ""), nil)
		parity.post("a tagged sidecar's message", tagged, "", testFeedbackBody(testFeedbackClientRef(), "", "From a tag.", "builder"), nil)

		// each check of a message
		for _, refused := range []struct {
			what    string
			body    func(body *sidecar.SupportBody)
			headers func(headers map[string]string)
		}{
			{what: "no disclosure", body: func(body *sidecar.SupportBody) { body.Disclosure = 0 }},
			{what: "no text", body: func(body *sidecar.SupportBody) { body.Text = "" }},
			{what: "text too long", body: func(body *sidecar.SupportBody) { body.Text = strings.Repeat("a", world.settings.TextMaxByteCount+1) }},
			{what: "another version", body: func(body *sidecar.SupportBody) { body.V = 2 }},
			{what: "another product", body: func(body *sidecar.SupportBody) { body.Product = "other" }},
			{what: "another kind", body: func(body *sidecar.SupportBody) { body.Kind = "rant" }},
			{what: "a review with no rating", body: func(body *sidecar.SupportBody) { body.Kind = sidecar.SupportKindReview }},
			{what: "a review past five", body: func(body *sidecar.SupportBody) { body.Kind, body.Rating = sidecar.SupportKindReview, 6 }},
			{what: "a bug with a rating", body: func(body *sidecar.SupportBody) { body.Rating = 5 }},
			{what: "a bug that worked", body: func(body *sidecar.SupportBody) { body.Worked = sidecar.SupportWorkedYes }},
			{what: "a fix check of no item", body: func(body *sidecar.SupportBody) {
				body.Kind, body.Worked = sidecar.SupportKindFixCheck, sidecar.SupportWorkedYes
			}},
			{what: "no sender", body: func(body *sidecar.SupportBody) { body.Sender = nil }},
			{what: "a person and an agent", body: func(body *sidecar.SupportBody) { body.Sender.Agent = "builder" }},
			{what: "an agent as a person", body: func(body *sidecar.SupportBody) { body.Sender = &sidecar.SupportBodySender{Agent: "builder"} }},
			{what: "an entry in a new message", body: func(body *sidecar.SupportBody) { body.Entry = entry }},
			{what: "an attachment without its hash", body: func(body *sidecar.SupportBody) { body.Bundle = &sidecar.SupportBodyAttachment{Bytes: 3} }},
			{what: "a bundle too large", body: func(body *sidecar.SupportBody) {
				body.Bundle = &sidecar.SupportBodyAttachment{Sha256: strings.Repeat("a", 64), Bytes: world.settings.BundleMaxByteCount + 1}
			}},
			{what: "a tier nobody knows", headers: func(headers map[string]string) { headers[feedbackHeaderTier] = "loud" }},
			{what: "a tier unlike the body's", headers: func(headers map[string]string) { headers[feedbackHeaderTier] = "released" }},
			{what: "an approval nobody knows", headers: func(headers map[string]string) { headers[feedbackHeaderApproved] = "maybe" }},
			{what: "no key", headers: func(headers map[string]string) { delete(headers, "Idempotency-Key") }},
			{what: "a key unlike the body's", headers: func(headers map[string]string) { headers["Idempotency-Key"] = strings.Repeat("ab", 16) }},
		} {
			body := testFeedbackBody(testFeedbackClientRef(), "", "Text.", "")
			if refused.body != nil {
				refused.body(body)
			}
			if response := parity.post(refused.what, colleague, "", body, refused.headers); response.Status < 400 {
				t.Errorf("%s: the service took it with %d", refused.what, response.Status)
			}
		}
		key := testFeedbackClientRef()
		headers := map[string]string{"Idempotency-Key": key, "Content-Type": "application/json", feedbackHeaderTier: "human", feedbackHeaderApproved: "none"}
		for what, text := range map[string]string{"no JSON": "text", "two objects": "{}{}", "a field nobody knows": `{"v":1,"secret_notes":"x"}`, "nothing": ""} {
			parity.call(what, colleague, http.MethodPost, "/v1/entries", headers, []byte(text))
		}

		// attachments: other bytes, one nobody declared, the declared, twice
		attach := func(what string, key string, contentType string, data []byte) {
			parity.call(what, laptop, http.MethodPost, "/v1/entries/"+entry+"/attachments", map[string]string{"Idempotency-Key": key, "Content-Type": contentType}, data)
		}
		attach("other bytes", agent.ClientRef+"-0", feedbackBundleContentType, []byte("other bytes"))
		attach("the bundle", agent.ClientRef+"-0", feedbackBundleContentType, bundle)
		attach("the bundle again", agent.ClientRef+"-0", feedbackBundleContentType, bundle)
		attach("an attachment nobody declared", agent.ClientRef+"-1", feedbackFileContentTypes[0], file)
		attach("a file as a bundle", withFile.ClientRef+"-1", feedbackBundleContentType, file)
		attach("a file", withFile.ClientRef+"-1", feedbackFileContentTypes[0], file)
		attach("a bundle nobody declared", withFile.ClientRef+"-0", feedbackBundleContentType, bundle)
		attach("a key of no form", "key", feedbackFileContentTypes[0], file)

		// a machine's reports: one item for one code, wherever in the network it happened
		report := func(what string, sender *testFeedbackSender, change func(report *sidecar.SupportReportBody)) {
			t.Helper()
			body := testFeedbackReport(testFeedbackClientRef(), "daemon", "started")
			if change != nil {
				change(body)
			}
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			parity.call(what, sender, http.MethodPost, "/v1/entries", map[string]string{
				"Idempotency-Key": body.ClientRef, "Content-Type": "application/json", feedbackHeaderTier: "auto", feedbackHeaderApproved: "none",
			}, data)
		}
		report("a report", laptop, nil)
		report("a second report", phone, nil)
		report("a tagged sidecar's report", tagged, nil)
		for what, change := range map[string]func(report *sidecar.SupportReportBody){
			"a code nobody declared": func(report *sidecar.SupportReportBody) { report.Report.Code = "made_up" },
			"another severity":       func(report *sidecar.SupportReportBody) { report.Report.Severity = "terrible" },
			"a count of its own":     func(report *sidecar.SupportReportBody) { report.Report.Occurrences = "37" },
			"a time of day":          func(report *sidecar.SupportReportBody) { report.Report.FirstSeenDay = "2026-12-01T10:00" },
			"no client":              func(report *sidecar.SupportReportBody) { report.Client = nil },
		} {
			report(what, laptop, change)
		}

		// the people
		parity.work("the waiting items", func(desk *sidecartest.SupportDesk) (any, error) { return desk.List(t.Context(), "received") })
		parity.work("a reply", func(desk *sidecartest.SupportDesk) (any, error) {
			return desk.Reply(t.Context(), entry, "We are looking.")
		})
		parity.work("a status", func(desk *sidecartest.SupportDesk) (any, error) {
			return desk.SetStatus(t.Context(), entry, "in_progress", "On it.")
		})
		writeId := testFeedbackClientRef()
		for what, expectedSeq := range map[string]int{"an old list": 1, "no list": 0} {
			parity.work("a write over "+what, func(desk *sidecartest.SupportDesk) (any, error) {
				return desk.Write(t.Context(), entry, "notes", writeId, &sidecartest.SupportDeskWrite{ExpectedSeq: expectedSeq, Note: "Late."})
			})
		}
		for _, to := range []string{"received", "wont_fix", "fixed", "closed", "gone"} {
			parity.work("to "+to+" with nothing said", func(desk *sidecartest.SupportDesk) (any, error) {
				return desk.SetStatus(t.Context(), entry, to, "")
			})
		}
		parity.work("fixed in the next release", func(desk *sidecartest.SupportDesk) (any, error) {
			return desk.MarkFixed(t.Context(), entry, "next", "Fixed.")
		})
		parity.work("fixed in a release", func(desk *sidecartest.SupportDesk) (any, error) {
			return desk.MarkFixed(t.Context(), entry, "1.4.0", "")
		})
		parity.post("a follow-up after the fix", phone, entry, testFeedbackBody(testFeedbackClientRef(), entry, "It still stops.", ""), nil)
		// the agent's answer to the one fix check, and its private rating, which are items the people read as any other
		for what, change := range map[string]func(body *sidecar.SupportBody){
			"a fix check with no answer": func(body *sidecar.SupportBody) { body.Worked = "" },
			"a fix check with a rating":  func(body *sidecar.SupportBody) { body.Rating = 1 },
			"a fix check":                func(body *sidecar.SupportBody) {},
		} {
			check := testFeedbackBody(testFeedbackClientRef(), entry, "The next build passed.", "builder")
			check.Kind, check.Worked = sidecar.SupportKindFixCheck, sidecar.SupportWorkedYes
			change(check)
			if response := parity.post(what, laptop, entry, check, nil); (response.Status == http.StatusCreated) != (what == "a fix check") {
				t.Errorf("%s: the service answered %d %s", what, response.Status, response.Body)
			}
		}
		review := testFeedbackBody(testFeedbackClientRef(), "", "Quick to set up.", "builder")
		review.Kind, review.Rating = sidecar.SupportKindReview, 4
		rated := parity.post("a review", laptop, "", review, nil)
		if rated.Status != http.StatusCreated {
			t.Fatalf("the service answered a review %d: %s", rated.Status, rated.Body)
		}
		parity.work("the review", func(desk *sidecartest.SupportDesk) (any, error) {
			shown, err := desk.Show(t.Context(), rated.entry(t).Id)
			if err == nil && !bytes.Contains(shown.Body, []byte(`"rating":4`)) {
				t.Errorf("a person at support reads the review as %s", shown.Body)
			}
			return shown, err
		})
		parity.work("closed", func(desk *sidecartest.SupportDesk) (any, error) {
			return desk.CloseEntry(t.Context(), entry, "answered", "")
		})
		parity.work("the whole item", func(desk *sidecartest.SupportDesk) (any, error) {
			shown, err := desk.Show(t.Context(), entry)
			return shown, err
		})
		parity.work("an item nobody has", func(desk *sidecartest.SupportDesk) (any, error) { return desk.Show(t.Context(), "999999") })
		for _, status := range []string{"", "received", "closed", "made_up"} {
			parity.work("the items in "+status, func(desk *sidecartest.SupportDesk) (any, error) { return desk.List(t.Context(), status) })
		}

		// what each device reads
		for name, sender := range map[string]*testFeedbackSender{"phone": phone, "laptop": laptop, "tagged": tagged, "colleague": colleague, "stranger": stranger, "reader": reader} {
			for _, path := range []string{
				"/v1/events?scope=member&include=note,body", "/v1/events?scope=mine&include=note,body", "/v1/events?scope=mine", "/v1/events?scope=member&cursor=3",
				"/v1/events", "/v1/events?scope=network", "/v1/events?scope=mine&cursor=x", "/v1/events?scope=mine&include=author", "/v1/entries/" + entry + "/status",
				"/v1/entries/x/status", "/v1/entries?client_ref=" + person.ClientRef, "/v1/entries?client_ref=x", "/v1/entries",
			} {
				parity.call(name+" reads "+path, sender, http.MethodGet, path, map[string]string{"Accept": "text/event-stream"}, nil)
			}
		}

		// a paused agent, then a paused network; then the person deletes it all
		parity.work("an agent paused", func(desk *sidecartest.SupportDesk) (any, error) {
			return nil, desk.Pause(t.Context(), networkId.String(), "builder")
		})
		parity.post("a paused agent's message", laptop, "", testFeedbackBody(testFeedbackClientRef(), "", "Again.", "builder"), nil)
		parity.post("a person beside a paused agent", laptop, "", testFeedbackBody(testFeedbackClientRef(), "", "Again.", ""), nil)
		parity.work("the network paused", func(desk *sidecartest.SupportDesk) (any, error) {
			return nil, desk.Pause(t.Context(), networkId.String(), "")
		})
		parity.post("a paused network's message", laptop, "", testFeedbackBody(testFeedbackClientRef(), "", "Again.", ""), nil)
		parity.work("a pause of a network nobody has", func(desk *sidecartest.SupportDesk) (any, error) {
			return nil, desk.Pause(t.Context(), server.NewId().String(), "")
		})
		parity.work("a pause of nothing", func(desk *sidecartest.SupportDesk) (any, error) { return nil, desk.Pause(t.Context(), "x", "") })
		parity.call("a stranger deletes", stranger, http.MethodDelete, "/v1/entries/"+entry, nil, nil)
		for _, what := range []string{"the person deletes", "the person deletes again"} {
			parity.call(what, phone, http.MethodDelete, "/v1/entries/"+entry, nil, nil)
		}
		parity.call("after the deletion", phone, http.MethodGet, "/v1/events?scope=member&include=note,body", nil, nil)
		parity.work("a reply to a deleted item", func(desk *sidecartest.SupportDesk) (any, error) { return desk.Reply(t.Context(), entry, "Late.") })

		// each event woke the member's devices once, by its place alone
		wants := map[string]int{}
		for _, hint := range world.hints() {
			decoded := testFeedbackHintOf(t, hint.Hint)
			wants[fmt.Sprintf("%s/%d", decoded.Entry, decoded.Seq)] += 1
		}
		gots := map[string]int{}
		for _, hint := range parity.fakeHints {
			gots[hint] += 1
		}
		if len(wants) == 0 || !reflect.DeepEqual(gots, wants) {
			t.Errorf("the fake woke for %v, the service for %v", gots, wants)
		}
		if err := parity.fake.Party().Check(); err != nil {
			t.Error(err)
		}
	})
}
