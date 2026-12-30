// The kinds about network names, for cmd_abuse_test.go's tests of every kind.

package main

// One case for each kind at the least, with the body that it has to send.
func testNetworkNameKindCases() []*testAbuseKindCase {
	caseId := "-case-id=" + testAbuseKindCaseId
	cases := []*testAbuseKindCase{
		{kind: "names_queue", args: []string{}, wantBody: map[string]any{"kind": "names_queue"}},
		{
			kind: "names_check",
			args: []string{caseId, "-check=right_ok", "-text=In the register, in force.", "-links=https://register.example/1,https://register.example/2"},
			wantBody: map[string]any{
				"kind": "names_check", "case_id": testAbuseKindCaseId, "check": "right_ok", "text": "In the register, in force.",
				"links": []string{"https://register.example/1", "https://register.example/2"},
			},
		},
		{
			kind:     "names_ask",
			args:     []string{caseId, "-text=Please send the number."},
			wantBody: map[string]any{"kind": "names_ask", "case_id": testAbuseKindCaseId, "text": "Please send the number."},
		},
		{
			kind:     "names_message",
			args:     []string{caseId, "-to=holder", "-text=We have your answer."},
			wantBody: map[string]any{"kind": "names_message", "case_id": testAbuseKindCaseId, "to": "holder", "text": "We have your answer."},
		},
		{
			kind:     "names_review",
			args:     []string{caseId, "-keep", "-category=phishing"},
			wantBody: map[string]any{"kind": "names_review", "case_id": testAbuseKindCaseId, "keep": true, "category": "phishing"},
		},
		{
			kind:     "names_review_claim",
			args:     []string{"-claim-id=" + testAbuseKindCaseId, "-pause"},
			wantBody: map[string]any{"kind": "names_review_claim", "claim_id": testAbuseKindCaseId, "pause": true},
		},
		{
			kind: "names_decide",
			args: []string{caseId, "-decision=rename", "-reserve", "-reason=It claims to be a bank."},
			wantBody: map[string]any{
				"kind": "names_decide", "case_id": testAbuseKindCaseId, "decision": "rename", "reserve": true, "reason": "It claims to be a bank.",
			},
		},
	}
	for _, kind := range []string{"names_case", "names_notice", "names_freeze", "names_hide"} {
		cases = append(cases, &testAbuseKindCase{
			kind: kind, args: []string{caseId}, wantBody: map[string]any{"kind": kind, "case_id": testAbuseKindCaseId},
		})
	}
	return cases
}
