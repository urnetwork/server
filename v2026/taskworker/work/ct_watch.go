package work

// The Certificate Transparency watch (CLOUDFLARE.md G14 in the xops repo):
// the certificates CT logs hold for our domains, read from Cert Spotter's
// public search API and judged by ctwatch.DefaultDomains. A certificate from a
// CA a domain does not use, or for a name of the domain we do not serve, is a
// finding, kept until it expires or the code accepts or expects it.
//
// The API takes about 10 unauthenticated questions an hour (2026-12-09), so a
// run asks at most one: about 6 an hour at the default cadence. Each domain is
// paged with the API's cursor, the id of the last issuance read, so a question
// returns only the issuances discovered since. A domain whose last page held
// issuances is asked again at the next run until a page is empty; a caught-up
// domain waits for the API's Retry-After (an hour on 2026-12-09), bounded by
// MinQuestionInterval and MaxQuestionInterval. A rate limit or a failure
// holds the domain back without moving its cursor. On its first runs the
// watch reads each domain's unexpired certificates from the start, a page of
// up to 100 a run.
//
// The cursors and findings ride from run to run in the task's arguments: the
// run is claimed by whichever taskworker is free, and its post schedules the
// next run with them. A chain that loses its arguments reads every domain
// from the start again, which finds the same unexpired certificates.
//
// What the state holds is exported as gauges by the process that ran the last
// run, for ObservationTtl only (ct_watch_metrics.go), and read by the warp
// alert rules (grafana/alerting/ct-watch.yml in the warp repo).

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/ctwatch"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// One schedule fleet-wide.
const ctWatchTaskKey = "ct_watch"

// The outcomes of a run.
const (
	// a page with issuances
	ctWatchOutcomeRead = "read"
	// an empty page: every issuance discovered so far is read
	ctWatchOutcomeCaughtUp    = "caught_up"
	ctWatchOutcomeRateLimited = "rate_limited"
	ctWatchOutcomeFailed      = "failed"
	// no domain was due, so nothing was asked
	ctWatchOutcomeIdle = "idle"
)

// The outcomes of a question, the counter's label values.
func ctWatchQuestionOutcomes() []string {
	return []string{ctWatchOutcomeRead, ctWatchOutcomeCaughtUp, ctWatchOutcomeRateLimited, ctWatchOutcomeFailed}
}

// The tunables of the CT watch.
type CtWatchSettings struct {
	// Time between runs. A run asks at most one question, so this bounds the
	// question rate: 6 an hour, under the API's unauthenticated limit.
	Cadence time.Duration
	// The longest one question may take.
	RequestTimeout time.Duration
	// The least and the most a caught-up domain waits before it is asked
	// again; between them, the API's Retry-After.
	MinQuestionInterval time.Duration
	MaxQuestionInterval time.Duration
	// How long a rate-limited domain waits when the API names no time.
	RateLimitBackoff time.Duration
	// How long a domain waits after a question that failed.
	FailureBackoff time.Duration
	// The most findings kept per domain, the newest first; one is enough to
	// alert.
	MaxFindingsPerDomain int
	// How long a run's observation is exported: three runs, so one late run
	// leaves no gap.
	ObservationTtl time.Duration
	// The longest one run may take.
	MaxTime time.Duration
	// The envs the watch runs in. It reads production's domains against a
	// rate limit shared by everyone at the same address, so in any other env
	// a run only keeps the schedule.
	Envs []string
	// The API client's settings.
	CertSpotter *ctwatch.CertSpotterSettings
}

func DefaultCtWatchSettings() *CtWatchSettings {
	return &CtWatchSettings{
		Cadence:              10 * time.Minute,
		RequestTimeout:       30 * time.Second,
		MinQuestionInterval:  time.Hour,
		MaxQuestionInterval:  6 * time.Hour,
		RateLimitBackoff:     time.Hour,
		FailureBackoff:       30 * time.Minute,
		MaxFindingsPerDomain: 100,
		ObservationTtl:       30 * time.Minute,
		MaxTime:              2 * time.Minute,
		Envs:                 []string{"main"},
		CertSpotter:          ctwatch.DefaultCertSpotterSettings(),
	}
}

// Replaced by tests.
var ctWatchSettingsFunc = DefaultCtWatchSettings

// The watch's state carried to the next run.
type CtWatchArgs struct {
	Domains map[string]*CtWatchDomainState `json:"domains,omitempty"`
}

// One domain's reading.
type CtWatchDomainState struct {
	// the id of the last issuance read: the next question asks for those
	// discovered after it
	After string `json:"after,omitempty"`
	// whether the last page was empty
	CaughtUp bool `json:"caught_up,omitempty"`
	// when the domain may be asked next
	NextQuestionAt time.Time `json:"next_question_at,omitempty"`
	// when a question about the domain was last answered
	ReadAt time.Time `json:"read_at,omitempty"`
	// when the watch began reading the domain, which stands for ReadAt until
	// the first answer, so a domain never answered goes stale too
	WatchedSince time.Time `json:"watched_since,omitempty"`
	// the unexpected certificates read, until they expire
	Findings []*ctwatch.Finding `json:"findings,omitempty"`
}

// What one run did.
type CtWatchResult struct {
	// the domain asked, "" when none was
	Domain  string `json:"domain,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	// issuances on the page read
	Issuances   int `json:"issuances,omitempty"`
	NewFindings int `json:"new_findings,omitempty"`
	// every finding kept, all domains
	Findings int `json:"findings,omitempty"`
	// why the run read nothing
	Skip string `json:"skip,omitempty"`
	// the next run's state
	State *CtWatchArgs `json:"state,omitempty"`
}

// Schedules the first run one cadence from now, at startup. A pending run
// keeps its earlier time and its state, so a fleet restart neither moves nor
// resets the chain.
func ScheduleCtWatch(clientSession *session.ClientSession, tx server.PgTx) {
	scheduleCtWatchAt(clientSession, tx, &CtWatchArgs{}, server.NowUtc().Add(ctWatchSettingsFunc().Cadence))
}

func scheduleCtWatchAt(clientSession *session.ClientSession, tx server.PgTx, args *CtWatchArgs, runAt time.Time) {
	task.ScheduleTaskInTx(
		tx,
		CtWatch,
		args,
		clientSession,
		task.RunOnce(ctWatchTaskKey),
		task.RunAt(runAt),
		task.MaxTime(ctWatchSettingsFunc().MaxTime),
	)
}

// Asks about the domain most due, and judges what it reads.
func CtWatch(args *CtWatchArgs, clientSession *session.ClientSession) (*CtWatchResult, error) {
	settings := ctWatchSettingsFunc()
	return runCtWatch(clientSession.Ctx, args, settings, defaultCtWatchDependencies(settings))
}

// Schedules the next run one cadence after this one, with this run's state.
func CtWatchPost(
	args *CtWatchArgs,
	result *CtWatchResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	next := result.State
	if next == nil {
		next = args
	}
	scheduleCtWatchAt(clientSession, tx, next, server.NowUtc().Add(ctWatchSettingsFunc().Cadence))
	return nil
}

// The API's question, which tests answer.
type ctWatchIssuanceLister interface {
	ListIssuances(ctx context.Context, domain string, after string) (*ctwatch.IssuancePage, error)
}

// What a run reads from where it runs. Tests replace each.
type ctWatchDependencies struct {
	env     func() string
	domains func() []*ctwatch.Domain
	lister  ctWatchIssuanceLister
	now     func() time.Time
}

func defaultCtWatchDependencies(settings *CtWatchSettings) *ctWatchDependencies {
	return &ctWatchDependencies{
		env: func() string {
			env, _ := server.Env()
			return env
		},
		domains: ctwatch.DefaultDomains,
		lister:  ctwatch.NewCertSpotterClient(server.NewHttpClient(settings.RequestTimeout), settings.CertSpotter),
		now:     server.NowUtc,
	}
}

func runCtWatch(ctx context.Context, args *CtWatchArgs, settings *CtWatchSettings, dependencies *ctWatchDependencies) (*CtWatchResult, error) {
	if args == nil {
		args = &CtWatchArgs{}
	}
	if env := dependencies.env(); !slices.Contains(settings.Envs, env) {
		return &CtWatchResult{
			Skip:  "the watch runs in " + strings.Join(settings.Envs, ", ") + ", not " + env,
			State: args,
		}, nil
	}
	now := dependencies.now()
	domains := dependencies.domains()
	state := &CtWatchArgs{Domains: map[string]*CtWatchDomainState{}}
	for _, domain := range domains {
		domainState := &CtWatchDomainState{}
		if previous := args.Domains[domain.Name]; previous != nil {
			*domainState = *previous
		}
		if domainState.WatchedSince.IsZero() {
			domainState.WatchedSince = now
		}
		// the kept findings, judged again by the code that runs, until they
		// expire
		findings := []*ctwatch.Finding{}
		for _, finding := range domainState.Findings {
			if finding == nil || !now.Before(finding.NotAfter) {
				continue
			}
			if rejudged := ctwatch.Rejudge(domain, finding); rejudged != nil {
				findings = append(findings, rejudged)
			}
		}
		domainState.Findings = findings
		state.Domains[domain.Name] = domainState
	}

	result := &CtWatchResult{State: state, Outcome: ctWatchOutcomeIdle}
	if domain := ctWatchDueDomain(domains, state, now); domain != nil {
		result.Domain = domain.Name
		domainState := state.Domains[domain.Name]
		page, err := dependencies.lister.ListIssuances(ctx, domain.Name, domainState.After)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				// the task retries a canceled run with its arguments
				return nil, ctxErr
			}
			var rateLimited *ctwatch.RateLimitedError
			if errors.As(err, &rateLimited) {
				result.Outcome = ctWatchOutcomeRateLimited
				domainState.NextQuestionAt = now.Add(max(rateLimited.RetryAfter, settings.RateLimitBackoff))
			} else {
				result.Outcome = ctWatchOutcomeFailed
				domainState.NextQuestionAt = now.Add(settings.FailureBackoff)
			}
			glog.Warningf("[ctwatch]%s: the question failed (%s): %s\n", domain.Name, result.Outcome, err)
		} else {
			domainState.ReadAt = now
			result.Issuances = len(page.Issuances)
			if len(page.Issuances) == 0 {
				result.Outcome = ctWatchOutcomeCaughtUp
				domainState.CaughtUp = true
				domainState.NextQuestionAt = now.Add(min(max(page.RetryAfter, settings.MinQuestionInterval), settings.MaxQuestionInterval))
			} else {
				result.Outcome = ctWatchOutcomeRead
				domainState.CaughtUp = false
				domainState.After = page.Issuances[len(page.Issuances)-1].Id
				domainState.NextQuestionAt = now
				for _, issuance := range page.Issuances {
					finding := ctwatch.Judge(domain, issuance)
					if finding == nil || !now.Before(finding.NotAfter) {
						continue
					}
					if slices.ContainsFunc(domainState.Findings, func(kept *ctwatch.Finding) bool { return kept.TbsSha256 == finding.TbsSha256 }) {
						continue
					}
					domainState.Findings = append(domainState.Findings, finding)
					result.NewFindings += 1
					glog.Warningf(
						"[ctwatch]%s: unexpected certificate (%s) %s by %s for %s, valid %s to %s; unexpected names: %s\n",
						domain.Name, finding.Reason, finding.TbsSha256, finding.IssuerName,
						strings.Join(finding.Names, ","), finding.NotBefore.Format(time.RFC3339), finding.NotAfter.Format(time.RFC3339),
						strings.Join(finding.UnexpectedNames, ","),
					)
				}
				if excess := len(domainState.Findings) - settings.MaxFindingsPerDomain; 0 < excess && 0 < settings.MaxFindingsPerDomain {
					domainState.Findings = slices.Clone(domainState.Findings[excess:])
				}
			}
		}
		ctWatchQuestionsCounter.WithLabelValues(result.Outcome).Inc()
	}
	for _, domainState := range state.Domains {
		result.Findings += len(domainState.Findings)
	}
	observeCtWatch(domains, state, settings.ObservationTtl)
	glog.Infof(
		"[ctwatch]%s: %s, %d issuances, %d new findings, %d kept\n",
		result.Domain, result.Outcome, result.Issuances, result.NewFindings, result.Findings,
	)
	return result, nil
}

// The domain to ask this run: of those due, one still paging first, then the
// one due longest, then the first in the domains' order. Nil when none is due.
func ctWatchDueDomain(domains []*ctwatch.Domain, state *CtWatchArgs, now time.Time) *ctwatch.Domain {
	var due *ctwatch.Domain
	for _, domain := range domains {
		domainState := state.Domains[domain.Name]
		if now.Before(domainState.NextQuestionAt) {
			continue
		}
		if due == nil {
			due = domain
			continue
		}
		dueState := state.Domains[due.Name]
		switch {
		case !domainState.CaughtUp && dueState.CaughtUp:
			due = domain
		case domainState.CaughtUp == dueState.CaughtUp && domainState.NextQuestionAt.Before(dueState.NextQuestionAt):
			due = domain
		}
	}
	return due
}
