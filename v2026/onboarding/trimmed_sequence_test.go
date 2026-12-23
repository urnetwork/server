// SPDX-License-Identifier: MPL-2.0

package onboarding

import (
	"slices"
	"strings"
	"testing"
)

// walkSequence runs the sequence from E1 for facts that hold the whole time
// (a connection at or after sign-up, before E1), as the controller chains the
// steps by Decision.NextStep, and returns what each step sent.
func walkSequence(t *testing.T, f Facts) []string {
	t.Helper()
	var sent []string
	step := StepE1
	for range 10 {
		d := Decide(step, f)
		if d.Action == ActionSend {
			sent = append(sent, step+" "+d.Template+"/"+d.Variant)
		}
		if d.Action == ActionExit || d.NextStep == "" {
			return sent
		}
		step = d.NextStep
	}
	t.Fatalf("the sequence did not end: %v", sent)
	return nil
}

// The trimmed sequence (owner 2026-12-21, option C of the unsubscribe
// investigation): a never-connected network gets E1 and the day 7 setup help
// on either path; a connected one gets E2 and E3a on path A, and E2, the E3b
// feedback and the E4b offer on path B; E4a and E5b are gone.
func TestTrimmedSequence(t *testing.T) {
	never := func(path string) Facts {
		f := healthy(path)
		f.SetupHelpTemplate = true
		return f
	}
	connected := func(path string) Facts {
		f := never(path)
		f.HasConnected = true
		// a phone whose app has the widget, so E2 has its email
		f.Platform = "android"
		f.WidgetBuild = true
		return f
	}
	pathAOffer := func(f Facts) Facts {
		// the in-app offer, on its last day when E3a runs
		f.OfferState = OfferStateActive
		f.OfferEndsSoon = true
		return f
	}
	inControlArm := func(f Facts) Facts {
		f.NeverConnectedExperiment = "offer_never_connected_1"
		f.NeverConnectedArm = NeverConnectedArmControl
		return f
	}
	cases := []struct {
		name  string
		facts Facts
		want  []string
	}{
		{"never connected, path B", never(PathB), []string{"e1 e1_connect/default", "e4 e4b_setup_help/default"}},
		{"never connected, path A", pathAOffer(never(PathA)), []string{"e1 e1_connect/default", "e4 e4b_setup_help/default"}},
		{"never connected, path B, the setup help arm", func() Facts {
			f := never(PathB)
			f.NeverConnectedExperiment, f.NeverConnectedArm = "offer_never_connected_1", NeverConnectedArmSetupHelp
			return f
		}(), []string{"e1 e1_connect/default", "e4 e4b_setup_help/default"}},
		// the never-connected offer test's control arm keeps the offer on day
		// 7, and its last day (E5b) is gone
		{"never connected, path B, the offer test's control arm", inControlArm(never(PathB)), []string{"e1 e1_connect/default", "e4 e4b_offer/default"}},
		{"connected, path B", connected(PathB), []string{"e2 e2_widget/activated", "e3 e4_feedback/engaged", "e4 e4b_offer/default"}},
		{"connected, path A", pathAOffer(connected(PathA)), []string{"e2 e2_widget/activated", "e3 e3_last_chance/default"}},
	}
	for _, c := range cases {
		got := walkSequence(t, c.facts)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: sent %v, want %v", c.name, got, c.want)
		}
		if 3 < len(got) {
			t.Errorf("%s: %d emails", c.name, len(got))
		}
	}
}

// None of the dropped emails is ever decided, whatever the facts: E2's
// not-activated nudge, the not-activated feedback, E4a's feedback and E5b.
func TestTrimmedSequenceNeverSendsTheDroppedEmails(t *testing.T) {
	bools := []bool{false, true}
	for _, path := range []string{PathA, PathB} {
		for _, hasConnected := range bools {
			for _, feedbackSent := range bools {
				for _, offerState := range []string{OfferStateNone, OfferStateActive, OfferStateRedeemed, OfferStateExpired} {
					for _, arm := range []string{"", NeverConnectedArmControl, NeverConnectedArmSetupHelp} {
						f := healthy(path)
						f.HasConnected = hasConnected
						f.FeedbackEmailSent = feedbackSent
						f.OfferState = offerState
						f.OfferEndsSoon = offerState == OfferStateActive
						f.NeverConnectedArm = arm
						f.SetupHelpTemplate = true
						f.Platform = "android"
						f.WidgetBuild = true
						for _, step := range []string{StepE1, StepE2, StepE3, StepE4, StepE5} {
							d := Decide(step, f)
							where := strings.Join([]string{path, step, d.Template, d.Variant}, " ")
							if d.Action != ActionSend {
								continue
							}
							if d.Variant == VariantNotActivated {
								t.Errorf("%s: the not-activated %s is dropped", where, d.Template)
							}
							if path == PathA && step == StepE4 && d.Template != TemplateE4bSetupHelp {
								t.Errorf("%s: E4a's feedback is dropped", where)
							}
							if step == StepE5 {
								t.Errorf("%s: E5b is dropped", where)
							}
							if d.Template == TemplateE4bSetupHelp && hasConnected {
								t.Errorf("%s: the setup help went to a connected network", where)
							}
						}
					}
				}
			}
		}
	}
}

// The setup help carries the not-activated feedback email's one-tap reasons,
// in the same order, as the app's reason codes.
func TestSetupHelpReasonLinks(t *testing.T) {
	p := BuildParams(ParamsInput{Template: TemplateE4bSetupHelp, Variant: VariantDefault, Token: "T", SiteUrl: "https://ur.io/"})
	q := BuildParams(ParamsInput{Template: TemplateE4Feedback, Variant: VariantNotActivated, Token: "T", SiteUrl: "https://ur.io/"})
	want := map[string]string{
		"reason_url_1": "https://ur.io/f/T?why=not_needed",
		"reason_url_2": "https://ur.io/f/T?why=not_working",
		"reason_url_3": "https://ur.io/f/T?why=trust",
		"reason_url_4": "https://ur.io/f/T?why=other",
	}
	for k, v := range want {
		if p[k] != v {
			t.Errorf("setup help %s = %q, want %q", k, p[k], v)
		}
		if q[k] != v {
			t.Errorf("feedback %s = %q, want %q", k, q[k], v)
		}
	}
	if _, ok := p["reason_url_5"]; ok {
		t.Errorf("setup help has a fifth reason: %v", p)
	}
}
