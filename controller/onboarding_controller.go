package controller

import (
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
)

// The onboarding program's api surface (mmm/onboarding/PLAN.md): the regional
// price tier on the plan response, the welcome offer, the closed client event
// endpoint, the experiment assignments, and the landing/feedback token endpoints.
// The Stripe half (payment sheet, prices, coupon, webhooks) is in
// onboarding_stripe_controller.go.

type OnboardingError struct {
	// one of the `PurchaseErrorCode*` values, when the refusal has one. Added
	// after `Message`; older clients ignore it.
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// ----- price tier -----

// How the price tier was resolved. storefront is what the App Store or Google
// Play charges, which the plan response and the welcome offer show a store
// app; signals is what the server charges on every rail without a store,
// decided from the country signals it holds (price_tier_signals.go); default
// is the default tier when the server holds no signal, an estimate: a Stripe
// trial's card can still move it.
const (
	PriceTierSourceStorefront = "storefront"
	PriceTierSourceSignals    = "signals"
	PriceTierSourceDefault    = "default"
)

type PriceTierResult struct {
	Name       string  `json:"name"`
	YearlyUsd  float64 `json:"yearly_usd"`
	MonthlyUsd float64 `json:"monthly_usd"`
	Currency   string  `json:"currency"`
	// Source is one of storefront | signals | default
	Source string `json:"source"`
	// Estimate is true when the tier is an estimate (default)
	Estimate bool `json:"estimate"`
}

type ResolvedPriceTier struct {
	Tier *model.ProPriceTier
	// one of the PriceTierSource* values
	Source string
	// what decided a tier the server charges; nil for a storefront's, which
	// the store charges
	Evidence *PriceTierEvidence
}

func (self *ResolvedPriceTier) Result() *PriceTierResult {
	return &PriceTierResult{
		Name:       self.Tier.Name,
		YearlyUsd:  self.Tier.YearlyUsd,
		MonthlyUsd: self.Tier.MonthlyUsd,
		Currency:   model.PriceTierCurrency,
		Source:     self.Source,
		Estimate:   self.Source == PriceTierSourceDefault,
	}
}

// ResolvePriceTier is the tier the plan response and the welcome offer show:
// the storefront country's when a store app sent one, since the App Store and
// Google Play charge their own storefront's price, else the tier the server
// prices its own rails at (ResolvePurchasePriceTier). A purchase the server
// prices never reads the storefront country.
func ResolvePriceTier(clientSession *session.ClientSession, storefrontCountry string) *ResolvedPriceTier {
	if code := model.CountryCodeFromStorefront(storefrontCountry); code != "" {
		return &ResolvedPriceTier{Tier: model.Pro().PriceTierForCountry(code), Source: PriceTierSourceStorefront}
	}
	return ResolvePurchasePriceTier(clientSession, "")
}

// eventPriceTier is the tier a batch of client events is stamped with, an
// analytics estimate read cheaply on every batch: the Stripe billing
// country's, else the request address's, else the default tier. What a
// purchase is charged is ResolvePurchasePriceTier's.
func eventPriceTier(clientSession *session.ClientSession) *model.ProPriceTier {
	pro := model.Pro()
	if clientSession.ByJwt != nil {
		if code := model.NormalizeCountryCode(model.GetStripeCustomerBillingCountry(clientSession.Ctx, clientSession.ByJwt.NetworkId)); code != "" {
			return pro.PriceTierForCountry(code)
		}
	}
	if code := clientCountryCode(clientSession); code != "" {
		return pro.PriceTierForCountry(code)
	}
	return pro.DefaultPriceTier()
}

// clientCountryCode is the ip database's country for the session's address, ""
// when the address or the database is unavailable. Never fails the request: a
// missing ip database (local) just means an unknown country.
func clientCountryCode(clientSession *session.ClientSession) (code string) {
	defer func() {
		if r := recover(); r != nil {
			code = ""
		}
	}()
	ip, _, err := clientSession.ClientIpPort()
	if err != nil {
		return ""
	}
	ipInfo, err := server.GetIpInfoFromString(ip)
	if err != nil || ipInfo == nil {
		return ""
	}
	return model.NormalizeCountryCode(ipInfo.CountryCode)
}

// ----- the welcome offer -----

type OnboardingOfferResult struct {
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	PercentOff int       `json:"percent_off"`
	MonthsFree int       `json:"months_free"`
	// the first year at the offer, and the regular yearly price, for the caller's
	// current price tier
	FirstYearUsd   float64 `json:"first_year_usd"`
	RegularYearUsd float64 `json:"regular_year_usd"`
	Tier           string  `json:"tier"`
	Currency       string  `json:"currency"`
	// active | redeemed | expired
	State          string     `json:"state"`
	AppleOfferCode string     `json:"apple_offer_code,omitempty"`
	PlayOfferTag   string     `json:"play_offer_tag,omitempty"`
	StripeCouponId string     `json:"stripe_coupon_id,omitempty"`
	RedeemedAt     *time.Time `json:"redeemed_at,omitempty"`
	Store          string     `json:"store,omitempty"`
}

func onboardingOfferResult(offer *model.OnboardingOffer, tier *model.ProPriceTier, now time.Time) *OnboardingOfferResult {
	if offer == nil {
		return nil
	}
	regular := tier.YearlyUsd
	first := math.Round(regular*float64(100-offer.PercentOff)) / 100
	result := &OnboardingOfferResult{
		IssuedAt:       offer.IssuedAt,
		ExpiresAt:      offer.ExpiresAt,
		PercentOff:     offer.PercentOff,
		MonthsFree:     offer.MonthsFree,
		FirstYearUsd:   first,
		RegularYearUsd: regular,
		Tier:           tier.Name,
		Currency:       model.PriceTierCurrency,
		State:          model.OnboardingOfferState(offer, now),
		RedeemedAt:     offer.RedeemedAt,
	}
	if offer.AppleOfferCode != nil {
		result.AppleOfferCode = *offer.AppleOfferCode
	}
	if offer.PlayOfferTag != nil {
		result.PlayOfferTag = *offer.PlayOfferTag
	}
	if offer.StripeCouponId != nil {
		result.StripeCouponId = *offer.StripeCouponId
	}
	if offer.Store != nil {
		result.Store = *offer.Store
	}
	return result
}

type OnboardingOfferIssueArgs struct {
	// where the offer is being shown: intro_step | final_screen | account
	Surface string `json:"surface"`
	// the store's storefront country, when the app knows it
	StorefrontCountry string `json:"storefront_country,omitempty"`
}

type OnboardingOfferIssueResult struct {
	Offer *OnboardingOfferResult `json:"offer,omitempty"`
	// Created is true for the call that issued the offer; false when it already existed
	Created bool             `json:"created"`
	Error   *OnboardingError `json:"error,omitempty"`
}

func onboardingOfferError(message string) *OnboardingOfferIssueResult {
	return &OnboardingOfferIssueResult{Error: &OnboardingError{Message: message}}
}

// OnboardingOfferIssue issues the caller's welcome offer once. Idempotent: a
// second call returns the existing offer in whatever state it is in, and an
// expired offer is never re-issued. Refused for networks the in-app offer
// experiment holds out.
func OnboardingOfferIssue(
	args *OnboardingOfferIssueArgs,
	clientSession *session.ClientSession,
) (*OnboardingOfferIssueResult, error) {
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingOfferRateLimit); err != nil {
		return nil, err
	}
	cfg := model.Onboarding()
	if !cfg.OfferEnabled() {
		return onboardingOfferError("The welcome offer is not available."), nil
	}
	surface := strings.TrimSpace(args.Surface)
	switch surface {
	case model.OnboardingOfferSurfaceIntroStep, model.OnboardingOfferSurfaceFinalScreen, model.OnboardingOfferSurfaceAccount:
	case "":
		surface = model.OnboardingOfferSurfaceIntroStep
	default:
		return onboardingOfferError("Unknown surface."), nil
	}
	networkId := clientSession.ByJwt.NetworkId
	now := server.NowUtc()

	if existing := model.GetOnboardingOffer(clientSession.Ctx, networkId); existing != nil {
		tier := ResolvePriceTier(clientSession, args.StorefrontCountry)
		// an offer issued by email or on another platform takes its App Store
		// code when an App Store build first reads it
		existing = ensureOnboardingOfferAppleCode(clientSession, existing, now)
		return &OnboardingOfferIssueResult{Offer: onboardingOfferResult(existing, tier.Tier, now)}, nil
	}

	// the in-app holdout never gets an in-app offer; it reaches the email offer
	// on path B
	if a := cfg.AssignmentForSurface(networkId, model.ExperimentSurfaceOfferIntroStep, now); a != nil && a.Variant == model.ExperimentVariantHoldout {
		return onboardingOfferError("The welcome offer is not available."), nil
	}

	tier := ResolvePriceTier(clientSession, args.StorefrontCountry)
	// a one-time App Store code only for a reader who can redeem it: every
	// other reader gets the same offer through its own store's handle (the
	// Play offer tag, the Stripe coupon) and no App Store code
	appStore := appStoreReader(clientSession)
	appleOfferCode := ""
	if appStore {
		ensureAppleOfferCodePoolLoaded(clientSession)
		appleOfferCode = cfg.Offer.AppleCustomOfferCode
	}

	offer, created, err := model.IssueOnboardingOffer(clientSession.Ctx, &model.IssueOnboardingOfferArgs{
		NetworkId:          networkId,
		IssuedBy:           model.OnboardingOfferIssuedByInApp,
		Surface:            surface,
		Tier:               tier.Tier.Name,
		PercentOff:         cfg.Offer.PercentOff,
		MonthsFree:         cfg.Offer.MonthsFree,
		Validity:           cfg.OfferValidity(),
		StripeCouponId:     cfg.Offer.StripeCouponId,
		PlayOfferTag:       cfg.Offer.PlayOfferTag,
		AppleOfferCode:     appleOfferCode,
		AppleOfferCodePool: appStore,
	})
	if err != nil {
		glog.Errorf("[onboarding]could not issue offer for network %s: %s\n", networkId, err)
		return onboardingOfferError("Could not issue the offer. Please try again."), nil
	}
	switch {
	case !created:
		// a concurrent call issued it: an App Store reader takes its code now
		offer = ensureOnboardingOfferAppleCode(clientSession, offer, now)
	case appStore:
		onboardingAppleOfferCodeDrawsTotal.WithLabelValues(appleOfferCodeTriggerInApp, appleOfferCodeResult(offer, appleOfferCode)).Inc()
	default:
		onboardingAppleOfferCodeDrawsTotal.WithLabelValues(appleOfferCodeTriggerInApp, appleOfferCodeResultNotAppStore).Inc()
	}
	return &OnboardingOfferIssueResult{
		Offer:   onboardingOfferResult(offer, tier.Tier, now),
		Created: created,
	}, nil
}

// IssueOnboardingOfferByEmail is the campaign engine's (S2) issue path for step
// E4b: same terms, issued_by email. Returns the offer (existing or new). No
// App Store code is drawn at the send: whether the reader will open an App
// Store build is unknown until one reads the offer, and most readers of the
// email offer redeem through Google Play or Stripe. An App Store build that
// reads the offer draws its code then (ensureOnboardingOfferAppleCode).
func IssueOnboardingOfferByEmail(clientSession *session.ClientSession, networkId server.Id, tierName string) (*model.OnboardingOffer, bool, error) {
	cfg := model.Onboarding()
	if !cfg.OfferEnabled() {
		return nil, false, fmt.Errorf("the welcome offer is not enabled")
	}
	offer, created, err := model.IssueOnboardingOffer(clientSession.Ctx, &model.IssueOnboardingOfferArgs{
		NetworkId:      networkId,
		IssuedBy:       model.OnboardingOfferIssuedByEmail,
		Surface:        model.OnboardingOfferSurfaceEmailLink,
		Tier:           tierName,
		PercentOff:     cfg.Offer.PercentOff,
		MonthsFree:     cfg.Offer.MonthsFree,
		Validity:       cfg.OfferValidity(),
		StripeCouponId: cfg.Offer.StripeCouponId,
		PlayOfferTag:   cfg.Offer.PlayOfferTag,
	})
	if err == nil && created {
		onboardingAppleOfferCodeDrawsTotal.WithLabelValues(appleOfferCodeTriggerEmail, appleOfferCodeResultDeferred).Inc()
	}
	return offer, created, err
}

// EligibleOnboardingOffer is the network's offer when it can be redeemed now,
// else nil. Every purchase path asks this.
func EligibleOnboardingOffer(clientSession *session.ClientSession, networkId server.Id) *model.OnboardingOffer {
	offer := model.GetOnboardingOffer(clientSession.Ctx, networkId)
	if offer != nil && offer.Eligible(server.NowUtc()) {
		return offer
	}
	return nil
}

var appleOfferCodePoolLoad sync.Once

// ensureAppleOfferCodePoolLoaded loads the configured App Store one-time code
// batch (onboarding.yml offer.apple_offer_codes_path) into the pool table once per
// process. Idempotent against the table, so every server can do it. SEAM: App
// Store Connect batch generation (S2) inserts into the same pool through
// model.LoadAppleOfferCodePool.
func ensureAppleOfferCodePoolLoaded(clientSession *session.ClientSession) {
	appleOfferCodePoolLoad.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				glog.Errorf("[onboarding]apple offer code pool load failed: %v\n", r)
			}
		}()
		path := strings.TrimSpace(model.Onboarding().Offer.AppleOfferCodesPath)
		if path == "" {
			return
		}
		paths, err := server.Config.ResourcePaths(path)
		if err != nil || len(paths) == 0 {
			glog.Errorf("[onboarding]apple offer codes %q not found: %v\n", path, err)
			return
		}
		data, err := os.ReadFile(paths[0])
		if err != nil {
			glog.Errorf("[onboarding]apple offer codes %q could not be read: %s\n", path, err)
			return
		}
		codes, err := model.ParseAppleOfferCodeCsv(string(data))
		if err != nil {
			glog.Errorf("[onboarding]apple offer codes %q could not be parsed: %s\n", path, err)
			return
		}
		added, err := model.LoadAppleOfferCodePool(clientSession.Ctx, codes)
		if err != nil {
			glog.Errorf("[onboarding]apple offer code pool load failed: %s\n", err)
			return
		}
		glog.Infof("[onboarding]apple offer code pool: %d codes in batch, %d new\n", len(codes), added)
	})
}

// ----- the plan response -----

// SubscriptionBalanceForStorefront is SubscriptionBalance plus the onboarding plan
// fields: the price tier, the welcome offer and the experiment assignments.
// storefrontCountry is the store's storefront country when the app knows it.
func SubscriptionBalanceForStorefront(storefrontCountry string, clientSession *session.ClientSession) (*SubscriptionBalanceResult, error) {
	result, err := SubscriptionBalance(clientSession)
	if err != nil {
		return nil, err
	}
	DecoratePlan(result, storefrontCountry, clientSession)
	return result, nil
}

// DecoratePlan fills the onboarding plan fields on a balance result.
func DecoratePlan(result *SubscriptionBalanceResult, storefrontCountry string, clientSession *session.ClientSession) {
	now := server.NowUtc()
	networkId := clientSession.ByJwt.NetworkId
	tier := ResolvePriceTier(clientSession, storefrontCountry)
	result.PriceTier = tier.Result()
	// the plan is what an App Store build reads when the email offer's link
	// opens it: an offer without an App Store code takes one here
	offer := ensureOnboardingOfferAppleCode(clientSession, model.GetOnboardingOffer(clientSession.Ctx, networkId), now)
	result.OnboardingOffer = onboardingOfferResult(offer, tier.Tier, now)
	result.WinbackOffer = winbackPlanOfferResult(model.GetActiveWinbackOffer(clientSession.Ctx, networkId, now), tier.Tier, now)
	result.Experiments = planExperimentAssignments(networkId, now)
	// the apps' in-app re-engagement (the sdk's ReengageInApp) reads these
	result.ReengageHighlights = model.Reengagement().AppHighlights()
	// the crypto methods ride on the plan response every app already reads
	decorateCryptoPay(result, clientSession)
}

// planExperimentAssignments is the network's variant per surface: every
// onboarding test, and the re-engagement program's in-app reminder test, the
// one re-engagement test an app acts on.
func planExperimentAssignments(networkId server.Id, now time.Time) map[string]*model.ExperimentAssignment {
	assignments := model.Onboarding().AssignExperiments(networkId, now)
	if a := model.Reengagement().AssignmentForSurface(networkId, model.ExperimentSurfaceReengageReminder, now); a != nil {
		assignments[model.ExperimentSurfaceReengageReminder] = a
	}
	return assignments
}

// ----- client events -----

// The limits of POST /client/events.
type ClientEventSettings struct {
	// The most events one call may hold.
	MaxEventsPerCall int
	// How far a client's clock may be off. An event older than PastClamp is
	// moved to it, and one more than FutureClamp ahead is moved to now.
	PastClamp   time.Duration
	FutureClamp time.Duration
	// The most characters kept of the one free-text prop, a person's feedback.
	MaxTextRunes int
}

// The endpoint's defaults. Each call returns its own copy.
func DefaultClientEventSettings() *ClientEventSettings {
	return &ClientEventSettings{
		MaxEventsPerCall: 200,
		PastClamp:        30 * 24 * time.Hour,
		FutureClamp:      5 * time.Minute,
		MaxTextRunes:     2000,
	}
}

type ClientEvent struct {
	Name string `json:"name"`
	// At is the client's event time (RFC 3339); missing = now
	At         *time.Time     `json:"at,omitempty"`
	Platform   string         `json:"platform"`
	AppVersion string         `json:"app_version,omitempty"`
	Locale     string         `json:"locale,omitempty"`
	Session    string         `json:"session,omitempty"`
	Props      map[string]any `json:"props,omitempty"`
}

type ClientEventsSendArgs struct {
	Events []*ClientEvent `json:"events"`
}

type ClientEventRejection struct {
	Index   int    `json:"index"`
	Message string `json:"message"`
}

type ClientEventsSendResult struct {
	// Accepted counts the events stored (or deduplicated, for once-per-network
	// events); Rejected lists the schema refusals by batch index. A rejection is
	// final: the client must not resend the event.
	Accepted int                     `json:"accepted"`
	Rejected []*ClientEventRejection `json:"rejected,omitempty"`
}

// ClientEventsSend stores a batch of client events after checking each one
// against the closed schema. The network id comes from the jwt only; tier, path,
// experiment and variant are stamped by the server. Every event of the batch
// is counted in urnetwork_onboarding_client_events_total
// (onboarding_client_event_intake.go).
func ClientEventsSend(
	args *ClientEventsSendArgs,
	clientSession *session.ClientSession,
) (*ClientEventsSendResult, error) {
	intake := newClientEventIntake(args.Events)
	if maxEventsPerCall := DefaultClientEventSettings().MaxEventsPerCall; maxEventsPerCall < len(args.Events) {
		intake.recordFailed(clientEventReasonBatchSize)
		return nil, fmt.Errorf("400 At most %d events per call.", maxEventsPerCall)
	}
	if err := model.CheckOnboardingRateLimit(clientSession, model.ClientEventsRateLimit); err != nil {
		intake.recordFailed(clientEventReasonRateLimit)
		return nil, err
	}
	result := &ClientEventsSendResult{Rejected: []*ClientEventRejection{}}
	if len(args.Events) == 0 {
		return result, nil
	}
	recorded := false
	defer func() {
		// a store that raised: nothing of the batch was stored, and the
		// client resends it
		if !recorded {
			intake.recordFailed(clientEventReasonStore)
		}
	}()

	networkId := clientSession.ByJwt.NetworkId
	now := server.NowUtc()
	// stamped once per batch: the tier estimate and the campaign path
	tier := eventPriceTier(clientSession)
	path := model.OnboardingPathForNetwork(model.GetOnboardingOffer(clientSession.Ctx, networkId))
	assignments := planExperimentAssignments(networkId, now)

	connectFirstSeen := false
	// the surfaces whose welcome offer decision this batch stores
	offerDecisionSurfaces := map[string]bool{}
	events := []*model.OnboardingEvent{}
	// the welcome-back sheet's answers, routed as R2 answers once stored
	stopReasons := []string{}
	for i, clientEvent := range args.Events {
		if clientEvent == nil {
			result.Rejected = append(result.Rejected, &ClientEventRejection{Index: i, Message: "missing event"})
			intake.add(nil, clientEventOutcomeRejected, clientEventReasonMissingEvent)
			continue
		}
		event, err := normalizeClientEvent(clientEvent, now)
		if err != nil {
			result.Rejected = append(result.Rejected, &ClientEventRejection{Index: i, Message: err.Error()})
			intake.add(clientEvent, clientEventOutcomeRejected, clientEventRefusalReason(err))
			continue
		}
		event.NetworkId = networkId
		event.ReceivedAt = now
		event.Tier = tier.Name
		event.Path = path
		if a := clientEventAssignment(assignments, event); a != nil {
			event.Experiment = a.ExperimentId
			event.Variant = a.Variant
		}
		if event.Name == model.EventConnectFirst {
			// once per network: the client may resend it after a reinstall
			if connectFirstSeen || model.HasOnboardingEvent(clientSession.Ctx, networkId, model.EventConnectFirst) {
				result.Accepted += 1
				intake.add(clientEvent, clientEventOutcomeDeduplicated, clientEventReasonNone)
				continue
			}
			connectFirstSeen = true
		}
		if event.Name == model.EventOfferScreenEligible {
			// once per network and surface: the first decision is the
			// exposure; a flow that runs again, or a resend, adds nothing
			surface, _ := event.Props["surface"].(string)
			if offerDecisionSurfaces[surface] || model.HasOnboardingEventForSurface(clientSession.Ctx, networkId, model.EventOfferScreenEligible, surface) {
				result.Accepted += 1
				intake.add(clientEvent, clientEventOutcomeDeduplicated, clientEventReasonNone)
				continue
			}
			offerDecisionSurfaces[surface] = true
		}
		if event.Name == model.EventReengageReasonSubmitted {
			if reason, ok := event.Props["reason"].(string); ok {
				stopReasons = append(stopReasons, reason)
			}
		}
		events = append(events, event)
		result.Accepted += 1
		intake.add(clientEvent, clientEventOutcomeAccepted, clientEventReasonNone)
	}

	if err := model.AddOnboardingEvents(clientSession.Ctx, events); err != nil {
		glog.Errorf("[onboarding]could not store %d events for network %s: %s\n", len(events), networkId, err)
		return nil, fmt.Errorf("Could not store events.")
	}
	recorded = true
	intake.record()
	for _, reason := range stopReasons {
		applyReengagementAnswer(clientSession.Ctx, networkId, reason, now)
	}
	return result, nil
}

// normalizeClientEvent validates one client event against the schema and returns
// the row to store (without the server-stamped fields). A refusal is a
// *clientEventRefusal with its reason class.
func normalizeClientEvent(clientEvent *ClientEvent, now time.Time) (*model.OnboardingEvent, error) {
	props, err := model.ValidateClientEvent(clientEvent.Name, clientEvent.Props)
	if err != nil {
		return nil, clientEventSchemaRefused(clientEvent.Name, err)
	}
	platform := strings.ToLower(strings.TrimSpace(clientEvent.Platform))
	platformOk := false
	for _, allowed := range model.EventPlatforms {
		if platform == allowed {
			platformOk = true
			break
		}
	}
	if !platformOk {
		return nil, clientEventRefused(clientEventReasonBadPlatform, "platform must be one of %s", strings.Join(model.EventPlatforms, "|"))
	}
	appVersion := strings.TrimSpace(clientEvent.AppVersion)
	if appVersion != "" && !model.IsEventToken(appVersion, 64) {
		return nil, clientEventRefused(clientEventReasonBadAppVersion, "app_version must be a token of at most 64 characters")
	}
	// one language: the Windows app sent MRT's Language qualifier, the user's
	// languages separated by semicolons ("en-US;zh-Hans-CN"), and every event
	// it sent was refused for it; installed builds send it until they update.
	// A comma-separated (Accept-Language) list reads the same way, and an Apple
	// identifier's ICU keywords ("en_US@calendar=japanese") are not its language
	locale := clientEvent.Locale
	if i := strings.IndexAny(locale, ";,"); 0 <= i {
		locale = locale[:i]
	}
	if i := strings.IndexByte(locale, '@'); 0 <= i {
		locale = locale[:i]
	}
	locale = strings.TrimSpace(locale)
	if locale != "" && !model.IsEventToken(locale, 32) {
		return nil, clientEventRefused(clientEventReasonBadLocale, "locale must be a token of at most 32 characters")
	}
	sessionId := strings.TrimSpace(clientEvent.Session)
	if sessionId != "" && !model.IsEventToken(sessionId, 64) {
		return nil, clientEventRefused(clientEventReasonBadSession, "session must be a token of at most 64 characters")
	}
	at := now
	if clientEvent.At != nil {
		settings := DefaultClientEventSettings()
		at = clientEvent.At.UTC()
		if at.After(now.Add(settings.FutureClamp)) {
			at = now
		}
		if at.Before(now.Add(-settings.PastClamp)) {
			at = now.Add(-settings.PastClamp)
		}
	}
	// the only prose in the schema goes through the analytics redaction
	for _, key := range model.EventTextPropKeys(clientEvent.Name) {
		if value, ok := props[key].(string); ok {
			redacted, keep := redactEventText(value)
			if keep {
				props[key] = redacted
			} else {
				delete(props, key)
			}
		}
	}
	return &model.OnboardingEvent{
		Name:       clientEvent.Name,
		At:         at,
		Platform:   platform,
		AppVersion: appVersion,
		Locale:     locale,
		Session:    sessionId,
		Props:      props,
	}, nil
}

// clientEventAssignment picks the experiment an event is an exposure of: an
// offer.screen.shown event and an offer.screen.eligible decision name their
// surface; the other offer.* events belong to the in-app offer experiment;
// the apps' reengage.* events belong to the in-app reminder test; everything
// else carries no experiment.
func clientEventAssignment(assignments map[string]*model.ExperimentAssignment, event *model.OnboardingEvent) *model.ExperimentAssignment {
	if strings.HasPrefix(event.Name, "reengage.") {
		return assignments[model.ExperimentSurfaceReengageReminder]
	}
	if !strings.HasPrefix(event.Name, "offer.") {
		return nil
	}
	surface := model.ExperimentSurfaceOfferInApp
	if event.Name == model.EventOfferScreenShown || event.Name == model.EventOfferScreenEligible {
		if s, ok := event.Props["surface"].(string); ok && s != "" {
			surface = "offer." + s
		}
	}
	for _, candidate := range model.ExperimentSurfaceFallbacks(surface) {
		if a, ok := assignments[candidate]; ok {
			return a
		}
	}
	return nil
}

// redactEventText applies the analytics privacy rules (email, ip and phone
// redaction, whitespace normalization, a length cap) to the one free-text prop.
// Unlike the search-console path it always redacts: feedback text is prose a
// person typed, and it is stored per network.
func redactEventText(value string) (string, bool) {
	value = normalizeSpaces(strings.TrimSpace(value))
	if value == "" {
		return "", false
	}
	value = emailPattern.ReplaceAllString(value, "[redacted-email]")
	value = ipTokenPattern.ReplaceAllStringFunc(value, func(tokenValue string) string {
		trimmed := strings.Trim(tokenValue, "[](){}.,;")
		if net.ParseIP(trimmed) != nil {
			return strings.Replace(tokenValue, trimmed, "[redacted-ip]", 1)
		}
		return tokenValue
	})
	value = phonePattern.ReplaceAllString(value, "[redacted-phone]")
	value = truncateRunes(value, DefaultClientEventSettings().MaxTextRunes)
	return value, value != ""
}

// ----- server-written events -----

// WriteServerEvent stores an event the server itself observed (landing.clicked,
// app.opened, signup.optout_changed at sign-up, ...). The name must be in the
// schema. Never fails the caller: an event that cannot be stored is logged.
func WriteServerEvent(clientSession *session.ClientSession, networkId server.Id, name string, props map[string]any, platform string) bool {
	ctx := context.Background()
	tier := ""
	if clientSession != nil {
		ctx = clientSession.Ctx
		if code := clientCountryCode(clientSession); code != "" {
			tier = model.Pro().PriceTierForCountry(code).Name
		}
	}
	return writeServerEvent(ctx, networkId, name, props, platform, tier)
}

// WriteServerEventWithContext is WriteServerEvent for callers that have no
// client session (store notification handlers, the nightly rollup). The tier is
// taken from the network's onboarding row when there is one.
func WriteServerEventWithContext(ctx context.Context, networkId server.Id, name string, props map[string]any, platform string) bool {
	tier := ""
	if row := model.GetNetworkOnboarding(ctx, networkId); row != nil && row.Country != "" {
		tier = model.Pro().PriceTierForCountry(row.Country).Name
		if platform == "" {
			platform = row.Platform
		}
	}
	return writeServerEvent(ctx, networkId, name, props, platform, tier)
}

func writeServerEvent(ctx context.Context, networkId server.Id, name string, props map[string]any, platform string, tier string) bool {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[onboarding]could not write %s for network %s: %v\n", name, networkId, r)
		}
	}()
	validated, err := model.ValidateServerEvent(name, props)
	if err != nil {
		glog.Errorf("[onboarding]refusing server event: %s\n", err)
		return false
	}
	now := server.NowUtc()
	event := &model.OnboardingEvent{
		NetworkId:  networkId,
		Name:       name,
		At:         now,
		ReceivedAt: now,
		Platform:   platform,
		Tier:       tier,
		Path:       model.OnboardingPathForNetwork(model.GetOnboardingOffer(ctx, networkId)),
		Props:      validated,
	}
	if step, ok := validated["step"].(string); ok && step != "" {
		if a := model.Onboarding().AssignmentForSurface(networkId, "email."+step, now); a != nil {
			event.Experiment = a.ExperimentId
			event.Variant = a.Variant
		}
	}
	if err := model.AddOnboardingEvent(ctx, event); err != nil {
		glog.Errorf("[onboarding]could not write %s for network %s: %s\n", name, networkId, err)
		return false
	}
	return true
}

// AttributeAppOpen writes app.opened for the network when a landing click
// preceded this device authentication within the attribution window. Runs in the
// auth-client path, so it is one cheap query and never fails the caller.
func AttributeAppOpen(clientSession *session.ClientSession, networkId server.Id) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[onboarding]app open attribution failed for network %s: %v\n", networkId, r)
		}
	}()
	model.AttributeAppOpen(clientSession.Ctx, networkId, server.NowUtc())
}

// ----- landing click and feedback tokens -----

type OnboardingClickArgs struct {
	Token string `json:"token"`
}

type OnboardingClickResult struct {
	Ok bool `json:"ok"`
	// Step and Destination are returned for every token whose signature verifies
	// (expired ones too), so the landing page can still route the user
	Step        string `json:"step,omitempty"`
	Destination string `json:"destination,omitempty"`
	// OpenUrl, when set, is where the landing page opens instead of the app: a
	// W1 click by a network whose win-back offer is the App Store's opens
	// Apple's direct link to it (https://apps.apple.com/win-back/<Apple ID>),
	// and an offer click by a network the App Store bills, while its welcome
	// offer can be redeemed, opens Apple's redeem sheet with its code filled
	// in (https://apps.apple.com/redeem?ctx=offercodes&id=<Apple ID>&code=<code>;
	// welcomeOfferLandingOpenUrl).
	OpenUrl string `json:"open_url,omitempty"`
	// invalid | expired
	Error string `json:"error,omitempty"`
}

// OnboardingClick records a landing-page click (the campaign's attribution event)
// and tells the page where in the app to send the user. No auth: the token is the
// credential, and the response carries nothing about the network beyond where
// its email's button leads (Apple's win-back link, for a W1 that named it;
// Apple's redeem link with the network's welcome offer code, for an offer
// email to an App Store reader: the code is the offer the email itself
// presents).
func OnboardingClick(
	args *OnboardingClickArgs,
	clientSession *session.ClientSession,
) (*OnboardingClickResult, error) {
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingTokenRateLimit); err != nil {
		return nil, err
	}
	now := server.NowUtc()
	claims, err := onboarding.Parse(args.Token, now)
	// The landing page routes by the returned step, which must be a landing
	// slug: onboarding tokens carry the template name (e4b_offer), and the page
	// sent every such click to Connect (REVIEW.md finding 14).
	if err == onboarding.ErrTokenExpired && claims != nil {
		slug := onboarding.LandingSlug(claims.Step)
		return &OnboardingClickResult{
			Ok:          false,
			Step:        slug,
			Destination: onboarding.Destination(slug),
			Error:       "expired",
		}, nil
	}
	if err != nil || claims == nil {
		return &OnboardingClickResult{Ok: false, Error: "invalid"}, nil
	}
	slug := onboarding.LandingSlug(claims.Step)
	result := &OnboardingClickResult{
		Ok:          true,
		Step:        slug,
		Destination: onboarding.Destination(slug),
	}
	if onboarding.IsReengagementFlowStep(claims.FlowStep) {
		recordReengagementClick(clientSession, claims, slug)
		if slug == onboarding.SlugWinback {
			// the email named the App Store's offer: its link, not our plan screen
			result.OpenUrl = winbackLandingOpenUrl(clientSession.Ctx, claims.NetworkId, now)
		}
	} else {
		props := map[string]any{"step": claims.Step}
		if onboarding.IsFlowStep(claims.FlowStep) {
			props["flow_step"] = claims.FlowStep
		}
		WriteServerEvent(clientSession, claims.NetworkId, model.EventLandingClicked, props, "")
		if slug == onboarding.SlugOffer {
			// an App Store reader's welcome offer: Apple's redeem sheet
			result.OpenUrl = welcomeOfferLandingOpenUrl(clientSession, claims.NetworkId, now)
		}
	}
	return result, nil
}

type OnboardingFeedbackTokenResult struct {
	Ok     bool   `json:"ok"`
	Step   string `json:"step,omitempty"`
	Rating int    `json:"rating,omitempty"`
	Reason string `json:"reason,omitempty"`
	// an outbound launch link's answer (?job=), the follow-up it picks, and
	// whether an answer is saved (reengagement_outbound_answer.go)
	Answer      string `json:"answer,omitempty"`
	FollowUp    string `json:"follow_up,omitempty"`
	AnswerSaved bool   `json:"answer_saved,omitempty"`
	// invalid | expired
	Error string `json:"error,omitempty"`
}

// OnboardingFeedbackToken resolves a feedback link token (ur.io/f/<token>?r=n or
// ?why=n) to the rating or reason the one-tap button stood for, so the in-app
// feedback screen opens pre-filled. The token carries the step and may carry the
// rating/reason; the query values override when present and valid. An outbound
// launch link (?job=answer) is only read: its answer is saved by a press on its
// page (OnboardingAnswer).
func OnboardingFeedbackToken(
	token string,
	ratingQuery string,
	reasonQuery string,
	jobQuery string,
	clientSession *session.ClientSession,
) (*OnboardingFeedbackTokenResult, error) {
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingTokenRateLimit); err != nil {
		return nil, err
	}
	claims, err := onboarding.Parse(token, server.NowUtc())
	if err == onboarding.ErrTokenExpired {
		return &OnboardingFeedbackTokenResult{Ok: false, Error: "expired"}, nil
	}
	if err != nil || claims == nil {
		return &OnboardingFeedbackTokenResult{Ok: false, Error: "invalid"}, nil
	}
	if onboarding.IsOutboundFlowStep(claims.FlowStep) {
		return outboundAnswerLink(clientSession.Ctx, claims, jobQuery), nil
	}
	result := &OnboardingFeedbackTokenResult{
		Ok:     true,
		Step:   onboarding.LandingSlug(claims.Step),
		Rating: claims.Rating,
		Reason: claims.Reason,
	}
	if ratingQuery != "" {
		var rating int
		if _, err := fmt.Sscanf(strings.TrimSpace(ratingQuery), "%d", &rating); err == nil && 1 <= rating && rating <= 5 {
			result.Rating = rating
		}
	}
	if reason := strings.TrimSpace(reasonQuery); reason != "" && model.IsEventToken(reason, 64) {
		result.Reason = reason
	}
	if result.Rating < 1 || 5 < result.Rating {
		result.Rating = 0
	}

	if onboarding.IsReengagementFlowStep(claims.FlowStep) {
		// an R2 answer: recorded and routed now; the app's feedback screen
		// opens with the closest of its own four reasons
		if reengagement.IsR2Reason(result.Reason) {
			recordReengagementAnswer(clientSession, claims, result.Reason)
			result.Reason = reengagement.AppReason(result.Reason)
		} else {
			result.Reason = ""
		}
		result.Step = onboarding.SlugFeedback
		return result, nil
	}

	// The onboarding feedback email: the tap is the answer ("one tap is
	// enough"), recorded here so it counts even when the reader never sends
	// the in-app form. Older links carry the reason as 1..4.
	result.Reason = onboarding.FeedbackReasonCode(result.Reason)
	props := map[string]any{}
	if 0 < result.Rating {
		props["rating"] = result.Rating
	}
	switch result.Reason {
	case onboarding.ReasonNotNeeded, onboarding.ReasonNotWorking, onboarding.ReasonTrust, onboarding.ReasonOther:
		props["reason"] = result.Reason
	}
	if onboarding.IsFlowStep(claims.FlowStep) {
		props["flow_step"] = claims.FlowStep
	}
	if props["rating"] != nil || props["reason"] != nil {
		WriteServerEvent(clientSession, claims.NetworkId, model.EventFeedbackTapped, props, "")
	}
	return result, nil
}

// ----- sign-up opt-out -----

// ProductUpdatesFromCreateArgs is the product-updates preference a sign-up asked
// for: the explicit flag when sent, else on (the sign-up forms show the line with
// the box ticked).
func ProductUpdatesFromCreateArgs(networkCreate *model.NetworkCreateArgs) bool {
	if networkCreate.ProductUpdates == nil {
		return true
	}
	return *networkCreate.ProductUpdates
}
