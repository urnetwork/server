package model

import (
	"fmt"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
)

// mmm/ONBOARDING-RETENTION.md P18: the desktop email goes only once its own
// template is uploaded. TemplateId falls back to a step's `default` variant,
// so it cannot say whether the variant itself exists; HasTemplateVariant does,
// and an id of 0 is "not uploaded".
func TestHasTemplateVariantIgnoresTheDefaultFallback(t *testing.T) {
	b := OnboardingBrevoConfig{Templates: map[string]map[string]map[string]int{
		onboarding.TemplateE2Widget: {
			onboarding.VariantActivated:    {"en": 58},
			onboarding.VariantNotActivated: {"en": 86},
		},
	}}
	if b.HasTemplateVariant(onboarding.TemplateE2Widget, onboarding.VariantDesktop) {
		t.Error("no desktop ids: the variant exists")
	}
	b.Templates[onboarding.TemplateE2Widget][TemplateVariantDefault] = map[string]int{"en": 1}
	if _, ok := b.TemplateId(onboarding.TemplateE2Widget, onboarding.VariantDesktop, "en"); !ok {
		t.Fatal("the fixture's default variant does not stand in")
	}
	if b.HasTemplateVariant(onboarding.TemplateE2Widget, onboarding.VariantDesktop) {
		t.Error("a default variant made the desktop variant exist")
	}
	b.Templates[onboarding.TemplateE2Widget][onboarding.VariantDesktop] = map[string]int{"en": 0, "de": 0}
	if b.HasTemplateVariant(onboarding.TemplateE2Widget, onboarding.VariantDesktop) {
		t.Error("ids of 0 made the desktop variant exist")
	}
	b.Templates[onboarding.TemplateE2Widget][onboarding.VariantDesktop]["de"] = 500
	if !b.HasTemplateVariant(onboarding.TemplateE2Widget, onboarding.VariantDesktop) {
		t.Error("an uploaded desktop template is not found")
	}
	if b.HasTemplateVariant("e9_unknown", onboarding.VariantDesktop) {
		t.Error("an unknown step has the variant")
	}
}

// registryBaseRateDeferral is how a running entry's note defers its planned
// base_rate: it says, in one sentence, that base_rate is set before the
// decision is read, as offer_never_connected_1's does ("read the first matured
// week's control rate and set base_rate from it before reading a sequential
// decision"). A note that only says there is no rate yet does not match.
var registryBaseRateDeferral = regexp.MustCompile(`\bset base_rate\b[^.]*\bbefore reading\b`)

// registryBaseRateProblem is the registry's base_rate rule as the registry
// stands (owner 2026-12-21, "Test follows the config"), or "" when e keeps it:
//   - a done entry decides nothing more, so it is not checked;
//   - a base_rate that is given is in (0, 1), whatever the status;
//   - a draft assigns nothing, so it needs a base_rate only once it runs;
//   - a running (or paused) entry without one must say in its note when it
//     is set (registryBaseRateDeferral), so a bare missing base_rate fails.
func registryBaseRateProblem(e *OnboardingExperiment) string {
	if e.Status == ExperimentStatusDone {
		return ""
	}
	if e.BaseRate != 0 {
		if e.BaseRate < 0 || 1 <= e.BaseRate {
			return fmt.Sprintf("its planned base_rate %g is not in (0, 1)", e.BaseRate)
		}
		return ""
	}
	if e.Status == ExperimentStatusDraft {
		return ""
	}
	if registryBaseRateDeferral.MatchString(e.Note) {
		return ""
	}
	return fmt.Sprintf("it is %s with no planned base_rate, and its note does not say when it is set (\"set base_rate ... before reading ...\")", e.Status)
}

// The base_rate rule on made-up entries, so it is shown to fail a bare
// missing base_rate whatever the checked-in registry holds today.
func TestOnboardingRegistryBaseRateRule(t *testing.T) {
	deferral := "No control rate on connect_d7_21d exists from before the start: read the first matured week's control rate and set base_rate from it before reading a sequential decision."
	for _, c := range []struct {
		name   string
		e      OnboardingExperiment
		passes bool
	}{
		{"running with a base_rate", OnboardingExperiment{Status: ExperimentStatusRunning, BaseRate: 0.0012}, true},
		{"running with no base_rate and no note", OnboardingExperiment{Status: ExperimentStatusRunning}, false},
		{"running with no base_rate and a note that does not say when", OnboardingExperiment{Status: ExperimentStatusRunning, Note: "No control rate on connect_d7_21d exists from before the start."}, false},
		{"running with no base_rate and a note that splits the deferral across sentences", OnboardingExperiment{Status: ExperimentStatusRunning, Note: "We will set base_rate later. Then, before reading, look again."}, false},
		{"running with no base_rate and a note that says when it is set", OnboardingExperiment{Status: ExperimentStatusRunning, Note: deferral}, true},
		{"running with a base_rate of 1", OnboardingExperiment{Status: ExperimentStatusRunning, BaseRate: 1}, false},
		{"running with a negative base_rate and a deferral", OnboardingExperiment{Status: ExperimentStatusRunning, BaseRate: -0.1, Note: deferral}, false},
		{"paused with no base_rate and no note", OnboardingExperiment{Status: ExperimentStatusPaused}, false},
		{"draft with no base_rate", OnboardingExperiment{Status: ExperimentStatusDraft}, true},
		{"draft with a base_rate", OnboardingExperiment{Status: ExperimentStatusDraft, BaseRate: 0.00168}, true},
		{"draft with a base_rate out of range", OnboardingExperiment{Status: ExperimentStatusDraft, BaseRate: 1.5}, false},
		{"done with no base_rate", OnboardingExperiment{Status: ExperimentStatusDone}, true},
	} {
		if problem := registryBaseRateProblem(&c.e); (problem == "") != c.passes {
			t.Errorf("%s: passes = %t, want %t (%s)", c.name, problem == "", c.passes, problem)
		}
	}
}

// mmm/ONBOARDING-RETENTION.md P3, pinned on the checked-in config/main
// onboarding.yml (server.Testing_ConfigCheckoutFile),
// as the registry stands (owner 2026-12-21, "Test follows the config"): a test
// that is not done decides on a metric both of its arms can reach, and keeps
// registryBaseRateProblem's base_rate rule. email_sequence_2 was to decide on
// app_open_48h, which is written only after a landing click: its holdout gets
// no email, so the metric was zero there by construction (6 of 1,313 control
// and 0 of 130 holdout networks in email_sequence's last cohorts). Its
// pre-registration of 2026-11-30 (factury
// research/email-sequence-2-preregistration-2026-11-30.md) then moved it from
// connect_7d, which about 78% of email sign-ups reach before E1 goes out, to
// pro_start_d1_14d at the mailed arm's interim rate, 0.0012. offer_screen_2
// had no base_rate.
func TestOnboardingRegistryRestartsCanDecide(t *testing.T) {
	data := server.Testing_ConfigCheckoutFile(t, "main/onboarding.yml")
	var y onboardingYaml
	if err := yaml.Unmarshal(data, &y); err != nil {
		t.Fatal(err)
	}
	c := newOnboardingConfig(&y)
	byId := map[string]*OnboardingExperiment{}
	for _, e := range c.Experiments {
		byId[e.Id] = e
	}
	for _, e := range c.Experiments {
		if e.Status == ExperimentStatusDone {
			continue
		}
		if _, holdout := e.Variants[ExperimentVariantHoldout]; holdout && e.Surface == ExperimentSurfaceEmailSequence && e.PrimaryMetric == "app_open_48h" {
			t.Errorf("%s decides on app_open_48h, which its mail-less holdout cannot reach", e.Id)
		}
		if problem := registryBaseRateProblem(e); problem != "" {
			t.Errorf("%s: %s", e.Id, problem)
		} else if e.BaseRate == 0 {
			t.Logf("%s (%s) has no base_rate yet, as the rule allows", e.Id, e.Status)
		}
	}
	restart := byId["email_sequence_2"]
	if restart == nil {
		t.Fatal("email_sequence_2 is not in the registry")
	}
	if restart.PrimaryMetric != "pro_start_d1_14d" || restart.BaseRate != 0.0012 {
		t.Errorf("email_sequence_2 decides on %s at a base rate of %g, want pro_start_d1_14d at 0.0012", restart.PrimaryMetric, restart.BaseRate)
	}
	offer := byId["offer_screen_2"]
	if offer == nil {
		t.Fatal("offer_screen_2 is not in the registry")
	}
	if offer.PrimaryMetric != "purchase_started_7d" || offer.BaseRate != 0.0047 {
		t.Errorf("offer_screen_2 decides on %s at a base rate of %g, want purchase_started_7d at 0.0047", offer.PrimaryMetric, offer.BaseRate)
	}
}
