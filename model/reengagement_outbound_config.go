package model

// reengagement.yml's `outbound` section (QD-1482; mmm/outbound/PLAN.md §3 to
// §5): the outbound campaigns' stream in the re-engagement engine
// (reengagement/outbound.go), on only with `enabled` and `streams.outbound`.
// Data, like the rest of the file, and the stream's every outbound side
// effect stays behind `enabled`.
//
//	outbound:
//	  brevo:
//	    templates: {...}          # outbound/<template>/<variant>/<locale> -> Brevo id
//	  steps:                      # each version off until on and confirmed (§5)
//	    team_1_launch:
//	      default:
//	        on: true
//	        confirmed_by: owner   # who confirmed the manifest's `needs`
//	        confirmed_at: 2026-12-15
//	    relaunch_1_burner:
//	      lapsed:
//	        on: true
//	        confirmed_by: owner
//	        confirmed_at: 2026-12-16
//	        released: { ios: 2026-12-15, android: 2026-12-15 }   # Burner per platform; "*" for all
//	  team:
//	    experiment: outbound_team_1     # its holdout arm, 10% or more
//	    daily_batch: 1000
//	    stop_line: 0.0008
//	    reply_complaint_line: 0.0004    # default half the stop line
//	  relaunch:
//	    experiment: outbound_relaunch_1 # its holdout arm, 20% or more
//	    stop_line: 0.001
//	    band_months: [12, 24]
//	    waive_cooldown: false           # Q-OB-11 waives the 180-day cooldown once: the owner's switch
//	    legacy_readers: false           # readers with no connection on record (RE decision 4): outbound-stream-relaunch-legacy
//	  consumer_domains: [...]           # absent takes reengagement.DefaultOutboundConsumerDomains
//	  gmail_daily_limit: 4500
//	  call:                             # the answer page's call invite (reengagement/outbound_call.go)
//	    sender_name: Brien at URnetwork # the campaign's sender
//	    sender_email: support@ur.io
//	    support_email: support@ur.io    # the support inbox; absent takes brevo.reply_to
//
// Every value absent or non-positive takes reengagement.DefaultOutboundSettings'.

import (
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

// The `outbound` section of reengagement.yml.
type ReengagementOutboundConfig struct {
	// QD-2107. Only "open" accepts requests. Set "launched" or "cancelled"
	// on the api and taskworker to end collection and erase all requests.
	// The setting never enables delivery or changes a campaign.
	TeamLaunchNotice string `yaml:"team_launch_notice"`
	// the stream's Brevo template ids, template -> variant -> locale, kept
	// apart from the program's own `brevo.templates`, which
	// mmm/reengagement's write-config replaces whole. reply_to and
	// company_line fall back to the program's
	Brevo OnboardingBrevoConfig `yaml:"brevo"`
	// A mailbox verified by operations to exclude AI readers. No default.
	HumanReplyTo string `yaml:"human_reply_to"`
	// the switch of each template version, template -> variant
	Steps    map[string]map[string]*ReengagementOutboundStepConfig `yaml:"steps"`
	Team     ReengagementOutboundCampaignConfig                    `yaml:"team"`
	Relaunch ReengagementOutboundCampaignConfig                    `yaml:"relaunch"`
	// an absent list takes the default; an explicitly empty list means none
	ConsumerDomains *[]string `yaml:"consumer_domains"`
	GmailDomains    *[]string `yaml:"gmail_domains"`
	GmailDailyLimit int       `yaml:"gmail_daily_limit"`
	CliDeviceSpecs  *[]string `yaml:"cli_device_specs"`
	// how many days a send's links stay good
	TokenDays    int `yaml:"token_days"`
	StopMinSends int `yaml:"stop_min_sends"`
	ScanPageSize int `yaml:"scan_page_size"`
	ScanMaxPages int `yaml:"scan_max_pages"`
	// minutes a read of Brevo's complaint counts is reused
	ComplaintCacheMinutes int `yaml:"complaint_cache_minutes"`
	// the answer page's call invite
	Call ReengagementOutboundCallConfig `yaml:"call"`
}

// The call invite's part of the section, over
// reengagement.OutboundCallSettings: who the email to the support inbox comes
// from and where it goes, and how long a yes is held while the program is off.
type ReengagementOutboundCallConfig struct {
	SenderName   string `yaml:"sender_name"`
	SenderEmail  string `yaml:"sender_email"`
	SupportEmail string `yaml:"support_email"`
	// minutes before a held yes is tried again
	HoldWaitMinutes int `yaml:"hold_wait_minutes"`
	// days after which a yes is not sent any more
	MaxAgeDays int `yaml:"max_age_days"`
}

// One campaign's part of the section:
// its experiment and its tunables over reengagement.OutboundCampaignSettings.
type ReengagementOutboundCampaignConfig struct {
	// the campaign's randomized holdout: the id of an experiment in
	// `experiments` on the surface reengagement.outbound with a `holdout`
	// arm. A scan opens nothing for the campaign while it is not running
	Experiment         string  `yaml:"experiment"`
	MinHoldoutPercent  float64 `yaml:"min_holdout_percent"`
	DailyBatch         int     `yaml:"daily_batch"`
	StopLine           float64 `yaml:"stop_line"`
	FollowAfterDays    int     `yaml:"follow_after_days"`
	ReplyAfterDays     int     `yaml:"reply_after_days"`
	ReplyComplaintLine float64 `yaml:"reply_complaint_line"`
	LapsedDays         int     `yaml:"lapsed_days"`
	BandMonths         []int   `yaml:"band_months"`
	BandGapDays        int     `yaml:"band_gap_days"`
	BotAfterDays       int     `yaml:"bot_after_days"`
	ReleaseWaitDays    int     `yaml:"release_wait_days"`
	WaiveCooldown      bool    `yaml:"waive_cooldown"`
	// the relaunch mails readers with no connection on record (RE's
	// decision 4's legacy backlog); off until the owner answers
	// outbound-stream-relaunch-legacy
	LegacyReaders bool `yaml:"legacy_readers"`
}

// One template version's switch, with the
// record of a person's confirmation of its manifest's `needs` beside it
// (mmm/outbound/templates/<template>/<variant>/manifest.json). A switch on
// without both confirmed_by and a confirmed_at on or before now sends
// nothing, and the step logs that it would have.
type ReengagementOutboundStepConfig struct {
	On          bool   `yaml:"on"`
	ConfirmedBy string `yaml:"confirmed_by"`
	// YYYY-MM-DD or RFC 3339
	ConfirmedAt string `yaml:"confirmed_at"`
	// the relaunch's product release per platform (ios, android, macos,
	// windows, linux, web; "*" for every platform without its own), part of
	// what the confirmation covers: the step goes to a reader only once its
	// product has reached the reader's platform
	Released map[string]string `yaml:"released"`
}

// Lays the section over
// reengagement.DefaultOutboundSettings: a positive number replaces the
// default, a present list replaces it, and team_3_reply's line defaults to
// half the campaign's stop line.
func newReengagementOutboundSettings(c *ReengagementOutboundConfig) *reengagement.OutboundSettings {
	s := reengagement.DefaultOutboundSettings()
	campaign := func(cs *reengagement.OutboundCampaignSettings, cc *ReengagementOutboundCampaignConfig) {
		pickFloat := func(v float64, into *float64) {
			if 0 < v {
				*into = v
			}
		}
		pickInt := func(v int, into *int) {
			if 0 < v {
				*into = v
			}
		}
		pickFloat(cc.MinHoldoutPercent, &cs.MinHoldoutPercent)
		pickInt(cc.DailyBatch, &cs.DailyBatch)
		if 0 < cc.StopLine {
			cs.StopLine = cc.StopLine
			cs.ReplyComplaintLine = cc.StopLine / 2
		}
		pickFloat(cc.ReplyComplaintLine, &cs.ReplyComplaintLine)
		pickInt(cc.FollowAfterDays, &cs.FollowAfterDays)
		pickInt(cc.ReplyAfterDays, &cs.ReplyAfterDays)
		pickInt(cc.LapsedDays, &cs.LapsedDays)
		if 0 < len(cc.BandMonths) {
			months := []int{}
			for _, m := range cc.BandMonths {
				if 0 < m && (len(months) == 0 || months[len(months)-1] < m) {
					months = append(months, m)
				}
			}
			cs.BandMonths = months
		}
		pickInt(cc.BandGapDays, &cs.BandGapDays)
		pickInt(cc.BotAfterDays, &cs.BotAfterDays)
		pickInt(cc.ReleaseWaitDays, &cs.ReleaseWaitDays)
		cs.WaiveCooldown = cc.WaiveCooldown
		cs.LegacyReaders = cc.LegacyReaders
	}
	campaign(s.Team, &c.Team)
	campaign(s.Relaunch, &c.Relaunch)
	if c.ConsumerDomains != nil {
		s.ConsumerDomains = slices.Clone(*c.ConsumerDomains)
	}
	if c.GmailDomains != nil {
		s.GmailDomains = slices.Clone(*c.GmailDomains)
	}
	if 0 < c.GmailDailyLimit {
		s.GmailDailyLimit = c.GmailDailyLimit
	}
	if c.CliDeviceSpecs != nil {
		s.CliDeviceSpecs = slices.Clone(*c.CliDeviceSpecs)
	}
	if 0 < c.TokenDays {
		s.TokenTtl = time.Duration(c.TokenDays) * 24 * time.Hour
	}
	if 0 < c.StopMinSends {
		s.StopMinSends = c.StopMinSends
	}
	if 0 < c.ScanPageSize {
		s.ScanPageSize = c.ScanPageSize
	}
	if 0 < c.ScanMaxPages {
		s.ScanMaxPages = c.ScanMaxPages
	}
	if 0 < c.ComplaintCacheMinutes {
		s.ComplaintCacheTtl = time.Duration(c.ComplaintCacheMinutes) * time.Minute
	}
	pickString := func(v string, into *string) {
		if v = strings.TrimSpace(v); v != "" {
			*into = v
		}
	}
	pickString(c.Call.SenderName, &s.Call.SenderName)
	pickString(c.Call.SenderEmail, &s.Call.SenderEmail)
	pickString(c.Call.SupportEmail, &s.Call.SupportEmail)
	if 0 < c.Call.HoldWaitMinutes {
		s.Call.HoldWait = time.Duration(c.Call.HoldWaitMinutes) * time.Minute
	}
	if 0 < c.Call.MaxAgeDays {
		s.Call.MaxAge = time.Duration(c.Call.MaxAgeDays) * 24 * time.Hour
	}
	return s
}

// Says, at each load, what in the
// section would keep a step off without saying so: a switch for a template
// or version the stream does not have, a confirmation date or release date
// that does not parse, a campaign with no experiment.
func logReengagementOutboundConfigProblems(c *ReengagementOutboundConfig) {
	for template, variants := range c.Steps {
		known := reengagement.OutboundTemplateVariants(template)
		for variant, step := range variants {
			if !slices.Contains(known, variant) {
				glog.Errorf("[reengagement]outbound.steps.%s.%s names no version of the stream; it sends nothing\n", template, variant)
				continue
			}
			if step == nil {
				continue
			}
			if step.On && strings.TrimSpace(step.ConfirmedAt) != "" {
				if _, err := parseExperimentDay(step.ConfirmedAt); err != nil {
					glog.Errorf("[reengagement]outbound.steps.%s.%s.confirmed_at %q is not a date; the step stays unconfirmed\n", template, variant, step.ConfirmedAt)
				}
			}
			for platform, day := range step.Released {
				if t, err := parseExperimentDay(day); err != nil || t == nil {
					glog.Errorf("[reengagement]outbound.steps.%s.%s.released.%s %q is not a date; that platform has no release\n", template, variant, platform, day)
				}
			}
		}
	}
}

// The outbound stream's tunables: the section laid over
// reengagement.DefaultOutboundSettings. Never nil.
func (c *ReengagementConfig) OutboundSettings() *reengagement.OutboundSettings {
	if c.outboundSettings == nil {
		return newReengagementOutboundSettings(&c.Outbound)
	}
	return c.outboundSettings
}

// A version's switch config, or nil.
func (c *ReengagementConfig) outboundStep(template string, variant string) *ReengagementOutboundStepConfig {
	return c.Outbound.Steps[template][variant]
}

// OutboundStepState is a template version's switch at now: on, confirmed
// (confirmed_by and a confirmed_at on or before now), and uploaded (an id in
// `outbound.brevo.templates`).
func (c *ReengagementConfig) OutboundStepState(template string, variant string, now time.Time) reengagement.OutboundStepState {
	if variant == reengagement.VariantLabs && c.OutboundHumanMailbox() == "" {
		return reengagement.OutboundStepState{}
	}
	state := reengagement.OutboundStepState{
		TemplateReady: c.Outbound.Brevo.HasTemplateVariant(template, variant),
	}
	step := c.outboundStep(template, variant)
	if step == nil {
		return state
	}
	state.On = step.On
	if strings.TrimSpace(step.ConfirmedBy) != "" {
		if at, err := parseExperimentDay(step.ConfirmedAt); err == nil && at != nil && !now.Before(*at) {
			state.Confirmed = true
		}
	}
	return state
}

// The switches of every version of a template at now.
func (c *ReengagementConfig) OutboundVersions(template string, now time.Time) map[string]reengagement.OutboundStepState {
	versions := map[string]reengagement.OutboundStepState{}
	for _, variant := range reengagement.OutboundTemplateVariants(template) {
		versions[variant] = c.OutboundStepState(template, variant, now)
	}
	return versions
}

// A version's product release by platform, the dates
// that parse.
func (c *ReengagementConfig) OutboundReleased(template string, variant string) map[string]time.Time {
	released := map[string]time.Time{}
	step := c.outboundStep(template, variant)
	if step == nil {
		return released
	}
	for platform, day := range step.Released {
		if t, err := parseExperimentDay(day); err == nil && t != nil {
			released[strings.ToLower(strings.TrimSpace(platform))] = *t
		}
	}
	return released
}

// Why a campaign has no holdout to open episodes under.
const (
	OutboundExperimentNone         = "no_experiment"
	OutboundExperimentNotFound     = "experiment_not_found"
	OutboundExperimentWrongSurface = "experiment_surface"
	OutboundExperimentNotRunning   = "experiment_not_running"
	OutboundExperimentHoldoutShort = "holdout_short"
)

// OutboundExperiment is the campaign's running experiment at now, with its
// holdout, or nil and why not: the campaign names one, it is in
// `experiments` on the surface reengagement.outbound, it runs now, and its
// `holdout` arm holds at least the campaign's MinHoldoutPercent. A scan
// opens nothing for a campaign without one: a wave without its holdout could
// not be measured, and an episode keeps the arm it opened with.
func (c *ReengagementConfig) OutboundExperiment(campaign string, now time.Time) (*OnboardingExperiment, string) {
	var cc *ReengagementOutboundCampaignConfig
	switch campaign {
	case reengagement.OutboundCampaignTeam:
		cc = &c.Outbound.Team
	case reengagement.OutboundCampaignRelaunch:
		cc = &c.Outbound.Relaunch
	default:
		return nil, OutboundExperimentNone
	}
	id := strings.TrimSpace(cc.Experiment)
	if id == "" {
		return nil, OutboundExperimentNone
	}
	for _, e := range c.Experiments {
		if e.Id != id {
			continue
		}
		if e.Surface != ExperimentSurfaceReengagementOutbound {
			return nil, OutboundExperimentWrongSurface
		}
		if !e.Active(now) {
			return nil, OutboundExperimentNotRunning
		}
		if experimentHoldoutPercent(e) < c.OutboundSettings().Campaign(campaign).MinHoldoutPercent || experimentHoldoutPercent(e) <= 0 {
			return nil, OutboundExperimentHoldoutShort
		}
		return e, ""
	}
	return nil, OutboundExperimentNotFound
}

// The share of an experiment its `holdout` arm
// holds, in percent: its allocation, or an even split without one.
func experimentHoldoutPercent(e *OnboardingExperiment) float64 {
	if _, ok := e.Variants[ExperimentVariantHoldout]; !ok {
		return 0
	}
	if len(e.Allocation) == 0 {
		return 100 / float64(len(e.Variants))
	}
	return e.Allocation[ExperimentVariantHoldout]
}

// A network's arm in the campaign's running
// experiment at now, or nil without one. A paused arm is served as control,
// as every registry arm is.
func (c *ReengagementConfig) OutboundAssignment(campaign string, networkId server.Id, now time.Time) *ExperimentAssignment {
	e, _ := c.OutboundExperiment(campaign, now)
	if e == nil {
		return nil
	}
	variant := e.Assign(networkId)
	if paused := PausedVariantsForExperiment(e.Id, now); len(paused) != 0 {
		variant = onboarding.EffectiveVariant(variant, e.VariantNames(), paused)
	}
	return &ExperimentAssignment{ExperimentId: e.Id, Variant: variant}
}

// The stream's footer company line, else the program's.
func (c *ReengagementConfig) EffectiveOutboundCompanyLine() string {
	if v := strings.TrimSpace(c.Outbound.Brevo.CompanyLine); v != "" {
		return v
	}
	return c.EffectiveCompanyLine()
}

// The stream's reply-to, else the program's.
func (c *ReengagementConfig) EffectiveOutboundReplyTo() string {
	if v := strings.TrimSpace(c.Outbound.Brevo.ReplyTo); v != "" {
		return v
	}
	return c.EffectiveReplyTo()
}

// The support inbox a call yes is sent to: the call invite's own, else the
// stream's reply-to.
func (c *ReengagementConfig) EffectiveOutboundSupportEmail() string {
	if v := c.OutboundSettings().Call.SupportEmail; v != "" {
		return v
	}
	return c.EffectiveOutboundReplyTo()
}

// Only operations can confirm who reads a mailbox. Refuse absent or malformed
// settings and the known support and sender mailboxes, including plus tags.
func (self *ReengagementConfig) OutboundHumanMailbox() string {
	address := strings.TrimSpace(self.Outbound.HumanReplyTo)
	human, err := mail.ParseAddress(address)
	if err != nil || human.Address != address {
		return ""
	}
	mailbox := func(address string) string {
		local, domain, _ := strings.Cut(strings.ToLower(address), "@")
		name, _, _ := strings.Cut(local, "+")
		return name + "@" + domain
	}
	for _, other := range []string{
		self.EffectiveOutboundSupportEmail(), self.EffectiveOutboundReplyTo(), self.EffectiveReplyTo(),
		self.OutboundSettings().Call.SenderEmail, reengagement.DefaultOutboundCallSettings().SenderEmail,
	} {
		if other == "" {
			continue
		}
		parsed, err := mail.ParseAddress(other)
		if err != nil || mailbox(parsed.Address) == mailbox(address) {
			return ""
		}
	}
	return address
}
