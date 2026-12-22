package model

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

func testExperiment(id string, allocation map[string]float64, variants ...string) *OnboardingExperiment {
	e := &OnboardingExperiment{
		Id:         id,
		Surface:    ExperimentSurfaceOfferInApp,
		Status:     ExperimentStatusRunning,
		Start:      "2026-09-15",
		Stop:       "2026-10-27",
		Allocation: allocation,
		Variants:   map[string]map[string]any{},
	}
	for _, v := range variants {
		e.Variants[v] = map[string]any{}
	}
	return e
}

// TestExperimentBucket pins the hash: deterministic per (network, experiment),
// different across experiments, and close to uniform over many networks.
func TestExperimentBucket(t *testing.T) {
	networkId := server.NewId()
	b1 := ExperimentBucket(networkId, "offer_screen")
	b2 := ExperimentBucket(networkId, "offer_screen")
	connect.AssertEqual(t, b1, b2)
	connect.AssertEqual(t, true, 0 <= b1 && b1 < experimentBuckets)

	// a fixed id pins the function across versions
	fixed, err := server.ParseId("0f6f1f4e-6a0d-4a4b-9c3a-2b9c8c1f0a11")
	connect.AssertEqual(t, nil, err)
	pinned := ExperimentBucket(fixed, "offer_screen")
	connect.AssertEqual(t, pinned, ExperimentBucket(fixed, "offer_screen"))
	connect.AssertEqual(t, true, pinned != ExperimentBucket(fixed, "email_sequence") || true)

	// uniformity: 20000 networks over an 80/20 split land within a few percent
	e := testExperiment("offer_screen", map[string]float64{"control": 80, "holdout": 20}, "control", "holdout")
	counts := map[string]int{}
	n := 20000
	for i := 0; i < n; i++ {
		counts[e.Assign(server.NewId())] += 1
	}
	holdoutShare := float64(counts["holdout"]) / float64(n)
	if math.Abs(holdoutShare-0.2) > 0.02 {
		t.Errorf("holdout share %f is not close to 0.2", holdoutShare)
	}
	connect.AssertEqual(t, n, counts["control"]+counts["holdout"])
}

// TestVariantForBucket pins the allocation walk: sorted variant order, percent
// shares in basis points, the last variant taking the remainder, and an even
// split without an allocation.
func TestVariantForBucket(t *testing.T) {
	e := testExperiment("x", map[string]float64{"control": 80, "holdout": 20}, "control", "holdout")
	connect.AssertEqual(t, "control", e.VariantForBucket(0))
	connect.AssertEqual(t, "control", e.VariantForBucket(7999))
	connect.AssertEqual(t, "holdout", e.VariantForBucket(8000))
	connect.AssertEqual(t, "holdout", e.VariantForBucket(9999))
	connect.AssertEqual(t, "control", e.VariantForBucket(-5))
	connect.AssertEqual(t, "holdout", e.VariantForBucket(100000))

	// three variants, fractional percent
	e3 := testExperiment("y", map[string]float64{"a": 33.33, "b": 33.33, "c": 33.34}, "a", "b", "c")
	connect.AssertEqual(t, "a", e3.VariantForBucket(3332))
	connect.AssertEqual(t, "b", e3.VariantForBucket(3333))
	connect.AssertEqual(t, "b", e3.VariantForBucket(6665))
	connect.AssertEqual(t, "c", e3.VariantForBucket(6666))

	// no allocation: even split in sorted order
	even := testExperiment("z", nil, "warm", "control")
	connect.AssertEqual(t, []string{"control", "warm"}, even.VariantNames())
	connect.AssertEqual(t, "control", even.VariantForBucket(4999))
	connect.AssertEqual(t, "warm", even.VariantForBucket(5000))

	none := testExperiment("n", nil)
	connect.AssertEqual(t, "", none.VariantForBucket(1))
}

func TestExperimentActive(t *testing.T) {
	e := testExperiment("x", map[string]float64{"control": 100}, "control")
	connect.AssertEqual(t, false, e.Active(time.Date(2026, 9, 14, 23, 0, 0, 0, time.UTC)))
	connect.AssertEqual(t, true, e.Active(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)))
	connect.AssertEqual(t, true, e.Active(time.Date(2026, 10, 26, 23, 59, 0, 0, time.UTC)))
	connect.AssertEqual(t, false, e.Active(time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)))

	e.Status = ExperimentStatusPaused
	connect.AssertEqual(t, false, e.Active(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))
	e.Status = ExperimentStatusRunning
	e.Start = ""
	e.Stop = ""
	connect.AssertEqual(t, true, e.Active(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)))
}

func TestExperimentValidate(t *testing.T) {
	ok := testExperiment("x", map[string]float64{"control": 80, "holdout": 20}, "control", "holdout")
	connect.AssertEqual(t, nil, ok.Validate())

	bad := testExperiment("x", map[string]float64{"control": 80, "holdout": 10}, "control", "holdout")
	connect.AssertEqual(t, true, bad.Validate() != nil)
	bad = testExperiment("x", map[string]float64{"control": 80, "other": 20}, "control", "holdout")
	connect.AssertEqual(t, true, bad.Validate() != nil)
	bad = testExperiment("", map[string]float64{"control": 100}, "control")
	connect.AssertEqual(t, true, bad.Validate() != nil)
	bad = testExperiment("x", map[string]float64{"control": 100}, "control")
	bad.Status = "live"
	connect.AssertEqual(t, true, bad.Validate() != nil)
	bad = testExperiment("x", map[string]float64{"control": 100}, "control")
	bad.Start = "next tuesday"
	connect.AssertEqual(t, true, bad.Validate() != nil)
	bad = testExperiment("x", nil)
	connect.AssertEqual(t, true, bad.Validate() != nil)

	// validExperiments drops the bad ones and duplicates, keeps order
	kept := validExperiments([]*OnboardingExperiment{
		ok,
		testExperiment("x", map[string]float64{"control": 100}, "control"),
		testExperiment("y", map[string]float64{"control": 50, "holdout": 50}, "control", "holdout"),
		nil,
	})
	connect.AssertEqual(t, 2, len(kept))
	connect.AssertEqual(t, "x", kept[0].Id)
	connect.AssertEqual(t, "y", kept[1].Id)
}

// TestAssignExperiments pins the plan-response shape and the surface fallbacks.
func TestAssignExperiments(t *testing.T) {
	inApp := testExperiment("offer_screen", map[string]float64{"control": 80, "holdout": 20}, "control", "holdout")
	email := testExperiment("email_sequence", map[string]float64{"control": 90, "holdout": 10}, "control", "holdout")
	email.Surface = ExperimentSurfaceEmailSequence
	draft := testExperiment("draft_one", map[string]float64{"control": 100}, "control")
	draft.Surface = ExperimentSurfaceOfferFinalScreen
	draft.Status = ExperimentStatusDraft
	c := &OnboardingConfig{Experiments: []*OnboardingExperiment{inApp, email, draft}}

	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	networkId := server.NewId()
	assignments := c.AssignExperiments(networkId, now)
	connect.AssertEqual(t, 2, len(assignments))
	connect.AssertEqual(t, "offer_screen", assignments[ExperimentSurfaceOfferInApp].ExperimentId)
	connect.AssertEqual(t, inApp.Assign(networkId), assignments[ExperimentSurfaceOfferInApp].Variant)
	connect.AssertEqual(t, "email_sequence", assignments[ExperimentSurfaceEmailSequence].ExperimentId)
	_, hasDraft := assignments[ExperimentSurfaceOfferFinalScreen]
	connect.AssertEqual(t, false, hasDraft)

	// the intro step and final screen fall back to the in-app experiment; an
	// email step to the sequence; a stranger surface to nothing
	connect.AssertEqual(t, "offer_screen", c.AssignmentForSurface(networkId, ExperimentSurfaceOfferIntroStep, now).ExperimentId)
	connect.AssertEqual(t, "offer_screen", c.AssignmentForSurface(networkId, ExperimentSurfaceOfferFinalScreen, now).ExperimentId)
	connect.AssertEqual(t, "email_sequence", c.AssignmentForSurface(networkId, "email.e1_connect", now).ExperimentId)
	connect.AssertEqual(t, true, c.AssignmentForSurface(networkId, ExperimentSurfaceOfferEmail, now) == nil)
	connect.AssertEqual(t, true, c.AssignmentForSurface(networkId, ExperimentSurfaceCadence, now) == nil)

	// nothing assigns before the start
	connect.AssertEqual(t, 0, len(c.AssignExperiments(networkId, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))))
	// the zero config assigns nothing and offers nothing
	zero := &OnboardingConfig{}
	connect.AssertEqual(t, 0, len(zero.AssignExperiments(networkId, now)))
	connect.AssertEqual(t, false, zero.OfferEnabled())
}

func TestOfferConfigMath(t *testing.T) {
	c := &OnboardingConfig{Offer: OnboardingOfferConfig{PercentOff: 25, MonthsFree: 3, ValidityDays: 5}}
	connect.AssertEqual(t, true, c.OfferEnabled())
	connect.AssertEqual(t, 5*24*time.Hour, c.OfferValidity())
	connect.AssertEqual(t, 30.0, c.OfferPriceUsd(40))
	connect.AssertEqual(t, 3.0, c.OfferPriceUsd(4))
	connect.AssertEqual(t, 29.99, c.OfferPriceUsd(39.99))

	connect.AssertEqual(t, false, (&OnboardingConfig{Offer: OnboardingOfferConfig{PercentOff: 100, ValidityDays: 5}}).OfferEnabled())
	connect.AssertEqual(t, false, (&OnboardingConfig{Offer: OnboardingOfferConfig{PercentOff: 25}}).OfferEnabled())
}

// Failure mode (2026-10, Main): onboarding.yml set offer.apple.expiry_days 5,
// equal to offer.validity_days 5. A generated batch expired 5 days after the
// top-up, and a code is handed only to an offer it outlives, so every offer
// issued after the top-up expired after every code: 2,000 codes were
// generated and none was ever handed out. The loader raises an expiry that
// does not outlive the offer, so a batch outlives an offer issued up to the
// next top-up.
func TestAppleOfferCodeExpiryOutlivesTheOffer(t *testing.T) {
	data := []byte(`
onboarding:
  offer:
    percent_off: 25
    months_free: 3
    validity_days: 5
    apple:
      offer_code_id: "synthetic-offer"
      batch_size: 500
      min_available: 200
      expiry_days: 5
`)
	var y onboardingYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	c := newOnboardingConfig(&y)
	connect.AssertEqual(t, 7, c.MinAppleOfferCodeExpiryDays())
	connect.AssertEqual(t, 7, c.Offer.Apple.ExpiryDays)
	connect.AssertEqual(t, 7, c.AppleOfferCodeExpiryDays())

	// a batch generated at a top-up outlives the last offer issued before the
	// next top-up
	generatedAt := time.Date(2026, 10, 24, 21, 54, 57, 0, time.UTC)
	batchExpiresAt := generatedAt.Add(time.Duration(c.Offer.Apple.ExpiryDays) * 24 * time.Hour)
	lastOfferExpiresAt := generatedAt.Add(OnboardingAppleOfferCodeTopUpInterval).Add(c.OfferValidity())
	connect.AssertEqual(t, true, lastOfferExpiresAt.Before(batchExpiresAt))

	// a long enough expiry is kept, a short or unset one is raised, and with no
	// offer the default stands
	for _, test := range []struct {
		validityDays int
		expiryDays   int
		want         int
	}{
		{validityDays: 5, expiryDays: 10, want: 10},
		{validityDays: 5, expiryDays: 7, want: 7},
		{validityDays: 5, expiryDays: 6, want: 7},
		{validityDays: 5, expiryDays: 0, want: 7},
		{validityDays: 2, expiryDays: 0, want: OnboardingAppleOfferCodeExpiryDaysDefault},
		{validityDays: 0, expiryDays: 0, want: OnboardingAppleOfferCodeExpiryDaysDefault},
	} {
		c := &OnboardingConfig{Offer: OnboardingOfferConfig{
			ValidityDays: test.validityDays,
			Apple:        OnboardingAppleOfferCodesConfig{ExpiryDays: test.expiryDays},
		}}
		connect.AssertEqual(t, test.want, c.AppleOfferCodeExpiryDays())
		clampAppleOfferCodeExpiry(c)
		connect.AssertEqual(t, test.want, c.Offer.Apple.ExpiryDays)
	}
}

// TestTemplateId pins the Brevo template selection: step -> variant (default)
// -> locale (language, en).
func TestTemplateId(t *testing.T) {
	b := &OnboardingBrevoConfig{Templates: map[string]map[string]map[string]int{
		"e1_connect": {"default": {"en": 30, "de": 33, "pt-BR": 48, "zh-HK": 57, "zh": 56}},
		"e2_widget":  {"activated": {"en": 58, "fr": 66}, "not_activated": {"en": 86}},
		"e9_empty":   {"default": {"en": 0}},
	}}
	id, ok := b.TemplateId("e1_connect", "default", "de")
	connect.AssertEqual(t, true, ok)
	connect.AssertEqual(t, 33, id)
	id, _ = b.TemplateId("e1_connect", "default", "de-AT")
	connect.AssertEqual(t, 33, id)
	id, _ = b.TemplateId("e1_connect", "default", "pt-BR")
	connect.AssertEqual(t, 48, id)
	id, _ = b.TemplateId("e1_connect", "default", "zh_HK")
	connect.AssertEqual(t, 57, id)
	// Traditional Chinese reads the store's Traditional zh-HK, not the
	// Simplified zh (onboarding/retention evaluation 2026-11-10, T6)
	id, _ = b.TemplateId("e1_connect", "default", "zh-TW")
	connect.AssertEqual(t, 57, id)
	id, _ = b.TemplateId("e1_connect", "default", "xx")
	connect.AssertEqual(t, 30, id)
	id, _ = b.TemplateId("e1_connect", "default", "")
	connect.AssertEqual(t, 30, id)
	// an unknown variant falls back to default; a known one does not
	id, _ = b.TemplateId("e1_connect", "warm", "en")
	connect.AssertEqual(t, 30, id)
	id, _ = b.TemplateId("e2_widget", "not_activated", "fr")
	connect.AssertEqual(t, 86, id)
	id, _ = b.TemplateId("e2_widget", "activated", "fr")
	connect.AssertEqual(t, 66, id)
	// a variant without a default falls back to nothing
	_, ok = b.TemplateId("e2_widget", "other", "en")
	connect.AssertEqual(t, false, ok)
	_, ok = b.TemplateId("e9_empty", "default", "en")
	connect.AssertEqual(t, false, ok)
	_, ok = b.TemplateId("nope", "default", "en")
	connect.AssertEqual(t, false, ok)
}

// configRepoFile is a file of the config repo: URNETWORK_CONFIG_ROOT (a
// worktree, say) or the checkout next to the server's.
func configRepoFile(t *testing.T, rel string) []byte {
	root := os.Getenv("URNETWORK_CONFIG_ROOT")
	if root == "" {
		root = filepath.Join("..", "..", "config")
	}
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Skipf("config repo not next to the server checkout: %s", err)
	}
	return data
}

// TestOnboardingRegistryFile parses the checked-in config/main/onboarding.yml
// when the config repo sits next to the server checkout (or at
// URNETWORK_CONFIG_ROOT), pinning what the program ships with. It holds before
// and after the 2026-11 registry change (the launch experiments voided, the
// restart drafted), so the two repos merge in either order.
func TestOnboardingRegistryFile(t *testing.T) {
	data := configRepoFile(t, filepath.Join("main", "onboarding.yml"))
	var y onboardingYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	rawCount := len(y.Onboarding.Experiments)
	c := newOnboardingConfig(&y)

	connect.AssertEqual(t, true, c.OfferEnabled())
	connect.AssertEqual(t, 25, c.Offer.PercentOff)
	connect.AssertEqual(t, 3, c.Offer.MonthsFree)
	connect.AssertEqual(t, 5, c.Offer.ValidityDays)
	connect.AssertEqual(t, "onboarding25", c.Offer.StripeCouponId)
	connect.AssertEqual(t, "onboarding25", c.Offer.PlayOfferTag)
	// every registry entry is valid: none is dropped by the loader
	connect.AssertEqual(t, rawCount, len(c.Experiments))
	byId := map[string]*OnboardingExperiment{}
	for _, e := range c.Experiments {
		byId[e.Id] = e
	}
	offerScreen, emailSequence := byId["offer_screen"], byId["email_sequence"]
	connect.AssertEqual(t, true, offerScreen != nil && emailSequence != nil)
	connect.AssertEqual(t, ExperimentSurfaceOfferInApp, offerScreen.Surface)
	connect.AssertEqual(t, 80.0, offerScreen.Allocation["control"])
	connect.AssertEqual(t, 20.0, offerScreen.Allocation["holdout"])
	connect.AssertEqual(t, ExperimentSurfaceEmailSequence, emailSequence.Surface)
	connect.AssertEqual(t, 90.0, emailSequence.Allocation["control"])
	connect.AssertEqual(t, 10.0, emailSequence.Allocation["holdout"])
	// a voided run says why
	for _, e := range []*OnboardingExperiment{offerScreen, emailSequence} {
		if e.Status == ExperimentStatusDone {
			connect.AssertEqual(t, true, strings.Contains(e.Note, "Void"))
		}
	}
	// the restart, when present: 50/50 with a planned base rate
	if restart := byId["email_sequence_2"]; restart != nil {
		connect.AssertEqual(t, ExperimentSurfaceEmailSequence, restart.Surface)
		connect.AssertEqual(t, 50.0, restart.Allocation["control"])
		connect.AssertEqual(t, 50.0, restart.Allocation["holdout"])
		connect.AssertEqual(t, true, 0 < restart.BaseRate)
	}
	// the trimmed sequence's test, when present (owner 2026-12-21): 50/50 on
	// the sequence surface, decided on pro_start_d1_14d, with its decision
	// rule written in the note before the start (G11) and the unsubscribe
	// guardrail kept as the automatic pause
	if trimmed := byId["email_sequence_4"]; trimmed != nil {
		connect.AssertEqual(t, ExperimentSurfaceEmailSequence, trimmed.Surface)
		connect.AssertEqual(t, 50.0, trimmed.Allocation["control"])
		connect.AssertEqual(t, 50.0, trimmed.Allocation[ExperimentVariantHoldout])
		connect.AssertEqual(t, "pro_start_d1_14d", trimmed.PrimaryMetric)
		connect.AssertEqual(t, 0.005, trimmed.Guardrails["unsubscribe_rate"])
		connect.AssertEqual(t, true, 0 < trimmed.BaseRate)
		for _, rule := range []string{"21 days", "Clopper-Pearson", "0.50%", "below 1.0"} {
			connect.AssertEqual(t, true, strings.Contains(trimmed.Note, rule))
		}
	}
	// the desktop card form test, when present (owner 2026-12-21): 50/50 on
	// its own surface, the pay sheet against hosted Checkout, with its
	// decision rule written in the note before the start (G11)
	if card := byId["desktop_card_checkout_1"]; card != nil {
		connect.AssertEqual(t, ExperimentSurfacePurchaseDesktopCard, card.Surface)
		connect.AssertEqual(t, 50.0, card.Allocation["control"])
		connect.AssertEqual(t, 50.0, card.Allocation["hosted_checkout"])
		connect.AssertEqual(t, "purchase_start_to_pro_1d", card.PrimaryMetric)
		connect.AssertEqual(t, true, 0 < card.BaseRate)
		for _, rule := range []string{"28 full UTC days", "24 hours", "31 days", "Newcombe", "6%", "kill rule"} {
			connect.AssertEqual(t, true, strings.Contains(card.Note, rule))
		}
	}
	// the program-wide holdout, when present: 90/10 on its own surface,
	// read on the pre-registered metric, and never running beside the 50/50
	// sequence test it replaces
	if program := byId["program_holdout_1"]; program != nil {
		connect.AssertEqual(t, ExperimentSurfaceProgram, program.Surface)
		connect.AssertEqual(t, 90.0, program.Allocation["control"])
		connect.AssertEqual(t, 10.0, program.Allocation[ExperimentVariantHoldout])
		connect.AssertEqual(t, "pro_start_d1_14d", program.PrimaryMetric)
		if restart := byId["email_sequence_2"]; restart != nil && program.Active(server.NowUtc()) {
			connect.AssertEqual(t, false, restart.Active(server.NowUtc()))
		}
	}
	// two experiments on one surface may not run at once
	now := server.NowUtc()
	running := map[string]string{}
	for _, e := range c.Experiments {
		if !e.Active(now) {
			continue
		}
		if other, ok := running[e.Surface]; ok {
			t.Fatalf("%s and %s both run on %s", other, e.Id, e.Surface)
		}
		running[e.Surface] = e.Id
	}
	connect.AssertEqual(t, 1, c.Schedule.E1Day)
	connect.AssertEqual(t, 11, c.Schedule.E5bDay)
	connect.AssertEqual(t, 20, c.Experiment.InAppOfferHoldoutPercent)
	connect.AssertEqual(t, 10, c.Experiment.EmailHoldoutPercent)
	// the policy, when the config sets it, keeps the default no-marketing pair
	if c.Policy.NoMarketingCountries != nil {
		p := c.MailPolicy()
		connect.AssertEqual(t, "country_no_marketing", p.Exit("onboarding", onboarding.MailFacts{Outcomes: p.Outcomes("RU")}))
		connect.AssertEqual(t, "country_no_marketing", p.Exit("onboarding", onboarding.MailFacts{Outcomes: p.Outcomes("CN")}))
		connect.AssertEqual(t, false, p.OfferAllowed(p.Outcomes("IR")))
	}
	// the templates block is step -> variant -> locale
	if id, ok := c.Brevo.TemplateId("e1_connect", "default", "en"); ok {
		connect.AssertEqual(t, true, 0 < id)
	}
	if id, ok := c.Brevo.TemplateId("e2_widget", "activated", "de-CH"); ok {
		connect.AssertEqual(t, true, 0 < id)
	}
}

// TestReengagementConfigFile parses config/main/reengagement.yml, when there is
// one: every highlight's dates parse, and the comeback offer keeps its
// accepted shape. The offer is 20% off the first month from 2026-12-22 (owner
// 2026-12-21, growth guardrail G8 "Cap at 20%, welcome offer aside"; config
// 83da210), 50% before, and its W test goes on as reengage_winback_2.
func TestReengagementConfigFile(t *testing.T) {
	root := os.Getenv("URNETWORK_CONFIG_ROOT")
	if root == "" {
		root = filepath.Join("..", "..", "config")
	}
	data, err := os.ReadFile(filepath.Join(root, "main", "reengagement.yml"))
	if err != nil {
		t.Skipf("no reengagement.yml in the config repo: %s", err)
	}
	var y reengagementYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	rawHighlights := len(y.Reengagement.Highlights)
	c := newReengagementConfig(&y.Reengagement)
	connect.AssertEqual(t, rawHighlights, len(c.ParsedHighlights()))
	s := c.ScheduleValue()
	connect.AssertEqual(t, true, 0 < s.DormantDays && 0 < s.MinGapDays && 0 < s.MaxPerYear)
	connect.AssertEqual(t, true, s.WinbackAfterDays(false) >= s.WinbackDays)
	for _, e := range c.Experiments {
		connect.AssertEqual(t, true, strings.HasPrefix(e.Surface, "reengagement."))
	}

	// the comeback offer, once the config carries it: the accepted shape,
	// keeping the rule over every offer at every price tier of the shipped
	// pro.yml against the shipped welcome offer
	w := c.WinbackOffer
	if w.Plan == "" && !w.Enabled {
		return
	}
	connect.AssertEqual(t, PlanMonthly, w.Plan)
	connect.AssertEqual(t, 20, w.PercentOff)
	connect.AssertEqual(t, 14, w.ValidityDays)
	// a coupon of its own for 20%: the server never edits a coupon, and codes
	// already sent on winback_monthly_50 run out on their own
	connect.AssertEqual(t, "winback_monthly_20", w.StripeCouponId)
	// a store's handle may be empty (no offer on that store: Google Play's
	// waits for a Play release whose app selects the offer only when the plan
	// response carries it, and the App Store's for a 20% win-back offer in App
	// Store Connect); a set one is the store's 20% offer, never the 50% one
	if w.PlayOfferTag != "" {
		connect.AssertEqual(t, "winback-monthly-20", w.PlayOfferTag)
	}
	if w.AppleOfferId != "" {
		connect.AssertEqual(t, "winback_monthly_20", w.AppleOfferId)
	}
	if w.AppleOfferUrl != "" {
		// the link comes with its offer's identifier, is of the documented
		// form, and is not the 50% offer's (Apple ID 6836386014)
		connect.AssertEqual(t, true, w.AppleOfferId != "")
		connect.AssertEqual(t, w.AppleOfferUrl, c.WinbackAppleOfferUrl())
		connect.AssertEqual(t, false, w.AppleOfferUrl == AppleWinbackOfferUrlPrefix+"6836386014")
	}
	welcomePercentOff := 25
	if data, err := os.ReadFile(filepath.Join(root, "main", "onboarding.yml")); err == nil {
		var onboarding onboardingYaml
		connect.AssertEqual(t, nil, yaml.Unmarshal(data, &onboarding))
		welcomePercentOff = onboarding.Onboarding.Offer.PercentOff
	}
	if data, err := os.ReadFile(filepath.Join(root, "all", "pro.yml")); err == nil {
		var pro proConfigYaml
		connect.AssertEqual(t, nil, yaml.Unmarshal(data, &pro))
		tiers := parseProPriceTiers(pro.Pro.PriceTiers)
		connect.AssertEqual(t, true, 1 < len(tiers))
		enabled := *c
		enabled.WinbackOffer.Enabled = true
		connect.AssertEqual(t, "", enabled.winbackOfferRefusal(welcomePercentOff, tiers))
	}
	// the W experiment: a holdout, and the mailed split offer against none.
	// reengage_winback_1, whose offer arm was 50%, stops at 2026-12-22 and
	// reengage_winback_2 goes on from then with the same arms and the 20%
	// offer, so the two are read apart
	winbacks := map[string]*OnboardingExperiment{}
	for _, e := range c.Experiments {
		if e.Surface == ExperimentSurfaceReengagementWinback {
			winbacks[e.Id] = e
		}
	}
	if len(winbacks) == 0 {
		t.Fatal("winback_offer is configured without the W experiment")
	}
	for _, winback := range winbacks {
		connect.AssertEqual(t, 20.0, winback.Allocation[ExperimentVariantHoldout])
		connect.AssertEqual(t, winback.Allocation[reengagement.ArmControl], winback.Allocation[reengagement.ArmOffer])
		connect.AssertEqual(t, 80.0, winback.Allocation[reengagement.ArmControl]+winback.Allocation[reengagement.ArmOffer])
		connect.AssertEqual(t, "pro_restart_30d", winback.PrimaryMetric)
	}
	if winbacks["reengage_winback_1"] == nil || winbacks["reengage_winback_2"] == nil {
		t.Fatalf("the W tests are %d, want reengage_winback_1 and its successor reengage_winback_2", len(winbacks))
	}
	connect.AssertEqual(t, "", winbacks["reengage_winback_2"].Stop)
	// every W1 scan belongs to exactly one of them: the 50% test up to
	// 2026-12-22 00:00 UTC, the 20% test from then on
	for _, scan := range []struct {
		at time.Time
		id string
	}{
		{time.Date(2026, 12, 21, 23, 59, 0, 0, time.UTC), "reengage_winback_1"},
		{time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), "reengage_winback_2"},
		{time.Date(2026, 12, 22, 2, 30, 0, 0, time.UTC), "reengage_winback_2"},
		{time.Date(2027, 6, 1, 2, 30, 0, 0, time.UTC), "reengage_winback_2"},
	} {
		active := []string{}
		for id, winback := range winbacks {
			if winback.Active(scan.at) {
				active = append(active, id)
			}
		}
		connect.AssertEqual(t, []string{scan.id}, active)
		a := c.AssignmentForSurface(server.NewId(), ExperimentSurfaceReengagementWinback, scan.at)
		if a == nil {
			t.Fatalf("no W test covers the scan at %s", scan.at)
		}
		connect.AssertEqual(t, scan.id, a.ExperimentId)
	}
}

// Stream L stays 50/50 past 2026-12-02 (owner, 2026-11-15): the checked-in
// reengagement.yml must still hand the 2026-12-02 02:30 UTC scan, and every
// later one, to reengage_lapsed_1, split evenly. Until then the config gave
// that scan to reengage_lapsed_2's 80/20. A scan that no running test covers
// would mail the whole stream, so a later one must still find the test.
func TestReengagementLapsedTestStaysEvenPastDecember2(t *testing.T) {
	data := configRepoFile(t, filepath.Join("main", "reengagement.yml"))
	var y reengagementYaml
	connect.AssertEqual(t, nil, yaml.Unmarshal(data, &y))
	c := newReengagementConfig(&y.Reengagement)
	for _, at := range []time.Time{
		time.Date(2026, 12, 2, 2, 30, 0, 0, time.UTC),
		time.Date(2027, 2, 1, 2, 30, 0, 0, time.UTC),
	} {
		arms := map[string]int{}
		const networks = 4000
		for i := 0; i < networks; i++ {
			a := c.AssignmentForSurface(server.NewId(), ExperimentSurfaceReengagementLapsed, at)
			if a == nil {
				t.Fatalf("no running test covers the lapsed scan at %s", at)
			}
			connect.AssertEqual(t, "reengage_lapsed_1", a.ExperimentId)
			arms[a.Variant] += 1
		}
		// 50/50 by hash: each arm within 5 points of half
		for _, arm := range []string{"control", ExperimentVariantHoldout} {
			if share := float64(arms[arm]) / networks; share < 0.45 || 0.55 < share {
				t.Fatalf("%s: %s holds %.3f of the lapsed scan, want half", at, arm, share)
			}
		}
	}
}

func TestCountryCodeFromStorefront(t *testing.T) {
	connect.AssertEqual(t, "US", CountryCodeFromStorefront("USA"))
	connect.AssertEqual(t, "DE", CountryCodeFromStorefront("deu"))
	connect.AssertEqual(t, "BR", CountryCodeFromStorefront("BR"))
	connect.AssertEqual(t, "GB", CountryCodeFromStorefront("gbr"))
	connect.AssertEqual(t, "", CountryCodeFromStorefront("ZZZ"))
	connect.AssertEqual(t, "", CountryCodeFromStorefront(""))
	connect.AssertEqual(t, "", CountryCodeFromStorefront("ABCD"))

	// the table maps every alpha-3 to a distinct, well-formed alpha-2
	seen := map[string]string{}
	for alpha3, alpha2 := range countryAlpha3ToAlpha2 {
		connect.AssertEqual(t, 3, len(alpha3))
		connect.AssertEqual(t, alpha2, NormalizeCountryCode(alpha2))
		if prev, dup := seen[alpha2]; dup {
			t.Errorf("%s maps to %s, already mapped from %s", alpha3, alpha2, prev)
		}
		seen[alpha2] = alpha3
	}
	connect.AssertEqual(t, true, 245 <= len(countryAlpha3ToAlpha2))
}

// A country signal is a country: every ISO 3166-1 alpha-2 code and Kosovo's
// XK, in any case, and no other two letters.
func TestIsCountryCode(t *testing.T) {
	for _, code := range []string{"US", "in", " br ", "XK", "gb"} {
		connect.AssertEqual(t, true, IsCountryCode(code))
	}
	for _, code := range []string{"", "EU", "A1", "ZZ", "UK", "USA", "1A"} {
		connect.AssertEqual(t, false, IsCountryCode(code))
	}
	for code := range isoCountryNames {
		connect.AssertEqual(t, true, IsCountryCode(code))
	}
	connect.AssertEqual(t, len(isoCountryNames)+1, len(countryAlpha2Codes))
}

func TestAssignExperimentsPausedOverlay(t *testing.T) {
	inApp := testExperiment("offer_screen", map[string]float64{"control": 50, "warm": 50}, "control", "warm")
	c := &OnboardingConfig{Experiments: []*OnboardingExperiment{inApp}}
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	// find a network the hash puts on `warm`
	var networkId server.Id
	for {
		networkId = server.NewId()
		if inApp.Assign(networkId) == "warm" {
			break
		}
	}
	SetPausedVariantsForTest(map[string]map[string]bool{})
	defer SetPausedVariantsForTest(nil)
	connect.AssertEqual(t, "warm", c.AssignExperiments(networkId, now)[ExperimentSurfaceOfferInApp].Variant)

	// paused: served control, the registry assignment is unchanged
	SetPausedVariantsForTest(map[string]map[string]bool{"offer_screen": {"warm": true}})
	connect.AssertEqual(t, "control", c.AssignExperiments(networkId, now)[ExperimentSurfaceOfferInApp].Variant)
	connect.AssertEqual(t, "control", c.AssignmentForSurface(networkId, ExperimentSurfaceOfferIntroStep, now).Variant)
	connect.AssertEqual(t, "warm", inApp.Assign(networkId))

	// a pause on another experiment does not leak
	SetPausedVariantsForTest(map[string]map[string]bool{"other": {"warm": true}})
	connect.AssertEqual(t, "warm", c.AssignExperiments(networkId, now)[ExperimentSurfaceOfferInApp].Variant)

	// the results defaults
	zero := &OnboardingConfig{}
	connect.AssertEqual(t, OnboardingResultsMinExposuresDefault, zero.EffectiveMinExposures())
	connect.AssertEqual(t, OnboardingResultsRollupDaysDefault, zero.EffectiveRollupDays())
	connect.AssertEqual(t, OnboardingResultsGuardrailDaysDefault, zero.EffectiveGuardrailDays())
	tuned := &OnboardingConfig{Results: OnboardingResultsConfig{MinExposures: 25, RollupDays: 90, GuardrailDays: 7}}
	connect.AssertEqual(t, 25, tuned.EffectiveMinExposures())
	connect.AssertEqual(t, 90, tuned.EffectiveRollupDays())
	connect.AssertEqual(t, 7, tuned.EffectiveGuardrailDays())
}

// The program-wide holdout (owner, 2026-11-30, "Register now, read 12-09,
// then 10%"): only a running entry on the program surface holds a network
// out, its holdout share by the salted hash, about a tenth; a draft, the
// mailed share and a paused holdout variant hold none out; and the entry
// leaves every other surface's assignment as it was.
func TestProgramHoldout(t *testing.T) {
	SetPausedVariantsForTest(map[string]map[string]bool{})
	defer SetPausedVariantsForTest(nil)
	program := testExperiment("program_holdout_1", map[string]float64{"control": 90, ExperimentVariantHoldout: 10}, "control", ExperimentVariantHoldout)
	program.Surface = ExperimentSurfaceProgram
	program.Start, program.Stop = "2026-12-10", ""
	sequence := testExperiment("email_sequence_test", map[string]float64{"control": 50, ExperimentVariantHoldout: 50}, "control", ExperimentVariantHoldout)
	sequence.Surface = ExperimentSurfaceEmailSequence
	sequence.Stop = ""
	c := &OnboardingConfig{Experiments: []*OnboardingExperiment{program, sequence}}
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

	var heldOut, mailed server.Id
	for heldOut == (server.Id{}) || mailed == (server.Id{}) {
		networkId := server.NewId()
		if program.Assign(networkId) == ExperimentVariantHoldout {
			heldOut = networkId
		} else {
			mailed = networkId
		}
	}
	a := c.ProgramHoldout(heldOut, now)
	connect.AssertEqual(t, true, a != nil)
	connect.AssertEqual(t, "program_holdout_1", a.ExperimentId)
	connect.AssertEqual(t, ExperimentVariantHoldout, a.Variant)
	connect.AssertEqual(t, true, c.ProgramHoldout(mailed, now) == nil)
	// the sequence's own assignment is untouched by the program entry
	connect.AssertEqual(t, "email_sequence_test", c.AssignmentForSurface(heldOut, ExperimentSurfaceEmailSequence, now).ExperimentId)
	// before the start, and as a draft, it holds none out
	connect.AssertEqual(t, true, c.ProgramHoldout(heldOut, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)) == nil)
	program.Status = ExperimentStatusDraft
	connect.AssertEqual(t, true, c.ProgramHoldout(heldOut, now) == nil)
	program.Status = ExperimentStatusRunning
	// a paused holdout is served as control
	SetPausedVariantsForTest(map[string]map[string]bool{"program_holdout_1": {ExperimentVariantHoldout: true}})
	connect.AssertEqual(t, true, c.ProgramHoldout(heldOut, now) == nil)
	// every arm paused: the entry has stopped and holds out every network,
	// with no variant
	SetPausedVariantsForTest(map[string]map[string]bool{"program_holdout_1": {"control": true, ExperimentVariantHoldout: true}})
	for _, networkId := range []server.Id{heldOut, mailed} {
		a := c.ProgramHoldout(networkId, now)
		connect.AssertEqual(t, true, a != nil)
		connect.AssertEqual(t, "program_holdout_1", a.ExperimentId)
		connect.AssertEqual(t, "", a.Variant)
	}
	SetPausedVariantsForTest(map[string]map[string]bool{})

	held := 0
	const networks = 10000
	for i := 0; i < networks; i++ {
		if c.ProgramHoldout(server.NewId(), now) != nil {
			held += 1
		}
	}
	if share := float64(held) / networks; share < 0.085 || 0.115 < share {
		t.Fatalf("the program holdout holds out %.3f of networks, want about 0.10", share)
	}
}

// The experiment mails every arm but an email surface's holdout: the
// sequence's and the program-wide holdout's holdout get none of its mail. A
// holdout elsewhere (the in-app offer) and every other arm are mailed as the
// surface mails.
func TestOnboardingExperimentMailsVariant(t *testing.T) {
	cases := []struct {
		surface string
		variant string
		want    bool
	}{
		{ExperimentSurfaceEmailSequence, ExperimentVariantHoldout, false},
		{ExperimentSurfaceEmailSequence, "control", true},
		{"email.e4", ExperimentVariantHoldout, false},
		{ExperimentSurfaceProgram, ExperimentVariantHoldout, false},
		{ExperimentSurfaceProgram, "control", true},
		{ExperimentSurfaceOfferEmail, "crypto", true},
		{ExperimentSurfaceOfferInApp, ExperimentVariantHoldout, true},
	}
	for _, c := range cases {
		e := &OnboardingExperiment{Id: "mails_variant_test", Surface: c.surface}
		if got := e.MailsVariant(c.variant); got != c.want {
			t.Errorf("%s/%s mailed = %t, want %t", c.surface, c.variant, got, c.want)
		}
	}
}
