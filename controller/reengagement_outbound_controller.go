// SPDX-License-Identifier: MPL-2.0

package controller

// The outbound stream (QD-1482; server/reengagement/outbound.go): the daily
// scan's part that opens the two campaigns' episodes, the facts their steps
// read that the engine's other streams do not, and Brevo's complaint counts
// behind the stop lines. The episodes then run through the shared step
// (ReengagementStep): every outbound side effect stays behind
// reengagement.yml `enabled`, the stream behind `streams.outbound`, and each
// step's version behind its own switch and a person's confirmation of its
// needs.
//
// A scan opens a campaign's wave only when its first step is live (on,
// confirmed, uploaded) and its experiment runs on reengagement.outbound with
// a holdout at least the campaign's share: at most the campaign's daily
// batch, most recently active first, within the day's Gmail limit, and none
// once a wave's complaint rate (Brevo's spam reports of the wave's tag,
// anonymous ones included) has passed the campaign's stop line. Every scan
// publishes its judgment of each campaign's line, on which the monitor's
// reengagement-outbound signal pages (urnetwork_reengagement_outbound_stopped
// beside the scan's time; SIGNALS.md §2.22e). The relaunch opens its lapse
// bands in turn, one a day at most, each after the one before it has had
// its complaints read. Every reader under the house rules only, and never a
// network in an open episode, a running onboarding sequence or a running
// experiment's holdout of any program.

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
)

var reengagementOutboundScanTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "outbound_scan_total",
	Help:      "Outbound scan outcomes per campaign: opened, dry_run, policy and the gates that held a candidate or the whole campaign back (audience, holdout_elsewhere, recent_mail, has_team, gmail_limit, stopped, no_test and the rest).",
}, []string{"campaign", "result"})

// A scan's judgment of each campaign's stop line, set at every scan in the
// process that ran it (publishOutboundJudgment). The newest judgment across
// processes is the campaign's, which the monitor's reengagement-outbound
// signal reads (server/monitor SIGNALS.md §2.22e).
var reengagementOutboundStopped = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "outbound_stopped",
	Help:      "1 while this process's latest scan held a campaign at its complaint stop line (a wave's complaint rate passed it, so the scan opens no more episodes; the monitor pages on the newest judgment), 0 after any other outcome. Set at every scan beside outbound_judged_timestamp_seconds.",
}, []string{"campaign"})

var reengagementOutboundComplaintsUnread = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "outbound_complaints_unread",
	Help:      "1 while this process's latest scan could not read a campaign's complaint counts from Brevo and so opened none of its episodes, 0 after any other outcome. Set at every scan beside outbound_judged_timestamp_seconds.",
}, []string{"campaign"})

var reengagementOutboundJudgedTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Namespace: "urnetwork",
	Subsystem: "reengagement",
	Name:      "outbound_judged_timestamp_seconds",
	Help:      "When this process's latest scan judged a campaign's stop line, in Unix seconds: the newest across processes is the campaign's judgment.",
}, []string{"campaign"})

func init() {
	prometheus.MustRegister(
		reengagementOutboundScanTotal,
		reengagementOutboundStopped,
		reengagementOutboundComplaintsUnread,
		reengagementOutboundJudgedTimestamp,
	)
}

// Publishes a scan's judgment of a campaign's stop line, whatever held the
// campaign: the stream or its first step off, its experiment, a day's batch
// done or the line itself. A campaign switched off after a stop therefore
// reads under the line at the next scan. The time goes last, so a push
// between the sets carries the new values under the previous time at worst.
func publishOutboundJudgment(campaign string, stopped bool, complaintsUnread bool, now time.Time) {
	stoppedValue, complaintsUnreadValue := 0.0, 0.0
	if stopped {
		stoppedValue = 1
	}
	if complaintsUnread {
		complaintsUnreadValue = 1
	}
	reengagementOutboundStopped.WithLabelValues(campaign).Set(stoppedValue)
	reengagementOutboundComplaintsUnread.WithLabelValues(campaign).Set(complaintsUnreadValue)
	reengagementOutboundJudgedTimestamp.WithLabelValues(campaign).Set(float64(now.Unix()))
}

// What held a campaign or one of its candidates back, as outbound_scan_total
// results. A refusal of the experiment is model.OutboundExperiment*'s.
const (
	outboundScanOpened           = "opened"
	outboundScanDryRun           = "dry_run"
	outboundScanSkipped          = "skipped"
	outboundScanStepOff          = "step_off"
	outboundScanNoTemplate       = "no_template"
	outboundScanBatchDone        = "batch_done"
	outboundScanStopped          = "stopped"
	outboundScanComplaintsUnread = "complaints_unread"
	outboundScanBot              = "bot"
	outboundScanOnboarding       = "onboarding"
	outboundScanAudience         = "audience"
	outboundScanNoDevice         = "no_device"
	outboundScanLegacy           = "legacy"
	outboundScanActive           = "active"
	outboundScanHad              = "had"
	outboundScanHoldoutElsewhere = "holdout_elsewhere"
	outboundScanRecentMail       = "recent_mail"
	outboundScanNoTeamStore      = "no_team_store"
	outboundScanHasTeam          = "has_team"
	outboundScanNotReleased      = "not_released"
	outboundScanPolicy           = "policy"
	outboundScanGmailLimit       = "gmail_limit"
	outboundScanBandGap          = "band_gap"
	outboundScanNoTest           = "no_test"
)

// Reads whether a network's reader has a team now; a
// seam for tests, whose untagged builds do not link MG6's team tables.
var outboundNetworkHasTeam = model.NetworkHasTeam

// Keys a campaign in the scan's result maps.
func reengagementOutboundResultKey(campaign string) string {
	return reengagement.StreamOutbound + "." + campaign
}

// Opens the day's outbound episodes, campaign by
// campaign, when the stream is on. A network the Team launch opens today is
// left out of the relaunch.
func reengagementScanOutbound(clientSession *session.ClientSession, cfg *model.ReengagementConfig, now time.Time, today time.Time, dryRun bool, result *ReengagementScanResult) {
	if !cfg.StreamEnabled(reengagement.StreamOutbound) {
		// the stream off holds no campaign at its line
		for _, campaign := range reengagement.OutboundCampaigns() {
			publishOutboundJudgment(campaign, false, false, now)
		}
		return
	}
	var candidates []*model.OutboundCandidate
	loaded := false
	opened := map[server.Id]bool{}
	for _, campaign := range reengagement.OutboundCampaigns() {
		scan := newOutboundCampaignScan(clientSession, cfg, campaign, now, today, dryRun, result)
		if scan.gate() {
			if !loaded {
				candidates = listOutboundCandidates(clientSession.Ctx, cfg.OutboundSettings())
				loaded = true
			}
			scan.run(candidates, opened)
		}
		publishOutboundJudgment(campaign, scan.stopped, scan.complaintsUnread, now)
		scan.log()
	}
}

// The campaigns' one audience built: the readers behind mailable networks,
// read page by page within the scan's page bounds.
//
// The seam for a second: the "Tell me when Team launches" box's sign-ups
// (Q-OB-12; they get the general launch email under the same rules) have no
// network, and where they are kept waits for the UI developer's
// UI-REQUESTS.md ask (QD-1482). Such an audience would be read beside this
// one, under each campaign's gates, and keep its own record of what it was
// sent, since an episode here is a network's row; none is built.
func listOutboundCandidates(ctx context.Context, settings *reengagement.OutboundSettings) []*model.OutboundCandidate {
	all := []*model.OutboundCandidate{}
	after := server.Id{}
	for page := 0; ; page++ {
		if settings.ScanMaxPages <= page {
			glog.Warningf("[reengagement]outbound scan read its %d pages of %d and stopped; the rest wait for a later scan\n", settings.ScanMaxPages, settings.ScanPageSize)
			break
		}
		batch := model.ListOutboundCandidates(ctx, after, settings.ScanPageSize)
		all = append(all, batch...)
		if len(batch) < settings.ScanPageSize {
			break
		}
		after = batch[len(batch)-1].NetworkId
	}
	return all
}

// One campaign's part of a scan.
type outboundCampaignScan struct {
	clientSession *session.ClientSession
	ctx           context.Context
	cfg           *model.ReengagementConfig
	settings      *reengagement.OutboundSettings
	c             *reengagement.OutboundCampaignSettings
	campaign      string
	now           time.Time
	today         time.Time
	result        *ReengagementScanResult
	// open nothing, count what would open: the program's or the CLI's dry
	// run, or a first step switched on without its confirmation
	dryRun      bool
	unconfirmed bool
	// the gate held the campaign at its stop line, or because its
	// complaint counts did not read
	stopped          bool
	complaintsUnread bool
	waves            []*model.OutboundWave
	// what is left of the day's batch and of the day's Gmail limit
	batch       int
	gmailBudget int
	counts      map[string]int
}

func newOutboundCampaignScan(clientSession *session.ClientSession, cfg *model.ReengagementConfig, campaign string, now time.Time, today time.Time, dryRun bool, result *ReengagementScanResult) *outboundCampaignScan {
	settings := cfg.OutboundSettings()
	return &outboundCampaignScan{
		clientSession: clientSession,
		ctx:           clientSession.Ctx,
		cfg:           cfg,
		settings:      settings,
		c:             settings.Campaign(campaign),
		campaign:      campaign,
		now:           now,
		today:         today,
		result:        result,
		dryRun:        dryRun,
		counts:        map[string]int{},
	}
}

func (self *outboundCampaignScan) count(outcome string) {
	self.counts[outcome]++
	reengagementOutboundScanTotal.WithLabelValues(self.campaign, outcome).Inc()
}

// Decides whether the campaign opens anything today, counting what
// holds it back: its first step's switch, its experiment, the day's batch,
// its stop line and the Gmail limit.
func (self *outboundCampaignScan) gate() bool {
	first := reengagement.OutboundFirstStep(self.campaign)
	template := reengagement.OutboundStepTemplate(first)
	state := self.cfg.OutboundStepState(template, reengagement.OutboundTemplateVariants(template)[0], self.now)
	switch {
	case !state.On:
		self.count(outboundScanStepOff)
		return false
	case !state.Confirmed:
		// a switch on without a confirmation sends nothing and logs what it
		// would have: the scan counts the wave it would open
		self.unconfirmed = true
		self.dryRun = true
	case !state.TemplateReady:
		self.count(outboundScanNoTemplate)
		return false
	}
	if _, refusal := self.cfg.OutboundExperiment(self.campaign, self.now); refusal != "" {
		self.count(refusal)
		return false
	}
	self.waves = model.ListOutboundWaves(self.ctx, self.campaign, self.now.Add(-self.settings.StopLookback))
	openedToday := 0
	for _, wave := range self.waves {
		if !wave.Day.Before(self.today) {
			openedToday += wave.Episodes
		}
	}
	self.batch = self.c.DailyBatch - openedToday
	if self.batch <= 0 {
		self.count(outboundScanBatchDone)
		return false
	}
	if ReengagementEnabled() && !self.unconfirmed {
		stopped, known, detail := self.stopLine()
		if !known {
			// a stop line that cannot be read holds the campaign: fail closed
			glog.Warningf("[reengagement]outbound %s opens nothing today: its complaint counts could not be read (%s)\n", self.campaign, detail)
			self.complaintsUnread = true
			self.count(outboundScanComplaintsUnread)
			return false
		}
		if stopped {
			glog.Errorf("[reengagement]outbound %s stopped: %s passed its stop line of %.3f%%; it opens no more episodes until the line or the campaign's config changes\n", self.campaign, detail, 100*self.c.StopLine)
			self.stopped = true
			self.count(outboundScanStopped)
			return false
		}
	}
	gmailDue := 0
	for _, due := range model.ListOutboundDue(self.ctx, self.today, self.today.Add(day), self.settings.ScanPageSize*self.settings.ScanMaxPages) {
		if reengagement.GmailAddress(due.UserAuth, self.settings.GmailDomains) {
			gmailDue++
		}
	}
	self.gmailBudget = self.settings.GmailDailyLimit - gmailDue
	return true
}

// Judges every wave the campaign mailed within the lookback, and
// all of them together, against its stop line: Brevo's spam reports of each
// wave's tag over the sends Brevo was asked for. known is false when a count
// could not be read.
func (self *outboundCampaignScan) stopLine() (stopped bool, known bool, detail string) {
	days := []time.Time{}
	for _, wave := range self.waves {
		if 0 < wave.Mailed && wave.Day.Before(self.today.Add(day)) && !slices.ContainsFunc(days, wave.Day.Equal) {
			days = append(days, wave.Day)
		}
	}
	totalSends, totalComplaints := 0, 0
	for _, waveDay := range days {
		tag := reengagement.OutboundWaveTag(self.campaign, waveDay)
		stats, err := outboundBrevoTagStats(self.ctx, tag, waveDay, self.now, self.settings.ComplaintCacheTtl)
		if err != nil {
			return false, false, err.Error()
		}
		totalSends += stats.Requests
		totalComplaints += stats.SpamReports
		if reengagement.OutboundComplaintsPassLine(stats.Requests, stats.SpamReports, self.c.StopLine, self.settings.StopMinSends) {
			return true, true, fmt.Sprintf("the wave of %s (%d spam reports of %d sends)", waveDay.Format(time.DateOnly), stats.SpamReports, stats.Requests)
		}
	}
	if reengagement.OutboundComplaintsPassLine(totalSends, totalComplaints, self.c.StopLine, self.settings.StopMinSends) {
		return true, true, fmt.Sprintf("its waves together (%d spam reports of %d sends)", totalComplaints, totalSends)
	}
	return false, true, ""
}

// The candidates most recently active first. The
// Team launch reads activity as the last connection, the networks without
// one after the rest, newest first; the relaunch as the last connection,
// else the network's creation, which bounds the lapse, so its lapse bands
// come in order.
func outboundCandidateOrder(campaign string, candidates []*model.OutboundCandidate) []*model.OutboundCandidate {
	ordered := slices.Clone(candidates)
	activity := func(c *model.OutboundCandidate) (time.Time, bool) {
		if c.LastConnectAt != nil {
			return *c.LastConnectAt, true
		}
		return c.CreatedAt, campaign == reengagement.OutboundCampaignRelaunch
	}
	slices.SortStableFunc(ordered, func(a *model.OutboundCandidate, b *model.OutboundCandidate) int {
		aAt, aKnown := activity(a)
		bAt, bKnown := activity(b)
		if aKnown != bKnown {
			if aKnown {
				return -1
			}
			return 1
		}
		if c := bAt.Compare(aAt); c != 0 {
			return c
		}
		return a.NetworkId.Cmp(b.NetworkId)
	})
	return ordered
}

// The relaunch's measure of a reader's lapse: the last
// connection, else the network's creation.
func outboundLapseAnchor(c *model.OutboundCandidate) time.Time {
	if c.LastConnectAt != nil {
		return *c.LastConnectAt
	}
	return c.CreatedAt
}

// Opens the day's wave from the ordered candidates.
func (self *outboundCampaignScan) run(candidates []*model.OutboundCandidate, opened map[server.Id]bool) {
	key := reengagementOutboundResultKey(self.campaign)
	relaunch := self.campaign == reengagement.OutboundCampaignRelaunch
	band := -1
	for _, candidate := range outboundCandidateOrder(self.campaign, candidates) {
		if self.batch <= 0 {
			break
		}
		if opened[candidate.NetworkId] {
			continue
		}
		candidateBand := 0
		if relaunch {
			candidateBand = reengagement.OutboundLapseBand(outboundLapseAnchor(candidate), self.now, self.c.BandMonths)
			if 0 <= band && band < candidateBand {
				// a day's wave holds one band: the next waits for a later scan
				break
			}
		}
		refusal, mailContext, reader := self.refusal(candidate)
		if refusal != "" {
			self.count(refusal)
			if refusal == outboundScanPolicy {
				self.result.Refused[key]++
			}
			if refusal == outboundScanNoTeamStore {
				// the store cannot answer for any reader today
				break
			}
			continue
		}
		if band < 0 {
			band = candidateBand
			if !self.bandMayOpen(band) {
				self.count(outboundScanBandGap)
				break
			}
		}
		assignment := self.cfg.OutboundAssignment(self.campaign, candidate.NetworkId, self.now)
		if assignment == nil {
			// the experiment stopped since the gate: an episode keeps the arm
			// it opens with, so none opens without one
			self.count(outboundScanNoTest)
			break
		}
		gmail := assignment.Variant != model.ExperimentVariantHoldout && reengagement.GmailAddress(candidate.UserAuth, self.settings.GmailDomains)
		if gmail && self.gmailBudget <= 0 {
			self.count(outboundScanGmailLimit)
			continue
		}
		self.result.Candidates[key]++
		if self.dryRun {
			self.count(outboundScanDryRun)
		} else if openOutboundEpisode(self.clientSession, candidate.NetworkId, self.campaign, candidateBand, candidate.LastConnectAt, mailContext, reader.SendZone, assignment, self.now) {
			self.count(outboundScanOpened)
			self.result.Opened[key]++
		} else {
			self.count(outboundScanSkipped)
			continue
		}
		// one campaign a day per network, a dry run's count included
		opened[candidate.NetworkId] = true
		self.batch--
		if gmail {
			self.gmailBudget--
		}
	}
}

// Whether the relaunch may open a band today: the first band
// always; a later one once every band before it last opened BandGapDays ago
// or more, so their complaints are read first (a band with no readers opens
// nothing and holds nothing).
func (self *outboundCampaignScan) bandMayOpen(band int) bool {
	if band <= 0 {
		return true
	}
	var last *time.Time
	for _, wave := range self.waves {
		if wave.Band < band && (last == nil || last.Before(wave.Day)) {
			day := wave.Day
			last = &day
		}
	}
	if last == nil {
		return true
	}
	return !self.today.Before(last.Add(time.Duration(self.c.BandGapDays) * day))
}

// refusal is why a candidate may not open the campaign's episode today, or
// "" with its mail context: the house rules, the campaign's audience, its
// earlier episodes, the holdouts of every program, the one-a-week rule, a
// team (Team), the product's release (the relaunch) and the mail policy, the
// cheap checks first.
func (self *outboundCampaignScan) refusal(candidate *model.OutboundCandidate) (string, ReengagementContext, mailReader) {
	ctx := self.ctx
	networkId := candidate.NetworkId
	none := func(reason string) (string, ReengagementContext, mailReader) {
		return reason, ReengagementContext{}, mailReader{}
	}
	if candidate.LikelyBot {
		return none(outboundScanBot)
	}
	if candidate.OnboardingActive {
		return none(outboundScanOnboarding)
	}
	switch self.campaign {
	case reengagement.OutboundCampaignTeam:
		if !self.atWork(candidate) {
			return none(outboundScanAudience)
		}
	case reengagement.OutboundCampaignRelaunch:
		if !candidate.HasDevice {
			return none(outboundScanNoDevice)
		}
		if candidate.LastConnectAt == nil && !self.c.LegacyReaders {
			// no connection on record: RE's decision 4's legacy backlog, left
			// out until the owner answers outbound-stream-relaunch-legacy
			return none(outboundScanLegacy)
		}
		if !reengagement.OutboundLapsed(candidate.LastConnectAt, self.now, self.c.LapsedDays) {
			return none(outboundScanActive)
		}
	}
	starts := model.ListNetworkReengagementEpisodeStarts(ctx, networkId, self.settings.HistoryLimit)
	if model.OutboundCampaignHad(starts, self.campaign) {
		return none(outboundScanHad)
	}
	row := model.GetNetworkReengagement(ctx, networkId)
	if model.ReengagementHoldoutOf(model.Onboarding(), self.cfg, networkId, candidate.OnboardingCreatedAt, row, starts, self.now) != nil {
		return none(outboundScanHoldoutElsewhere)
	}
	if last := model.LastCampaignSendAt(ctx, networkId); last != nil && self.now.Before(last.Add(time.Duration(self.cfg.ScheduleValue().MinGapDays)*day)) {
		// left out today; the step's own deferral is the backstop
		return none(outboundScanRecentMail)
	}
	if self.campaign == reengagement.OutboundCampaignTeam {
		hasTeam, ok := outboundNetworkHasTeam(ctx, networkId)
		if !ok {
			return none(outboundScanNoTeamStore)
		}
		if hasTeam {
			return none(outboundScanHasTeam)
		}
	}
	mailContext, reader := reengagementContextReader(ctx, networkId)
	if self.campaign == reengagement.OutboundCampaignRelaunch {
		released := self.cfg.OutboundReleased(reengagement.TemplateRelaunchBurner, reengagement.VariantLapsed)
		if !reengagement.OutboundReleased(released, mailContext.Platform, self.now) {
			return outboundScanNotReleased, mailContext, reader
		}
	}
	if reengagementPolicyExit(ctx, networkId, reengagement.StreamOutbound, mailContext.Outcomes) != "" {
		return outboundScanPolicy, mailContext, reader
	}
	return "", mailContext, reader
}

// The Team launch's audience (Q-OB-3): a company domain, then Pro,
// then a desktop or CLI client, the reads in that order.
func (self *outboundCampaignScan) atWork(candidate *model.OutboundCandidate) bool {
	if reengagement.CompanyAddress(candidate.UserAuth, self.settings.ConsumerDomains) {
		return true
	}
	if model.IsProNetwork(self.ctx, candidate.NetworkId) {
		return true
	}
	return outboundDesktopOrCli(self.ctx, candidate.NetworkId, self.settings)
}

// Whether the network has a desktop or CLI client: a
// device whose spec is the ur CLI's or names a desktop platform, or an app
// build its clients reported on a desktop platform.
func outboundDesktopOrCli(ctx context.Context, networkId server.Id, settings *reengagement.OutboundSettings) bool {
	for _, spec := range model.ListNetworkDeviceSpecs(ctx, networkId, settings.HistoryLimit) {
		if reengagement.CliDeviceSpec(spec, settings.CliDeviceSpecs) || reengagement.DesktopPlatform(platformFromDeviceSpec(spec)) {
			return true
		}
	}
	if mailContext := model.GetNetworkMailContext(ctx, networkId); mailContext != nil {
		for _, client := range mailContext.Clients {
			if reengagement.DesktopPlatform(client.Platform) {
				return true
			}
		}
	}
	return false
}

func (self *outboundCampaignScan) log() {
	what := "opened"
	if self.dryRun {
		what = "would have opened"
	}
	if self.unconfirmed {
		what = "would have opened (its first step is on without a confirmation of its needs)"
	}
	glog.Infof("[reengagement]scan outbound %s: %s %d; %v\n", self.campaign, what, self.counts[outboundScanOpened]+self.counts[outboundScanDryRun], self.counts)
}

// Starts a campaign's episode in the network's resolved
// mail context and arm, and schedules its first step in the context's send
// zone, with its start event: all three or none, so a scan that stops here
// leaves a network the next one opens, once. The Team launch is news, not a
// re-engagement, so the cooldown between episodes does not hold it; the
// relaunch keeps the cooldown unless its waiver is on (Q-OB-11).
func openOutboundEpisode(
	clientSession *session.ClientSession,
	networkId server.Id,
	campaign string,
	band int,
	lastConnect *time.Time,
	mailContext ReengagementContext,
	sendZone onboarding.SendZone,
	assignment *model.ExperimentAssignment,
	now time.Time,
) bool {
	ctx := clientSession.Ctx
	cfg := model.Reengagement()
	s := cfg.ScheduleValue()
	settings := cfg.OutboundSettings()
	firstStep := reengagement.OutboundFirstStep(campaign)
	row := &model.NetworkReengagement{
		NetworkId:     networkId,
		Stream:        reengagement.StreamOutbound,
		StartedAt:     now,
		LastConnectAt: lastConnect,
		Platform:      mailContext.Platform,
		Locale:        mailContext.Locale,
		Outcomes:      mailContext.Outcomes,
		PriceTier:     mailContext.PriceTier,
		ExperimentId:  assignment.ExperimentId,
		Variant:       assignment.Variant,
		NextStep:      firstStep,
	}
	at := reengagement.SendAtZone(now, 0, sendZone, s, now)
	row.NextSendAt = &at
	cooldownBefore := now.Add(-time.Duration(s.CooldownDays) * day)
	if campaign == reengagement.OutboundCampaignTeam || settings.Relaunch.WaiveCooldown {
		// every earlier episode started before now
		cooldownBefore = now
	}
	props := map[string]any{
		"stream":     reengagement.StreamOutbound,
		"campaign":   campaign,
		"experiment": assignment.ExperimentId,
		"arm":        assignment.Variant,
	}
	if campaign == reengagement.OutboundCampaignRelaunch {
		props["band"] = band
	}
	if mailContext.Outcomes != nil {
		// the mail policy's outcomes and their source in place of the country,
		// as every episode (openReengagementEpisode; owner, 2026-12-10)
		props["no_marketing"] = mailContext.Outcomes.NoMarketing
		props["no_offer"] = mailContext.Outcomes.NoOffer
		props["evidence_needed"] = mailContext.Outcomes.EvidenceNeeded
		props["country_source"] = mailContext.OutcomesSource
	}
	// at the scan's own now: the waves, the band gaps and a campaign's
	// earlier episodes are read from these
	event := outboundEvent(networkId, model.EventReengageEpisodeStarted, props, mailContext.Platform, now)
	started := false
	server.Tx(ctx, func(tx server.PgTx) {
		var episode int
		episode, started = model.StartNetworkReengagementInTx(tx, ctx, row, cooldownBefore, now)
		if !started {
			return
		}
		if event != nil {
			if err := model.AddOnboardingEventInTx(tx, ctx, event); err != nil {
				glog.Errorf("[reengagement]could not write %s for network %s: %s\n", event.Name, networkId, err)
			}
		}
		scheduleReengagementStepInTx(tx, clientSession, networkId, episode, firstStep, 0, at)
	})
	return started
}

// A server event of the stream at `at`, checked against the closed schema;
// nil for one the schema refuses.
func outboundEvent(networkId server.Id, name string, props map[string]any, platform string, at time.Time) *model.OnboardingEvent {
	validated, err := model.ValidateServerEvent(name, props)
	if err != nil {
		glog.Errorf("[reengagement]refusing %s: %s\n", name, err)
		return nil
	}
	return &model.OnboardingEvent{
		NetworkId:  networkId,
		Name:       name,
		At:         at,
		ReceivedAt: server.NowUtc(),
		Platform:   reengagementEventPlatform(platform),
		Props:      validated,
	}
}

// ----- the step's facts -----

// The stream's part of a step's facts, as of now: the
// switches of the step's versions; for the Team launch whether the reader
// has a team and the reader's answer, and before team_3_reply
// team_2_follow's complaint rate; for the relaunch whether the step's
// product reached the reader's platform and how long the step has waited.
func loadOutboundFacts(ctx context.Context, row *model.NetworkReengagement, now time.Time) reengagement.OutboundFacts {
	cfg := model.Reengagement()
	settings := cfg.OutboundSettings()
	step := row.NextStep
	template := reengagement.OutboundStepTemplate(step)
	f := reengagement.OutboundFacts{
		Settings: settings,
		Versions: cfg.OutboundVersions(template, now),
	}
	if reengagement.IsOutboundAnswer(row.Reason) {
		// the answer is this stream's alone (Q-OB-4)
		f.Answer = row.Reason
	}
	switch reengagement.OutboundStepCampaign(step) {
	case reengagement.OutboundCampaignTeam:
		f.HasTeam, f.TeamKnown = outboundNetworkHasTeam(ctx, row.NetworkId)
		if step == reengagement.StepTeamReply && f.Answer != "" {
			f.ReplyComplaintsKnown, f.ReplyComplaintsOver = outboundReplyComplaints(ctx, settings, now)
		}
	case reengagement.OutboundCampaignRelaunch:
		f.Released = reengagement.OutboundReleased(cfg.OutboundReleased(template, reengagement.VariantLapsed), row.Platform, now)
		dueAt := row.StartedAt.Add(time.Duration(reengagement.OutboundStepDay(step, settings)) * day)
		f.ReleaseWaitOver = !now.Before(dueAt.Add(time.Duration(settings.Relaunch.ReleaseWaitDays) * day))
	}
	return f
}

// Judges team_2_follow's complaint rate, every send
// Brevo counted under its template's tag within the lookback, against
// team_3_reply's line (Q-OB-6). known is false when the counts could not be
// read. While the program is off nothing was sent, so nothing passed it.
func outboundReplyComplaints(ctx context.Context, settings *reengagement.OutboundSettings, now time.Time) (known bool, over bool) {
	if !ReengagementEnabled() {
		return true, false
	}
	stats, err := outboundBrevoTagStats(ctx, reengagement.TemplateTeamFollow, now.Add(-settings.StopLookback), now, settings.ComplaintCacheTtl)
	if err != nil {
		glog.Warningf("[reengagement]outbound team_3_reply waits: team_2_follow's complaint counts could not be read: %s\n", err)
		return false, false
	}
	return true, reengagement.OutboundComplaintsPassLine(stats.Requests, stats.SpamReports, settings.Team.ReplyComplaintLine, 1)
}

// ----- Brevo's complaint counts -----

// What Brevo counted for one tag over a date range: the
// sends it was asked for and the spam reports they drew, the anonymous ones
// included.
type outboundTagStats struct {
	Requests    int `json:"requests"`
	SpamReports int `json:"spamReports"`
}

// Keeps Brevo's counts per tag and range for a while,
// so the steps of a day read them once. Entries expire; a put prunes the
// expired ones. Safe for concurrent use.
type outboundComplaintCache struct {
	stateLock sync.Mutex
	entries   map[string]outboundComplaintEntry
}

type outboundComplaintEntry struct {
	stats     outboundTagStats
	expiresAt time.Time
}

var outboundComplaints = &outboundComplaintCache{entries: map[string]outboundComplaintEntry{}}

func (self *outboundComplaintCache) get(key string, now time.Time) (stats outboundTagStats, ok bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	entry, ok := self.entries[key]
	if !ok || !now.Before(entry.expiresAt) {
		return outboundTagStats{}, false
	}
	return entry.stats, true
}

func (self *outboundComplaintCache) put(key string, stats outboundTagStats, now time.Time, ttl time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for k, entry := range self.entries {
		if !now.Before(entry.expiresAt) {
			delete(self.entries, k)
		}
	}
	if 0 < ttl {
		self.entries[key] = outboundComplaintEntry{stats: stats, expiresAt: now.Add(ttl)}
	}
}

// Forgets every entry (tests).
func (self *outboundComplaintCache) clear() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.entries)
}

// Reads Brevo's aggregated report of a tag from `from`'s
// day to `to`'s (GET /v3/smtp/statistics/aggregatedReport), through the
// cache. A read refuses while the program is off: no path reaches Brevo
// around the switch.
func outboundBrevoTagStats(ctx context.Context, tag string, from time.Time, to time.Time, ttl time.Duration) (outboundTagStats, error) {
	if !ReengagementEnabled() {
		return outboundTagStats{}, fmt.Errorf("re-engagement is disabled (reengagement.yml enabled: false)")
	}
	startDate, endDate := from.UTC().Format(time.DateOnly), to.UTC().Format(time.DateOnly)
	key := tag + " " + startDate + " " + endDate
	now := server.NowUtc()
	if stats, ok := outboundComplaints.get(key, now); ok {
		return stats, nil
	}
	query := url.Values{}
	query.Set("tag", tag)
	query.Set("startDate", startDate)
	query.Set("endDate", endDate)
	status, stats, err := server.HttpGetWithStatus(
		ctx,
		brevoApiUrl("smtp/statistics/aggregatedReport")+"?"+query.Encode(),
		brevoHeader,
		brevoResponseJsonObject[outboundTagStats],
	)
	if err != nil {
		return outboundTagStats{}, fmt.Errorf("brevo statistics for %s: %w", tag, err)
	}
	if status == nil || status.Code < 200 || 300 <= status.Code {
		code := "?"
		if status != nil {
			code = status.Status
		}
		return outboundTagStats{}, fmt.Errorf("brevo statistics for %s: %s", tag, code)
	}
	outboundComplaints.put(key, stats, now, ttl)
	return stats, nil
}
