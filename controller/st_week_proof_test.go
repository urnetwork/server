package controller

// st_week_proof_test.go — the week proof on a recorded epoch (st_week_proof.go),
// over the real database, the server's own builder and the extender relay
// scenario's fixture: epoch 2 is covered by the extender amendment, holds own,
// foreign, unfunded and measurement contracts and two relaying extenders, and is
// recorded by its root.

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Epoch 2 of the relay scenario, ended an hour and more ago and recorded by its
// root when record is set.
func newWeekProofScenario(t testing.TB, record bool) *stExtenderRelayScenario {
	t.Helper()
	s := newStExtenderRelayScenario(t, 2)
	s.f.chain.state.Epoch, s.f.chain.state.EpochStartBlock = 3, 300
	now := stLedgerV2EpochReadNow
	stLedgerV2EpochReadNow = func() time.Time { return ledgerV2BuildTime(300).Add(2 * time.Hour) }
	t.Cleanup(func() { stLedgerV2EpochReadNow = now })
	if !record {
		return s
	}
	if outcome := stLedgerV2CaptureExtenderCensus(s.f.ctx, s.f.cfg, s.f.chain, 2); outcome.Status != model.StPublishStatusConfirmed {
		t.Fatalf("census capture %+v", outcome)
	}
	build, err := (stLedgerV2Builder{}).Build(s.f.ctx, s.input)
	if err != nil {
		t.Fatal(err)
	}
	s.f.publish(s.input, build, 0)
	return s
}

// Runs a proof as the command runs it: PostgreSQL and the object store refuse
// every write of the process.
func (self *stExtenderRelayScenario) prove(t testing.TB, options *StWeekProofOptions) *StWeekProofReport {
	t.Helper()
	server.RequirePgReadOnly()
	defer server.Testing_ReleasePgReadOnly()
	settings := model.DefaultStWeekProofSettings()
	settings.ReadShare = 1
	proof, err := NewStWeekProof(self.f.ctx, options, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := proof.Run(self.f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	report, err := proof.Report(self.f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// The latest ended epoch, proven with derived answers, is equal with and
// without names and equal to what its root recorded: provider rows, pool, its
// contracts and payers, and relay rows. The summary says so with totals and no
// id.
func TestStWeekProofEqualsTheRecordedEpoch(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		s := newWeekProofScenario(t, true)
		report := s.prove(t, &StWeekProofOptions{Answers: model.StWeekProofDerivedAnswers})
		if !report.Proven() || report.Epoch != 2 || !report.WholeEpoch || !report.Record.Compared || report.Record.Relays != 2 || report.Record.Providers == 0 {
			t.Fatalf("%s", StWeekProofSummary(report))
		}
		if sum := report.Named; sum.IntraNetworkBytes != 500 || sum.UnfundedBytes != 300 || sum.MeasurementBytes != 200 || sum.RelayBytes != 700 || sum.PoolPayers != 1 {
			t.Fatalf("the scenario's totals: %+v", sum)
		}
		summary := StWeekProofSummary(report)
		if !strings.HasPrefix(summary, "WEEK PROOF EQUAL: epoch 2, derived answers") || !strings.Contains(summary, "record of the epoch: equal") || !strings.Contains(summary, "first difference: none") {
			t.Fatal(summary)
		}
		if id := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}`).FindString(summary); id != "" {
			t.Fatalf("the summary holds an id, %s:\n%s", id, summary)
		}
	})
}

// A contract that joined the week after its record changes nothing between the
// two sums and is said to differ from the record, by the kinds it moves. A
// part of the epoch is not compared with the record, and an epoch no root has
// recorded is not proven whole.
func TestStWeekProofNamesADifferenceFromTheRecord(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		s := newWeekProofScenario(t, true)
		two := ledgerV2BuildAuthority(2)
		later := two.StartTime.Add(8 * time.Minute)
		s.f.pooledContract(later, s.origin, &s.origin, ledgerV2BuildUsage{s.receiver, s.origin, 40}, ledgerV2BuildUsage{s.ext2, s.ext2Network, 40})
		s.f.extenderParties(later, s.ext2)
		report := s.prove(t, &StWeekProofOptions{Answers: model.StWeekProofDerivedAnswers, Epoch: 2})
		kinds := map[string]uint64{}
		for _, difference := range report.Record.Differences {
			kinds[difference.Kind] = difference.Bytes
		}
		want := map[string]uint64{StWeekProofRecordProviders: 40, StWeekProofRecordPool: 40, StWeekProofRecordContracts: 0, StWeekProofRecordRelay: 40}
		if !report.Equal || report.Proven() || !maps.Equal(kinds, want) {
			t.Fatalf("differs in %v, want %v\n%s", kinds, want, StWeekProofSummary(report))
		}
		if summary := StWeekProofSummary(report); !strings.HasPrefix(summary, "WEEK PROOF EQUAL WITH AND WITHOUT NAMES, BUT NOT TO THE RECORD") {
			t.Fatal(summary)
		}

		part := s.prove(t, &StWeekProofOptions{Answers: model.StWeekProofDerivedAnswers, Epoch: 2, From: two.StartTime, To: two.StartTime.Add(7 * time.Minute)})
		if !part.Proven() || part.WholeEpoch || part.Record != nil || !strings.Contains(StWeekProofSummary(part), "a part of the epoch") {
			t.Fatalf("a part of the epoch:\n%s", StWeekProofSummary(part))
		}
	})
}

// An epoch without a record is equal and not proven.
func TestStWeekProofNeedsTheRecordOfAWholeEpoch(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		s := newWeekProofScenario(t, false)
		report := s.prove(t, &StWeekProofOptions{Answers: model.StWeekProofDerivedAnswers, Epoch: 2})
		if !report.Equal || report.Proven() || report.Record == nil || report.Record.Compared || !strings.Contains(StWeekProofSummary(report), "no root has recorded epoch 2") {
			t.Fatalf("%s", StWeekProofSummary(report))
		}
	})
}

// Stored answers are read over the running epoch between two given times, and a
// contract there without one is named.
func TestStWeekProofReadsStoredAnswersOfTheRunningEpoch(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		s := newWeekProofScenario(t, false)
		s.f.chain.state.Epoch, s.f.chain.state.EpochStartBlock = 2, 200
		two := ledgerV2BuildAuthority(2)
		options := &StWeekProofOptions{Answers: model.StWeekProofStoredAnswers, From: two.StartTime.Add(90 * time.Second), To: two.StartTime.Add(5 * time.Minute)}
		// before the closes store answers
		report := s.prove(t, options)
		if left := report.Counts.LeftOut[model.StWeekProofNoAnswer]; report.Equal || report.Epoch != 2 || left == nil || left.Contracts != 3 {
			t.Fatalf("%s", StWeekProofSummary(report))
		}
		// as the closes store them: who paid in the lowest two bits, then
		// whether the user did, and from bit 9 which shares are the user's own
		server.Tx(s.f.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(s.f.ctx, `
				UPDATE transfer_contract SET usage_answer = CASE
					WHEN payer_network_id IS NULL THEN 1 | (SELECT sum(1::bigint << (9 + (place - 1)::int)) FROM jsonb_array_elements(provider_usage->'providers') WITH ORDINALITY AS provider(share, place)
						WHERE (share->>'network_id')::uuid = source_network_id)::bigint
					WHEN payer_network_id = $1 THEN 3 | 4 | (1::bigint << 9)
					ELSE 2 | 4 END
				WHERE $2 <= close_time AND close_time < $3
			`, s.measurementNetwork, options.From, options.To))
		})
		if report := s.prove(t, options); !report.Proven() || report.Counts.AnswersSame != 3 || report.WholeEpoch || report.Named.UnfundedBytes != 300 || report.Named.MeasurementBytes != 200 {
			t.Fatalf("%s", StWeekProofSummary(report))
		}
	})
}

// A proof that can't be asked for is refused before anything is read.
func TestStWeekProofRefusesAWindowItCannotProve(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		s := newWeekProofScenario(t, false)
		two := ledgerV2BuildAuthority(2)
		for name, options := range map[string]*StWeekProofOptions{
			"an epoch to come":                  {Answers: model.StWeekProofDerivedAnswers, Epoch: 4},
			"stored answers without times":      {Answers: model.StWeekProofStoredAnswers, Epoch: 2},
			"the running epoch without an end":  {Answers: model.StWeekProofDerivedAnswers, Epoch: 3},
			"a start before the epoch":          {Answers: model.StWeekProofDerivedAnswers, Epoch: 2, From: two.StartTime.Add(-time.Second)},
			"an end after the epoch":            {Answers: model.StWeekProofDerivedAnswers, Epoch: 2, To: two.EndTime.Add(time.Second)},
			"an end contracts can close before": {Answers: model.StWeekProofDerivedAnswers, Epoch: 3, To: ledgerV2BuildTime(300).Add(90 * time.Minute)},
			"an epoch before the amendment":     {Answers: model.StWeekProofDerivedAnswers, Epoch: 1},
		} {
			if _, err := NewStWeekProof(s.f.ctx, options, model.DefaultStWeekProofSettings(), nil); err == nil {
				t.Errorf("%s was taken", name)
			}
		}
		// an unreadable chain is an error, not an empty week
		ctx, cancel := context.WithCancel(s.f.ctx)
		cancel()
		s.f.chain.authorityErr = errors.New("no answer")
		if _, err := NewStWeekProof(ctx, &StWeekProofOptions{Answers: model.StWeekProofDerivedAnswers, Epoch: 2}, model.DefaultStWeekProofSettings(), nil); err == nil {
			t.Error("a chain that does not answer was taken")
		}
	})
}

var stWeekProofContractRead = regexp.MustCompile(`(?i)\b(?:from|join)\s+(?:public\.)?(transfer_contract|contract_[a-z_]+|transfer_escrow[a-z_]*)\b`)

// The settlement reads contracts in the files the proof covers and nowhere
// else: a new read of a contract table in a settlement file needs a look at
// whether it asks for a user, and a place in the proof if it does.
func TestStSettlementReadsContractsOnlyWhereTheProofLooks(t *testing.T) {
	want := map[string][]string{
		// the two reads the proof takes its rows from
		"model/st_extender_pool.go":  {"transfer_contract"},
		"model/st_extender_relay.go": {"contract_extender", "transfer_contract"},
		// an epoch before the amendment: the usage snapshots alone, no name
		"model/st_provider_usage.go": {"transfer_contract"},
		// an operator that keeps the signed originals, whose closes keep the
		// names (contract_unlink.go)
		"model/st_provider_close_originals.go": {"contract_close_report", "contract_close_report_evidence", "transfer_contract"},
		// the proof's own view for the judge of zero-carry providers
		"model/st_week_proof_judge.go": {"transfer_contract"},
	}
	got := map[string][]string{}
	for _, pattern := range []string{"../model/st_*.go", "../controller/st_*.go"} {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) == 0 {
			t.Fatalf("%s: %d files, %v", pattern, len(paths), err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			source, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, source, 0)
			if err != nil {
				t.Fatal(err)
			}
			tables := []string{}
			ast.Inspect(file, func(node ast.Node) bool {
				literal, ok := node.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return true
				}
				text, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Fatal(err)
				}
				for _, match := range stWeekProofContractRead.FindAllStringSubmatch(text, -1) {
					tables = append(tables, strings.ToLower(match[1]))
				}
				return true
			})
			if slices.Sort(tables); 0 < len(tables) {
				got[strings.TrimPrefix(path, "../")] = slices.Compact(tables)
			}
		}
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Fatalf("contract tables read by the settlement:\n%v\nwant\n%v", got, want)
	}
}
