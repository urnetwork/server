package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type launchPlaybook struct {
	Schema int `yaml:"schema"`
	Season struct {
		EpochCount                  int    `yaml:"epoch_count"`
		SubmissionWindowSeconds     int    `yaml:"submission_window_seconds"`
		PreparationWindowSeconds    int    `yaml:"preparation_window_seconds"`
		SubmissionFeeUsd            int    `yaml:"submission_fee_usd"`
		QueueLimit                  int    `yaml:"queue_limit"`
		ScoreTimeoutSeconds         int    `yaml:"score_timeout_seconds"`
		BaselineSourcePolicy        string `yaml:"baseline_source_policy"`
		ScoreBaselineScope          string `yaml:"score_baseline_scope"`
		ScoreBaselineReplicateCount int    `yaml:"score_baseline_replicates"`
		CandidateReplicateCount     int    `yaml:"candidate_replicates_per_submission"`
		FirstAttemptOrder           string `yaml:"first_attempt_order"`
		LaterAttemptOrder           string `yaml:"later_attempt_order"`
		BaselineFailurePolicy       string `yaml:"baseline_failure_policy"`
		HostDriftPolicy             string `yaml:"host_drift_policy"`
	} `yaml:"season"`
	Significance struct {
		Authority                 string  `yaml:"authority"`
		Method                    string  `yaml:"method"`
		Alpha                     float64 `yaml:"alpha"`
		InitialImprovementPercent float64 `yaml:"initial_improvement_percent"`
		ThresholdScope            string  `yaml:"threshold_scope"`
		ControlSampleScope        string  `yaml:"control_sample_scope"`
		ControlIdentity           string  `yaml:"control_identity"`
		NoWinnerPolicy            string  `yaml:"no_winner_policy"`
	} `yaml:"significance"`
	HonestyReview struct {
		Ordering            string `yaml:"ordering"`
		NormalizedScoreRole string `yaml:"normalized_score_role"`
	} `yaml:"honesty_review"`
	EvaluationSource struct {
		Repositories []string `yaml:"repositories"`
	} `yaml:"evaluation_source"`
	Checklist []struct {
		Id     string `yaml:"id"`
		Status string `yaml:"status"`
	} `yaml:"checklist"`
}

func TestHostBuildAndRunEntrypoints(t *testing.T) {
	makefileBytes, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	makefile := string(makefileBytes)
	for _, required := range []string{
		"all: clean build",
		"BUILD_DIR := build/$(GOOS)/$(GOARCH)",
		"CGO_ENABLED=0",
		"$(GO) build",
		"test:",
		"./tests.sh",
	} {
		if !strings.Contains(makefile, required) {
			t.Errorf("Makefile is missing %q", required)
		}
	}

	runnerBytes, err := os.ReadFile("run-local-main.sh")
	if err != nil {
		t.Fatal(err)
	}
	runner := string(runnerBytes)
	for _, required := range []string{
		"WARP_ENV=\"$env\"",
		"BRINGYOUR_POSTGRES_HOSTNAME=\"127.0.0.1\"",
		"BRINGYOUR_REDIS_HOSTNAME=\"127.0.0.1\"",
		"exec go run . \"$@\"",
	} {
		if !strings.Contains(runner, required) {
			t.Errorf("run-local-main.sh is missing %q", required)
		}
	}

	testsBytes, err := os.ReadFile("tests.sh")
	if err != nil {
		t.Fatal(err)
	}
	tests := string(testsBytes)
	if !strings.Contains(tests, "go test") || !strings.Contains(tests, "-race") {
		t.Fatal("tests.sh must run the Go package under the race detector")
	}
	if !strings.Contains(tests, "^TestRunMainCompleteSixEpochLifecycle$") {
		t.Fatal("tests.sh must always run the deterministic six-epoch lifecycle tier")
	}
	if strings.Contains(strings.ToLower(tests), "python") {
		t.Fatal("tests.sh must remain Go-only")
	}

	seasonHarnessBytes, err := os.ReadFile("run-main.sh")
	if err != nil {
		t.Fatal(err)
	}
	seasonHarness := string(seasonHarnessBytes)
	for _, required := range []string{
		"set -euo pipefail",
		"WARP_HOME=${WARP_HOME:-$workspace_root}",
		"/competition/generate-staging-round",
		"staging-worker",
		"--replace-current",
		"SIM_LATENCY_STAGING_WINDOW_SECONDS",
		".staging == true",
		"/competition/generate-round",
		".staging == false",
		"competitionworker",
		"--check",
		"sudo -n --preserve-env=",
		"epoch-review",
		"pending_review",
		"promote --epoch=",
		"--no-winner",
		"return 20",
	} {
		if !strings.Contains(seasonHarness, required) {
			t.Errorf("run-main.sh is missing fail-closed lifecycle contract %q", required)
		}
	}
	if !strings.Contains(seasonHarness, "advance_staging() {\n    preflight_worker staging\n    close_staging_round") {
		t.Fatal("advance-staging must preflight the worker before closing admission")
	}
	if strings.Contains(strings.ToLower(seasonHarness), "python") {
		t.Fatal("run-main.sh must remain Go/shell-only")
	}
	seasonRunbook, err := os.ReadFile("RUN-MAIN.md")
	if err != nil {
		t.Fatal(err)
	}
	// Model-role contracts survive prose line wrapping but must keep the exact
	// model, reasoning level, and ownership required by the current handoff.
	runbook := strings.Join(strings.Fields(string(seasonRunbook)), " ")
	for _, required := range []string{
		"Mandatory candidate review",
		"Use Sol 6.1 (`gpt-6.1-sol`) with low reasoning for all test execution",
		"failure or suspected flake must be handed to Sol 6.1 (`gpt-6.1-sol`) with max reasoning to diagnose the root cause, implement the correction, and add a deterministic regression test",
		"A separate Sol 6.1 low agent then reruns the affected test and required suite",
		"do not accept a debugging agent's test run as the independent completion result",
		"Use GPT-6.2 Astra at `max` for competition code review and honesty/safety review.",
		"Review the authenticated patch and frozen evidence, including useful traffic preservation and production-client benefit.",
		"Record the actual reviewer model and reasoning effort.",
		"Missing evidence holds progression; it is not an approval or a finding of dishonesty.",
		"The frozen `elected_winner_snow_union_v2` policy still requires genuine Qwen and Gemma evidence and all twelve attributed findings.",
		"use an authorized Astra import for that round; if no such path is authorized, hold review and obtain the policy change before closing.",
		"Never label Astra findings as Snow output or waive independent evaluator qualification.",
		"manual approval binds the current elected decision, job/patch/review and exact selected product source lock.",
		"Uncertainty blocks; it must not be fabricated as either approval or misconduct.",
		"Sol 6.1 max retains implementation, debugging, and source/config merge/push ownership after the required independent review",
		"The low-reasoning test agent must not approve candidates, merge branches, or push source/config refs",
		"Sol 6.1 max owns the source pull/merge and release review; Sol 6.1 low owns independent regression and image validation",
		"Before qualifying the repaired evaluator, Sol 6.1 low must independently exercise the deterministic regressions",
		"fabricated measurements",
		"status 20",
		"mode-0700 temporary directory",
		"After epoch 6",
	} {
		if !strings.Contains(runbook, required) {
			t.Errorf("RUN-MAIN.md is missing agent handoff contract %q", required)
		}
	}
	// The Epoch 2 amendment binds the official import and historical reviewer
	// identity to the original record.
	const officialHeading = "\n### Epoch 2 official Astra amendment (2026-11-17)\n"
	const legacyHeading = "\n\nLegacy v1 candidate honesty review"
	beforeOfficial, remainder, hasOfficial := strings.Cut(string(seasonRunbook), officialHeading)
	official, afterOfficial, hasEnd := strings.Cut(remainder, legacyHeading)
	if !hasOfficial || !hasEnd {
		t.Fatal("RUN-MAIN.md is missing the bounded epoch-two official review section")
	}
	officialRunbook := strings.Join(strings.Fields(official), " ")
	for _, required := range []string{
		"`reviewer_model: gpt-6.2-astra` and `reviewer_reasoning: max`",
		"Historical `gpt-6-astra` / `max` reviews retain their original identity and digest",
		"`official_review_import_sha256`",
		"`native_qualification_waived: false`",
	} {
		if !strings.Contains(officialRunbook, required) {
			t.Errorf("RUN-MAIN.md is missing official review provenance contract %q", required)
		}
	}
	roleRunbook := strings.Join(strings.Fields(beforeOfficial+legacyHeading+afterOfficial), " ")
	for _, stale := range []string{
		"gpt-6-sol",
		"gpt-6-astra",
		"The prospective production policy uses Snow's two reviewers:",
		"Sol medium",
		"Terra max",
		"Use Terra (`gpt-5.6-terra`) with max reasoning",
		"Use Terra (`gpt-5.6-terra`) with medium reasoning",
		"Terra medium",
		"Terra must not",
	} {
		checked := runbook
		if stale == "gpt-6-astra" {
			checked = roleRunbook
		}
		if strings.Contains(checked, stale) {
			t.Errorf("RUN-MAIN.md retains superseded agent handoff contract %q", stale)
		}
	}
	incidentRunbook, err := os.ReadFile("launch/STAGING-4-G5-INCIDENT.md")
	if err != nil {
		t.Fatal(err)
	}
	// Keep current release instructions aligned without rewriting historical
	// model identities in the incident's captured validation evidence.
	incident := strings.Join(strings.Fields(string(incidentRunbook)), " ")
	if !strings.Contains(incident, "Have an independent Sol 6.1 low agent verify that the tests reproduce the pre-fix behavior and pass on the repaired source; Sol 6.1 max reviews the repair and merges") {
		t.Error("STAGING-4-G5-INCIDENT.md is missing the current release-review model roles")
	}
	for _, stale := range []string{"Have Terra medium verify", "Have Sol medium verify", "Astra max reviews the repair and merges"} {
		if strings.Contains(incident, stale) {
			t.Errorf("STAGING-4-G5-INCIDENT.md retains superseded release-review role %q", stale)
		}
	}
}

// The current and recorded automation contracts retain their review
// requirements and the same test and implementation roles.
func TestActiveHarnessDocumentationUsesSol61Roles(t *testing.T) {
	cases := []struct {
		path     string
		required []string
	}{
		{path: "AUTOMATION.md", required: []string{
			"For reviews going forward, use GPT-6.2 Astra at `max`.",
			"Record `gpt-6.2-astra` and `max` for new authorized Astra code and honesty/safety reviews.",
			"Use an authorized Astra import where the frozen contract still expects Snow; do not change provider attribution.",
			"Retain authenticated provider evidence for both members under `elected_winner_snow_union_v2`.",
			"missing, malformed, unavailable or uncertain evidence holds progression",
			"Sol 6.1 max retains implementation, debugging, correction and source/config merges",
			"an independent Sol 6.1 low agent executes tests",
		}},
		{path: "FINAL-AUTOMATE.md", required: []string{
			"Snow's two reviewers, `qwen3.8-27b` (`xhigh`) and `gemma-4-26b-a4b` (`high`)",
			"Both must approve; retain the union of their attributed findings",
			"`elected_winner_snow_union_v2`",
			"runbook's Snow two-model formal review, Sol 6.1 (`gpt-6.1-sol`) max implementation/debugging/source-merge ownership, and independent Sol 6.1 low test ownership",
		}},
	}
	for _, c := range cases {
		content, err := os.ReadFile(c.path)
		if err != nil {
			t.Fatal(err)
		}
		documentation := strings.Join(strings.Fields(string(content)), " ")
		for _, required := range c.required {
			if !strings.Contains(documentation, required) {
				t.Errorf("%s is missing agent handoff contract %q", c.path, required)
			}
		}
		for _, stale := range []string{"gpt-6-sol", "gpt-6-astra", "gpt-5.6-terra", "Astra max", "Astra-max", "Sol medium", "Sol-medium", "Terra max", "Terra medium"} {
			if strings.Contains(documentation, stale) {
				t.Errorf("%s retains superseded agent handoff contract %q", c.path, stale)
			}
		}
	}
}

func TestRunMainAdvancesAndExplicitlyReplacesStagingRounds(t *testing.T) {
	commandPath := runMainTestCommandPath(t)
	cases := []struct {
		name           string
		currentStatus  string
		replaceCurrent bool
	}{
		{name: "advance finalized", currentStatus: "finalized", replaceCurrent: false},
		{name: "replace open", currentStatus: "open", replaceCurrent: true},
	}
	for _, c := range cases {
		requestCount := 0
		var stagingRequest struct {
			OpensAt        time.Time `json:"opens_at"`
			ClosesAt       time.Time `json:"closes_at"`
			RevealAt       time.Time `json:"reveal_at"`
			ReplaceCurrent bool      `json:"replace_current"`
		}
		apiServer := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
			response.Header().Set("Content-Type", "application/json")
			if request.Header.Get("Authorization") != "Bearer synthetic-stage-token" {
				response.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch {
			case request.Method == http.MethodGet && request.URL.Path == "/competition/info":
				_ = json.NewEncoder(response).Encode(map[string]any{
					"active_round": nil,
					"staging_round": map[string]any{
						"round_id": "00000000-0000-0000-0000-000000000001",
						"epoch":    0, "staging": true, "status": c.currentStatus,
					},
				})
			case request.Method == http.MethodPost && request.URL.Path == "/competition/generate-staging-round":
				requestCount++
				decoder := json.NewDecoder(request.Body)
				decoder.DisallowUnknownFields()
				if err := decoder.Decode(&stagingRequest); err != nil {
					t.Errorf("%s staging request: %v", c.name, err)
				}
				response.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(response).Encode(map[string]any{
					"round_id": "00000000-0000-0000-0000-000000000002",
					"epoch":    1, "staging": true, "status": "open",
				})
			default:
				response.WriteHeader(http.StatusNotFound)
			}
		}))
		tokenPath := filepath.Join(t.TempDir(), "operator.token")
		if err := os.WriteFile(tokenPath, []byte("synthetic-stage-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sourceConfigPath := filepath.Join(t.TempDir(), "sim-latency.yml")
		if err := os.WriteFile(sourceConfigPath, []byte("epochs:\n  - epoch: 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		binaryPath := filepath.Join(t.TempDir(), "sim-latency")
		sourceRecordBytes, err := json.Marshal(sourceRecord{
			Schema:       1,
			Epoch:        0,
			Branch:       stagingEvaluationSourceBranch,
			Repositories: sourceTestCommits(strings.Repeat("a", 40)),
		})
		if err != nil {
			t.Fatal(err)
		}
		binaryFixture := `#!/usr/bin/env bash
set -euo pipefail
[[ ${1:-} == staging-source-check ]]
printf '%s\n' '` + string(sourceRecordBytes) + "'\n"
		if err := os.WriteFile(binaryPath, []byte(binaryFixture), 0o700); err != nil {
			t.Fatal(err)
		}
		arguments := []string{"./run-main.sh", "staging"}
		if c.replaceCurrent {
			arguments = append(arguments, "--replace-current")
		}
		command := exec.Command("/bin/bash", arguments...)
		command.Env = append(os.Environ(),
			"PATH="+commandPath,
			"SIM_LATENCY_API_URL="+apiServer.URL,
			"SIM_LATENCY_OPERATOR_TOKEN_FILE="+tokenPath,
			"SIM_LATENCY_SOURCE_CONFIG="+sourceConfigPath,
			"SIM_LATENCY_BINARY="+binaryPath,
			"SIM_LATENCY_STATE_DIR="+t.TempDir(),
			"SIM_LATENCY_STAGING_WINDOW_SECONDS=120",
		)
		output, err := command.CombinedOutput()
		apiServer.Close()
		if err != nil {
			t.Fatalf("%s run-main staging: %v\n%s", c.name, err, output)
		}
		if requestCount != 1 || stagingRequest.ReplaceCurrent != c.replaceCurrent ||
			!stagingRequest.RevealAt.Equal(stagingRequest.ClosesAt) ||
			stagingRequest.ClosesAt.Sub(stagingRequest.OpensAt) != 2*time.Minute {
			t.Errorf("%s request count=%d body=%+v", c.name, requestCount, stagingRequest)
		}
	}
}

func TestLaunchPlaybookFreezesWeeklySixEpochContract(t *testing.T) {
	bytes, err := os.ReadFile("playbook.yml")
	if err != nil {
		t.Fatal(err)
	}
	var playbook launchPlaybook
	if err := yaml.Unmarshal(bytes, &playbook); err != nil {
		t.Fatal(err)
	}
	if playbook.Schema != 1 || playbook.Season.EpochCount != 6 ||
		playbook.Season.SubmissionWindowSeconds != 7*24*60*60 ||
		playbook.Season.PreparationWindowSeconds != 16*60*60 ||
		playbook.Season.SubmissionFeeUsd != 20 || playbook.Season.QueueLimit != 0 ||
		playbook.Season.ScoreTimeoutSeconds != 10800 ||
		playbook.Season.BaselineSourcePolicy != "promote_significant_winner_or_carry_forward_unchanged" ||
		playbook.Season.ScoreBaselineScope != "one_append_only_control_per_epoch" ||
		playbook.Season.ScoreBaselineReplicateCount != 9 || playbook.Season.CandidateReplicateCount != 9 ||
		playbook.Season.FirstAttemptOrder != "trusted_baseline_before_untrusted_candidate_build" ||
		playbook.Season.LaterAttemptOrder != "authenticate_frozen_baseline_then_build_and_run_candidate" ||
		playbook.Season.BaselineFailurePolicy != "freeze_completed_control_even_when_candidate_build_is_terminal" ||
		playbook.Season.HostDriftPolicy != "full_self_check_after_every_job_stop_without_rebaseline_on_mismatch" {
		t.Fatalf("launch season is not frozen: %+v", playbook.Season)
	}
	if playbook.Significance.Authority != "config/main/sim-latency.yml" ||
		playbook.Significance.Method != scoreSignificanceMethod ||
		playbook.Significance.Alpha != scoreSignificanceAlpha ||
		playbook.Significance.InitialImprovementPercent != 16.1 ||
		playbook.Significance.ThresholdScope != "per_source_epoch" ||
		playbook.Significance.ControlSampleScope != "immutable_round_baseline_shared_by_all_submissions" ||
		playbook.Significance.ControlIdentity != "exact_baseline_json_sha256_in_every_score" ||
		playbook.Significance.NoWinnerPolicy != "carry_commits_and_threshold_forward_when_none_significant_or_all_rejected" {
		t.Fatalf("launch significance policy is not frozen: %+v", playbook.Significance)
	}
	if playbook.HonestyReview.Ordering != "raw_score_asc_submitted_at_job_id" ||
		playbook.HonestyReview.NormalizedScoreRole != "display_only" {
		t.Fatalf("launch ranking policy is not frozen: %+v", playbook.HonestyReview)
	}
	if strings.Join(playbook.EvaluationSource.Repositories, " ") != strings.Join(sourceRepositoryNames(), " ") {
		t.Fatalf("playbook source repositories = %v, want %v", playbook.EvaluationSource.Repositories, sourceRepositoryNames())
	}
	statuses := map[string]string{}
	for _, item := range playbook.Checklist {
		if statuses[item.Id] != "" {
			t.Errorf("duplicate checklist id %q", item.Id)
		}
		statuses[item.Id] = item.Status
	}
	for _, completeId := range []string{
		"main_postgres_redis_restore",
		"api_migration_worker_ordering",
		"public_ingress_controls",
		"competition_api_and_leaderboard",
		"six_epoch_immediate_fifo_lifecycle",
		"immutable_artifact_implementation",
		"grafana_implementation",
		"runtime_control_plane_identity",
		"winner_source_policy",
		"winner_honesty_review_gate",
	} {
		if !strings.HasPrefix(statuses[completeId], "complete") {
			t.Errorf("checklist item %q = %q, want complete", completeId, statuses[completeId])
		}
	}
}

func TestOnlyCurrentEntrypointsRemainAtPackageRoot(t *testing.T) {
	archived := []string{
		"APEX-CALIBRATION.md",
		"APEX-SCORE-SPEC.md",
		"EVALUATION2.md",
		"FINALIZATION-STATUS.md",
		"FINALIZE.md",
		"eval-48.sh",
		"eval-frontier-12c.sh",
		"finalize-local-baseline.sh",
		"run-reserved-boundary-baseline.sh",
		"sample-host-resources.sh",
		"sample-rss.sh",
		"sample-service-resources.sh",
		"summarize-baseline.py",
		"summarize-frontier.py",
		"verify-local-baseline.sh",
		"final-baseline2.html",
		"final-preview.html",
	}
	for _, name := range archived {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("archived file remains at package root: %s", name)
		}
		if info, err := os.Stat(filepath.Join("old", name)); err != nil || !info.Mode().IsRegular() {
			t.Errorf("archived file is not preserved under old/: %s", name)
		}
	}

	for _, name := range []string{
		"README.md",
		"OFFICIAL-RUN.md",
		"PLAYBOOK.md",
		"RUN-MAIN.md",
		"run-main.sh",
		"playbook.yml",
		"official-run.sh",
		"baseline/README.md",
		"baseline/final-baseline.html",
		"baseline/verify.sh",
	} {
		if info, err := os.Stat(name); err != nil || !info.Mode().IsRegular() {
			t.Errorf("current package file is missing: %s", name)
		}
	}
	for _, name := range []string{
		"launch/ONBOARDING.md",
		"launch/INCIDENT-RESPONSE.md",
	} {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Errorf("launch document is missing: %s: %v", name, err)
			continue
		}
		if !strings.Contains(string(content), "support@ur.xyz") {
			t.Errorf("launch document %s does not identify the operations owner", name)
		}
	}

	pythonFiles, err := filepath.Glob("*.py")
	if err != nil {
		t.Fatal(err)
	}
	if len(pythonFiles) != 0 {
		t.Errorf("live package root contains Python utilities: %v", pythonFiles)
	}
}

func TestCurrentDocumentationDoesNotLinkArchivedContracts(t *testing.T) {
	documents := []string{"README.md", "OFFICIAL-RUN.md", "PLAYBOOK.md"}
	archivedReferences := []string{
		"APEX-CALIBRATION.md",
		"APEX-SCORE-SPEC.md",
		"EVALUATION2.md",
		"FINALIZATION-STATUS.md",
		"FINALIZE.md",
		"final-preview.html",
		"final-baseline2.html",
	}
	for _, document := range documents {
		contents, err := os.ReadFile(document)
		if err != nil {
			t.Fatal(err)
		}
		for _, archived := range archivedReferences {
			if strings.Contains(string(contents), archived) {
				t.Errorf("%s still references archived %s", document, archived)
			}
		}
	}
}
