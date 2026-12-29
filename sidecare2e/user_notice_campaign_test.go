//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The launch campaigns NOTICE-3 and NOTICE-4 read: the product's own scan and steps on the case's clock over the
// private stores, with every mail it sends kept by an in-memory Brevo.
package sidecare2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

const (
	noticeTeamExperiment     = "notice_team_1"
	noticeRelaunchExperiment = "notice_relaunch_1"
	noticeControlArm         = "control"
	// The mailbox operations confirmed that no agent reads.
	noticeHumanMailbox = "calls@human.notice.example"
	noticeBrevoKey     = "synthetic-notice-brevo-key"
	noticeMailPath     = "/v3/smtp/email"
	noticeMailCounts   = "/v3/smtp/statistics/aggregatedReport"
	// The Team launch goes to people at work, whose address is a company's, and the relaunch to people at home.
	noticeWorkDomain = "work.notice.example"
	noticeHomeDomain = "home.notice.example"
)

// Keeps what the campaigns ask Brevo for. Safe for concurrent use.
type noticeBrevo struct {
	stateLock sync.Mutex
	mails     []map[string]any
	// how many mails it refuses before it takes one
	refuseCount int
	refused     int
	// requests that are none of the two the campaigns make
	strange []string
}

// Brevo for the test: takes a campaign's messages, or refuses them where the case says so.
func (self *noticeBrevo) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Content-Type", "application/json")
	body, err := io.ReadAll(request.Body)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch {
	case err != nil || request.Header.Get("api-key") != noticeBrevoKey:
	case request.Method == http.MethodPost && request.URL.Path == noticeMailPath:
		if self.refused < self.refuseCount {
			self.refused++
			response.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(response, `{"code":"synthetic_unavailable"}`)
			return
		}
		mail := map[string]any{}
		if json.Unmarshal(body, &mail) == nil {
			self.mails = append(self.mails, mail)
			response.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(response, `{"messageId":"<`+server.NewId().String()+`@mail.notice.example>"}`)
			return
		}
	case request.Method == http.MethodGet && request.URL.Path == noticeMailCounts:
		_, _ = io.WriteString(response, `{"requests":0,"spamReports":0}`)
		return
	}
	self.strange = append(self.strange, request.Method+" "+request.URL.Path)
	response.WriteHeader(http.StatusBadRequest)
}

// The mails to one address, in the order they were sent.
func (self *noticeBrevo) mailsTo(address string) []map[string]any {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	mails := []map[string]any{}
	for _, mail := range self.mails {
		if to, _ := mail["to"].([]any); len(to) == 1 {
			if party, _ := to[0].(map[string]any); party["email"] == address {
				mails = append(mails, mail)
			}
		}
	}
	return mails
}

// How many mails it took, and how many it refused.
func (self *noticeBrevo) counts() (mailCount int, refusedCount int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.mails), self.refused
}

// Has Brevo refuse the next count requests.
func (self *noticeBrevo) refuseNext(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refuseCount = self.refused + count
}

// Holds that the campaigns asked for nothing the stand-in does not know.
func (self *noticeBrevo) requireNothingStrange(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.strange) != 0 {
		t.Errorf("the campaigns also asked Brevo for %q", self.strange)
	}
}

// The campaign engine over the private stores.
type noticeCampaign struct {
	t           testing.TB
	ctx         context.Context
	owner       *session.ClientSession
	brevo       *noticeBrevo
	experiments map[string]*model.OnboardingExperiment
	readers     []*noticeReader
}

// One person the campaigns may write to.
type noticeReader struct {
	networkId server.Id
	email     string
}

// api's routes for a case that runs them with no world, with the pepper of the keyed requests' records, which api's vault
// holds in every environment and a world's too (router's idempotency.yml).
func newNoticeApi(ctx context.Context, t testing.TB) *router.Router {
	t.Helper()
	t.Cleanup(server.Vault.PushSimpleResource("idempotency.yml", []byte("idempotency_pepper: synthetic-notice-pepper\n")))
	return router.NewRouter(ctx, api.Routes())
}

// Turns the program on with the named templates live in every one of the locales, each campaign under its own
// experiment. released names, by template, the days its product reached each platform; a template it leaves out has
// reached them all.
func openNoticeCampaign(t testing.TB, ctx context.Context, templates []string, locales []string, released map[string]map[string]string) *noticeCampaign {
	t.Helper()
	started := server.NowUtc().AddDate(0, -8, 0).Format(time.DateOnly)
	steps := map[string]map[string]*model.ReengagementOutboundStepConfig{}
	ids := map[string]map[string]map[string]int{}
	templateId := 700
	for _, template := range templates {
		steps[template] = map[string]*model.ReengagementOutboundStepConfig{}
		ids[template] = map[string]map[string]int{}
		reached := released[template]
		if reached == nil {
			reached = map[string]string{"*": started}
		}
		for _, variant := range reengagement.OutboundTemplateVariants(template) {
			steps[template][variant] = &model.ReengagementOutboundStepConfig{On: true, ConfirmedBy: "synthetic operator", ConfirmedAt: started, Released: reached}
			ids[template][variant] = map[string]int{}
			for _, locale := range locales {
				templateId++
				ids[template][variant][locale] = templateId
			}
		}
	}
	experiment := func(id string, holdoutPercent float64) *model.OnboardingExperiment {
		return &model.OnboardingExperiment{
			Id:         id,
			Surface:    model.ExperimentSurfaceReengagementOutbound,
			Status:     model.ExperimentStatusRunning,
			Start:      started,
			Allocation: map[string]float64{noticeControlArm: 100 - holdoutPercent, model.ExperimentVariantHoldout: holdoutPercent},
			Variants:   map[string]map[string]any{noticeControlArm: {}, model.ExperimentVariantHoldout: {}},
		}
	}
	homeDomains := []string{noticeHomeDomain}
	self := &noticeCampaign{
		t:           t,
		ctx:         ctx,
		owner:       session.NewLocalClientSession(ctx, "", nil),
		brevo:       &noticeBrevo{},
		experiments: map[string]*model.OnboardingExperiment{},
	}
	t.Cleanup(self.owner.Cancel)
	t.Cleanup(model.Testing_SetReengagementConfig(&model.ReengagementConfig{
		Enabled:     true,
		Streams:     model.ReengagementStreamsConfig{Outbound: true},
		Experiments: []*model.OnboardingExperiment{experiment(noticeTeamExperiment, 10), experiment(noticeRelaunchExperiment, 20)},
		Outbound: model.ReengagementOutboundConfig{
			HumanReplyTo:    noticeHumanMailbox,
			ConsumerDomains: &homeDomains,
			Brevo:           model.OnboardingBrevoConfig{Templates: ids},
			Steps:           steps,
			Team:            model.ReengagementOutboundCampaignConfig{Experiment: noticeTeamExperiment},
			Relaunch:        model.ReengagementOutboundCampaignConfig{Experiment: noticeRelaunchExperiment},
		},
	}))
	for _, held := range model.Reengagement().Experiments {
		self.experiments[held.Id] = held
	}
	if self.experiments[noticeTeamExperiment] == nil || self.experiments[noticeRelaunchExperiment] == nil {
		t.Fatalf("the program holds the experiments %v", self.experiments)
	}
	t.Cleanup(model.Testing_SetOnboardingConfig(&model.OnboardingConfig{}))
	model.SetPausedVariantsForTest(map[string]map[string]bool{})
	t.Cleanup(func() { model.SetPausedVariantsForTest(nil) })
	sink := httptest.NewServer(self.brevo)
	t.Cleanup(sink.Close)
	restore, err := controller.Testing_UseLoopbackBrevo(sink.URL, noticeBrevoKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return self
}

// Signs up a person who asked for product news, whose network falls in the arm of the experiment.
func (self *noticeCampaign) reader(name string, experimentId string, arm string) *noticeReader {
	self.t.Helper()
	networkId := server.NewId()
	for self.experiments[experimentId].Assign(networkId) != arm {
		networkId = server.NewId()
	}
	userId := server.NewId()
	model.Testing_CreateNetwork(self.ctx, networkId, "notice-"+name+"-"+networkId.String(), userId)
	return self.adopt(name, experimentId, networkId, userId)
}

// Has the person behind a network ask for product news at the address the experiment's campaign writes to.
func (self *noticeCampaign) adopt(name string, experimentId string, networkId server.Id, userId server.Id) *noticeReader {
	self.t.Helper()
	domain := noticeWorkDomain
	if experimentId == noticeRelaunchExperiment {
		domain = noticeHomeDomain
	}
	reader := &noticeReader{networkId: networkId, email: strings.ToLower(name) + "-" + networkId.String() + "@" + domain}
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_user SET user_auth = $2 WHERE user_id = $1`, userId, reader.email))
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO account_preferences (network_id, product_updates, product_updates_source) VALUES ($1, true, $2)
			ON CONFLICT (network_id) DO UPDATE SET product_updates = true, product_updates_source = EXCLUDED.product_updates_source`,
			networkId, onboarding.ConsentSourceSignupSwitch))
	})
	self.readers = append(self.readers, reader)
	return reader
}

// Leaves the campaign that opens with template on, and every other campaign off.
func (self *noticeCampaign) only(template string) {
	for name, variants := range model.Reengagement().Outbound.Steps {
		if name != reengagement.TemplateTeamLaunch && name != reengagement.TemplateRelaunchBurner {
			continue
		}
		for _, step := range variants {
			step.On = name == template
		}
	}
}

// Puts one of the server's events of a network on the day it happened.
func (self *noticeCampaign) happened(reader *noticeReader, name string, at time.Time) {
	self.t.Helper()
	if err := model.AddOnboardingEvent(self.ctx, &model.OnboardingEvent{NetworkId: reader.networkId, Name: name, At: at, ReceivedAt: at}); err != nil {
		self.t.Fatalf("%s of %s: %v", name, reader.email, err)
	}
}

// Runs do as on a day before the reader's network connected in this case: the connection path has put today's event
// on record, which the campaign's clock has not reached. The event is back when do returns.
func (self *noticeCampaign) beforeToday(reader *noticeReader, do func()) {
	self.t.Helper()
	today := server.NowUtc().Truncate(24 * time.Hour)
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for last := model.NetworkLastConnectDay(self.ctx, reader.networkId); last == nil || last.Before(today); last = model.NetworkLastConnectDay(self.ctx, reader.networkId) {
		select {
		case <-self.ctx.Done():
			self.t.Fatalf("%s connected, and no connection of today is on record", reader.email)
		case <-ticker.C:
		}
	}
	move := func(from string, to string) {
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(self.ctx, `UPDATE network_onboarding_event SET name = $3 WHERE network_id = $1 AND name = $2 AND $4 <= at`,
				reader.networkId, from, to, today))
		})
	}
	// a name no event of the server's has
	const aside = "notice.connect.later"
	move(model.EventConnectDay, aside)
	defer move(aside, model.EventConnectDay)
	do()
}

// The nightly scan, at now.
func (self *noticeCampaign) scan(now time.Time) *controller.ReengagementScanResult {
	self.t.Helper()
	result, err := controller.Testing_ReengagementScanAt(&controller.ReengagementScanArgs{}, self.owner, now)
	if err != nil {
		self.t.Fatalf("the scan of %s: %v", now, err)
	}
	return result
}

// Runs the reader's next step on the day the engine placed it.
func (self *noticeCampaign) step(reader *noticeReader) *controller.ReengagementStepResult {
	self.t.Helper()
	row := model.GetNetworkReengagement(self.ctx, reader.networkId)
	if row == nil || row.Exited() || row.NextSendAt == nil {
		self.t.Fatalf("%s has no step to run: %+v", reader.email, row)
	}
	result, err := controller.Testing_ReengagementStepAt(&controller.ReengagementStepArgs{NetworkId: reader.networkId, Episode: row.Episode, Step: row.NextStep}, self.owner, *row.NextSendAt)
	if err != nil {
		self.t.Fatalf("step %s of %s: %v", row.NextStep, reader.email, err)
	}
	return result
}

// Whether the seed's fault falls at this point of the case.
func (self *userReviewQualification) noticeFault() bool {
	index := self.reached
	self.reached++
	if !self.chaos || index != self.at {
		return false
	}
	self.faults++
	return true
}
