//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-4: a reader of the Team launch answers its question on ur.io's own page in Chromium, and only then decides
// about a call. The launch mail is the product's own, its links open the site's build, the page talks to the API's own
// routes, and the one message a yes brings is sent by a real task worker to an in-memory Brevo.
package sidecare2e

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/task"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	noticeSupportMailbox = "support@ur.io"
	noticeAnswerPath     = "/onboarding/answer"
	noticeCallPath       = "/onboarding/answer/call"
	noticeLinkPath       = "/f/"
	// The browser's whole life, inside the runner's five minutes for a P0 case.
	noticeSiteTimeout = 4 * time.Minute
	// How the shared close names the messages a yes sends, and what a reader sees.
	noticeCallMessage  = "message for a call"
	noticeBrowser      = "browser"
	noticeAnswerScreen = "the answer page"
)

// What the answer page says in each language the launch mail goes out in, with the words of the invitation that name
// the person who is copied and the AI agent that helps. Written from the site's reviewed catalog.
//
//go:embed testdata/notice/team_answer.json
var noticeAnswerCatalog []byte

// What the page behind a notice's link says in one language, as its catalog has it.
type noticeAnswerCopy struct {
	Bill, Purpose, Save, Saved, Ask, Asked, Support string
	Person, Agent                                   string
	// English only
	Labs, Human, Retry, Again, Expired string
}

// One request of a reader's browser.
type noticeRequest struct {
	host, method, path, query, referrer string
}

// ur.io and the API behind one listener, as a reader's browser reaches them. Safe for concurrent use.
type noticeSite struct {
	*tierSite

	stateLock sync.Mutex
	// The address the browser comes from now: each reader has their own.
	address string
	// The path whose next answer is lost between the API and the reader.
	losing   string
	requests []noticeRequest
}

// Serves the site's build beside api's own routes.
func openNoticeSite(t testing.TB, ctx context.Context) *noticeSite {
	t.Helper()
	bundle := requireTierSite(t)
	self := &noticeSite{tierSite: &tierSite{t: t, files: readTierSite(t, bundle), api: router.NewRouter(ctx, api.Routes())}}
	listener := httptest.NewTLSServer(self)
	t.Cleanup(listener.Close)
	self.browser = startSiteBrowser(t, listener, noticeSiteTimeout, tierSiteHost+":443", tierSiteApiHost+":443")
	return self
}

// See http.Handler.
func (self *noticeSite) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	lost := false
	self.stateLock.Lock()
	request.RemoteAddr = self.address
	self.requests = append(self.requests, noticeRequest{host: request.Host, method: request.Method, path: request.URL.Path, query: request.URL.RawQuery, referrer: request.Referer()})
	if request.Method == http.MethodPost && request.URL.Path == self.losing {
		lost, self.losing = true, ""
	}
	self.stateLock.Unlock()
	if lost {
		// The API does its part, and the load balancer has no answer to pass on.
		self.tierSite.ServeHTTP(httptest.NewRecorder(), request)
		response.Header().Set("Access-Control-Allow-Origin", "https://"+tierSiteHost)
		response.WriteHeader(http.StatusBadGateway)
		return
	}
	if request.Host == tierSiteHost && strings.HasPrefix(request.URL.Path, noticeLinkPath) {
		// A token has a dot, and names no file: the host's rewrite rule sends every link to the site's one page.
		request.URL.Path = noticeLinkPath
	}
	self.tierSite.ServeHTTP(response, request)
}

// Has the answer to a request for path go lost.
func (self *noticeSite) lose(path string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.losing = path
}

// Names the address the next requests come from.
func (self *noticeSite) from(address string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.address = address
}

// Every request the browser made.
func (self *noticeSite) made() []noticeRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.requests)
}

// What a reader sees on the answer page once it has settled.
type noticeAnswerView struct {
	Language, Direction, Heading, Status string
	Lines, Buttons, Links                []string
}

// Waits until the page has nothing under way, and reads it. A page that never settles fails with its words.
const noticeReadPage = `(async () => {
	const deadline = performance.now() + 20000;
	for (;;) {
		await new Promise((resolve) => setTimeout(resolve, 20));
		const panel = document.querySelector("main section");
		if (panel && panel.getAttribute("aria-busy") === "false" && !panel.querySelector("progress")) {
			const words = (selector) => [...panel.querySelectorAll(selector)].map((element) => element.textContent);
			return { language: document.documentElement.lang, direction: document.documentElement.dir, heading: words("h1").join(), status: words("[role=status]").join(),
				lines: words("p"), buttons: words("button"), links: [...panel.querySelectorAll("a")].map((link) => link.getAttribute("href")) };
		}
		if (deadline < performance.now()) throw new Error("the page never settled: " + document.body.innerText);
	}
})()`

// The page behind a notice's link, open in a browser.
type noticeAnswerPage struct {
	*tierPage
}

// Opens a link of the mail in a new tab.
func (self *noticeSite) visit(link string) *noticeAnswerPage {
	t := self.t
	t.Helper()
	var target struct{ TargetId string }
	self.browser.call(t, "", "Target.createTarget", map[string]string{"url": "about:blank"}, &target)
	var attached struct{ SessionId string }
	self.browser.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetId, "flatten": true}, &attached)
	page := &noticeAnswerPage{tierPage: &tierPage{site: self.tierSite, targetId: target.TargetId, sessionId: attached.SessionId}}
	page.call("Page.enable", nil, nil)
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": `window.tierPageErrors = [];
		addEventListener("error", (event) => tierPageErrors.push(String(event.message)));
		addEventListener("unhandledrejection", (event) => tierPageErrors.push(String(event.reason)));`}, nil)
	var nav struct{ ErrorText string }
	page.call("Page.navigate", map[string]string{"url": link}, &nav)
	if nav.ErrorText != "" {
		t.Fatalf("the link of the mail: %s", nav.ErrorText)
	}
	return page
}

// What the page shows now, kept for the case's close.
func (self *noticeAnswerPage) read() *noticeAnswerView {
	self.site.t.Helper()
	view := &noticeAnswerView{}
	self.evaluate(noticeReadPage, view)
	if closing := caseCloseRunning.Load(); closing != nil {
		shown := slices.Concat([]string{view.Heading, view.Status}, view.Lines, view.Buttons)
		closing.Screens().Showed(noticeBrowser, noticeAnswerScreen, strings.Join(shown, "\n"))
	}
	return view
}

// Presses the page's one button, twice before the page can answer the first, and reads what it says then.
func (self *noticeAnswerPage) press() *noticeAnswerView {
	self.site.t.Helper()
	self.evaluate(`(() => { const button = document.querySelector("main section button"); button.click(); button.click(); })()`, nil)
	return self.read()
}

// Presses the page's button and holds what it says to status, the button after it and whether it invites to a call.
func (self *noticeAnswerPage) pressFor(what string, copy *noticeAnswerCopy, status string, button string, invitation string) {
	t := self.site.t
	t.Helper()
	view := self.press()
	buttons := []string{}
	if button != "" {
		buttons = append(buttons, button)
	}
	if view.Status != status || !slices.Equal(view.Buttons, buttons) {
		t.Fatalf("%s: the page says %q with the buttons %q, want %q with %q", what, view.Status, view.Buttons, status, buttons)
	}
	for _, words := range []string{copy.Support, copy.Human} {
		if words != "" && slices.Contains(view.Lines, words) != (words == invitation) {
			t.Fatalf("%s: the page's lines are %q, and its invitation should be %q", what, view.Lines, invitation)
		}
	}
}

// What the server keeps of a reader's presses.
type noticeKept struct {
	answer       string
	answers      []*model.OnboardingEvent
	calls        []*model.OnboardingEvent
	pendingCalls []*controller.OutboundCallEmailArgs
}

// What the platform kept of a reader's answers.
func (self *noticeCampaign) kept(reader *noticeReader) *noticeKept {
	self.t.Helper()
	kept := &noticeKept{}
	if row := model.GetNetworkReengagement(self.ctx, reader.networkId); row != nil {
		kept.answer = row.Reason
	}
	for _, event := range model.ListOnboardingEvents(self.ctx, reader.networkId, 0) {
		switch event.Name {
		case model.EventReengageOutboundAnswerSaved:
			kept.answers = append(kept.answers, event)
		case model.EventReengageOutboundCallAsked:
			kept.calls = append(kept.calls, event)
		}
	}
	server.Db(self.ctx, func(conn server.PgConn) {
		result, err := conn.Query(self.ctx, `SELECT args_json, to_jsonb(pending_task)::text, client_address_hash IS NOT NULL OR client_by_jwt_json IS NOT NULL FROM pending_task WHERE function_name = $1`,
			task.NewTaskTarget(controller.OutboundCallEmail).TargetFunctionName())
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var argsJson, row string
				var ofRequest bool
				server.Raise(result.Scan(&argsJson, &row, &ofRequest))
				args := &controller.OutboundCallEmailArgs{}
				server.Raise(json.Unmarshal([]byte(argsJson), args))
				if args.NetworkId != reader.networkId {
					continue
				}
				if ofRequest || strings.Contains(row, reader.email) {
					self.t.Errorf("the waiting message keeps the reader's request or address: %s", row)
				}
				kept.pendingCalls = append(kept.pendingCalls, args)
			}
		})
	})
	return kept
}

// Holds what is kept to the answer, one event of it, and callCount yeses with pendingCount messages waiting.
func (self *noticeCampaign) requireKept(what string, reader *noticeReader, answer string, callCount int, pendingCount int) *noticeKept {
	self.t.Helper()
	kept := self.kept(reader)
	answerCount := 0
	if answer != "" {
		answerCount = 1
	}
	if kept.answer != answer || len(kept.answers) != answerCount || len(kept.calls) != callCount || len(kept.pendingCalls) != pendingCount {
		self.t.Fatalf("%s: the server keeps the answer %q in %d events, %d yeses and %d waiting messages, want %q, %d, %d and %d",
			what, kept.answer, len(kept.answers), len(kept.calls), len(kept.pendingCalls), answer, answerCount, callCount, pendingCount)
	}
	return kept
}

// The message a yes brings, whole.
func noticeCallMail(reader *noticeReader, mailbox string, answer string) map[string]any {
	return map[string]any{
		"sender":      map[string]any{"email": noticeSupportMailbox, "name": "Brien at URnetwork"},
		"to":          []any{map[string]any{"email": mailbox}},
		"replyTo":     map[string]any{"email": reader.email},
		"subject":     "A reader asked for a call about Team",
		"textContent": "A reader of the Team launch email asked for a call about Team.\n\nThe answer they tapped: " + answer + "\n",
		"htmlContent": "<p>A reader of the Team launch email asked for a call about Team.</p><p>The answer they tapped: " + answer + "</p>",
		"tags":        []any{"outbound_call"},
	}
}

// Runs the call messages that are due, as taskworker does, and answers how many went and how many were put back.
func (self *noticeCampaign) runCallMails() (sentCount int, putBackCount int) {
	self.t.Helper()
	settings := task.DefaultTaskWorkerSettings()
	settings.ClaimRegisteredTargetsOnly = true
	worker := task.NewTaskWorker(self.ctx, settings)
	defer worker.Close()
	target := task.NewTaskTargetWithPost(controller.OutboundCallEmail, controller.OutboundCallEmailPost)
	worker.AddTargets(target)
	// a message put back waits for its backoff, which the case does not
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE pending_task SET run_at = $1, claim_time = $1, release_time = $1 WHERE function_name = $2`,
			server.NowUtc().Add(-time.Minute), target.TargetFunctionName()))
	})
	for {
		finishedIds, putBackIds, postIds, err := worker.EvalTasks(8)
		if err != nil || len(postIds) != 0 {
			self.t.Fatalf("the task worker: %v, %d ends put back", err, len(postIds))
		}
		if len(finishedIds)+len(putBackIds) == 0 {
			return sentCount, putBackCount
		}
		sentCount += len(finishedIds)
		putBackCount += len(putBackIds)
	}
}

// See the file's comment.
func TestE2eUserNotice4(t *testing.T) {
	// The fault: the answer to the first press is lost, the answer to the yes is lost, or Brevo refuses the message.
	run := qualifyUserReview(t, "NOTICE-4", 3)
	requireTierSite(t)
	closing := newCaseClose(t, "NOTICE-4", nil)
	closing.leaveOut("the readers have no plan and no device: a mail and a page cost them nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the readers act in a browser with no device, so no signed log records them", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.NoCanaryReason = "the readers write nothing: each presses an answer and a yes, which the campaign keeps"
	// No object and no device's log is there to scan. The services' own log is.
	closing.settings.Privacy.Classes = slices.DeleteFunc(slices.Clone(closing.settings.Privacy.Classes), func(class sidecartest.PrivacyClass) bool {
		return class == sidecartest.PrivacyClassObject || class == sidecartest.PrivacyClassLog
	})
	closing.settings.Close.NoObjectsReason = "the readers have no device to store by"
	catalog := map[string]*noticeAnswerCopy{}
	if err := json.Unmarshal(noticeAnswerCatalog, &catalog); err != nil {
		t.Fatal(err)
	}
	// Readers whose own regional words are the ones their language has.
	sameWords := map[string]string{"es-419": "es", "es-MX": "es", "pt-BR": "pt"}
	locales := []string{}
	for locale, copy := range catalog {
		locales = append(locales, locale)
		if copy.Person == "" || copy.Agent == "" || !strings.Contains(copy.Support, copy.Person) || !strings.Contains(copy.Support, copy.Agent) || !strings.Contains(copy.Support, noticeSupportMailbox) {
			t.Errorf("%s: the invitation names no person, no agent or no address: %q", locale, copy.Support)
		}
		for other, words := range catalog {
			if other != locale && words.Support == copy.Support && sameWords[other] != locale && sameWords[locale] != other && sameWords[other] != sameWords[locale] {
				t.Errorf("%s and %s have the same invitation: %q", locale, other, copy.Support)
			}
		}
	}
	slices.Sort(locales)
	if len(locales) != 30 {
		t.Fatalf("the catalog has %d languages", len(locales))
	}
	english := catalog["en"]

	e2eTestEnv().Run(t, func(t testing.TB) {
		// Nobody here has a network of the world's. It lends the case its stores, its services' log and its close.
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs}
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), noticeSiteTimeout)
		defer cancel()
		campaign := openNoticeCampaign(t, ctx, []string{reengagement.TemplateTeamLaunch, reengagement.TemplateTeamFollow, reengagement.TemplateTeamReply}, locales, nil)
		site := openNoticeSite(t, ctx)
		now := server.NowUtc()

		// The launch mail, whose question links the reader taps.
		launch := func(reader *noticeReader, locale string, answer string) string {
			t.Helper()
			if result := campaign.step(reader); result.Action != reengagement.ActionSend || result.Template != reengagement.TemplateTeamLaunch {
				t.Fatalf("%s: the launch %+v", reader.email, result)
			}
			mails := campaign.brevo.mailsTo(reader.email)
			if len(mails) != 1 {
				t.Fatalf("%s has %d mails of the launch", reader.email, len(mails))
			}
			id, _ := mails[0]["templateId"].(float64)
			if want := model.Reengagement().Outbound.Brevo.Templates[reengagement.TemplateTeamLaunch][reengagement.VariantDefault][locale]; int(id) != want {
				t.Fatalf("a reader in %s got the template %v, want %d", locale, id, want)
			}
			params, _ := mails[0]["params"].(map[string]any)
			link, _ := params["job_url_"+answer].(string)
			if parsed, err := url.Parse(link); err != nil || parsed.Scheme != "https" || parsed.Host != tierSiteHost || !strings.HasPrefix(parsed.Path, noticeLinkPath) || parsed.RawQuery != "job="+answer {
				t.Fatalf("the link of the answer %s is %q", answer, link)
			}
			return link
		}

		// One reader's launch went out before the links' 45 days, and hers has ended by now.
		late := campaign.reader("late", noticeTeamExperiment, noticeControlArm)
		campaign.scan(now.AddDate(0, 0, -50))
		lateLink := launch(late, "en", reengagement.AnswerBill)

		readers := map[string]*noticeReader{}
		for _, locale := range locales {
			reader := campaign.reader(locale, noticeTeamExperiment, noticeControlArm)
			readers[locale] = reader
			// The language her app reports when she signs in.
			controller.RecordNetworkMailContext(campaign.owner, reader.networkId, "", []string{locale}, locale, "")
		}
		private := campaign.reader("private", noticeTeamExperiment, noticeControlArm)
		if opened := campaign.scan(now.AddDate(0, 0, -4)).Opened; opened["outbound."+reengagement.OutboundCampaignTeam] != len(locales)+1 {
			t.Fatalf("the launch opened %v for %d readers", opened, len(locales)+1)
		}
		links := map[string]string{}
		for _, locale := range locales {
			links[locale] = launch(readers[locale], locale, reengagement.AnswerBill)
		}
		privateLink := launch(private, "en", reengagement.AnswerLabs)
		launchCount, _ := campaign.brevo.counts()

		// 1. Each reader opens their link in a browser that asks for English. The page speaks the language of the mail,
		// and opening it keeps nothing. Saving keeps the answer, and only then does the page invite to a call.
		for i, locale := range locales {
			copy, reader := catalog[locale], readers[locale]
			site.from("[2001:db8:" + strconv.FormatInt(int64(i+1), 16) + "::1]:40000")
			page := site.visit(links[locale])
			view := page.read()
			direction := "ltr"
			if slices.Contains([]string{"ar", "fa", "he"}, locale) {
				direction = "rtl"
			}
			if view.Language != locale || view.Direction != direction || view.Heading != copy.Bill || view.Status != "" ||
				!slices.Equal(view.Lines, []string{copy.Purpose}) || !slices.Equal(view.Buttons, []string{copy.Save}) || len(view.Links) != 0 {
				t.Fatalf("%s: before the answer the page is %+v", locale, view)
			}
			campaign.requireKept(locale+": opening the page", reader, "", 0, 0)
			if locale == "en" && run.noticeFault() {
				site.lose(noticeAnswerPath)
				page.pressFor("the answer to the press is lost", copy, copy.Retry, copy.Again, "")
				campaign.requireKept("the answer to the press is lost", reader, reengagement.AnswerBill, 0, 0)
			}
			page.pressFor(locale+": the answer", copy, copy.Saved, copy.Ask, copy.Support)
			campaign.requireKept(locale+": the answer", reader, reengagement.AnswerBill, 0, 0)
			page.close()
		}
		// No message waits, and none has gone.
		if sentCount, putBackCount := campaign.runCallMails(); sentCount != 0 || putBackCount != 0 {
			t.Fatalf("%d messages went and %d waited before anybody asked for a call", sentCount, putBackCount)
		}
		if mailCount, _ := campaign.brevo.counts(); mailCount != launchCount {
			t.Fatalf("%d mails left after the launch's before anybody asked for a call", mailCount-launchCount)
		}

		// 2. Each reader comes back by the same link. The page shows the answer again and asks for nothing more until it
		// is saved again, which changes nothing. Then they press the call button twice: one yes and one message.
		for i, locale := range locales {
			copy, reader := catalog[locale], readers[locale]
			site.from("[2001:db8:" + strconv.FormatInt(int64(i+1), 16) + "::1]:40001")
			page := site.visit(links[locale])
			if view := page.read(); view.Heading != copy.Bill || !slices.Equal(view.Lines, []string{copy.Purpose}) || !slices.Equal(view.Buttons, []string{copy.Save}) {
				t.Fatalf("%s: the link opens again as %+v", locale, view)
			}
			page.pressFor(locale+": the same answer", copy, copy.Saved, copy.Ask, copy.Support)
			campaign.requireKept(locale+": the same answer", reader, reengagement.AnswerBill, 0, 0)
			if locale == "en" && run.noticeFault() {
				site.lose(noticeCallPath)
				page.pressFor("the answer to the yes is lost", copy, copy.Retry, copy.Again, copy.Support)
				campaign.requireKept("the answer to the yes is lost", reader, reengagement.AnswerBill, 1, 1)
			}
			page.pressFor(locale+": the yes", copy, copy.Asked, "", "")
			campaign.requireKept(locale+": the yes", reader, reengagement.AnswerBill, 1, 1)
			page.close()
		}
		// The English reader opens the mail's link again, before the message goes and after it, and asks again.
		mira := readers["en"]
		askAgain := func(what string, pendingCount int) {
			t.Helper()
			site.from("[2001:db8:ffff::1]:40002")
			page := site.visit(links["en"])
			if view := page.read(); !slices.Equal(view.Buttons, []string{english.Save}) || slices.Contains(view.Lines, english.Support) {
				t.Fatalf("%s: the link opens as %+v", what, view)
			}
			page.pressFor(what+", the answer", english, english.Saved, english.Ask, english.Support)
			page.pressFor(what+", the yes", english, english.Asked, "", "")
			campaign.requireKept(what, mira, reengagement.AnswerBill, 1, pendingCount)
			page.close()
		}
		askAgain("asking again before the message goes", 1)

		// A yes whose message could not go for the life of the link is given up, and nothing is sent.
		waiting := campaign.kept(mira).pendingCalls[0]
		expired, err := controller.Testing_OutboundCallEmailAt(waiting, campaign.owner, waiting.AskedAt.Add(reengagement.DefaultOutboundCallSettings().MaxAge+time.Minute))
		if err != nil || expired.Outcome != "dropped" {
			t.Fatalf("a yes older than its link: %+v, %v", expired, err)
		}

		// The reader whose answer is the frontier labs is invited by a person alone, and writes to the mailbox no agent reads.
		site.from("[2001:db8:fffe::1]:40000")
		privatePage := site.visit(privateLink)
		if view := privatePage.read(); view.Heading != english.Labs || slices.Contains(view.Lines, english.Human) {
			t.Fatalf("the labs answer opens as %+v", view)
		}
		privatePage.pressFor("the labs answer", english, english.Saved, english.Ask, english.Human)
		campaign.requireKept("the labs answer", private, reengagement.AnswerLabs, 0, 0)
		privatePage.pressFor("the labs yes", english, english.Asked, "", "")
		campaign.requireKept("the labs yes", private, reengagement.AnswerLabs, 1, 1)
		privatePage.close()

		// The worker sends each yes's message. One Brevo refuses is put back, and goes once.
		messageCount, refusedCount := len(locales)+1, 0
		if run.noticeFault() {
			campaign.brevo.refuseNext(1)
			refusedCount = 1
		}
		sentCount, putBackCount := campaign.runCallMails()
		if sentCount != messageCount-refusedCount || putBackCount != refusedCount {
			t.Fatalf("%d messages went and %d were put back, want %d and %d", sentCount, putBackCount, messageCount-refusedCount, refusedCount)
		}
		if again, putBack := campaign.runCallMails(); again != refusedCount || putBack != 0 {
			t.Fatalf("the second run sent %d and put back %d, want %d and none", again, putBack, refusedCount)
		}
		askAgain("asking again after the message went", 0)
		if sentCount, putBackCount := campaign.runCallMails(); sentCount != 0 || putBackCount != 0 {
			t.Fatalf("a second yes brought %d messages, and %d waiting", sentCount, putBackCount)
		}

		// Each message has the agreed words and the reader's address to answer, and nothing else.
		supportMails := campaign.brevo.mailsTo(noticeSupportMailbox)
		for _, locale := range locales {
			reader := readers[locale]
			want, found := noticeCallMail(reader, noticeSupportMailbox, english.Bill), 0
			for _, mail := range supportMails {
				if reflect.DeepEqual(mail["replyTo"], want["replyTo"]) {
					found++
					if !reflect.DeepEqual(mail, want) {
						t.Errorf("%s: the message is %v, want %v", locale, mail, want)
					}
				}
			}
			if found != 1 {
				t.Errorf("%s: %d messages answer to the reader", locale, found)
			}
			campaign.requireKept(locale+": the end", reader, reengagement.AnswerBill, 1, 0)
		}
		if mails, want := campaign.brevo.mailsTo(noticeHumanMailbox), noticeCallMail(private, noticeHumanMailbox, english.Labs); len(mails) != 1 || !reflect.DeepEqual(mails[0], want) {
			t.Errorf("the human mailbox has %v, want %v", mails, want)
		}
		mailCount, refused := campaign.brevo.counts()
		if len(supportMails) != len(locales) || mailCount != launchCount+messageCount || refused != refusedCount {
			t.Errorf("%d messages for support, %d mails and %d refused, want %d, %d and %d", len(supportMails), mailCount, refused, len(locales), launchCount+messageCount, refusedCount)
		}
		campaign.brevo.requireNothingStrange(t)
		// However often a reader asked, one message answers to them, and still does at the close.
		for _, reader := range slices.Concat(slices.Collect(maps.Values(readers)), []*noticeReader{private}) {
			closing.Effects().Did(noticeCallMessage, reader.email)
		}
		closing.Effects().Read(noticeCallMessage, func(context.Context) ([]string, error) {
			asked := []string{}
			for _, mail := range slices.Concat(campaign.brevo.mailsTo(noticeSupportMailbox), campaign.brevo.mailsTo(noticeHumanMailbox)) {
				replyTo, _ := mail["replyTo"].(map[string]any)
				asked = append(asked, fmt.Sprint(replyTo["email"]))
			}
			return asked, nil
		})
		closing.Screens().Says(noticeBrowser, noticeAnswerScreen, english.Bill, english.Saved, english.Support, english.Asked, english.Expired)

		// A yes keeps the answer it stands for and the step it came from, and nothing of the browser it came from.
		for _, event := range campaign.kept(mira).calls {
			if want := map[string]any{"flow_step": reengagement.StepTeamLaunch, "answer": reengagement.AnswerBill}; !reflect.DeepEqual(event.Props, want) {
				t.Errorf("the yes keeps %v, want %v", event.Props, want)
			}
		}

		// An ended link offers neither, and the API takes neither from it.
		site.from("[2001:db8:fffd::1]:40000")
		latePage := site.visit(lateLink)
		if view := latePage.read(); view.Status != english.Expired || len(view.Buttons) != 0 || len(view.Links) != 0 || slices.Contains(view.Lines, english.Support) {
			t.Fatalf("an ended link opens as %+v", view)
		}
		latePage.close()
		lateToken := strings.TrimPrefix(strings.TrimSuffix(lateLink, "?job="+reengagement.AnswerBill), "https://"+tierSiteHost+noticeLinkPath)
		for _, path := range []string{noticeAnswerPath, noticeCallPath} {
			body, err := json.Marshal(map[string]string{"token": lateToken, "answer": reengagement.AnswerBill})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "https://"+tierSiteApiHost+path, strings.NewReader(string(body)))
			request.Header.Set("Content-Type", "application/json")
			request.RemoteAddr = "[2001:db8:fffd::1]:40001"
			recorder := httptest.NewRecorder()
			site.api.ServeHTTP(recorder, request)
			answer, _ := io.ReadAll(recorder.Body)
			var refusal struct {
				Ok    bool   `json:"ok"`
				Error string `json:"error"`
			}
			if err := json.Unmarshal(answer, &refusal); err != nil || recorder.Code != http.StatusOK || refusal.Ok || refusal.Error != "expired" {
				t.Errorf("%s answers an ended link %d %s", path, recorder.Code, answer)
			}
		}
		campaign.requireKept("an ended link", late, "", 0, 0)

		// The link's token goes to the two hosts that need it, in no other address and in no referrer the API sees.
		tokens := []string{lateToken}
		for _, link := range links {
			tokens = append(tokens, strings.TrimPrefix(strings.TrimSuffix(link, "?job="+reengagement.AnswerBill), "https://"+tierSiteHost+noticeLinkPath))
		}
		for _, request := range site.made() {
			for _, token := range tokens {
				carried := strings.Contains(request.path+"?"+request.query, token)
				needed := request.host == tierSiteHost && request.path == noticeLinkPath+token || request.host == tierSiteApiHost && request.path == "/onboarding/feedback/"+token
				if carried && !needed || request.host != tierSiteHost && strings.Contains(request.referrer, token) {
					t.Errorf("the link's token went out in %s %s%s from %q", request.method, request.host, request.path, request.referrer)
				}
			}
		}

		// The yes ends with the answer: both are held for the same time, and one sweep takes them.
		kept := campaign.kept(mira)
		answeredAt, askedAt := kept.answers[0].At, kept.calls[0].At
		if askedAt.Before(answeredAt) {
			t.Errorf("the yes of %s comes before the answer of %s", askedAt, answeredAt)
		}
		model.PruneOnboardingEvents(ctx, answeredAt.Add(model.OnboardingEventRetention-time.Minute), 0)
		if kept := campaign.kept(mira); len(kept.answers) != 1 || len(kept.calls) != 1 {
			t.Errorf("a minute before their time ends %d answers and %d yeses are kept", len(kept.answers), len(kept.calls))
		}
		model.PruneOnboardingEvents(ctx, server.NowUtc().Add(model.OnboardingEventRetention+time.Minute), 0)
		for _, reader := range []*noticeReader{mira, private} {
			if kept := campaign.kept(reader); len(kept.answers) != 0 || len(kept.calls) != 0 || len(kept.pendingCalls) != 0 {
				t.Errorf("%s: past their time %d answers, %d yeses and %d messages are kept", reader.email, len(kept.answers), len(kept.calls), len(kept.pendingCalls))
			}
		}
		closing.finish(ctx, t)
	})
	run.finish(t)
}
