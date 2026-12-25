//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-7 (INTEGRATION.md section 7.5): Ana adds her company's domain in her app, keeps the record it shows her at the
// registrar and verifies it. Cleo takes mail and signs in at the domain, and a visitor opens the app a device of the team
// serves on it. Once Ana's record is gone for seven days, the domain and all it did stop.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam7Domain = "company.team7.example"
	// An admin event of the domain, by its action.
	userTeam7DomainEffect = "domain event"
	// Why a record of a domain that left is still listed: it is the registrar's to remove (DESIGN.md section 15.9.1).
	userTeam7RemoveReason = "remove_delegation"
)

// The whole case. A registrar whose record points elsewhere for some days gets the same claim back. After the seven days
// a second Team can claim the domain and publish from its own device.
func TestE2eUserTeam7(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-7", 2, "")
	closing := newCaseClose(t, "TEAM-7", defaultPebbleCaseCloseSettings("TEAM-7"))
	closing.leaveOut("the case moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("a domain is api's own row, which no signed log records", sidecartest.CaseCheckRecord)
	runUserTeamDomainLifecycle(t, &userTeam7Journey{
		handoff: true, mail: true, ana: &userTeam7Ana{closing: closing}, qualification: qualification,
	})
}

// What a run of the domain's journey holds beside its web path.
type userTeam7Journey struct {
	// The registrar's record points elsewhere and comes back, and a second Team takes the lapsed domain.
	handoff bool
	// Cleo's address at the domain takes mail, and stops with it.
	mail bool
	// Ana acts in her app, and the case ends with the shared close. Set with mail alone.
	ana           *userTeam7Ana
	qualification *userTeamQualification
}

// Ana's side of the case, in her app.
type userTeam7Ana struct {
	closing *caseClose
	stack   *dnsCertsStack
	team    *WorldTeam
	app     *sdk.Sidecar
}

// Lets the schedule's fault meet service here, if the run has one.
func (self *userTeam7Journey) checkpoint(t testing.TB, world *World, service string) {
	t.Helper()
	if self.qualification != nil {
		self.qualification.checkpoint(t, world, service)
	}
}

// The world with the certificate services, which an app reaches too where Ana acts in hers.
func (self *userTeam7Journey) newStack(t testing.TB, settings *dnsCertsSettings) *dnsCertsStack {
	t.Helper()
	blocks := []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
	configure := func(worldSettings *WorldSettings) {
		worldSettings.Blocks = blocks
		if self.mail {
			worldSettings.Blocks = append(worldSettings.Blocks, WorldBlockMxedge)
			worldSettings.Dnssec.ParentZones = append(worldSettings.Dnssec.ParentZones, dns.Fqdn(userTeam7Domain))
		}
	}
	if self.ana == nil {
		worldSettings := DefaultWorldSettings()
		configure(worldSettings)
		return newDnsCertsStackForWorld(t, settings, worldSettings)
	}
	world, _ := newUserSdkWorld(t, self.ana.closing.join, configure, func(worldSettings *WorldSettings) {
		worldSettings.NetworkCount = 0
		hosts := *worldSettings.Hosts
		hosts.CaseTimeout = settings.CaseTimeout
		worldSettings.Hosts = &hosts
	})
	self.ana.stack = startDnsCertsOnWorld(t, settings, world)
	return self.ana.stack
}

// See the file's comment.
func runUserTeamDomainLifecycle(t *testing.T, journey *userTeam7Journey) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		const domain = userTeam7Domain
		const host = "www." + domain
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 2
		settings.PebbleNonceRejectPercent = 0
		timeout := settings.PhaseTimeout
		if journey.ana != nil {
			settings.CaseTimeout = 9 * time.Minute
			timeout = settings.CaseTimeout
		}
		stack := journey.newStack(t, settings)
		world := stack.World
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), timeout)
		defer cancel()

		proof := startUserTeamDomainProof(t, model.NetworkDomainChallengeName(domain))
		model.SetNetworkDomainResolver(proof)
		defer model.SetNetworkDomainResolver(nil)

		grants := []string{settings.DnsAclGrant, settings.TlsAclGrant(time.Now().Add(settings.TlsGrantLife))}
		teamGrants := grants
		var successorGrants []string
		if journey.handoff {
			successorGrants = slices.Clone(grants)
		}
		if journey.mail {
			teamGrants = append(teamGrants, defaultWorldSmokeMailSettings().AclGrants...)
		}
		team := userTeamDomainTeam(t, ctx, world, "ana", teamGrants)
		other := userTeamDomainTeam(t, ctx, world, "bea", successorGrants)
		if journey.handoff {
			checkUserTeamDomainOwner(t, team)
			checkUserTeamDomainOwner(t, other)
		}
		if journey.ana != nil {
			// the DNS API checks the bearers of the edge, of the certs worker and of the monitor
			if err := world.T3().Net().Capture().ExpectCredential("dns_internal_credential", sidecartest.PrivacyClassHandler, WorldBlockDns+" request head"); err != nil {
				t.Fatal(err)
			}
			defer journey.ana.open(ctx, t, team)()
			journey.ana.add(ctx, t)
		}
		args := &model.NetworkDomainArgs{Domain: domain}
		added := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", team.Owner.Root, args)
		again := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", team.Owner.Root, args)
		if added.Error != nil || added.Domain == nil || added.Domain.Verified || added.Domain.Domain != domain ||
			added.Domain.TxtName != model.NetworkDomainChallengeName(domain) || added.Domain.TxtValue == "" ||
			again.Error != nil || again.Domain == nil || again.Domain.TxtValue != added.Domain.TxtValue {
			t.Fatal("the Team API did not return a stable ownership challenge")
		}
		unverified := userTeamDomainCall[sidecar.NetworkDns](t, ctx, world, http.MethodGet, "/network/dns", team.Owner.Root, nil)
		if len(unverified.CustomDomains) != 0 {
			t.Fatal("the DNS console offered a delegation before domain verification")
		}
		if journey.ana != nil {
			proof.publish(journey.ana.record(ctx, t, added.Domain.TxtName, added.Domain.TxtValue))
			journey.ana.verify(ctx, t)
		} else {
			proof.publish(added.Domain.TxtValue)
		}
		verified := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-verify", team.Owner.Root, args)
		if verified.Error != nil || verified.Domain == nil || !verified.Domain.Verified ||
			verified.Domain.VerifyTime == nil || verified.Domain.CheckTime == nil || verified.Domain.FailTime != nil {
			t.Fatal("the ownership verifier did not accept the signed-in Owner's TXT proof")
		}
		stored := model.GetNetworkDomain(ctx, team.NetworkId, domain)
		if stored == nil || stored.VerifyTime == nil || !stored.VerifyTime.Equal(*verified.Domain.VerifyTime) {
			t.Fatal("the verified claim was missing from the durable domain row")
		}

		// A second Team may prepare its challenge during a migration. Publishing
		// both proof values still leaves the existing verified owner in place.
		candidate := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-add", other.Owner.Root, args)
		if candidate.Error != nil || candidate.Domain == nil || candidate.Domain.TxtValue == "" || candidate.Domain.TxtValue == added.Domain.TxtValue {
			t.Fatal("the second Team did not get its own pending challenge")
		}
		proof.publish(added.Domain.TxtValue, candidate.Domain.TxtValue)
		collision := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-verify", other.Owner.Root, args)
		if collision.Error == nil || collision.Error.Message != "Another network has verified this domain." ||
			collision.Domain == nil || collision.Domain.Verified {
			t.Fatal("the incumbent Team's domain was not exclusive")
		}
		withdrawn := userTeamDomainCall[model.NetworkDomainResult](t, ctx, world, http.MethodPost, "/network/domain-remove", other.Owner.Root, args)
		if withdrawn.Error != nil || !withdrawn.Removed {
			t.Fatal("the second Team could not withdraw its own pending claim")
		}
		proof.publish(added.Domain.TxtValue)

		incumbent := publishUserTeamDomainHost(t, ctx, stack, team, domain, host, "ana-host")
		defer incumbent.close()
		// a visitor comes by an edge that has just started, which hears of the host again
		journey.checkpoint(t, world, WorldBlockTlsedge)
		incumbent.visit(t, ctx, stack)
		t.Log("The verified Team domain resolved through its CNAME and served the publishing device's Pebble certificate.")

		claim := &userTeamDomainClaim{team: team, domain: domain, checkedAt: *verified.Domain.CheckTime}
		var mail *userTeamDomainMailWitness
		if journey.handoff {
			cleo, invite := checkUserTeamDomainSignIn(t, ctx, world, team, domain, journey.mail)
			incumbent.visit(t, ctx, stack)
			t.Log("Cleo signed in with the verified Team domain while its Pebble app served the same response and leaf.")
			if journey.mail {
				if journey.ana != nil {
					capture := world.T3().Net().Capture()
					journey.ana.closing.Plant(capture, "a mail's subject", userTeam7MailSubject)
					journey.ana.closing.Plant(capture, "a mail's text", userTeam7MailBody)
				}
				mail = checkUserTeamDomainMail(t, ctx, world, team, cleo, invite, domain)
				if journey.ana != nil {
					// the check above held the message her laptop opened to exactly these
					journey.ana.closing.Screens().Showed("cleo's laptop", "her company mail", userTeam7MailSubject+"\n"+userTeam7MailBody)
					journey.ana.closing.Screens().Says("cleo's laptop", "her company mail", userTeam7MailBody)
				}
			}
			userTeamDomainRecover(t, ctx, stack, proof, claim, incumbent, added.Domain.TxtValue, candidate.Domain.TxtValue)
		}
		var beforeDrop userTeamDomainAuditCursor
		if journey.mail {
			checkUserTeamDomainDnsAvailability(t, ctx, stack, proof, claim, incumbent, added.Domain.TxtValue)
			beforeDrop = userTeamDomainAuditSequence(t, ctx, world, team, userTeamDomainAuditCursor{}, false)
		}
		// the edge that starts again serves the domain from its zone, until the domain lapses there
		journey.checkpoint(t, world, WorldBlockDnsedge)
		var failing func(since time.Time)
		if journey.ana != nil {
			journey.ana.checkMail(ctx, t, proof)
			failing = func(since time.Time) { journey.ana.failing(ctx, t, since) }
		}
		userTeamDomainLapse(t, ctx, world, proof, claim, failing)
		awaitQuotaDowngradeTlsRefusal(t, ctx, world, host, dnsCertsSpkiSha256(incumbent.leaf), []byte(settings.TlsRequest), settings.Tls)
		t.Log("After the seven-day failing run, the domain and host mapping disappeared and the TLS edge refused the host.")
		if journey.mail {
			checkUserTeamDomainLapseConsequences(t, ctx, world, claim, mail, beforeDrop)
		}
		if journey.ana != nil {
			journey.ana.dropped(ctx, t)
		}
		if journey.handoff {
			userTeamDomainHandoff(t, ctx, stack, proof, claim, other, host, candidate.Domain.TxtValue, incumbent)
		}
		if journey.ana != nil {
			journey.ana.closing.finish(ctx, t)
			journey.qualification.finish(t)
		}
	})
}

// A domain as the app's Team screen shows it.
type userTeam7AppDomain struct {
	Domain              string `json:"domain"`
	Verified            bool   `json:"verified"`
	TxtName             string `json:"txt_name"`
	TxtValue            string `json:"txt_value"`
	VerifyMillis        int64  `json:"verify_millis"`
	FailMillis          int64  `json:"fail_millis"`
	AcmeChallengeTarget string `json:"acme_challenge_target"`
}

// One event of the team's log as the app shows it.
type userTeam7AppEvent struct {
	Action    string `json:"action"`
	ActorKind string `json:"actor_kind"`
}

// Ana's phone joins her team, its Team screen signed in as her. Answers what closes it.
func (self *userTeam7Ana) open(ctx context.Context, t testing.TB, team *WorldTeam) func() {
	t.Helper()
	self.team = team
	root := strings.TrimPrefix(team.Owner.Root, "Bearer ")
	space := newUserStart5EntryPhoneSpace(t, self.stack.World)
	phone := openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	space.GetApi().SetByJwt(root)
	phone.app.Team().SetApi(space.GetApi())
	userFindAdmitPhone(ctx, t, team.Owner.Devices()[0], phone.app)
	self.app = phone.app
	return func() {
		phone.close(t)
		space.Close()
	}
}

// The app's request about the domain.
func (self *userTeam7Ana) request() string {
	return fmt.Sprintf(`{"domain":%q}`, userTeam7Domain)
}

// Keeps what was done to the domain, for the case's close.
func (self *userTeam7Ana) did(action string) {
	self.closing.Effects().Did(userTeam7DomainEffect, action)
}

// Ana adds the domain.
func (self *userTeam7Ana) add(_ context.Context, t testing.TB) {
	t.Helper()
	answer, err := self.app.Team().AddDomain(self.request())
	if added := userDecTeamAct(t, "Ana's add of the domain", answer, err); !added.Ok {
		t.Fatalf("Ana's app does not add the domain: %s (%s)", added.Message, added.Code)
	}
	self.did(model.AdminEventActionDomainAdd)
}

// The Team screen, refreshed until its row of the domain is one shows takes. nil stands for no row.
func (self *userTeam7Ana) awaitDomain(ctx context.Context, t testing.TB, what string, shows func(domain *userTeam7AppDomain) bool) (*userTeam7AppDomain, string) {
	t.Helper()
	var domain *userTeam7AppDomain
	var screen string
	userRecoveryWait(ctx, t, "Ana's Team screen to show "+what, func() (bool, error) {
		self.app.Team().Refresh()
		state, err := self.app.Team().State()
		if err != nil {
			return false, err
		}
		shown := &struct {
			Domains []*userTeam7AppDomain `json:"domains"`
		}{}
		if err := json.Unmarshal([]byte(state), shown); err != nil {
			return false, err
		}
		domain, screen = nil, state
		for _, each := range shown.Domains {
			if each.Domain == userTeam7Domain {
				domain = each
			}
		}
		return shows(domain), nil
	})
	return domain, screen
}

// The record the screen tells Ana to keep at her registrar, which is the one the domain is proven by. Its value.
func (self *userTeam7Ana) record(ctx context.Context, t testing.TB, name string, value string) string {
	t.Helper()
	domain, screen := self.awaitDomain(ctx, t, "the domain's record", func(domain *userTeam7AppDomain) bool {
		return domain != nil && domain.TxtValue != ""
	})
	if domain.Verified || domain.TxtName != name || domain.TxtValue != value {
		t.Fatalf("Ana's app shows %+v, not the record %s %s", domain, name, value)
	}
	self.closing.Screens().Showed("ana's phone", "the domain's record", screen)
	self.closing.Screens().Says("ana's phone", "the domain's record", userTeam7Domain, name, value)
	return domain.TxtValue
}

// Ana asks for the check, and the screen shows the domain verified, with the name its certificates are delegated to.
func (self *userTeam7Ana) verify(ctx context.Context, t testing.TB) {
	t.Helper()
	answer, err := self.app.Team().VerifyDomain(self.request())
	if verified := userDecTeamAct(t, "Ana's check of the domain", answer, err); !verified.Ok {
		t.Fatalf("Ana's app does not verify the domain: %s (%s)", verified.Message, verified.Code)
	}
	self.did(model.AdminEventActionDomainVerify)
	self.awaitDomain(ctx, t, "the domain verified", func(domain *userTeam7AppDomain) bool {
		return domain != nil && domain.Verified && domain.VerifyMillis != 0 && domain.FailMillis == 0 && domain.AcmeChallengeTarget != ""
	})
}

// The daily check of mail records covers the domain, as Ana's app then shows. The registrar's TXT record is still
// proof's to answer.
func (self *userTeam7Ana) checkMail(ctx context.Context, t testing.TB, proof *userTeamDomainProof) {
	t.Helper()
	hosts, err := self.stack.World.StartDnsHosts(nil)
	if err != nil {
		t.Fatal(err)
	}
	model.SetNetworkDomainResolver(proof)
	if err := hosts.RunCheck(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	awaitUserMailShopSdkMail(t, ctx, self.app.Core())
	if domain := self.mailDomain(ctx, t); domain == nil || domain.Departed != 0 || domain.Records.Len() == 0 {
		t.Fatalf("Ana's mail screen does not show the verified domain's records: %+v", domain)
	}
}

// The domain as Ana's mail screen lists it, nil for a domain it does not.
func (self *userTeam7Ana) mailDomain(ctx context.Context, t testing.TB) *sdk.SidecarMailDomain {
	t.Helper()
	answers := make(chan *sdk.SidecarMailRecords, 1)
	self.app.GetMail().GetMailRecords(false, userTierPlanRecordsCallback(func(records *sdk.SidecarMailRecords, err error) {
		if err != nil {
			records = &sdk.SidecarMailRecords{Message: err.Error()}
		}
		answers <- records
	}))
	select {
	case <-ctx.Done():
		t.Fatalf("read the mail records in Ana's app: %v", ctx.Err())
	case records := <-answers:
		if !records.Ok {
			t.Fatalf("Ana's app does not read the mail records: %s (%s)", records.Message, records.Code)
		}
		for index := range records.Domains.Len() {
			if domain := records.Domains.Get(index); domain.Domain == userTeam7Domain {
				return domain
			}
		}
	}
	return nil
}

// While the check fails, the screen still shows the domain as the team's, with the day it began to fail.
func (self *userTeam7Ana) failing(ctx context.Context, t testing.TB, since time.Time) {
	t.Helper()
	domain, screen := self.awaitDomain(ctx, t, "the domain's failing check", func(domain *userTeam7AppDomain) bool {
		return domain != nil && domain.FailMillis != 0
	})
	if !domain.Verified || domain.FailMillis != since.UnixMilli() {
		t.Fatalf("Ana's app shows %+v for a check that fails since %s", domain, since)
	}
	self.closing.Screens().Showed("ana's phone", "the failing domain", screen)
	self.closing.Screens().Says("ana's phone", "the failing domain", userTeam7Domain, fmt.Sprintf(`"fail_millis":%d`, since.UnixMilli()))
}

// The domain is dropped: the Team screen lists it no more, the log tells Ana that the network dropped a domain, and her
// mail screen names the domain that left and the records still at her registrar.
func (self *userTeam7Ana) dropped(ctx context.Context, t testing.TB) {
	t.Helper()
	self.did(model.AdminEventActionDomainDrop)
	self.awaitDomain(ctx, t, "no domain", func(domain *userTeam7AppDomain) bool { return domain == nil })

	answer, err := self.app.Team().AdminEvents(`{"after":0,"limit":100}`)
	page := &struct {
		userDecTeamAnswer
		Events []*userTeam7AppEvent `json:"events"`
		More   bool                 `json:"more"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), page) != nil || !page.Ok || page.More {
		t.Fatalf("Ana's app does not read the team's log: %s, %v", answer, err)
	}
	domainEvents := []*userTeam7AppEvent{}
	for _, event := range page.Events {
		if strings.HasPrefix(event.Action, "domain.") {
			domainEvents = append(domainEvents, event)
		}
	}
	if len(domainEvents) == 0 || domainEvents[len(domainEvents)-1].Action != model.AdminEventActionDomainDrop ||
		domainEvents[len(domainEvents)-1].ActorKind != model.AdminEventActorSystem {
		t.Fatalf("the last thing Ana's log says of a domain is not that the network dropped it: %s", answer)
	}
	self.closing.Screens().Showed("ana's phone", "the team's log", answer)
	self.closing.Screens().Says("ana's phone", "the team's log", model.AdminEventActionDomainDrop)
	self.closing.Effects().Read(userTeam7DomainEffect, func(context.Context) ([]string, error) {
		actions := []string{}
		for _, event := range domainEvents {
			actions = append(actions, event.Action)
		}
		return actions, nil
	})

	domain := self.mailDomain(ctx, t)
	if domain == nil || domain.Departed == 0 || domain.Records.Len() == 0 {
		t.Fatalf("Ana's mail screen does not say that the domain left: %+v", domain)
	}
	words := []string{domain.Domain}
	for index := range domain.Records.Len() {
		record := domain.Records.Get(index)
		if record.Reason != userTeam7RemoveReason {
			t.Errorf("Ana's mail screen lists %s %s of the domain that left as %s, %s", record.Type, record.Owner, record.State, record.Reason)
		}
		words = append(words, record.Type+" "+record.Owner)
	}
	self.closing.Screens().Showed("ana's phone", "the domain that left", strings.Join(words, "\n"))
	self.closing.Screens().Says("ana's phone", "the domain that left", userTeam7Domain)
}
