// The kinds of `sidecarctl abuse` about network names (controller/network_name_staff_controller.go; sidecar DESIGN-NAMES.md
// section 5): the names agent's and the reviewer's client. cmd_abuse.go registers them with its own.

package main

import (
	"flag"
	"strings"
)

// Each kind as the abuse command takes it: its flags, and the body that it posts.
func networkNameStaffKindSpecs() []*abuseStaffKindSpec {
	caseKind := func(kind string, summary string) *abuseStaffKindSpec {
		return &abuseStaffKindSpec{
			kind:    kind,
			usage:   "-case-id=<case_id>",
			summary: summary,
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				caseId := flags.String("case-id", "", "the case's id")
				return func(body *abuseStaffKindBody) {
					body.id("case_id", "case-id", *caseId)
				}
			},
		}
	}
	return []*abuseStaffKindSpec{
		{
			kind:    "names_queue",
			usage:   "",
			summary: "Read the network names' day: every open case and claim, each claim that moved a name and nobody has looked at, and what the agent holds or hides (reviewer or names_agent).",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				return func(body *abuseStaffKindBody) {}
			},
		},
		caseKind("names_case", "Read a case about a network name whole (reviewer or names_agent). That it was read is written in it first."),
		{
			kind:    "names_check",
			usage:   "-case-id=<case_id> -check=<right_ok|right_no|authority_ok|authority_no|draft|note> -text=<text> [-links=<https link>,...]",
			summary: "Keep what a check at its source said: that the right exists, that the claimant can speak for it, a draft of a decision, or a note (reviewer or names_agent). Only staff read it.",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				caseId := flags.String("case-id", "", "the case's id")
				check := flags.String("check", "", "right_ok, right_no, authority_ok, authority_no, draft or note")
				text := flags.String("text", "", "the source and what it said")
				links := flags.String("links", "", "links to the source, separated by commas")
				return func(body *abuseStaffKindBody) {
					body.id("case_id", "case-id", *caseId)
					body.choice("check", "check", *check, []string{"right_ok", "right_no", "authority_ok", "authority_no", "draft", "note"})
					body.text("text", "text", *text)
					if *links != "" {
						body.set("links", strings.Split(*links, ","))
					}
				}
			},
		},
		{
			kind:    "names_ask",
			usage:   "-case-id=<case_id> -text=<text>",
			summary: "Ask the claimant for what is missing; without an answer the case closes after 14 days (reviewer or names_agent).",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				caseId := flags.String("case-id", "", "the case's id")
				text := flags.String("text", "", "what is missing, in words the claimant reads")
				return func(body *abuseStaffKindBody) {
					body.id("case_id", "case-id", *caseId)
					body.text("text", "text", *text)
				}
			},
		},
		{
			kind:    "names_message",
			usage:   "-case-id=<case_id> -to=<holder|claimant> -text=<text>",
			summary: "Write to one side of a case (reviewer or names_agent). Never says anything about the other side.",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				caseId := flags.String("case-id", "", "the case's id")
				to := flags.String("to", "", "holder or claimant")
				text := flags.String("text", "", "what they read")
				return func(body *abuseStaffKindBody) {
					body.id("case_id", "case-id", *caseId)
					body.choice("to", "to", *to, []string{"holder", "claimant"})
					body.text("text", "text", *text)
				}
			},
		},
		caseKind("names_notice", "Tell the network that has the name of a claim by right, once both checks say yes; its 20 days begin (reviewer or names_agent)."),
		caseKind("names_freeze", "Hold a name still under its open case. The agent's word ends after 24 hours unless a reviewer keeps it (reviewer or names_agent)."),
		caseKind("names_hide", "Keep a name out of public lists under its open case. The agent hides only impersonation, phishing and hate, for 24 hours (reviewer or names_agent)."),
		{
			kind:    "names_review",
			usage:   "-case-id=<case_id> [-keep] [-category=<impersonation|phishing|hate|other>]",
			summary: "Mark a case as looked at by a person: -keep lets what holds or hides the name stand, and without it that ends now (reviewer). Deletes the reports' own words.",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				caseId := flags.String("case-id", "", "the case's id")
				keep := flags.Bool("keep", false, "what holds or hides the name stands")
				category := flags.String("category", "", "the report's category, corrected")
				return func(body *abuseStaffKindBody) {
					body.id("case_id", "case-id", *caseId)
					body.set("keep", *keep)
					if *category != "" {
						body.choice("category", "category", *category, []string{"impersonation", "phishing", "hate", "other"})
					}
				}
			},
		},
		{
			kind:    "names_review_claim",
			usage:   "-claim-id=<claim_id> [-pause]",
			summary: "Mark a claim by an X account as looked at; -pause stops one that waits and gives it to a person as a case (reviewer).",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				claimId := flags.String("claim-id", "", "the claim's id")
				pause := flags.Bool("pause", false, "stop the claim until a person decides")
				return func(body *abuseStaffKindBody) {
					body.id("claim_id", "claim-id", *claimId)
					body.set("pause", *pause)
				}
			},
		},
		{
			kind:    "names_decide",
			usage:   "-case-id=<case_id> -decision=<upheld|refused|dismissed|rename|kept|reversed> [-reserve] (-reason=<text> | -reason-file=<file>)",
			summary: "Decide a case: upheld or refused for a claim, dismissed or rename for a report, kept or reversed for an appeal, which only another reviewer decides (reviewer). Both sides read the reason. -reserve keeps a renamed name from everybody.",
			register: func(flags *flag.FlagSet) func(body *abuseStaffKindBody) {
				caseId := flags.String("case-id", "", "the case's id")
				decision := flags.String("decision", "", "upheld, refused, dismissed, rename, kept or reversed")
				reserve := flags.Bool("reserve", false, "nobody has the name again after a rename")
				reasonFlags := registerAbuseStaffReasonFlags(flags)
				return func(body *abuseStaffKindBody) {
					body.id("case_id", "case-id", *caseId)
					body.choice("decision", "decision", *decision, []string{"upheld", "refused", "dismissed", "rename", "kept", "reversed"})
					body.set("reserve", *reserve)
					body.reason(reasonFlags)
				}
			},
		},
	}
}
