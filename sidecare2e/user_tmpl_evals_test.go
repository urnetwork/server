//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TMPL-15: the eval suite measures a rule against no rule.
package sidecare2e

import "testing"

// TMPL-15 whole. No part of it is reachable from a person's devices yet. The statistics it holds are checked where they
// are computed, by sidecar's TestProgramTemplateEvalClusters and TestProgramTemplateEvalReport.
func TestE2eUserTmpl15(t *testing.T) {
	t.Skip("not run. Missing in the product: the miner that makes tasks of merged pull requests; any caller of the evaluation " +
		"(templateEvalPlan's prepare, evaluate and due are called by tests alone), so no preview of its tasks, runs, cost and smallest effect, no kind 21 raise and no weekly run on a changed rule; " +
		"and an install that can finish: the template's one check is a bare `inspect eval`, which has no task to run in a person's repository and prints no JSON list, the only report its reader takes")
}
