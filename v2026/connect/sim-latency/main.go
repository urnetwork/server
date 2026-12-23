package main

// sim-latency: a local simulation environment for the egress-provider stack,
// used to run an algorithmic competition to improve FindProviders2, the
// client, LocalUserNat, and related latency-sensitive code. See README.md.
//
// Commands:
//   init      sample the mixture and write providers.yml (locks a run's fleet)
//   run       stand up the environment (services, fake site, provider fleet)
//             and drive Poisson client load, printing per-request stats as CSV
//             to stdout (only stats go to stdout; all logs go to stderr) plus
//             a run.json side-car (--meta)
//   fleet     run one provider fleet shard against an existing run's services
//             (used internally by `run --fleet-shards`, also usable standalone
//             to add providers from another machine)
//   analyze   summarize one run's metrics from its CSV + side-car
//   baseline  measure the environment noise floor + its convergence
//             (baseline.json), from existing artifacts (--runs) or by
//             running n fresh replicates; the error term for compare
//   compare   decide whether run set A is statistically better than B
//   score-baseline
//             validate trusted same-round baseline artifacts and write the
//             authenticated manifest payload consumed by score
//   score-progress
//             compare completed candidate live metrics to the frozen control
//   score     validate and score a complete candidate artifact bundle
//   calibrate replay pinned offline cohorts and analyze the release noise floor
//   source-check
//             verify one frozen source epoch against the measured repositories
//   source-record
//             verify and print one epoch from the remote competition branches
//   source-index
//             preview exact public source and authenticated intake/grading purpose
//   staging-source-check
//             verify immutable staging branches alias frozen baseline source
//   epoch-review
//             enumerate, reject, or approve ranked significant candidates
//   staging-review
//             inspect and explicitly approve a finalized staging winner
//   promote   publish a significant winner or no-winner source transition
//   launch-preflight
//             prove frozen source, image, API, MinIO, Grafana, and heartbeat
//   handoff-manifest
//             authenticate the launch evidence awaiting Apex signatures
//   credentials
//             generate, rotate, and revoke competition credentials
//   reset     clear cross-run reliability state so runs are independent

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/docopt/docopt-go"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

func simulationUsage() string {
	return `sim-latency: local latency/load simulation for the egress provider stack.

Usage:
  sim-latency init [--out=<path>] [--count=<n>] [--clients=<n>] [--rate=<m>] [--seed=<s>] [--quality-window=<n>]
  sim-latency run --epoch=<n> [--source-config=<path>] [--repos-root=<dir>] [--providers=<path>] [--site-home=<dir>] [--ramp=<d>] [--prewarm=<d>] [--settle=<d>] [--client-warmup-timeout=<d>] [--duration=<d>] [--request-timeout=<d>] [--fleet-shards=<n>] [--site-listen=<addr>] [--hosts=<n>] [--api-port=<p>] [--pipeline-interval=<d>] [--test-timeout=<d>] [--announce-timeout=<d>] [--no-impair] [--reset] [--meta=<path>] [--evaluation-id=<id>] [--official] [--expected-revision=<sha>] [--resource-report=<path>] [--accounting-report=<path>] [--accounting-source=<path>] [--final-marker=<path>] [--g2-volume-policy=<policy>] [--work-coverage-policy=<kind>]
  sim-latency fleet --epoch=<n> [--source-config=<path>] [--repos-root=<dir>] --providers=<path> --shard=<i/n> --api-url=<url> --ws-urls=<urls> [--ramp=<d>] [--no-impair] [--evaluation-id=<id>] [--accounting-command-fd=<n>] [--accounting-response-fd=<n>]
  sim-latency analyze --run=<path> [--window=<w>] [--out=<path>] [--json]
  sim-latency baseline --epoch=<n> [--source-config=<path>] [--repos-root=<dir>] --runs=<paths> [--alpha=<a>] [--out=<path>]
  sim-latency baseline --epoch=<n> [--source-config=<path>] [--repos-root=<dir>] [--replicates=<n>] [--out-dir=<dir>] [--alpha=<a>] [--out=<path>] [--providers=<path>] [--site-home=<dir>] [--ramp=<d>] [--prewarm=<d>] [--settle=<d>] [--client-warmup-timeout=<d>] [--duration=<d>] [--request-timeout=<d>] [--fleet-shards=<n>] [--site-listen=<addr>] [--hosts=<n>] [--api-port=<p>] [--pipeline-interval=<d>] [--test-timeout=<d>] [--announce-timeout=<d>] [--no-impair]
  sim-latency compare --a=<paths> --b=<paths> [--baseline=<path>] [--p=<a>] [--window=<w>] [--json]
  sim-latency score-baseline --run=<paths> --stderr=<paths> --accounting=<paths> --samples=<paths> --resource-report=<paths> --marker=<paths> --round-id=<id> --takeover-margin=<m> [--g2-volume-policy=<policy>] [--work-coverage-policy=<kind>] [--providers=<path>] [--out=<path>]
  sim-latency score-progress --run=<paths> --baseline=<path>
  sim-latency score --run=<paths> --stderr=<paths> --baseline=<path> --accounting=<paths> --samples=<paths> --resource-report=<paths> --marker=<paths> [--providers=<path>] [--out=<path>]
  sim-latency score-policy [--g2-volume-policy=<policy>] [--work-coverage-policy=<kind>]
  sim-latency calibrate --calibration-inputs=<path> --calibration-inputs-sha256=<digest> --calibration-lock=<path> --calibration-cpuset=<cpus> [--calibration-protocol=<name> --calibration-approval=<path> --calibration-approval-sha256=<digest> --calibration-original-plan=<path> --calibration-original-plan-sha256=<digest>]
  sim-latency source-check --epoch=<n> [--source-config=<path>] [--repos-root=<dir>] [--json]
  sim-latency source-record --epoch=<n> [--staging] [--source-config=<path>] [--repos-root=<dir>]
  sim-latency source-index --activation-generation=<n> [--json]
  sim-latency staging-source-check --epoch=0 [--source-config=<path>] [--repos-root=<dir>]
  sim-latency epoch-review --epoch=<n> next [--out-dir=<dir>]
  sim-latency epoch-review --epoch=<n> export-winner --job-id=<id> [--out-dir=<dir>]
  sim-latency epoch-review --epoch=<n> reject --job-id=<id> --reviewer=<id> --reason=<text> --evidence=<path> [--out-dir=<dir>]
  sim-latency epoch-review --epoch=<n> approve --job-id=<id> --reviewer=<id> --reason=<text> --evidence=<path>
  sim-latency staging-review --epoch=<n> next [--out-dir=<dir>]
  sim-latency staging-review --epoch=<n> approve --job-id=<id> --reviewer=<id> --reason=<text> --evidence=<path>
  sim-latency promote --epoch=<n> (--winner=<dir> --winner-job-id=<id> | --no-winner) [--message=<text>] [--source-config=<path>] [--repos-root=<dir>] [--dry-run]
  sim-latency supervise --enable-automation --owner-id=<id> --state-dir=<dir> --worker-command=<path> --worker-sha256=<digest> [--worker-control-join-timeout=<duration>] --prepare-command=<path> --prepare-sha256=<digest> [--official-review-round-id=<id>] [--review-command=<path>] [--review-sha256=<digest>] [--reviewer-token-file=<path>] [--review-api-url=<url>] [--build-command=<path>] [--build-sha256=<digest>] [--source-config=<path>] [--repos-root=<dir>] [--once] [--prepare-only]
  sim-latency stage-reviewed-source --review-id=<id> --state-dir=<dir> --build-command=<path> --build-sha256=<digest> [--source-config=<path>] [--repos-root=<dir>] [--reuse-reviewed-stage=<path>] [--source-build-base-image=<digest>]
  sim-latency bootstrap-source --enable-automation --owner-id=<id> --state-dir=<dir> --manifest-commit=<sha> [--opens-at=<time>] [--source-config=<path>] [--repos-root=<dir>]
  sim-latency source-review-packet --round-id=<id> --job-id=<id> --out-dir=<dir>
  sim-latency review-broker --model-key-file=<path>
  sim-latency review-broker --review-provider-settings=<path> --review-provider-settings-sha256=<sha256> --review-state-directory=<path>
  sim-latency review-multipass-broker --review-provider-settings=<path> --review-provider-settings-sha256=<sha256> --review-state-directory=<path>
  sim-latency source-build-broker --build-settings=<path> --build-settings-sha256=<digest> [--recover-host-qualification=<digest>] [--resume-host-qualification=<digest>] [--replay-qualifier=<path> --replay-qualifier-sha256=<digest>]
  sim-latency source-qualify-build --qualification-settings=<path> --qualification-settings-sha256=<digest> [--retained-test-evidence-only]
  sim-latency launch-preflight --epoch=<n> --evaluator-image=<digest> --operator-token-file=<path> --grafana-url=<url> --grafana-token-file=<path> --metrics-url=<url> --metrics-token-file=<path> [--api-url=<url>] [--openapi=<path>] [--artifact-capacity-bytes=<n>] [--preflight-timeout=<d>] [--source-config=<path>] [--repos-root=<dir>] [--out=<path>]
  sim-latency handoff-manifest --epoch=<n> --evaluator-image=<digest> --openapi=<path> --baseline-manifest=<path> --preflight=<path> [--staging-evidence=<paths>] [--source-config=<path>] [--repos-root=<dir>] [--out=<path>]
  sim-latency credentials generate --vault=<path> --delivery=<path> --submitter-name=<name> --operator-name=<name>
  sim-latency credentials rotate-token --vault=<path> --delivery=<path> --role=<role> --name=<name> [--environment=<env> --competition-id=<id> --season-id=<id>]
  sim-latency credentials issue-patch-retry --registration=<path> --token-file=<path> --name=<name> --environment=<env> --competition-id=<id> --season-id=<id> --round-id=<id> --job-id=<id> --expires-at=<time>
  sim-latency credentials rotate-seed --vault=<path> --confirm-no-unrevealed-rounds
  sim-latency credentials revoke --vault=<path> --name=<name>
  sim-latency reset
  sim-latency -h | --help
  sim-latency --version

Options:
  --calibration-inputs=<path>  Private pinned same-seed calibration manifest.
  --calibration-inputs-sha256=<digest>  Exact SHA-256 of that manifest.
  --calibration-lock=<path>  Existing canonical singleton scoring lock; never created by analysis.
  --calibration-cpuset=<cpus>  Approved management CPU affinity for offline scorer replay.
  --calibration-protocol=<name>  Explicit separately approved prospective protocol; omission keeps five cohorts.
  --calibration-approval=<path>  Independently published amendment approval bytes.
  --calibration-approval-sha256=<digest>  Exact approval publication SHA-256.
  --calibration-original-plan=<path>  Complete original five-position precommitment plan.
  --calibration-original-plan-sha256=<digest>  Exact original plan publication SHA-256.
  --qualification-settings=<path> Private deployment settings for exact-image independent qualification.
  --qualification-settings-sha256=<digest> Immutable installed qualification-settings digest.
  --build-settings=<path> Private deployment settings for the isolated source build broker.
  --build-settings-sha256=<digest> Immutable installed build-settings digest.
  --recover-host-qualification=<digest>  Exact expired source-build request digest authorized for one retained-evidence host qualification.
  --resume-host-qualification=<digest>  Exact live source-build reservation for one host-only correction without extending its deadline.
  --replay-qualifier=<path>  Installed qualifier for the host-only replay correction.
  --replay-qualifier-sha256=<digest>  Immutable replay qualifier wrapper digest.
  --retained-test-evidence-only  Replay original authenticated test evidence without executing or dispatching tests.
  --reuse-reviewed-stage=<path>  Verify one exact private source checkout left by a prior staging attempt.
  --source-build-base-image=<digest>  Exact admitted toolchain image for the approved epoch-three build.
  --model-key-file=<path> Dedicated OpenAI API key leaf; no main credentials belong in the broker.
  --review-provider-settings=<path> Immutable public Snow provider settings leaf.
  --review-provider-settings-sha256=<sha256> Authenticated provider settings digest.
  --review-state-directory=<path> Private durable member journal directory.
  --opens-at=<time>      Pin the initial automation opening (RFC3339; immutable on recovery).
  --staging             Require an explicitly staging v2 manifest and staging source refs.
  -h --help              Show this screen.
  --version              Show version.
  --epoch=<n>            Source epoch: 0 is baseline; 1..6 follow finalized epoch transitions.
  --source-config=<path> Epoch ledger path [default: discovered config/main/sim-latency.yml].
  --repos-root=<dir>     Parent of all repositories in the frozen evaluator source graph [default: discovered workspace].
  --winner=<dir>         Winner directory containing score.json and one or more patch files.
  --winner-job-id=<id>   Published winning competition job id recorded in the next epoch.
  --job-id=<id>          Exact candidate job id currently presented for honesty review.
  --reviewer=<id>        Stable operator or agent-harness reviewer identity.
  --reason=<text>        Concise honesty-review finding recorded append-only.
  --evidence=<path>      JSON honesty-review report; its SHA-256 is recorded with the decision.
  --no-winner            Carry the prior repository commits forward after an epoch with no significant winner.
  --message=<text>       Promotion commit message suffix.
  --dry-run              Validate and stage a promotion without pushing or updating local branches.
  --enable-automation    Explicitly enable the separately approved v2 supervisor; off by default.
  --owner-id=<id>         Stable fenced supervisor identity for this environment and season.
  --state-dir=<dir>       Private durable source staging and recovery directory.
  --worker-command=<path> Absolute prequalified one-shot worker or trusted launcher executable.
  --worker-sha256=<digest> Exact SHA-256 of the trusted worker launcher executable.
  --worker-control-join-timeout=<duration> Pinned worker role control_join_timeout; omission uses its default. Unit stop grace must exceed this plus supervisor handoff.
  --prepare-command=<path> Absolute trusted runtime propagation and qualification executable.
  --prepare-sha256=<digest> Exact SHA-256 of the trusted preparation executable.
  --official-review-round-id=<id> Exact production epoch-two round that waits for an imported official review instead of invoking the native broker.
  --review-command=<path> Qualified isolated elected-winner review broker executable.
  --review-sha256=<digest> Exact SHA-256 of the trusted review broker.
  --reviewer-token-file=<path> Scoped reviewer credential; never passed to the model broker.
  --review-api-url=<url> HTTPS reviewer API origin [default: https://api.bringyour.com].
  --once                 Reconcile one durable supervisor step and exit.
  --prepare-only         With --once, prepare an existing intent without activation, round creation or ordinary evaluation.
  --review-id=<id>        Exact persisted, genuinely approved v2 source review identity.
  --build-command=<path> Pinned isolated source build/test broker; never a candidate host command.
  --build-sha256=<digest> SHA-256 of the qualified isolated build/test broker.
  --manifest-commit=<sha> Exact already-published, prospectively approved baseline config commit.
  --activation-generation=<n> Exact persisted source activation to preview; never a moving branch head.
  --evaluator-image=<digest>  Immutable sha256 evaluator image identity.
  --operator-token-file=<path>  Private file containing the competition operator bearer token.
  --grafana-url=<url>     Main Grafana origin used by launch preflight.
  --grafana-token-file=<path>  Private file containing a Grafana service-account token.
  --metrics-url=<url>     Main Prometheus-compatible Mimir query origin.
  --metrics-token-file=<path>  Private file containing a Mimir query token.
  --openapi=<path>        Competition OpenAPI source file.
  --artifact-capacity-bytes=<n>  Approved MinIO allocation [default: 10000000000000].
  --preflight-timeout=<d>  Positive bound for the complete launch proof; default 10m.
  --baseline-manifest=<path>  Versioned baseline evidence manifest.
  --preflight=<path>      Passing launch-preflight JSON evidence.
  --staging-evidence=<paths>  Comma-separated Apex staging evidence files.
  --vault=<path>          Private competition vault YAML to create or update atomically.
  --delivery=<path>       New private JSON file receiving raw generated bearer tokens.
  --submitter-name=<name> Stable name for the initial submitter credential.
  --operator-name=<name>  Stable name for the initial operator credential.
  --name=<name>           Stable name of the token to create or revoke.
  --role=<role>           submitter/operator, or scoped scheduler/reviewer/settlement/source_promoter.
  --environment=<env>    Exact v2 credential environment scope.
  --competition-id=<id>  Exact v2 credential competition scope.
  --season-id=<id>       Exact v2 credential season scope.
  --registration=<path> New root-owned local patch-retry registration; never the API vault.
  --token-file=<path>   New root-owned raw patch-retry bearer file.
  --expires-at=<time>   Exact patch-retry credential expiry in RFC3339 format.
  --confirm-no-unrevealed-rounds  Confirm seed rotation cannot invalidate an unrevealed round.
  --out=<path>           Output path for the selected file-producing command.
  --count=<n>            Number of providers [default: 100000].
  --clients=<n>          Client identity pool size [default: 4000].
  --rate=<m>             Mean client arrivals per minute [default: 1000].
  --seed=<s>             Master seed [default: 1].
  --quality-window=<n>   Fixed quality-window size for frontier sweeps; 0 keeps adaptive defaults [default: 0].
  --providers=<path>     providers.yml path [default: providers.yml].
  --site-home=<dir>      Site dir for settings + stats [default: .sim-site].
  --ramp=<d>             Warm-up: fleet connect-stagger duration [default: 1m].
  --prewarm=<d>          Warm-up: establish providers (reliability window; 0 = cold ~8.4h warm-up) [default: 13h].
  --settle=<d>           Warm-up: stabilization after prewarm, before measurement [default: 1m].
  --client-warmup-timeout=<d>  Maximum wall time to establish the complete client pool [default: 30m].
  --pipeline-interval=<d>  Warm-up: reliability/score/sample refresh cadence [default: 10s].
  --test-timeout=<d>     Warm-up: synthetic speed-test trigger delay [default: 3s].
  --announce-timeout=<d>  Warm-up: connection register/test delay [default: 2s].
  --no-impair            Disable provider network impairment (clean baseline).
  --reset                Clear cross-run reliability state (local pg + redis) before the run.
  --meta=<path>          Run summary side-car (run.json) output [default: run.json].
  --duration=<d>         Measured window duration [default: 30m].
  --request-timeout=<d>  Crawl deadline and failed-observation score ceiling [default: 2m].
  --fleet-shards=<n>     Provider fleet subprocess count (0 = in-process) [default: 0].
  --site-listen=<addr>   Fake site listen address [default: 127.0.0.1:0].
  --hosts=<n>            Exchange host/ws-port count [default: 4].
  --api-port=<p>         Api listen port [default: 7640].
  --evaluation-id=<id>   Evaluation id included in logs and artifact metadata.
  --official             Enforce a clean, revision-pinned official build.
  --expected-revision=<sha>  Revision required by --official.
  --resource-report=<path>  Resource report path recorded in run.json.
  --accounting-report=<path>  Accounting snapshot path recorded in run.json.
  --accounting-source=<path>  Trusted provider-counter source written by the simulator.
  --accounting-command-fd=<n>  Parent-to-fleet accounting control descriptor (internal).
  --accounting-response-fd=<n>  Fleet-to-parent accounting response descriptor (internal).
  --final-marker=<path>  Completion marker path (defaults to <meta>.complete.json).
  --shard=<i/n>          Fleet shard index/count.
  --api-url=<url>        Api url (fleet).
  --ws-urls=<urls>       Comma-separated exchange ws urls (fleet).
  --run=<path>           A run artifact; score, score-baseline and score-progress require comma-separated results CSV paths with run-manifest sidecars.
  --runs=<paths>         Comma-separated existing replicate artifacts (csv or run.json);
                         without it, baseline measures --replicates fresh runs itself.
  --replicates=<n>       Baseline replicate runs to measure [default: 5].
  --out-dir=<dir>        Directory for measured replicate artifacts [default: baseline-runs].
  --a=<paths>            Side A run artifact(s), comma-separated.
  --b=<paths>            Side B run artifact(s), comma-separated.
  --baseline=<path>      Compare noise floor, or authenticated score baseline manifest (score).
  --round-id=<id>        Competition round id bound into a score baseline manifest.
  --takeover-margin=<m>  Frozen fractional improvement required for takeover.
  --g2-volume-policy=<policy>  Frozen G2 policy; omission retains historical 95–105%, minimum-work/1 retains only inclusive 95% floors.
  --work-coverage-policy=<kind>  Explicit prospective seeded-crawl-coverage/v1; omission preserves historical workload and six gates.
  --stderr=<paths>       Comma-separated candidate stderr artifacts (score).
  --accounting=<paths>   Comma-separated immutable accounting snapshots (score).
  --samples=<paths>      Comma-separated FindProviders2 corpora (score).
  --marker=<paths>       Comma-separated completion markers (score).
  --window=<w>           Measure window override "<startMs>,<endMs>" for a csv without run.json.
  --alpha=<a>            Significance level stored with the baseline [default: 0.05].
  --p=<a>                One-sided significance threshold [default: 0.05].
  --json                 Machine-readable output.`
}

func main() {
	// The sdk's mobile initialization redirects diagnostics to stdout. Restore
	// stderr before logging: stdout belongs exclusively to machine results.
	os.Stderr = os.NewFile(2, "/dev/stderr")
	// Everything this command logs goes to stderr, through the services'
	// scrubber: supervise runs as a systemd unit whose journal is shipped, and
	// the runs it starts inherit its stderr (owner 2026-12-08: "logs should
	// not include unhashed ids"). stdout, the machine results, is written
	// exactly. Every way out flushes the scrubber first: the deferred Flush for
	// a return or a panic, exitCommand for an exit, and DocoptHelp for
	// docopt's own (server.ScrubCommandStderr).
	commandLogs = server.ScrubCommandStderr()
	defer commandLogs.Flush()

	setDefaultEnv()

	opts, err := (&docopt.Parser{HelpHandler: commandLogs.DocoptHelp}).ParseArgs(simulationUsage(), os.Args[1:], server.RequireVersion())
	if err != nil {
		panic(err)
	}

	switch {
	case optBool(opts, "score-policy"):
		policy := model.CompetitionG2VolumePolicy(optString(opts, "--g2-volume-policy", ""))
		coverage := coveragePolicyOption(opts)
		version, err := model.CompetitionScorerVersionForWorkCoverage(policy, coverage)
		if err != nil {
			fatalf("score policy: %s", err)
		}
		printJson(struct {
			ScoreSchema        int                                  `json:"score_schema"`
			ScorerVersion      string                               `json:"scorer_version"`
			G2VolumePolicy     model.CompetitionG2VolumePolicy      `json:"g2_volume_policy,omitempty"`
			WorkCoveragePolicy *model.CompetitionWorkCoveragePolicy `json:"work_coverage_policy,omitempty"`
		}{ScoreSchema: apexScoreSchema, ScorerVersion: version, G2VolumePolicy: policy, WorkCoveragePolicy: coverage})
	case optBool(opts, "init"):
		runInit(opts)
	case optBool(opts, "run"):
		requireLocalEnvironment("run")
		runRun(opts)
	case optBool(opts, "fleet"):
		requireLocalEnvironment("fleet")
		runFleet(opts)
	case optBool(opts, "analyze"):
		runAnalyze(opts)
	case optBool(opts, "baseline"):
		// computing from existing artifacts is file-only; measuring fresh
		// replicates stands up the full local environment
		if optString(opts, "--runs", "") == "" {
			requireLocalEnvironment("baseline")
		}
		runBaselineCmd(opts)
	case optBool(opts, "compare"):
		runCompare(opts)
	case optBool(opts, "score-baseline"):
		runScoreBaseline(opts)
	case optBool(opts, "score-progress"):
		runScoreProgress(opts)
	case optBool(opts, "score"):
		runScore(opts)
	case optBool(opts, "calibrate"):
		runCalibrationAnalysis(opts)
	case optBool(opts, "source-check"):
		runSourceCheck(opts)
	case optBool(opts, "source-record"):
		runSourceRecord(opts)
	case optBool(opts, "source-index"):
		requireMainEnvironment("source-index")
		runSourceIndex(opts)
	case optBool(opts, "staging-source-check"):
		runStagingSourceCheck(opts)
	case optBool(opts, "epoch-review"):
		requireMainEnvironment("epoch-review")
		runEpochReview(opts)
	case optBool(opts, "staging-review"):
		requireMainEnvironment("staging-review")
		runStagingReview(opts)
	case optBool(opts, "promote"):
		requireMainEnvironment("promote")
		runPromote(opts)
	case optBool(opts, "supervise"):
		requireMainEnvironment("supervise")
		runSourceSupervisor(opts)
	case optBool(opts, "stage-reviewed-source"):
		requireMainEnvironment("stage-reviewed-source")
		runStageReviewedSource(opts)
	case optBool(opts, "bootstrap-source"):
		requireMainEnvironment("bootstrap-source")
		runBootstrapSource(opts)
	case optBool(opts, "source-review-packet"):
		requireMainEnvironment("source-review-packet")
		runSourceReviewPacket(opts)
	case optBool(opts, "review-broker"):
		runWinnerReviewBroker(opts)
	case optBool(opts, "review-multipass-broker"):
		runWinnerMultipassBroker(opts)
	case optBool(opts, "source-build-broker"):
		runSourceBuildBroker(opts)
	case optBool(opts, "source-qualify-build"):
		runSourceBuildQualifier(opts)
	case optBool(opts, "launch-preflight"):
		requireMainEnvironment("launch-preflight")
		runLaunchPreflight(opts)
	case optBool(opts, "handoff-manifest"):
		runHandoffManifest(opts)
	case optBool(opts, "credentials"):
		requireMainEnvironment("credentials")
		runCredentials(opts)
	case optBool(opts, "reset"):
		requireLocalEnvironment("reset")
		runReset()
	}
}

// runReset clears the cross-run simulation state (standalone form of
// `run --reset`).
func runReset() {
	ctx, cancel := signalContext()
	defer cancel()
	if err := resetLocalState(ctx); err != nil {
		fatalf("%s", err)
	}
}

func runInit(opts docopt.Opts) {
	out := optString(opts, "--out", "providers.yml")
	count := optInt(opts, "--count", 100000)
	clients := optInt(opts, "--clients", 4000)
	rate := float64(optInt(opts, "--rate", 1000))
	seed := int64(optInt(opts, "--seed", 1))
	qualityWindow := optInt(opts, "--quality-window", 0)

	config, err := generatedConfig(seed, count, clients, rate, qualityWindow)
	if err != nil {
		fatalf("invalid generated config: %s", err)
	}
	if err := SaveConfig(out, config); err != nil {
		fatalf("save config: %s", err)
	}
	logf("wrote %s: %d providers, %d client pool, seed %d, quality window %d", out, count, clients, seed, qualityWindow)
}

func generatedConfig(seed int64, count int, clients int, rate float64, qualityWindow int) (*Config, error) {
	configBytes, err := controller.GenerateSimLatencyWorkload(seed, count, clients, rate, qualityWindow)
	if err != nil {
		return nil, fmt.Errorf("generate workload: %w", err)
	}
	config, err := decodeConfig(configBytes)
	if err != nil {
		return nil, fmt.Errorf("decode generated workload: %w", err)
	}
	if err := config.validate(); err != nil {
		return nil, err
	}
	return config, nil
}

func runRun(opts docopt.Opts) {
	epochNumber, sourceConfig, repositoriesRoot, err := checkConfiguredSource(opts)
	if err != nil {
		fatalf("source epoch preflight: %s", err)
	}
	providers, _ := opts.String("--providers")
	siteHome, _ := opts.String("--site-home")
	absSiteHome := mustAbs(siteHome)
	// the in-process services read the site settings/stats via WARP_SITE_HOME
	os.Setenv("WARP_SITE_HOME", absSiteHome)

	servicesConfig := DefaultServicesConfig()
	servicesConfig.HostCount = optInt(opts, "--hosts", 4)
	servicesConfig.ApiPort = optInt(opts, "--api-port", 7640)
	// warm-up tuning knobs (see DefaultServicesConfig for the fast defaults)
	servicesConfig.PipelineInterval = optDuration(opts, "--pipeline-interval", servicesConfig.PipelineInterval)
	servicesConfig.SpeedTestTimeout = optDuration(opts, "--test-timeout", servicesConfig.SpeedTestTimeout)
	servicesConfig.AnnounceTimeout = optDuration(opts, "--announce-timeout", servicesConfig.AnnounceTimeout)

	options := &RunOptions{
		G2VolumePolicy:      model.CompetitionG2VolumePolicy(optString(opts, "--g2-volume-policy", "")),
		WorkCoveragePolicy:  coveragePolicyOption(opts),
		Epoch:               epochNumber,
		SourceConfig:        sourceConfig,
		RepositoriesRoot:    repositoriesRoot,
		ConfigPath:          providers,
		SiteHome:            absSiteHome,
		Ramp:                optDuration(opts, "--ramp", 1*time.Minute),
		Prewarm:             optDuration(opts, "--prewarm", 13*time.Hour),
		Settle:              optDuration(opts, "--settle", 1*time.Minute),
		ClientWarmupTimeout: optDuration(opts, "--client-warmup-timeout", 30*time.Minute),
		Duration:            optDuration(opts, "--duration", 30*time.Minute),
		RequestTimeout:      optDuration(opts, "--request-timeout", 2*time.Minute),
		FleetShards:         optInt(opts, "--fleet-shards", 0),
		FleetSettings:       fleetSettingsFromOpts(opts),
		SiteListen:          optString(opts, "--site-listen", "127.0.0.1:0"),
		Services:            servicesConfig,
		MetaPath:            optString(opts, "--meta", "run.json"),
		Reset:               optBool(opts, "--reset"),
		EvaluationId:        optString(opts, "--evaluation-id", ""),
		Official:            optBool(opts, "--official"),
		ExpectedRevision:    optString(opts, "--expected-revision", ""),
		ResourceReport:      optString(opts, "--resource-report", ""),
		AccountingReport:    optString(opts, "--accounting-report", ""),
		AccountingSource:    optString(opts, "--accounting-source", ""),
		FinalMarker:         optString(opts, "--final-marker", ""),
	}
	if err := Run(options); err != nil {
		fatalf("run: %s", err)
	}
}

func runFleet(opts docopt.Opts) {
	if _, _, _, err := checkConfiguredSource(opts); err != nil {
		fatalf("source epoch preflight: %s", err)
	}
	providers, _ := opts.String("--providers")
	shard, _ := opts.String("--shard")
	apiUrl, _ := opts.String("--api-url")
	wsUrlsStr, _ := opts.String("--ws-urls")
	ramp := optDuration(opts, "--ramp", 10*time.Minute)
	evaluationId := optString(opts, "--evaluation-id", "")
	accountingCommandFd := optInt(opts, "--accounting-command-fd", 0)
	accountingResponseFd := optInt(opts, "--accounting-response-fd", 0)
	setLogEvaluationId(evaluationId)
	defer setLogEvaluationId("")

	index, count := parseShard(shard)
	wsUrls := strings.Split(wsUrlsStr, ",")
	wsPorts := wsPortsFromUrls(wsUrls)

	config, err := LoadConfig(providers)
	if err != nil {
		fatalf("load providers: %s", err)
	}
	entries := config.shard(index, count)
	logf("fleet shard %d/%d: %d providers", index, count, len(entries))

	ctx, cancel := signalContext()
	defer cancel()

	fleet, err := NewFleet(ctx, config, entries, apiUrl, wsUrls, wsPorts, ramp, *fleetSettingsFromOpts(opts))
	if err != nil {
		fatalf("fleet shard %d/%d: %s", index, count, err)
	}
	accountingDone, err := startFleetAccountingServer(
		ctx,
		fleet,
		accountingCommandFd,
		accountingResponseFd,
	)
	if err != nil {
		fatalf("fleet shard %d/%d accounting setup: %s", index, count, err)
	}

	<-ctx.Done()
	logf("fleet shard %d/%d draining", index, count)
	if err := fleet.Wait(); err != nil {
		fatalf("fleet shard %d/%d drain: %s", index, count, err)
	}
	if accountingDone != nil {
		if err := <-accountingDone; err != nil {
			fatalf("fleet shard %d/%d accounting: %s", index, count, err)
		}
	}
}

// ---- env + option helpers ----

func fleetSettingsFromOpts(opts docopt.Opts) *FleetSettings {
	settings := DefaultFleetSettings()
	settings.ImpairmentEnabled = !optBool(opts, "--no-impair")
	return &settings
}

// setDefaultEnv fills the local-env vars a self-contained invocation needs,
// without clobbering anything the caller set (e.g. via run-local.sh).
func setDefaultEnv() {
	setIfUnset := func(key string, value string) {
		if os.Getenv(key) == "" {
			os.Setenv(key, value)
		}
	}
	setIfUnset("WARP_ENV", "local")
	setIfUnset("WARP_SERVICE", "sim")
	setIfUnset("WARP_BLOCK", "sim")
	setIfUnset("WARP_VERSION", "0.0.0-sim")
	setIfUnset("WARP_HOST", "127.0.0.1")
	setIfUnset("BRINGYOUR_POSTGRES_HOSTNAME", "local-pg.bringyour.com")
	setIfUnset("BRINGYOUR_REDIS_HOSTNAME", "local-redis.bringyour.com")
}

// validateEnvironment prevents every command that can connect to or mutate
// service state from running against a non-local environment. `init` and the
// analysis commands (`analyze`, `compare`, `baseline --runs`) are
// intentionally excluded: they only read and write local files. `baseline`
// appears here for its measuring mode (no --runs), which runs full
// replicates.
func validateEnvironment(command string, env string) error {
	switch command {
	case "run", "fleet", "reset", "baseline":
		if env != "local" {
			return fmt.Errorf(
				"sim-latency %s is local-only: refusing WARP_ENV=%q",
				command,
				env,
			)
		}
	case "epoch-review", "staging-review", "promote", "launch-preflight", "credentials", "supervise", "stage-reviewed-source", "bootstrap-source", "source-review-packet", "source-index":
		if env != "main" {
			return fmt.Errorf(
				"sim-latency %s is main-only: refusing WARP_ENV=%q",
				command,
				env,
			)
		}
	}
	return nil
}

func requireLocalEnvironment(command string) {
	if err := validateEnvironment(command, server.RequireEnv()); err != nil {
		fatalf("%s", err)
	}
}

func requireMainEnvironment(command string) {
	if err := validateEnvironment(command, server.RequireEnv()); err != nil {
		fatalf("%s", err)
	}
}

func optBool(opts docopt.Opts, key string) bool {
	v, _ := opts.Bool(key)
	return v
}

func optInt(opts docopt.Opts, key string, fallback int) int {
	s, err := opts.String(key)
	if err != nil || s == "" {
		return fallback
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return fallback
	}
	return v
}

func optString(opts docopt.Opts, key string, fallback string) string {
	s, err := opts.String(key)
	if err != nil || s == "" {
		return fallback
	}
	return s
}

func optDuration(opts docopt.Opts, key string, fallback time.Duration) time.Duration {
	s, err := opts.String(key)
	if err != nil || s == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return fallback
	}
	return d
}

func parseShard(shard string) (index int, count int) {
	parts := strings.SplitN(shard, "/", 2)
	if len(parts) != 2 {
		return 0, 1
	}
	index, _ = strconv.Atoi(parts[0])
	count, _ = strconv.Atoi(parts[1])
	if count <= 0 {
		count = 1
	}
	return index, count
}

func wsPortsFromUrls(wsUrls []string) map[int]bool {
	ports := map[int]bool{}
	for _, wsUrl := range wsUrls {
		u, err := url.Parse(wsUrl)
		if err != nil {
			continue
		}
		if port, err := strconv.Atoi(u.Port()); err == nil {
			ports[port] = true
		}
	}
	return ports
}

func intToStr(v int) string {
	return strconv.Itoa(v)
}

func mustAbs(path string) string {
	if abs, err := absPath(path); err == nil {
		return abs
	}
	return path
}
