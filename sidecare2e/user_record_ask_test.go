//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// REC-2: what an agent asks its person for, on every variant, with the ur a person installs.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// The names Dana's agent asks to publish at: one she says yes to, and one nobody answers in time.
	userRec2AppHost    = "programme"
	userRec2LapsedHost = "draft"

	userRec2Pending = "approval_pending"
	// What mail_send answers where no approval of the send can be spent any more, and where a crash hid its outcome.
	userRec2Refused   = "no approval of this could be spent"
	userRec2Uncertain = "whether the mail went is not known yet"
	// ApprovalUseBody.state of a use whose outcome is not known.
	userRec2UseUncertain = 3
)

// The one body a push may have: that something changed, and the version of what.
var userRec2PushBody = regexp.MustCompile(`^\{"aps":\{"content-available":1\},"t":"evs","v":[0-9]+\}$`)

// Dana's agent and the two things it needs her for: a page of hers on the web, and a message to somebody new.
type userRec2 struct {
	*userRecDesk
	run  *userVariantRun
	dana *casePerson
	// the certificate side and the visitors of her page, as WEB-1 has them
	web     *userWeb1World
	address string
	folder  string
	page    *httptest.Server
	// what the page says, which passes the edge sealed
	pageText string
}

// REC-2 on every variant, with the `ur` a person installs. Dana's agent publishes a page of hers, reads a page from
// outside and then asks to write to somebody new. While the run is clean the harness's own prompt is a yes where the
// laptop is all she has; with a phone her yes is there. Once the run has read something from outside, neither that
// prompt nor her standing rule for mail counts. The phone sleeps until the request wakes it, she approves what it shows
// and declines what the agent changed since, and the approved message goes out once whatever happens to the daemon. With
// chaos the daemon dies between keeping a use and answering for it.
func runUserRec2(t *testing.T, run *userVariantRun) {
	rec := &userRec2{run: run}
	client := sidecar.DefaultSidecarSettings()
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	if err := table.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	settings := DefaultUserRecDeskSettings()
	settings.Close = defaultPebbleCaseCloseSettings
	settings.Configure = func(variant *userVariantSettings) {
		variant.Blocks = append(variant.Blocks, WorldBlockTlsedge, WorldBlockMxedge)
		variant.PhoneComponents = append(variant.PhoneComponents, sdk.SidecarComponentMail)
		variant.Configure = append(variant.Configure, func(world *WorldSettings) {
			hosts := *world.Hosts
			hosts.DnsRoot, hosts.TlsEdgeRoot = client.UserRoot+".", client.UserRoot
			world.Hosts = &hosts
			world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			world.SidecarYamlLines = append(world.SidecarYamlLines, "  wake: {enabled: true}")
		})
	}
	settings.Opened = func(t testing.TB, desk *userRecDesk) {
		issuer, err := url.Parse(client.AuthUrl)
		if err != nil {
			t.Fatal(err)
		}
		rec.userRecDesk, rec.dana = desk, newCasePerson(desk.closing, "dana", nil)
		rec.web = &userWeb1World{userVariantWorld: desk.userVariantWorld, settings: defaultUserWeb1Settings(), run: run, issuer: issuer}
		rec.web.stack = startDnsCertsOnWorld(t, rec.web.settings.Certs, desk.World)
		rec.web.siteRoots = rec.web.stack.Pebble.Roots.Clone()
		// api installs this at its start: without it every network counts as on probation, which has one endpoint
		desk.World.T3().OnClose(itBridgeInstallAbuseStanding(desk.World.T3().Context()))
	}
	runUserRecDesk(t, run, settings, func(ctx context.Context, t testing.TB, desk *userRecDesk) {
		rec.settle(ctx, t)
		defer rec.page.Close()
		if desk.Phone == nil {
			rec.actAlone(ctx, t)
			return
		}
		rec.act(ctx, t)
	})
}

// Dana's network a while after she made it: her policy, whose rules let her agent ask for a public page and let her
// devices send mail, her address, Claude Code on the laptop and the page she works on.
func (self *userRec2) settle(ctx context.Context, t testing.TB) {
	t.Helper()
	mail := defaultWorldSmokeMailSettings()
	if err := worldAgeNetwork(ctx, self.Network.NetworkId, self.web.settings.Certs.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if self.Settings.Variant == userVariantHosted {
		if err := self.World.VerifyNetwork(ctx, &WorldNetwork{T3Network: self.Network}, false, self.web.settings.Certs.Tls); err != nil {
			t.Fatal(err)
		}
	}
	const grants = `{ "grants": [`
	policy := userVariantCommunityPolicy(t, string(sidecar.AclImplicitPolicySource()))
	if strings.Count(policy, grants) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	version := self.savePolicy(ctx, t, []byte(strings.Replace(policy, grants, grants+strings.Join(mail.AclGrants, ", ")+",", 1)))
	for _, native := range []*userVariantNative{self.Nas, self.laptop.userVariantNative} {
		if native != nil {
			native.AwaitConfig(ctx, t, version)
		}
	}
	if err := s5Wait(ctx, func() error {
		if standing, loaded := self.web.stack.apiCertsAbuse.Standing(connect.Id(self.NetworkId())); loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended {
			return nil
		}
		return errors.New("the certificate service has not loaded the network's standing")
	}); err != nil {
		t.Fatal(err)
	}
	self.laptop.install(ctx, t, userFlClaude)
	self.folder = self.laptop.project(t, "programme")
	self.pageText = "The spring programme opens on the ninth. " + self.canary("programme")
	self.page = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { io.WriteString(writer, self.pageText) }))
	if self.Phone == nil {
		enabling := self.laptop.Terminal(ctx, t, "mail", "enable")
		enabling.Await(inst7YesOrNo)
		enabling.Answer("y")
		enabling.Finish()
	} else {
		if _, err := self.Phone.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
			t.Fatalf("the phone follows Dana's policy: %v", err)
		}
		self.AllowPhoneApprovals(ctx, t)
		self.address = makeUserStart1Address(ctx, t, self.Phone.app, "dana")
	}
	if err := worldAgeMailEnable(ctx, self.Network.NetworkId, mail.SenderMailAge); err != nil {
		t.Fatal(err)
	}
}

// Dana with her phone, on hosted and on a store of her own.
func (self *userRec2) act(ctx context.Context, t testing.TB) {
	t.Helper()
	// 1. A clean run asks to publish. Her yes at the harness's prompt lets the call go, and the page waits for the phone.
	session := self.laptop.open(ctx, t, userFlClaude, "dana-publish", self.folder)
	session.prompt(t, "Put the programme on the web until tonight.")
	self.awaitAddress(ctx, t, session)
	asked := self.publishArgs(t, userRec2AppHost, 6*time.Hour)
	held := &userRec2Published{}
	if refusal := self.tool(t, session, "tls_publish", asked, held); refusal != "" {
		t.Fatalf("the agent's publish was refused: %s\n%s", refusal, self.laptop.recentLogs())
	}
	if held.Status != userRec2Pending || held.Url != "" || len(self.web.listeners(ctx, t, 443, userRec2AppHost)) != 0 {
		t.Fatalf("the agent's publish did not wait for Dana's phone: %+v", held)
	}
	self.dana.approve(ctx, t, "phone", self.Phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "publish",
		Reads: []string{"host: " + userRec2AppHost, userWeb1Audience(t, sidecar.TlsPublishAudiencePublic)}})
	self.awaitStatus(ctx, t, session, held.ApprovalId, "approved")
	self.checkPublished(ctx, t, self.publish(ctx, t, session, asked, nil))
	self.checkSpent(ctx, t, session, held.ApprovalId, "device")

	// the first mail to a friend waits for her too, whatever her rules let a device send. Her yes stands for the friend,
	// so the next one of a clean run goes at once
	friend := &userRec2Draft{From: self.address, To: "friend-" + self.canary("friend") + "@sender.example", Subject: "The programme is out", Text: "Have a look. " + self.canary("friend mail")}
	friendId := self.asks(t, session, friend)
	self.dana.approve(ctx, t, "phone", self.Phone.app, friend.card())
	self.awaitStatus(ctx, t, session, friendId, "approved")
	self.sends(ctx, t, session, friend)
	self.checkSpent(ctx, t, session, friendId, "device")
	next := &userRec2Draft{From: self.address, To: friend.To, Subject: "The programme's second page", Text: "This one too."}
	if sent, refusal := self.mail(t, session, next); refusal != "" || sent.Status != "sent" {
		t.Errorf("a clean run's next mail to a friend Dana approved is %+v %s", sent, refusal)
	}
	session.finish(t)
	session.close(t)

	// 2. Her phone is asleep when a run that has read a page from outside asks to write to somebody new.
	wake := self.sleepPhone(ctx, t)
	reader, outside := self.readOutside(ctx, t)
	before := len(wake.vendor.Submissions())
	draft := &userRec2Draft{From: self.address, To: "stage-" + self.canary("stranger") + "@sender.example", Subject: "Confirm the rehearsal time", Text: "Can you confirm seven? " + self.canary("first draft")}
	approvedId := self.asks(t, reader, draft)
	if again := self.asks(t, reader, draft); again != approvedId {
		t.Errorf("asking again for the same message filed %s beside %s", again, approvedId)
	}
	lapsed := &userRec2Published{}
	if refusal := self.tool(t, reader, "tls_publish", self.publishArgs(t, userRec2LapsedHost, 20*time.Second), lapsed); refusal != "" || lapsed.Status != userRec2Pending {
		t.Fatalf("a publish no one answers does not wait: %+v %s", lapsed, refusal)
	}
	self.checkPush(ctx, t, wake, before)
	wake.open(ctx, t)
	self.StandPhone(ctx, t)

	// She reads the message on the phone, and while she does the agent changes it: her yes is for what she read.
	card := draft.card()
	if _, err := self.dana.awaitCard(ctx, self.Phone.app, card); err != nil {
		t.Fatalf("the phone does not show the message: %v\n%s", err, self.laptop.recentLogs())
	}
	changed := *draft
	changed.Text = "Please confirm eight instead. " + self.canary("changed draft")
	changedId := self.asks(t, reader, &changed)
	if changedId == approvedId {
		t.Fatal("the changed message waits on the request for the first one")
	}
	self.dana.approve(ctx, t, "phone", self.Phone.app, card)
	self.awaitStatus(ctx, t, reader, approvedId, "approved", draft.To, draft.Subject, draft.Text, changed.Text)
	if still := self.asks(t, reader, &changed); still != changedId {
		t.Errorf("her yes to the first message moved the changed one from %s to %s", changedId, still)
	}
	self.dana.decline(ctx, t, "phone", self.Phone.app, changed.card())
	self.awaitStatus(ctx, t, reader, changedId, "denied")
	// what stands for a friend in a clean run stands for nobody in this one
	third := &userRec2Draft{From: self.address, To: friend.To, Subject: "The programme's third page", Text: "And the last one."}
	thirdId := self.asks(t, reader, third)
	self.dana.decline(ctx, t, "phone", self.Phone.app, third.card())
	self.awaitStatus(ctx, t, reader, thirdId, "denied")
	if sent, refusal := self.mail(t, reader, &changed); !strings.Contains(refusal, userRec2Refused) {
		t.Errorf("the declined message answered %+v and %q", sent, refusal)
	}

	// 3. The approved message goes out, and the daemon dies: with chaos between keeping the use and answering for it.
	var crashed func()
	if self.run.Chaos {
		crashed = self.crashOnceReserved(ctx, t)
	}
	sent := self.sends(ctx, t, reader, draft)
	if crashed == nil {
		crashUserRecDaemon(t, self.laptop)
	} else {
		crashed()
		self.run.AddFaults(1)
	}
	if again := self.sends(ctx, t, reader, draft); again.MessageId != sent.MessageId {
		t.Errorf("after the crash the approved message is %s, and it was %s", again.MessageId, sent.MessageId)
	}
	self.checkSpent(ctx, t, reader, approvedId, "device")

	// Also: two of her devices answer one request at once, one yes and one no.
	raced := &userRec2Draft{From: self.address, To: "usher-" + self.canary("usher") + "@sender.example", Subject: "Two more seats", Text: "Can you keep two seats? " + self.canary("raced draft")}
	racedId := self.asks(t, reader, raced)
	racedSent := self.race(ctx, t, reader, raced, racedId)

	// Also: a request nobody answered in time is over, and its page never opened.
	self.awaitStatus(ctx, t, reader, lapsed.ApprovalId, "expired")
	if listeners := self.web.listeners(ctx, t, 443, userRec2LapsedHost); len(listeners) != 0 {
		t.Errorf("%v listen at a name nobody approved", listeners)
	}
	reader.finish(t)
	reader.show(t, self.closing, outside)
	reader.close(t)

	drafts := map[*userRec2Draft]bool{friend: true, next: true, draft: true, &changed: false, third: false, raced: racedSent}
	self.closeMail(t, drafts)
	self.closeApprovals(t, map[string]bool{held.ApprovalId: true, friendId: true, approvedId: true, changedId: false, thirdId: false, lapsed.ApprovalId: false, racedId: racedSent})
	self.closing.Screens().Says("phone", "approval", friend.To, friend.Text, draft.To, draft.Subject, draft.Text, changed.Text, raced.Text)
	self.draws[sidecar.QuotaMeterTls] = int64(len(self.pageText))
	self.expect(t, len(draft.Text)+len(changed.Text)+len(friend.Text)+len(raced.Text)+len(outside),
		"key_register by phone", "repo_create(mailcfg) by phone", "repo_create(mailbox) by phone",
		"grant_activate by "+self.laptop.Name, "sidecar_admit by "+self.admits())
}

// Dana with the laptop alone, whose own prompt is the only yes a clean run needs, and none of a tainted one.
func (self *userRec2) actAlone(ctx context.Context, t testing.TB) {
	t.Helper()
	// 1. Her yes at the harness's prompt publishes the page. 3. The daemon dies, with chaos while the page's certificate
	// is on its way, and the same call goes on with the same yes.
	session := self.laptop.open(ctx, t, userFlClaude, "dana-publish", self.folder)
	session.prompt(t, "Put the programme on the web until tonight.")
	asked := self.publishArgs(t, userRec2AppHost, 6*time.Hour)
	var crash func()
	if self.run.Chaos {
		crash = func() {
			if err := self.laptop.killDaemons(); err != nil {
				t.Errorf("crash the laptop's daemon: %v", err)
			}
			self.run.AddFaults(1)
		}
	}
	published := self.publish(ctx, t, session, asked, crash)
	self.checkPublished(ctx, t, published)
	crashUserRecDaemon(t, self.laptop)
	// the harness's own `ur mcp` starts the next daemon. A hook that is quicker finds none, and a run with a missed event
	// has no yes at the prompt any more (DESIGN 16.7, I-9): this one is to go on clean
	self.laptop.awaitDaemon(ctx, t)
	again := self.publish(ctx, t, session, asked, nil)
	if again.Url != published.Url || again.GrantId != published.GrantId {
		t.Errorf("after the crash the page is %+v, and it was %+v", again, published)
	}
	self.checkPublished(ctx, t, again)
	spent := self.statuses(t, session, map[string]any{"state": "spent"})
	if len(spent) != 1 || spent[0].UsedCount != 1 || !slices.Equal(spent[0].Channels, []string{"harness"}) {
		t.Fatalf("the page was published on %+v, not on one yes at the harness's prompt", spent)
	}
	// a yes the restarted daemon cannot seal into the record yet counts for nothing, and the agent asks again for the same
	alias := struct {
		Status  string `json:"status"`
		Address string `json:"address"`
	}{}
	asking, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(asking, func() error {
		refusal := self.tool(t, session, "mail_alias_create", map[string]any{"alias": "dana"}, &alias)
		if refusal != "" || !strings.HasPrefix(alias.Address, "dana@") {
			return fmt.Errorf("the agent's call answers %+v %s", alias, refusal)
		}
		return nil
	}); err != nil {
		t.Fatalf("Dana's address: %v\n%s", err, self.laptop.recentLogs())
	}
	self.address = alias.Address
	approvals := map[string]bool{}
	for _, status := range self.statuses(t, session, map[string]any{"state": "spent"}) {
		if status.UsedCount != 1 || !slices.Equal(status.Channels, []string{"harness"}) {
			t.Errorf("the agent acted on %+v, not on one yes at the harness's prompt", status)
		}
		approvals[status.ApprovalId] = true
	}
	if len(approvals) != 2 || !approvals[spent[0].ApprovalId] {
		t.Errorf("the page and the address were made on %v", approvals)
	}
	session.finish(t)
	session.close(t)

	// 2. A run that has read a page from outside asks to write to somebody new: the prompt's yes is not enough, and the
	// laptop, which made the request, takes a yes to it with the computer's own unlock alone where it has no presence key
	// (owner decision 1151). This machine has no part of the system's that asks for one, so nothing is approved there.
	reader, outside := self.readOutside(ctx, t)
	draft := &userRec2Draft{From: self.address, To: "stage-" + self.canary("stranger") + "@sender.example", Subject: "Confirm the rehearsal time", Text: "Can you confirm seven? " + self.canary("first draft")}
	waitingId := self.asks(t, reader, draft)
	lapsed := &userRec2Published{}
	if refusal := self.tool(t, reader, "tls_publish", self.publishArgs(t, userRec2LapsedHost, 20*time.Second), lapsed); refusal != "" || lapsed.Status != userRec2Pending {
		t.Fatalf("a publish of a run that read a page from outside does not wait: %+v %s", lapsed, refusal)
	}
	id, err := sidecar.ParseId(waitingId)
	if err != nil {
		t.Fatal(err)
	}
	deciding := self.laptop.Terminal(ctx, t, "approve", id.String())
	shown, decideErr := deciding.End()
	self.closing.Screens().Showed(self.laptop.Name, "approval", shown)
	if decideErr == nil || !strings.Contains(shown, "This is this computer's own request, code ") ||
		!strings.Contains(shown, "nothing was approved: this needs the URnetwork package for your system") {
		t.Errorf("the laptop alone said yes to its own request: %v %q", decideErr, shown)
	}
	if again := self.asks(t, reader, draft); again != waitingId {
		t.Errorf("the message waits on %s, and it was %s", again, waitingId)
	}
	self.awaitStatus(ctx, t, reader, waitingId, "pending", draft.To, draft.Subject, draft.Text)
	cancelling := self.laptop.Terminal(ctx, t, "approve", "cancel", id.String())
	cancelling.Await(inst7YesOrNo)
	cancelling.Answer("y")
	cancelling.Finish()
	self.awaitStatus(ctx, t, reader, waitingId, "cancelled")
	if sent, refusal := self.mail(t, reader, draft); !strings.Contains(refusal, userRec2Refused) {
		t.Errorf("the cancelled message answered %+v and %q", sent, refusal)
	}

	// Also: a request nobody answered in time is over, and its page never opened.
	self.awaitStatus(ctx, t, reader, lapsed.ApprovalId, "expired")
	if listeners := self.web.listeners(ctx, t, 443, userRec2LapsedHost); len(listeners) != 0 {
		t.Errorf("%v listen at a name nobody approved", listeners)
	}
	reader.finish(t)
	reader.show(t, self.closing, outside)
	reader.close(t)

	approvals[waitingId], approvals[lapsed.ApprovalId] = false, false
	self.closeApprovals(t, approvals)
	self.closing.Screens().Says(self.laptop.Name, "approval", draft.To, draft.Subject, draft.Text)
	self.draws[sidecar.QuotaMeterTls] = int64(len(self.pageText))
	self.expect(t, 0)
}

// What tls_publish answers.
type userRec2Published struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	Url        string `json:"url"`
	GrantId    string `json:"grant_id"`
	Serving    bool   `json:"serving"`
}

// One message the agent wants to send.
type userRec2Draft struct {
	From, To, Subject, Text string
}

// The card of the message on the phone, on which Dana reads who gets what.
func (self *userRec2Draft) card() *casePersonCard {
	return &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{self.To, self.Subject, self.Text}}
}

// The agent asks to use one of ur's tools and Dana lets the harness make the call. Answers why ur refused it, "" with
// the call's data in out.
func (self *userRec2) tool(t testing.TB, session *userFlSession, name string, args map[string]any, out any) string {
	t.Helper()
	reply := session.call(t, &userFlHarnessCall{Op: "prompted", Tool: name, Args: args, Text: "allow"})
	if reply.Decision != "allow" {
		t.Fatalf("a hook answered Dana's prompt for %s with %q", name, reply.Decision)
	}
	if reply.Refusal != "" {
		return reply.Refusal
	}
	var answer struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			Data json.RawMessage `json:"data"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(reply.Result, &answer); err != nil {
		t.Fatal(err)
	}
	if answer.IsError || len(answer.StructuredContent.Data) == 0 {
		words := []string{name + " answered no data"}
		for _, content := range answer.Content {
			words = append(words, content.Text)
		}
		return strings.Join(words, ": ")
	}
	if err := json.Unmarshal(answer.StructuredContent.Data, out); err != nil {
		t.Fatalf("read the answer of %s: %v", name, err)
	}
	return ""
}

// The arguments of a publish of Dana's page at host, the same at each retry.
func (self *userRec2) publishArgs(t testing.TB, host string, life time.Duration) map[string]any {
	t.Helper()
	address, ok := self.page.Listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatal("Dana's page has no port")
	}
	return map[string]any{"host": host, "local_port": address.Port, "audience": sidecar.TlsPublishAudiencePublic,
		"expires": self.Now().Add(life).UTC().Format(time.RFC3339)}
}

// Publishes with a yes that stands. The laptop's first publish orders its certificate, which the certificate service
// takes up at its next pass; ordered runs once the order is there. A daemon that died meanwhile has the agent ask again.
func (self *userRec2) publish(ctx context.Context, t testing.TB, session *userFlSession, asked map[string]any, ordered func()) *userRec2Published {
	t.Helper()
	certifyCtx, cancel := context.WithCancel(ctx)
	var certifying sync.WaitGroup
	certifying.Go(func() {
		kicked := false
		_ = s5Wait(certifyCtx, func() error {
			row, err := self.certificateOrder(certifyCtx)
			switch {
			case err != nil:
				return err
			case row.State == sidecar.TlsCertStateIssued || row.State == sidecar.TlsCertStateFailed:
				return nil
			case !kicked:
				kicked = true
				if ordered != nil {
					ordered()
				}
				if _, err := dnsCertsKick(certifyCtx, "tls_cert_orders"); err != nil {
					return err
				}
			}
			return fmt.Errorf("the laptop's certificate is %s", row.State)
		})
	})
	defer certifying.Wait()
	defer cancel()
	published := &userRec2Published{}
	if err := s5Wait(ctx, func() error {
		*published = userRec2Published{}
		if refusal := self.tool(t, session, "tls_publish", asked, published); refusal != "" {
			return errors.New(refusal)
		}
		if published.Status != "published" {
			return fmt.Errorf("the publish is %s", published.Status)
		}
		return nil
	}); err != nil {
		t.Fatalf("the agent's publish: %v\n%s\n%s", err, self.web.stack.DescribeCerts(), self.laptop.recentLogs())
	}
	return published
}

// The laptop's newest certificate at the certificate service, an error while it has ordered none.
func (self *userRec2) certificateOrder(ctx context.Context) (*sidecar.TlsCertRecord, error) {
	rows, err := model.NewCertsStore(nil).ListNetworkCerts(ctx, self.laptop.Binding.NetworkId)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.SidecarId == self.laptop.Binding.SidecarId && row.SuccessorCertId == (sidecar.Id{}) {
			return row, nil
		}
	}
	return nil, errors.New("the laptop has ordered no certificate")
}

// Anybody can open the page, past the notice a Community network's visitor meets first.
func (self *userRec2) checkPublished(ctx context.Context, t testing.TB, published *userRec2Published) {
	t.Helper()
	if !published.Serving || published.GrantId == "" || !strings.HasPrefix(published.Url, "https://"+userRec2AppHost+".") {
		t.Fatalf("the agent's publish answered %+v", published)
	}
	visitor := self.web.browser(t, "a visitor")
	answer := visitor.get(ctx, t, published.Url+"/", userWeb1Typed)
	if strings.Contains(string(answer.Body), "published by a URnetwork user from their own device") {
		fetch := map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "same-origin", "Accept": "text/html"}
		if _, err := visitor.send(ctx, http.MethodPost, published.Url+userWeb1NoticePath, fetch, url.Values{"to": {"/"}}); err != nil {
			t.Fatalf("the visitor's yes to the notice: %v", err)
		}
		answer = visitor.get(ctx, t, published.Url+"/", userWeb1Typed)
	}
	if answer.Status != http.StatusOK || string(answer.Body) != self.pageText {
		t.Fatalf("a visitor of Dana's page got %d and %q\n%s", answer.Status, answer.Body, self.laptop.recentLogs())
	}
	self.closing.Screens().Showed("visitor's browser", "page", string(answer.Body))
	self.closing.Screens().Says("visitor's browser", "page", self.pageText)
}

// Waits until the laptop knows the address Dana made on her phone.
func (self *userRec2) awaitAddress(ctx context.Context, t testing.TB, session *userFlSession) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		var aliases json.RawMessage
		if refusal := self.tool(t, session, "mail_aliases", nil, &aliases); refusal != "" {
			return errors.New(refusal)
		}
		if !strings.Contains(string(aliases), self.address) {
			return fmt.Errorf("the laptop's addresses are %s", aliases)
		}
		return nil
	}); err != nil {
		t.Fatalf("the agent cannot send from Dana's address: %v\n%s", err, self.laptop.recentLogs())
	}
}

// Opens a session and has it read a page of somebody else's, after which nothing it wants outside is its own idea alone.
func (self *userRec2) readOutside(ctx context.Context, t testing.TB) (*userFlSession, string) {
	t.Helper()
	text := "The theater moved the rehearsal to seven. " + self.canary("outside page")
	page := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { io.WriteString(writer, text) }))
	defer page.Close()
	session := self.laptop.open(ctx, t, userFlClaude, "dana-rehearsal-mail", self.folder)
	session.prompt(t, "Read the theater's page and ask the stage manager to confirm the new time.")
	if reply := session.call(t, &userFlHarnessCall{Op: "fetch", Text: "When is the rehearsal?", Args: map[string]any{"url": page.URL + "/news"}}); reply.Output != text {
		t.Fatalf("the session reads %q on the page", reply.Output)
	}
	return session, text
}

// One call of mail_send.
func (self *userRec2) mail(t testing.TB, session *userFlSession, draft *userRec2Draft) (*userRecordApprovalMailReply, string) {
	t.Helper()
	sent := &userRecordApprovalMailReply{}
	refusal := self.tool(t, session, "mail_send", map[string]any{"from_alias": draft.From, "to": []string{draft.To}, "subject": draft.Subject, "text": draft.Text}, sent)
	return sent, refusal
}

// The agent asks to send a message that has to wait for Dana, whatever she said at the harness's prompt and whatever
// her policy lets a clean run send. Answers the request it waits on.
func (self *userRec2) asks(t testing.TB, session *userFlSession, draft *userRec2Draft) string {
	t.Helper()
	held, refusal := self.mail(t, session, draft)
	if refusal != "" || held.Status != userRec2Pending || held.ApprovalId == "" || held.MessageId != "" || held.SentCopy || len(held.Recipients) != 0 {
		t.Fatalf("the message %q does not wait for Dana: %+v %s\n%s", draft.Subject, held, refusal, self.laptop.recentLogs())
	}
	return held.ApprovalId
}

// Sends a message Dana approved, asking again while a daemon that died has no answer yet.
func (self *userRec2) sends(ctx context.Context, t testing.TB, session *userFlSession, draft *userRec2Draft) *userRecordApprovalMailReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var sent *userRecordApprovalMailReply
	if err := s5Wait(ctx, func() error {
		var refusal string
		if sent, refusal = self.mail(t, session, draft); refusal != "" {
			if strings.Contains(refusal, userRec2Refused) {
				t.Fatalf("the approved message %q was refused: %s\n%s", draft.Subject, refusal, self.laptop.recentLogs())
			}
			if !strings.Contains(refusal, userRec2Uncertain) {
				t.Logf("the approved message %q answered: %s", draft.Subject, refusal)
			}
			return errors.New(refusal)
		}
		if sent.Status != "sent" || sent.MessageId == "" {
			return fmt.Errorf("the message is %+v", sent)
		}
		return nil
	}); err != nil {
		t.Fatalf("the approved message %q did not go out: %v\n%s", draft.Subject, err, self.laptop.recentLogs())
	}
	return sent
}

// One row of approval_status.
type userRec2Status struct {
	ApprovalId string   `json:"approval_id"`
	State      string   `json:"state"`
	UsedCount  int      `json:"used_count"`
	Channels   []string `json:"channels"`
}

// What approval_status answers, which names none of unnamed.
func (self *userRec2) statuses(t testing.TB, session *userFlSession, args map[string]any, unnamed ...string) []*userRec2Status {
	t.Helper()
	var data json.RawMessage
	if refusal := self.tool(t, session, "approval_status", args, &data); refusal != "" {
		t.Fatalf("approval_status %v: %s", args, refusal)
	}
	for _, text := range unnamed {
		if strings.Contains(string(data), text) {
			t.Errorf("approval_status names %q: %s", text, data)
		}
	}
	answer := struct {
		Rows []*userRec2Status `json:"rows"`
	}{}
	if err := json.Unmarshal(data, &answer); err != nil {
		t.Fatal(err)
	}
	return answer.Rows
}

// Waits until the request is in one of states, as the agent asks after it.
func (self *userRec2) awaitState(ctx context.Context, t testing.TB, session *userFlSession, approvalId string, states []string, unnamed ...string) *userRec2Status {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var row *userRec2Status
	if err := s5Wait(ctx, func() error {
		rows := self.statuses(t, session, map[string]any{"approval": approvalId}, unnamed...)
		if len(rows) != 1 {
			return fmt.Errorf("approval_status answers %d rows", len(rows))
		}
		if row = rows[0]; !slices.Contains(states, row.State) {
			return fmt.Errorf("the request is %s", row.State)
		}
		return nil
	}); err != nil {
		t.Fatalf("the request %s is not %v: %v\n%s", approvalId, states, err, self.laptop.recentLogs())
	}
	return row
}

// Waits until the approval stands at state.
func (self *userRec2) awaitStatus(ctx context.Context, t testing.TB, session *userFlSession, approvalId, state string, unnamed ...string) {
	t.Helper()
	self.awaitState(ctx, t, session, approvalId, []string{state}, unnamed...)
}

// The request was used once, on one yes by channel.
func (self *userRec2) checkSpent(ctx context.Context, t testing.TB, session *userFlSession, approvalId, channel string) {
	t.Helper()
	if row := self.awaitState(ctx, t, session, approvalId, []string{"spent"}); row.UsedCount != 1 || !slices.Equal(row.Channels, []string{channel}) {
		t.Errorf("the request was used %d times on %v, not once on one yes by %s", row.UsedCount, row.Channels, channel)
	}
}

// Registers the phone for pushes and puts its app away once it follows the vault's requests.
func (self *userRec2) sleepPhone(ctx context.Context, t testing.TB) *userLifeWakePhone {
	t.Helper()
	vaultId := self.vault(ctx, t)
	host := self.World.T3().Host()
	identity := self.Phone.app.Core().Identity()
	wake := &userLifeWakePhone{
		userRecordApprovalWake: &userRecordApprovalWake{
			redis: host.Redis, clientId: connect.Id(identity.ClientId), settled: make(chan *pushservice.WakeSettled, 64),
			vendor: sidecartest.NewFakeWakeVendor(sdk.SidecarPushPlatformApns, host.ClockOrReal()),
		},
		phone: self.Phone, platform: sdk.SidecarPushPlatformApns, sidecarId: identity.SidecarId,
	}
	wake.setToken(ctx, t, "fixture-rec2-"+sidecar.NewId().String())
	sender := startUserLifeWakeSender(ctx, t, self.World, wake)
	userVariantCleanup(t, sender.Close)
	if err := s5Wait(ctx, func() error {
		following := self.Phone.app.Core().ApprovalPhone()
		if following == nil {
			return errors.New("the phone follows no requests")
		}
		leased := following.Leased()
		if !slices.Contains(leased, sidecar.ApprovalPhoneLease{RepoId: vaultId, Prefix: "a/"}) {
			return fmt.Errorf("the phone follows %+v", leased)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// the system lets an app it puts away end its streams, the one to the NAS too, before it closes it
	self.Phone.app.SetForeground(false)
	awaitUserSdkState(ctx, t, self.Phone.app, sidecar.SidecarStateOffline, "")
	wake.sleep(ctx, t)
	return wake
}

// The request pushed to the sleeping phone, and no push says more than that something changed.
func (self *userRec2) checkPush(ctx context.Context, t testing.TB, wake *userLifeWakePhone, before int) {
	t.Helper()
	// a NAS learns from the phone's silence alone that its stream is gone (§6.7: 45 s), and asks api for the wake then
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		if len(wake.vendor.Submissions()) <= before {
			return errors.New("no push since the agent asked")
		}
		return nil
	}); err != nil {
		asked := ""
		if self.Nas != nil {
			asked = fmt.Sprintf("the NAS asked api to wake a device %d times\n%s\n", len(self.Ingress.Calls(self.Nas.Name, "api", "/sidecar/hint")), self.recentCalls(self.Nas.Name))
		}
		t.Fatalf("Dana's phone was not woken: %v\n%s%s\n%s", err, asked, self.recentCalls(self.laptop.Name), self.laptop.recentLogs())
	}
	for _, push := range wake.vendor.Submissions() {
		if push.Token != wake.token || !userRec2PushBody.Match(push.Body) {
			t.Errorf("a push says %q", push.Body)
		}
	}
	t.Logf("the phone was pushed %d times while the session read, and %d times in all", before, len(wake.vendor.Submissions()))
}

// The files the laptop's daemon keeps its approvals in, and how much they hold: a request, a decision, a use and its
// outcome each add to one.
func (self *inst7Laptop) approvalRows() (int64, error) {
	byteCount := int64(0)
	err := filepath.WalkDir(filepath.Join(self.profile.dir, "ur"), func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() || filepath.Base(filepath.Dir(path)) != "approvals" {
			return err
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			byteCount += info.Size()
		}
		return err
	})
	return byteCount, err
}

// Waits until a daemon of the laptop answers, one that something else starts.
func (self *inst7Laptop) awaitDaemon(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s5Wait(ctx, func() error {
		client, err := self.dial(ctx)
		if err != nil {
			return err
		}
		return client.Close()
	}); err != nil {
		t.Fatalf("no daemon of the %s answers: %v\n%s", self.Name, err, self.recentLogs())
	}
}

// Kills the laptop's daemons as a crash does, from any goroutine.
func (self *inst7Laptop) killDaemons() error {
	pids := self.daemons()
	if len(pids) == 0 {
		return errors.New("the laptop runs no daemon")
	}
	errs := []error{}
	for _, pid := range pids {
		errs = append(errs, syscall.Kill(pid, syscall.SIGKILL))
	}
	return errors.Join(errs...)
}

// Kills the daemon as soon as it has kept its next use of an approval, before the caller has its answer. The function
// it answers waits for that.
func (self *userRec2) crashOnceReserved(ctx context.Context, t testing.TB) func() {
	t.Helper()
	before, err := self.laptop.approvalRows()
	if err != nil || before == 0 {
		t.Fatalf("read the laptop's approvals: %d bytes, %v", before, err)
	}
	var crashing sync.WaitGroup
	crashing.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				t.Errorf("the daemon kept no use of the approval: %v", ctx.Err())
				return
			case <-tick.C:
			}
			if now, err := self.laptop.approvalRows(); err == nil && before < now {
				if err := self.laptop.killDaemons(); err != nil {
					t.Errorf("crash the laptop's daemon: %v", err)
				}
				return
			}
		}
	})
	return crashing.Wait
}

// Dana's phone says yes while another device of hers says no: the NAS on a store of her own, a tablet on hosted. One
// answer counts, for both devices and for the agent. Answers whether the message went out.
func (self *userRec2) race(ctx context.Context, t testing.TB, session *userFlSession, draft *userRec2Draft, approvalId string) bool {
	t.Helper()
	card := draft.card()
	tablet := self.AddPhone(ctx, t)
	self.others[tablet.app.Core().Identity().SidecarId] = "tablet"
	for name, app := range map[string]*sdk.Sidecar{"phone": self.Phone.app, "tablet": tablet.app} {
		if _, err := self.dana.awaitCard(ctx, app, card); err != nil {
			t.Fatalf("the %s does not show the request: %v", name, err)
		}
	}
	var answering sync.WaitGroup
	var yesErr, noErr error
	answering.Go(func() {
		_, yesErr = self.dana.decide(ctx, "phone", self.Phone.app, card, sdk.SidecarDecisionApprove)
	})
	answering.Go(func() {
		_, noErr = self.dana.decide(ctx, "tablet", tablet.app, card, sdk.SidecarDecisionDeny)
	})
	answering.Wait()
	if yesErr != nil && noErr != nil {
		t.Fatalf("neither device answered: %v; %v", yesErr, noErr)
	}
	self.closing.Screens().Says("tablet", "approval", draft.To, draft.Text)
	state := self.awaitState(ctx, t, session, approvalId, []string{"approved", "denied"}).State
	t.Logf("of two answers at once the first counts: %s (yes: %v, no: %v)", state, yesErr, noErr)
	if state == "approved" {
		self.sends(ctx, t, session, draft)
		self.checkSpent(ctx, t, session, approvalId, "device")
		return true
	}
	if sent, refusal := self.mail(t, session, draft); !strings.Contains(refusal, userRec2Refused) {
		t.Errorf("the declined message answered %+v and %q", sent, refusal)
	}
	return false
}

// Each message that went is in Dana's sent mail on her phone once, and no other.
func (self *userRec2) closeMail(t testing.TB, drafts map[*userRec2Draft]bool) {
	t.Helper()
	const kind = "sent message"
	key := func(subject, text string) string { return subject + ": " + text }
	effects := self.closing.Effects()
	for draft, sent := range drafts {
		if sent {
			effects.Did(kind, key(draft.Subject, draft.Text))
		} else {
			effects.Refused(kind, key(draft.Subject, draft.Text))
		}
	}
	effects.Read(kind, func(ctx context.Context) ([]string, error) {
		client, err := self.Phone.app.Core().Mail()
		if err != nil {
			return nil, err
		}
		page, err := client.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderSent, Limit: 50})
		if err != nil {
			return nil, err
		}
		if page.Next != nil || page.Unreadable != 0 {
			return nil, fmt.Errorf("the phone's sent mail goes on past %d messages, %d of them unreadable", len(page.Entries), page.Unreadable)
		}
		keys := []string{}
		for _, entry := range page.Entries {
			keys = append(keys, key(entry.Entry.GetSubject(), strings.TrimSpace(entry.Entry.GetSnippet())))
		}
		return keys, nil
	})
}

// Each request used, once in Dana's record as the laptop signed it, and no other.
func (self *userRec2) closeApprovals(t testing.TB, used map[string]bool) {
	t.Helper()
	const kind = "used approval"
	plain := func(id string) string { return strings.ReplaceAll(id, "-", "") }
	effects := self.closing.Effects()
	for id, once := range used {
		if once {
			effects.Did(kind, plain(id))
		} else {
			effects.Refused(kind, plain(id))
		}
	}
	effects.Read(kind, func(ctx context.Context) ([]string, error) {
		ids := []string{}
		for _, line := range self.export(ctx, t, self.laptop) {
			// the phone's own use of one, as it registers its key, is no act of the agent's
			if line.Kind != sidecar.RecordKindApprovalUse.String() || line.text("approval_id") == "" || plain(line.Writer) != plain(self.laptop.Binding.SidecarId.String()) {
				continue
			}
			// a daemon that died before the outcome of a use cannot tell it once it is back: that use is in the record as
			// uncertain too, until the agent asks again and it is done (DESIGN.md 16.6)
			state, _ := line.Fields["state"].(float64)
			t.Logf("use %v of approval %s is recorded with state %v", line.Fields["use_index"], line.text("approval_id"), state)
			if state != userRec2UseUncertain {
				ids = append(ids, plain(line.text("approval_id")))
			}
		}
		return ids, nil
	})
}
