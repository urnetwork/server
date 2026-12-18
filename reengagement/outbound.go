// SPDX-License-Identifier: MPL-2.0

package reengagement

// The outbound stream (QD-1482; mmm/outbound/PLAN.md §3 to §5, decisions in
// §7): the third stream the owner chose for the two outbound campaigns
// (Q-OB-2: "Third re-engagement stream"), beside lapsed, never_activated,
// fix, winback and trial, under reengagement.yml `streams.outbound` (absent
// is off) and its `outbound` section.
//
//   - The Team and CLI launch (§3): team_1_launch at the launch to readers
//     likely at work (Q-OB-3), whose six one-tap answers (Q-OB-14) are token
//     links that save nothing when opened (outbound-answer-links saves an
//     answer on a button press, onto the episode's reason and reason_at);
//     team_2_follow 7 days later to readers with no team, in the version the
//     answer picks (Files we share, Something else and no answer get the
//     general one); team_3_reply 14 days after the launch to readers who
//     tapped an answer and still have no team, only while team_2_follow's
//     complaint rate stays under its own line (Q-OB-6).
//   - The Burner and Bot relaunch (§4): relaunch_1_burner, once Burner's
//     release has reached the reader's platform, to readers with no
//     connection in 31 days or more, then relaunch_2_bot 7 days later, once
//     Bot's has, in waves by how long the reader has been lapsed (under 12
//     months, then 12 to 24, then over 24).
//
// One episode a network, as the engine keeps it (network_reengagement), its
// steps short flow steps the token knows (onboarding.StepTm1 and the rest).
// Each step's version is off until its switch is on with a person's
// confirmation of its manifest's `needs` recorded beside it (§5); a switch
// without a confirmation sends nothing and logs that it would have
// (Decision.UnconfirmedVariant). The answer is read only by this stream's
// follow-up step, never by another campaign (Q-OB-4). Each campaign's
// randomized holdout (Team 10%, the relaunch 20%) is an experiment on the
// surface reengagement.outbound, its holdout arm run as virtual sends on the
// same clock (ActionVirtual). Pure, as the rest of the engine: the
// controller loads the facts (controller/reengagement_outbound_controller.go).

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server/onboarding"
)

// The stream of the outbound campaigns.
const StreamOutbound = "outbound"

// The stream's two campaigns.
const (
	// the Team and CLI launch (§3)
	OutboundCampaignTeam = "team"
	// the Burner and Bot relaunch for lapsed readers (§4)
	OutboundCampaignRelaunch = "relaunch"
)

// The campaigns in the order a scan opens them: the
// relaunch goes after the Team launch email (§4).
func OutboundCampaigns() []string {
	return []string{OutboundCampaignTeam, OutboundCampaignRelaunch}
}

// The stream's steps, as the tokens and events carry them.
const (
	StepTeamLaunch     = onboarding.StepTm1
	StepTeamFollow     = onboarding.StepTm2
	StepTeamReply      = onboarding.StepTm3
	StepRelaunchBurner = onboarding.StepRl1
	StepRelaunchBot    = onboarding.StepRl2
)

// The templates (mmm/outbound/templates/<template>/<variant>), uploaded to
// Brevo as outbound/<template>/<variant>/<locale>, their ids kept in
// reengagement.yml `outbound.brevo.templates`.
const (
	TemplateTeamLaunch     = "team_1_launch"
	TemplateTeamFollow     = "team_2_follow"
	TemplateTeamReply      = "team_3_reply"
	TemplateRelaunchBurner = "relaunch_1_burner"
	TemplateRelaunchBot    = "relaunch_2_bot"
)

// Team follow-up versions. The labs version also has a separate reply.
const (
	VariantOps      = "ops"
	VariantDev      = "dev"
	VariantProduct  = "product"
	VariantGeneral  = "general"
	VariantSecurity = "security"
	VariantLabs     = "labs"
)

// The template a step sends, or "" for a step that is
// not the stream's.
func OutboundStepTemplate(step string) string {
	switch step {
	case StepTeamLaunch:
		return TemplateTeamLaunch
	case StepTeamFollow:
		return TemplateTeamFollow
	case StepTeamReply:
		return TemplateTeamReply
	case StepRelaunchBurner:
		return TemplateRelaunchBurner
	case StepRelaunchBot:
		return TemplateRelaunchBot
	}
	return ""
}

// The campaign a step belongs to, or "".
func OutboundStepCampaign(step string) string {
	switch step {
	case StepTeamLaunch, StepTeamFollow, StepTeamReply:
		return OutboundCampaignTeam
	case StepRelaunchBurner, StepRelaunchBot:
		return OutboundCampaignRelaunch
	}
	return ""
}

// The step a campaign's episodes open with, or "".
func OutboundFirstStep(campaign string) string {
	switch campaign {
	case OutboundCampaignTeam:
		return StepTeamLaunch
	case OutboundCampaignRelaunch:
		return StepRelaunchBurner
	}
	return ""
}

// A template's versions, one manifest each.
func OutboundTemplateVariants(template string) []string {
	switch template {
	case TemplateTeamLaunch:
		return []string{VariantDefault}
	case TemplateTeamReply:
		return []string{VariantDefault, VariantLabs}
	case TemplateTeamFollow:
		return []string{VariantOps, VariantDev, VariantProduct, VariantGeneral, VariantSecurity, VariantLabs}
	case TemplateRelaunchBurner, TemplateRelaunchBot:
		return []string{VariantLapsed}
	}
	return nil
}

// Whether template is one of the stream's.
func IsOutboundTemplate(template string) bool {
	return 0 < len(OutboundTemplateVariants(template))
}

// ----- the one-tap answers (Q-OB-14) -----

// The answers from both team_1_launch manifests, as their
// links carry them (https://ur.io/f/<token>?job=<answer>, the manifest's
// job_url_*).
const (
	// My machines
	AnswerMachines = "machines"
	// A service on my own domain
	AnswerDomain = "domain"
	// My AI agents
	AnswerAgents = "agents"
	// Files we share
	AnswerFiles = "files"
	// Checking it for security
	AnswerSecurity = "security"
	// Something else
	AnswerOther = "other"
	AnswerBill  = "bill"
	AnswerLabs  = "labs"
)

// A signed launch's choices, in email order. An unknown version permits none.
func LaunchAnswers(version string) []string {
	switch version {
	case "":
		return []string{AnswerMachines, AnswerDomain, AnswerAgents, AnswerFiles, AnswerSecurity, AnswerOther}
	case onboarding.TeamAnswerVersion:
		return []string{AnswerBill, AnswerAgents, AnswerDomain, AnswerMachines, AnswerSecurity, AnswerLabs, AnswerOther}
	}
	return nil
}

// All stored choices, including earlier campaigns, for reporting and validation.
func OutboundAnswers() []string {
	return append(LaunchAnswers(""), AnswerBill, AnswerLabs)
}

// Whether the launch that minted the link offered this answer.
func IsLaunchAnswer(version string, answer string) bool {
	return slices.Contains(LaunchAnswers(version), answer)
}

// Whether a saved answer is known to either campaign.
func IsOutboundAnswer(answer string) bool {
	return slices.Contains(OutboundAnswers(), answer)
}

// The English words that identify a saved answer in a call request.
func OutboundAnswerWords(version string, answer string) string {
	if !IsLaunchAnswer(version, answer) {
		return ""
	}
	if version == onboarding.TeamAnswerVersion {
		switch answer {
		case AnswerBill:
			return "My AI bill"
		case AnswerAgents:
			return "Agents that get stuck"
		case AnswerDomain:
			return "Getting my work online"
		case AnswerMachines:
			return "Reaching my machines"
		case AnswerSecurity:
			return "Keeping our data private"
		case AnswerLabs:
			return "Frontier labs taking our IP"
		}
	}
	switch answer {
	case AnswerMachines:
		return "My machines"
	case AnswerDomain:
		return "A service on my own domain"
	case AnswerAgents:
		return "My AI agents"
	case AnswerFiles:
		return "Files we share"
	case AnswerSecurity:
		return "Checking it for security"
	case AnswerOther:
		return "Something else"
	}
	return ""
}

// The team_2_follow version an answer picks (§3's table):
// My machines the IT and operations version, A service on my own domain the
// developers', My AI agents the product one, Checking it for security the
// security one, and Files we share, Something else or no answer the general
// one.
func OutboundFollowUp(answer string) string {
	switch answer {
	case AnswerMachines:
		return VariantOps
	case AnswerDomain:
		return VariantDev
	case AnswerAgents:
		return VariantProduct
	case AnswerLabs:
		return VariantLabs
	case AnswerSecurity:
		return VariantSecurity
	}
	return VariantGeneral
}

// ----- exits -----

// The stream's own exits, besides the shared ones (no email, network deleted,
// opt-out, suppressed, the mail policy's, complained, bounced, onboarding
// active, capped, done).
const (
	// the reader has a team now: the campaign is for readers with none
	ExitHasTeam = "has_team"
	// team_3_reply goes only to a reader who tapped an answer
	ExitNoAnswer = "no_answer"
	// team_2_follow's complaint rate passed team_3_reply's line (Q-OB-6)
	ExitReplyComplaints = "reply_complaints"
	// the step's product did not reach the reader's platform within its wait
	ExitNotReleased = "not_released"
	// the campaign's first step was switched off after the episode opened
	ExitStepOff = "step_off"
	// the campaign's first step lost its confirmation after the episode
	// opened: nothing is sent, and the controller logs what would have been
	ExitStepUnconfirmed = "step_unconfirmed"
)

// ----- settings -----

// OutboundCampaignSettings are one campaign's tunables. reengagement.yml's
// `outbound.team` and `outbound.relaunch` lay the owner's values over them
// (model.ReengagementConfig.OutboundSettings).
type OutboundCampaignSettings struct {
	// The least share, in percent, of the campaign's experiment its holdout
	// arm must hold: Team 10 (§3), the relaunch 20 (§4). A scan opens nothing
	// while the running experiment holds out less, so no wave goes without
	// its holdout. Non-positive takes any experiment with a holdout arm.
	MinHoldoutPercent float64
	// The most episodes one scan opens, a day's wave: small enough that the
	// first days' complaints and answers are read before the rest are
	// mailed (§3). Non-positive opens none.
	DailyBatch int
	// The complaint rate past which the campaign opens no more episodes
	// (spam reports of a wave's sends): Team 0.08%, the house line; the
	// relaunch 0.1%, where §4 pauses a wave. Non-positive stops at the first
	// complaint.
	StopLine float64
	// Days after the episode start that team_2_follow goes (7).
	FollowAfterDays int
	// Days after the episode start that team_3_reply goes, 14 after the
	// launch.
	ReplyAfterDays int
	// team_3_reply goes only while team_2_follow's complaint rate stays at or
	// under this line, half the stop line (Q-OB-6: "only while step 2's
	// complaints stay well under the stop line"). Non-positive stops it at
	// the first complaint.
	ReplyComplaintLine float64
	// Days without a connection that make a reader lapsed (31, §4).
	LapsedDays int
	// The lapse ages, in months, that separate the relaunch's waves: under
	// 12, then 12 to 24, then over 24 (§4: Yahoo closes accounts after 12
	// months of inactivity and Gmail after 24).
	BandMonths []int
	// Days a band waits after the band before it last opened an episode, so
	// that band's complaints are read before an older one is mailed.
	BandGapDays int
	// Days after the episode start that relaunch_2_bot goes (7).
	BotAfterDays int
	// How many days past its own day a relaunch step waits for its product
	// to reach the reader's platform before the episode ends without it.
	ReleaseWaitDays int
	// The relaunch waives the 180-day cooldown once for this news (Q-OB-11:
	// "the 180-day gap waived once"). Off unless reengagement.yml turns it
	// on. The Team launch is news, not a re-engagement, and is not held by
	// the cooldown.
	WaiveCooldown bool
	// Whether the relaunch mails readers with no connection on record: the
	// connect.day history starts in mid-September 2026, and RE's decision 4
	// left that legacy backlog unmailed ("No stream mails it"), while §4's
	// waves past 12 months can hold only such readers today. Off until the
	// owner answers outbound-stream-relaunch-legacy. On, a legacy reader's
	// lapse is bounded by its account's age, so it falls in no earlier wave
	// than its lapse.
	LegacyReaders bool
}

// The stream's tunables (QD-702).
type OutboundSettings struct {
	Team     *OutboundCampaignSettings
	Relaunch *OutboundCampaignSettings
	// Consumer mail providers' domains: an address outside them is at a
	// company domain (Q-OB-3: "any domain outside a list of consumer mail
	// providers, kept with the stream's eligibility code"). A domain matches
	// itself and its subdomains.
	ConsumerDomains []string
	// Gmail's own domains, whose messages the Gmail limit counts.
	GmailDomains []string
	// The most of the stream's messages a day to Gmail's own domains: under
	// the house's 5,000 (§3, RE/PLAN.md), with room for the other programs'
	// mail that day. Non-positive sends none there.
	GmailDailyLimit int
	// The device specs the ur CLI registers its devices with (sidecar's
	// identity_enroll.go and cli/bridge_host.go), matched whole and without
	// case: a device with one is a CLI client (Q-OB-3).
	CliDeviceSpecs []string
	// How long a send's landing and answer links stay good: past the
	// campaign's last step, so a late answer still resolves.
	TokenTtl time.Duration
	// A complaint rate is judged from this many sends of a wave on (a few
	// sends cannot carry a rate). team_3_reply's line judges every send.
	StopMinSends int
	// The candidate pages a scan reads, and their size: bounds on the work a
	// scan examines (the network table read in network id order).
	ScanPageSize int
	ScanMaxPages int
	// The most episode starts and device specs a scan reads of one network.
	HistoryLimit int
	// How far back the stop lines read the campaigns' waves, and the reply
	// line team_2_follow's sends: past a campaign's whole run.
	StopLookback time.Duration
	// How long a read of Brevo's complaint counts is reused before it is
	// read again.
	ComplaintCacheTtl time.Duration
	// The least wait before a step that could not read a fact it needs (the
	// team store, Brevo's counts, a release) runs again; the engine's backoff
	// doubles from there to a day.
	RetryMinWait time.Duration
	// The call invite on team_1_launch's answer page (outbound_call.go).
	Call *OutboundCallSettings
}

// DefaultOutboundTeamSettings are the Team launch's: a 10% holdout, waves of
// 1,000, the house complaint line of 0.08%, the follow-up on day 7, the reply
// on day 14 only while the follow-up's complaints stay under 0.04%.
func DefaultOutboundTeamSettings() *OutboundCampaignSettings {
	return &OutboundCampaignSettings{
		MinHoldoutPercent:  10,
		DailyBatch:         1000,
		StopLine:           0.0008,
		FollowAfterDays:    7,
		ReplyAfterDays:     14,
		ReplyComplaintLine: 0.0004,
		LapsedDays:         31,
		BandMonths:         []int{12, 24},
		BandGapDays:        2,
		BotAfterDays:       7,
		ReleaseWaitDays:    30,
	}
}

// DefaultOutboundRelaunchSettings are the relaunch's: a 20% holdout, waves of
// 1,000 with a pause near 0.1% complaints, lapse bands at 12 and 24 months
// two days apart, Bot 7 days after Burner, each waiting up to 30 days for its
// release.
func DefaultOutboundRelaunchSettings() *OutboundCampaignSettings {
	return &OutboundCampaignSettings{
		MinHoldoutPercent:  20,
		DailyBatch:         1000,
		StopLine:           0.001,
		FollowAfterDays:    7,
		ReplyAfterDays:     14,
		ReplyComplaintLine: 0.0005,
		LapsedDays:         31,
		BandMonths:         []int{12, 24},
		BandGapDays:        2,
		BotAfterDays:       7,
		ReleaseWaitDays:    30,
	}
}

// The stream's defaults. Each call returns its
// own copy.
func DefaultOutboundSettings() *OutboundSettings {
	return &OutboundSettings{
		Team:              DefaultOutboundTeamSettings(),
		Relaunch:          DefaultOutboundRelaunchSettings(),
		ConsumerDomains:   DefaultOutboundConsumerDomains(),
		GmailDomains:      []string{"gmail.com", "googlemail.com"},
		GmailDailyLimit:   4500,
		CliDeviceSpecs:    []string{"ur", "ur-bridge"},
		TokenTtl:          45 * 24 * time.Hour,
		StopMinSends:      100,
		ScanPageSize:      1000,
		ScanMaxPages:      500,
		HistoryLimit:      100,
		StopLookback:      90 * 24 * time.Hour,
		ComplaintCacheTtl: 10 * time.Minute,
		RetryMinWait:      time.Hour,
		Call:              DefaultOutboundCallSettings(),
	}
}

// The consumer mail providers' domains the
// Team audience leaves out (Q-OB-3): the big webmail providers in every
// region the list reaches, the private mail services, the ISPs' mailboxes,
// and Apple's relay addresses. Each call returns its own list.
func DefaultOutboundConsumerDomains() []string {
	return []string{
		// Google, Yahoo, Microsoft, Apple, AOL
		"gmail.com", "googlemail.com",
		"yahoo.com", "yahoo.co.uk", "yahoo.co.jp", "yahoo.co.in", "yahoo.com.br", "yahoo.com.au", "yahoo.ca",
		"yahoo.de", "yahoo.fr", "yahoo.es", "yahoo.it", "ymail.com", "rocketmail.com",
		"hotmail.com", "hotmail.co.uk", "hotmail.fr", "hotmail.de", "hotmail.it", "hotmail.es", "hotmail.com.br",
		"outlook.com", "outlook.fr", "outlook.de", "outlook.es", "outlook.com.br", "live.com", "live.co.uk",
		"live.fr", "msn.com", "passport.com",
		"icloud.com", "me.com", "mac.com", "privaterelay.appleid.com",
		"aol.com", "aim.com",
		// private and independent mail services
		"proton.me", "protonmail.com", "protonmail.ch", "pm.me", "tutanota.com", "tutanota.de", "tutamail.com",
		"tuta.io", "tuta.com", "fastmail.com", "fastmail.fm", "hey.com", "duck.com", "mailbox.org", "posteo.de",
		"posteo.net", "zoho.com", "zohomail.com", "mail.com", "gmx.com", "gmx.de", "gmx.net", "gmx.at", "gmx.ch",
		"web.de", "hushmail.com", "runbox.com", "disroot.org", "riseup.net", "cock.li", "skiff.com",
		// Russia, China, Korea, Japan, India
		"mail.ru", "inbox.ru", "list.ru", "bk.ru", "yandex.ru", "yandex.com", "ya.ru", "rambler.ru",
		"qq.com", "163.com", "126.com", "yeah.net", "sina.com", "sina.cn", "sohu.com", "aliyun.com", "139.com",
		"naver.com", "daum.net", "hanmail.net", "nate.com", "docomo.ne.jp", "ezweb.ne.jp", "softbank.ne.jp",
		"rediffmail.com",
		// Europe's national providers and ISPs
		"laposte.net", "orange.fr", "wanadoo.fr", "free.fr", "sfr.fr", "neuf.fr", "bbox.fr", "libero.it",
		"virgilio.it", "tiscali.it", "alice.it", "t-online.de", "freenet.de", "arcor.de", "seznam.cz",
		"centrum.cz", "wp.pl", "o2.pl", "interia.pl", "onet.pl", "op.pl", "abv.bg", "ukr.net", "telenet.be",
		"skynet.be", "ziggo.nl", "kpnmail.nl", "planet.nl", "home.nl", "btinternet.com", "sky.com",
		"virginmedia.com", "talktalk.net", "ntlworld.com", "bluewin.ch", "sapo.pt",
		// the Americas and Oceania's ISPs
		"comcast.net", "verizon.net", "att.net", "sbcglobal.net", "bellsouth.net", "cox.net", "charter.net",
		"earthlink.net", "optonline.net", "frontier.com", "windstream.net", "shaw.ca", "rogers.com",
		"sympatico.ca", "videotron.ca", "uol.com.br", "bol.com.br", "terra.com.br", "ig.com.br",
		"bigpond.com", "optusnet.com.au", "xtra.co.nz",
	}
}

// The settings of a campaign, or nil.
func (self *OutboundSettings) Campaign(campaign string) *OutboundCampaignSettings {
	switch campaign {
	case OutboundCampaignTeam:
		return self.Team
	case OutboundCampaignRelaunch:
		return self.Relaunch
	}
	return nil
}

// ----- the audience -----

// The lower-case domain of an address, or "".
func EmailDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(email[at+1:])), ".")
}

// Whether domain is one of domains or a subdomain of one.
func DomainIn(domain string, domains []string) bool {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if domain == "" {
		return false
	}
	for _, d := range domains {
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		if d == "" {
			continue
		}
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// Whether an address is at a company domain: one with a
// domain outside the consumer providers' (Q-OB-3).
func CompanyAddress(email string, consumerDomains []string) bool {
	domain := EmailDomain(email)
	return domain != "" && !DomainIn(domain, consumerDomains)
}

// Whether an address is at one of Gmail's own domains,
// whose daily messages the Gmail limit counts.
func GmailAddress(email string, gmailDomains []string) bool {
	return DomainIn(EmailDomain(email), gmailDomains)
}

// Whether a device spec is the ur CLI's.
func CliDeviceSpec(spec string, cliDeviceSpecs []string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return false
	}
	for _, cli := range cliDeviceSpecs {
		if strings.EqualFold(spec, strings.TrimSpace(cli)) {
			return true
		}
	}
	return false
}

// Whether an event platform is a desktop's.
func DesktopPlatform(platform string) bool {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "macos", "windows", "linux":
		return true
	}
	return false
}

// Whether a reader is likely at work, the Team
// launch's audience (Q-OB-3, "Readers likely at work"): a desktop or CLI
// client, an email at a company domain, or Pro. A phone-only reader on a
// consumer mail domain is left out; they see Team in the app's Account tab.
func OutboundAtWork(desktopOrCli bool, email string, pro bool, consumerDomains []string) bool {
	return desktopOrCli || pro || CompanyAddress(email, consumerDomains)
}

// Whether a reader whose last connection was at
// lastConnect (nil: none on record) has gone lapsedDays without one at now.
func OutboundLapsed(lastConnect *time.Time, now time.Time, lapsedDays int) bool {
	if lastConnect == nil {
		return true
	}
	return !now.Before(lastConnect.Add(time.Duration(lapsedDays) * 24 * time.Hour))
}

// The relaunch wave a reader's lapse belongs to: 0 for a
// last activity less than bandMonths[0] months before now, 1 for less than
// bandMonths[1], and len(bandMonths) past the last. lastActivity is the last
// connection on record, else the network's creation, which bounds the lapse
// from above, so a reader is never mailed in an earlier wave than its lapse.
func OutboundLapseBand(lastActivity time.Time, now time.Time, bandMonths []int) int {
	for i, months := range bandMonths {
		if now.AddDate(0, -months, 0).Before(lastActivity) {
			return i
		}
	}
	return len(bandMonths)
}

// Whether complaints of sends pass line:
// at least minSends sends (and at least one), and a complaint rate over line.
func OutboundComplaintsPassLine(sends int, complaints int, line float64, minSends int) bool {
	if sends < max(1, minSends) || complaints <= 0 {
		return false
	}
	if line <= 0 || math.IsNaN(line) {
		return true
	}
	return line*float64(sends) < float64(complaints)
}

// The wave an episode belongs to: the UTC day it opened.
func OutboundWaveDay(startedAt time.Time) time.Time {
	t := startedAt.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// OutboundWaveTag is the Brevo tag on every send of a campaign's wave, under
// which Brevo counts the wave's spam reports, its anonymous ones included
// (Brevo's anonymous tracking names no recipient, so no network records
// them): outbound_<campaign>_<yyyymmdd>.
func OutboundWaveTag(campaign string, waveDay time.Time) string {
	return "outbound_" + campaign + "_" + OutboundWaveDay(waveDay).Format("20060102")
}

// When a product reaches a platform, and whether it has a date: its release
// dates by platform, "*" standing for every platform without its own. An
// unknown platform has it only from a "*" date.
func OutboundReleaseAt(released map[string]time.Time, platform string) (at time.Time, ok bool) {
	at, ok = released[strings.ToLower(strings.TrimSpace(platform))]
	if !ok || platform == "" {
		at, ok = released["*"]
	}
	return at, ok
}

// Whether a product reached a platform by now (OutboundReleaseAt).
func OutboundReleased(released map[string]time.Time, platform string, now time.Time) bool {
	at, ok := OutboundReleaseAt(released, platform)
	return ok && !now.Before(at)
}

// ----- the decision -----

// One template version's switch as the step reads it.
type OutboundStepState struct {
	// reengagement.yml turned it on
	On bool
	// a person's confirmation of the version's manifest `needs` is recorded
	// beside the switch (who and when)
	Confirmed bool
	// the version has an uploaded Brevo template
	TemplateReady bool
}

// Whether the version may be sent: on, confirmed and uploaded.
func (self OutboundStepState) Live() bool {
	return self.On && self.Confirmed && self.TemplateReady
}

// Whether the version's switch is on without a confirmation:
// it sends nothing, and the controller logs that it would have.
func (self OutboundStepState) Unconfirmed() bool {
	return self.On && !self.Confirmed
}

// The outbound stream's own facts, loaded at the step.
type OutboundFacts struct {
	Settings *OutboundSettings
	// the switch of each version of the step's template
	Versions map[string]OutboundStepState
	// whether the reader has a team now (TEAM's model), and whether the team
	// store could answer: a store that cannot answer skips the step and
	// retries, never mails
	TeamKnown bool
	HasTeam   bool
	// the reader's one-tap answer (the episode's reason), read only here
	Answer string
	// team_2_follow's complaint rate against team_3_reply's line, and whether
	// the counts could be read
	ReplyComplaintsKnown bool
	ReplyComplaintsOver  bool
	// the step's product has reached the reader's platform (relaunch), and
	// whether the step waited for it past its ReleaseWaitDays
	Released        bool
	ReleaseWaitOver bool
}

// The stream's global exit, or "": the shared exits in
// the shared order, except Pro (Pro readers are in the Team audience, and the
// relaunch is a reason to stay on Pro).
func outboundGlobalExit(f Facts) string {
	switch {
	case !f.HasEmail:
		return ExitNoEmail
	case !f.NetworkExists:
		return ExitNetworkDeleted
	case !f.ProductUpdates:
		return ExitOptOut
	case f.Suppressed:
		return ExitSuppressed
	case f.PolicyExit != "":
		return f.PolicyExit
	case f.Complained:
		return ExitComplained
	case f.Bounced:
		return ExitBounced
	case f.OnboardingActive:
		return ExitOnboardingActive
	}
	return ""
}

// Applies the outbound stream's rules to one step. Decide
// calls it for every step of an outbound episode. The same rules hold for
// both arms: a holdout network's step is a virtual send where a mailed one
// would be sent.
func DecideOutbound(step string, f Facts, s Schedule) Decision {
	s = s.WithDefaults()
	o := f.Outbound
	settings := o.Settings
	if settings == nil {
		settings = DefaultOutboundSettings()
	}
	exit := func(reason string) Decision {
		return Decision{Action: ActionExit, ExitReason: reason}
	}
	if reason := outboundGlobalExit(f); reason != "" {
		return exit(reason)
	}
	if 0 < s.MaxPerYear && s.MaxPerYear <= f.SentLastYear {
		return exit(ExitCapped)
	}
	campaign := OutboundStepCampaign(step)
	c := settings.Campaign(campaign)
	if c == nil {
		return exit(ExitDone)
	}
	template := OutboundStepTemplate(step)
	first := step == OutboundFirstStep(campaign)
	mail := func(variant string, next string, nextDay int) Decision {
		action := ActionSend
		if f.Holdout {
			action = ActionVirtual
		}
		return Decision{Action: action, Template: template, Variant: variant, NextStep: next, NextDay: nextDay}
	}
	retry := Decision{Action: ActionRetry, Template: template, NextStep: step}
	// pick is the version the step sends: want when live, else fallback when
	// live; and the version whose switch stood on without a confirmation, if
	// one did
	pick := func(want string, fallback string) (variant string, unconfirmed string) {
		if o.Versions[want].Live() {
			return want, ""
		}
		if o.Versions[want].Unconfirmed() {
			unconfirmed = want
		}
		if fallback != "" && fallback != want {
			if o.Versions[fallback].Live() {
				return fallback, unconfirmed
			}
			if unconfirmed == "" && o.Versions[fallback].Unconfirmed() {
				unconfirmed = fallback
			}
		}
		return "", unconfirmed
	}
	// a step with no live version: the campaign's first step ends the
	// episode (every later step follows it); a later one is passed
	notLive := func(unconfirmed string, next string, nextDay int) Decision {
		if first {
			reason := ExitStepOff
			if unconfirmed != "" {
				reason = ExitStepUnconfirmed
			}
			return Decision{Action: ActionExit, ExitReason: reason, Template: template, UnconfirmedVariant: unconfirmed}
		}
		return Decision{Action: ActionSkip, Template: template, UnconfirmedVariant: unconfirmed, NextStep: next, NextDay: nextDay}
	}
	released := func() (Decision, bool) {
		if o.Released {
			return Decision{}, false
		}
		if o.ReleaseWaitOver {
			return exit(ExitNotReleased), true
		}
		return retry, true
	}

	switch step {
	case StepTeamLaunch:
		variant, unconfirmed := pick(VariantDefault, "")
		if variant == "" {
			return notLive(unconfirmed, StepTeamFollow, c.FollowAfterDays)
		}
		if !o.TeamKnown {
			return retry
		}
		if o.HasTeam {
			return exit(ExitHasTeam)
		}
		return mail(variant, StepTeamFollow, c.FollowAfterDays)
	case StepTeamFollow:
		fallback := VariantGeneral
		if o.Answer == AnswerLabs {
			fallback = "" // This reader requires the human-only mailbox.
		}
		variant, unconfirmed := pick(OutboundFollowUp(o.Answer), fallback)
		if variant == "" {
			return notLive(unconfirmed, StepTeamReply, c.ReplyAfterDays)
		}
		if !o.TeamKnown {
			return retry
		}
		if o.HasTeam {
			return exit(ExitHasTeam)
		}
		d := mail(variant, StepTeamReply, c.ReplyAfterDays)
		d.UnconfirmedVariant = unconfirmed
		return d
	case StepTeamReply:
		if o.Answer == "" {
			return exit(ExitNoAnswer)
		}
		want := VariantDefault
		if o.Answer == AnswerLabs {
			want = VariantLabs
		}
		variant, unconfirmed := pick(want, "")
		if variant == "" {
			return notLive(unconfirmed, "", 0)
		}
		if !o.TeamKnown {
			return retry
		}
		if o.HasTeam {
			return exit(ExitHasTeam)
		}
		if !o.ReplyComplaintsKnown {
			return retry
		}
		if o.ReplyComplaintsOver {
			return exit(ExitReplyComplaints)
		}
		return mail(variant, "", 0)
	case StepRelaunchBurner:
		variant, unconfirmed := pick(VariantLapsed, "")
		if variant == "" {
			return notLive(unconfirmed, StepRelaunchBot, c.BotAfterDays)
		}
		if d, held := released(); held {
			return d
		}
		return mail(variant, StepRelaunchBot, c.BotAfterDays)
	case StepRelaunchBot:
		variant, unconfirmed := pick(VariantLapsed, "")
		if variant == "" {
			return notLive(unconfirmed, "", 0)
		}
		if d, held := released(); held {
			return d
		}
		return mail(variant, "", 0)
	}
	return exit(ExitDone)
}

// The day after the episode start a step is placed on.
func OutboundStepDay(step string, settings *OutboundSettings) int {
	c := settings.Campaign(OutboundStepCampaign(step))
	if c == nil {
		return 0
	}
	switch step {
	case StepTeamFollow:
		return c.FollowAfterDays
	case StepTeamReply:
		return c.ReplyAfterDays
	case StepRelaunchBot:
		return c.BotAfterDays
	}
	return 0
}

// ----- params -----

// The landing slugs of the stream's buttons (ur.io /o/<slug>?t=<token>): the
// Team page (create a team), the CLI page, Burner and Bot; the security
// version opens the threat model, onboarding's learn. The landing page
// routes by the url's slug; the token keeps connect, a slug the click
// endpoint knows.
const (
	OutboundSlugLabs   = "labs"
	OutboundSlugTeam   = "team"
	OutboundSlugCli    = "cli"
	OutboundSlugBurner = "burner"
	OutboundSlugBot    = "bot"
)

// The landing slug of a template version's button, or ""
// for a version with none.
func OutboundCtaSlug(template string, variant string) string {
	switch template {
	case TemplateTeamFollow:
		switch variant {
		case VariantLabs:
			return OutboundSlugLabs
		case VariantDev:
			return OutboundSlugCli
		case VariantSecurity:
			return onboarding.SlugLearn
		}
		return OutboundSlugTeam
	case TemplateRelaunchBurner:
		return OutboundSlugBurner
	case TemplateRelaunchBot:
		return OutboundSlugBot
	}
	return ""
}

// outboundParams are exactly an outbound template's manifest keys
// (mmm/outbound/templates/<template>/<variant>/manifest.json) besides
// company_line: team_1_launch's answer links, which open the answer page
// and save nothing; a button's link with the reader's token; and the IT and
// operations version's link to the services page, opened on the team type.
func outboundParams(p map[string]string, in ParamsInput) {
	site := strings.TrimRight(in.SiteUrl, "/")
	switch in.Template {
	case TemplateTeamLaunch:
		for _, answer := range LaunchAnswers(onboarding.TeamAnswerVersion) {
			p["job_url_"+answer] = onboarding.FeedbackUrl(in.SiteUrl, in.Token, "job="+answer)
		}
	case TemplateTeamFollow, TemplateRelaunchBurner, TemplateRelaunchBot:
		p["cta_url"] = site + "/o/" + OutboundCtaSlug(in.Template, in.Variant) + "?t=" + in.Token
		if in.Template == TemplateTeamFollow && in.Variant == VariantOps {
			p["services_url"] = site + "/services?type=team&t=" + in.Token
		}
	}
}
