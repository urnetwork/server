// What the judge of zero-carry providers (provider_zero_carry.go) says of the
// contracts' names and of their usage answers alone, side by side: the one
// reader of the users beside the weekly settlement that goes by the answers once
// the names are gone (contract_user_judge.go). It makes and clears no verdict.
//
// The judge's own reads decide on both sides. On the nameless one the
// statement's transfer_contract is a view of the table in which every contract
// with an answer has the zero id for its user's network.
//
// The two may differ in one direction only. The answers count at most as many
// networks as there are and call no network older than it was at the close, so a
// verdict by them can come later or not at all. One that only they give is a
// fault.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// The contracts as the judge finds them without their users: its statements'
// columns, the user's network of an answered contract the zero id, on both sides
// of a contract within one network, as its close leaves it. The provider's
// client stays, and with it the index the reads walk. A contract without an
// answer keeps its names.
func stWeekProofJudgedContractsSql() string {
	return fmt.Sprintf(`
		SELECT
			contract_id, companion_contract_id, create_time, close_time, outcome, usage_unverified, provider_usage, usage_answer,
			destination_id,
			CASE WHEN usage_answer IS NOT NULL AND usage_origin_is_source AND source_network_id = destination_network_id
				THEN '%[1]s'::uuid ELSE destination_network_id END AS destination_network_id,
			CASE WHEN usage_answer IS NOT NULL AND usage_origin_is_source
				THEN '%[1]s'::uuid ELSE source_network_id END AS source_network_id
		FROM public.transfer_contract
	`, server.Id{})
}

// The judge's verdicts on the connected providers it would judge now, counted.
type StWeekProofJudgement struct {
	// the contracts judged closed up to then
	Time time.Time `json:"time"`
	// connected providers read, and the candidates among them
	Providers  int `json:"providers"`
	Candidates int `json:"candidates"`
	// zero-carry by both, by the names alone, by the answers alone
	Both    int `json:"both"`
	Names   int `json:"names"`
	Answers int `json:"answers"`
	// left undecided on a side, since its search reached its bound
	Undecided int              `json:"undecided"`
	Times     StWeekProofTimes `json:"times"`
}

// The judge's settings as they are, and over the contracts without their users.
func stWeekProofJudges(judge *ProviderZeroCarrySettings) (named *ProviderZeroCarrySettings, nameless *ProviderZeroCarrySettings) {
	withNames, withoutNames := *judge, *judge
	withNames.contractsSql, withoutNames.contractsSql = "", stWeekProofJudgedContractsSql()
	return &withNames, &withoutNames
}

// StWeekProofJudgePlans plans every statement CompareStWeekProofJudge runs at
// now, for a batch of providers that do not exist, without running any.
func StWeekProofJudgePlans(ctx context.Context, now time.Time, judge *ProviderZeroCarrySettings) ([]*StWeekProofPlan, error) {
	return stWeekProofExplain(ctx, stWeekProofJudgeStatements(now.UTC(), judge))
}

func stWeekProofJudgeStatements(now time.Time, judge *ProviderZeroCarrySettings) []*stWeekProofStatement {
	named, nameless := stWeekProofJudges(judge)
	statements := []*stWeekProofStatement{{name: "judge's page", sql: providerZeroCarryPageSql(),
		args: []any{server.Id{}, named.PageSize, now, ProvideModePublic, now.Add(-ProviderEgressHealthMaxAge)}}}
	contractIdFloor := providerZeroCarryContractIdFloor(now.Add(-ProviderZeroCarryWindow))
	for _, side := range []struct {
		name     string
		settings *ProviderZeroCarrySettings
	}{{"with names", named}, {"without names", nameless}} {
		for _, confirming := range []bool{false, true} {
			name, count := "judge's evidence ", side.settings.EvidenceBatchSize
			args := []any{}
			if confirming {
				name, count = "judge's confirmation ", side.settings.ConfirmationBatchSize
				args = append(args, side.settings.OlderSearchLimit)
			}
			evidenceFroms := slices.Repeat([]time.Time{now.Add(-ProviderZeroCarryWindow)}, count)
			args = slices.Concat([]any{make([]server.Id, count), evidenceFroms, now, contractIdFloor, side.settings.ContractReadLimit}, args)
			statements = append(statements, &stWeekProofStatement{name: name + side.name, sql: side.settings.evidenceSql(confirming), args: args})
		}
	}
	return statements
}

// CompareStWeekProofJudge asks the judge about every connected provider at now,
// with the names and without, a page of providers at a time and paced as a week
// proof is, once the plans of its statements read no contract table whole. now
// lies far enough back that no contract can still close before it.
func CompareStWeekProofJudge(ctx context.Context, now time.Time, judge *ProviderZeroCarrySettings, settings *StWeekProofSettings) (*StWeekProofJudgement, error) {
	named, nameless := stWeekProofJudges(judge)
	now = now.UTC()
	judgement := &StWeekProofJudgement{Time: now}
	pace := newStWeekProofPace(settings)
	defer func() { judgement.Times = pace.times }()
	stopped := func(err error) error {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", ErrStWeekProofStopped, ctx.Err())
		}
		return err
	}
	if err := pace.brake(ctx); err != nil {
		return judgement, stopped(err)
	}
	plans, err := StWeekProofJudgePlans(ctx, now, judge)
	if err == nil {
		err = checkStWeekProofPlans(plans, settings.MaxScanCost)
	}
	if err != nil {
		return judgement, stopped(err)
	}
	for cursor, last := (server.Id{}), false; !last; {
		if err := pace.brake(ctx); err != nil {
			return judgement, stopped(err)
		}
		began := pace.now()
		page, candidates := []providerZeroCarryPageRow{}, []providerZeroCarryPageRow{}
		err := func() (returnErr error) {
			// the judge's reads raise what they meet
			server.HandleError(func() {
				page = readProviderZeroCarryPage(ctx, now, cursor, named)
			}, func(err error) { returnErr = err })
			return
		}()
		if err != nil {
			return judgement, stopped(fmt.Errorf("week proof: the judge's page: %w", err))
		}
		last = len(page) < named.PageSize
		if 0 < len(page) {
			cursor = page[len(page)-1].clientId
		}
		judgement.Providers += len(page)
		for _, row := range page {
			// one that has its verdict already is as good a question as any
			if row.candidate {
				candidates = append(candidates, row)
			}
		}
		judgement.Candidates += len(candidates)
		pace.read(pace.now().Sub(began))
		if err := pace.rest(ctx, pace.now().Sub(began), pace.now()); err != nil {
			return judgement, stopped(err)
		}
		// a batch of the evidence read at a time, so that the proof rests and
		// asks its brake between them
		for start := 0; start < len(candidates); start += max(1, named.EvidenceBatchSize) {
			batch := candidates[start:min(start+max(1, named.EvidenceBatchSize), len(candidates))]
			if err := pace.brake(ctx); err != nil {
				return judgement, stopped(err)
			}
			began := pace.now()
			var namedVerdicts, namelessVerdicts map[server.Id]ProviderZeroCarryEvidence
			err := func() (returnErr error) {
				server.HandleError(func() {
					positives := []providerZeroCarryPageRow{}
					namedEvidence := readProviderZeroCarryEvidence(ctx, now, batch, named, false)
					namelessEvidence := readProviderZeroCarryEvidence(ctx, now, batch, nameless, false)
					for _, candidate := range batch {
						if namedEvidence[candidate.clientId].ZeroCarry() || namelessEvidence[candidate.clientId].ZeroCarry() {
							positives = append(positives, candidate)
						}
					}
					namedVerdicts = readProviderZeroCarryEvidence(ctx, now, positives, named, true)
					namelessVerdicts = readProviderZeroCarryEvidence(ctx, now, positives, nameless, true)
				}, func(err error) { returnErr = err })
				return
			}()
			if err != nil {
				return judgement, stopped(fmt.Errorf("week proof: the judge's evidence: %w", err))
			}
			if len(namedVerdicts) != len(namelessVerdicts) {
				return judgement, errors.New("week proof: the judge answered for different providers with and without names")
			}
			for clientId, byNames := range namedVerdicts {
				byAnswers := namelessVerdicts[clientId]
				switch {
				case byNames.OlderCapped && byNames.countedZeroCarry() || byAnswers.OlderCapped && byAnswers.countedZeroCarry():
					judgement.Undecided++
				case byNames.ZeroCarry() && byAnswers.ZeroCarry():
					judgement.Both++
				case byNames.ZeroCarry():
					judgement.Names++
				case byAnswers.ZeroCarry():
					judgement.Answers++
				}
			}
			pace.read(pace.now().Sub(began))
			if err := pace.rest(ctx, pace.now().Sub(began), pace.now()); err != nil {
				return judgement, stopped(err)
			}
		}
	}
	return judgement, nil
}
