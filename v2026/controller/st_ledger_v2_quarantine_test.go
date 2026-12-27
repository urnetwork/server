package controller

// st_ledger_v2_quarantine_test.go — quarantine and commit
// (st_ledger_v2_quarantine.go; sn EPOCH-CLOSE-AUTONOMY.md A4.3, D9).
//
// The root cause (2026-12-11): epoch 9's root failed every build in its commit
// window on one binding row whose two boundary answers the epoch step's merge
// refused, and the window closed with no root four minutes before the fix
// landed. One row's contradictory evidence cost the whole epoch's root.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A row-level invariant is quarantinable however it is wrapped; any other
// failure is not. A step is past its window's midpoint from end + window/2.
func TestStLedgerV2QuarantineRules(t *testing.T) {
	row := &stBindingRowError{index: 3, message: "binding boundary row 3 has divergent active records"}
	for _, err := range []error{row, fmt.Errorf("bindingAt batch: %w", row), errors.Join(errors.New("rpc a"), fmt.Errorf("rpc b: %w", row))} {
		if !stLedgerV2Quarantinable(err) {
			t.Fatalf("%v is not quarantinable", err)
		}
	}
	for _, err := range []error{nil, errors.New("binding boundary row 3 has divergent active records"), ErrStLedgerV2NoRoot, context.DeadlineExceeded} {
		if stLedgerV2Quarantinable(err) {
			t.Fatalf("%v is quarantinable", err)
		}
	}
	for _, c := range []struct {
		head, end, window uint64
		due               bool
	}{
		{1_000, 1_000, 1_200, false}, {1_599, 1_000, 1_200, false}, {1_600, 1_000, 1_200, true}, {2_200, 1_000, 1_200, true},
		{1_000 + 7_199, 1_000, 14_400, false}, {1_000 + 7_200, 1_000, 14_400, true},
	} {
		if got := stLedgerV2QuarantineDue(c.head, c.end, c.window); got != c.due {
			t.Fatalf("head %d, end %d, window %d: due %t", c.head, c.end, c.window, got)
		}
	}
}

// Boundary answers of a test, by block.
type quarantineAnswers map[uint64][]*StFleetBindingState

func (self quarantineAnswers) BindingAnswersAt(ctx context.Context, clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error) {
	return self[block], nil
}

func quarantineBinding(active bool, validTo uint64) *StFleetBindingState {
	return &StFleetBindingState{Active: active, FleetId: [32]byte{3}, Hotkey: [32]byte{4}, ClientKey: [32]byte{5}, CommitmentHash: [32]byte{6}, Generation: 1, ValidFrom: 1, ValidTo: validTo, Uid: 7}
}

// A quarantined read merges every valid row as the epoch step does, and sets
// each row that fails an invariant to the validators' semantics, active when
// either boundary answers active, recording the client, the invariant and both
// answers: a validity that grows between the boundaries, an active record that
// is impossible, a missing answer.
func TestStLedgerV2QuarantineSetsFailingRowsToTheValidatorsSemantics(t *testing.T) {
	clients := [][16]byte{{1}, {2}, {3}, {4}, {5}}
	impossible := quarantineBinding(true, 20)
	impossible.Generation = 0
	answers := quarantineAnswers{
		100: {quarantineBinding(true, 20), quarantineBinding(true, 20), impossible, nil, quarantineBinding(false, 20)},
		200: {quarantineBinding(true, 2), quarantineBinding(true, 30), quarantineBinding(false, 20), quarantineBinding(false, 20), quarantineBinding(false, 20)},
	}
	// without the quarantine the merge refuses the second row
	if _, err := stMergeBindingBoundaries(answers[100], answers[200], 2); !stLedgerV2Quarantinable(err) || !strings.Contains(err.Error(), "binding boundary row 1 has divergent active records") {
		t.Fatalf("the merge: %v", err)
	}
	quarantine := &stLedgerV2Quarantine{}
	bindings, err := quarantine.bindings(context.Background(), answers, clients, 2, 100, 200)
	if err != nil {
		t.Fatal(err)
	}
	active := []bool{}
	for _, binding := range bindings {
		active = append(active, binding.Active)
	}
	// a revocation that shortens validity is the same binding and merges
	if !reflect.DeepEqual(active, []bool{true, true, true, false, false}) {
		t.Fatalf("active %v", active)
	}
	got := []string{}
	for _, row := range quarantine.list() {
		got = append(got, fmt.Sprintf("%s %s start %t close %t head %t", row.ClientId, row.Reason, row.StartActive, row.CloseActive, row.HeadExcluded))
	}
	want := []string{
		fmt.Sprintf("%s binding boundary row 1 has divergent active records start true close true head true", server.Id(clients[1])),
		fmt.Sprintf("%s start binding boundary row 2 is active with an impossible record start true close false head true", server.Id(clients[2])),
		fmt.Sprintf("%s binding boundary row 3 is nil start false close false head false", server.Id(clients[3])),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("quarantined\n%v\nwant\n%v", got, want)
	}
}

// A builder that fails on a row-level invariant unless its build is
// quarantined, which quarantines one row, as the server's builder does when
// the head exclusion reads a contradictory row.
type quarantineFakeBuilder struct {
	*fakeLedgerBuilder
	quarantinedBuilds int
}

func (self *quarantineFakeBuilder) Build(ctx context.Context, input *StLedgerV2BuildInput) (*StLedgerV2Build, error) {
	if input.Epochs[len(input.Epochs)-1].Rows == nil {
		quarantine := stLedgerV2QuarantineOf(ctx)
		if quarantine == nil {
			return nil, fmt.Errorf("bindingAt batch: %w", &stBindingRowError{index: 0, message: "binding boundary row 0 has divergent active records"})
		}
		self.quarantinedBuilds++
		quarantine.add(&StLedgerV2QuarantinedRow{Epoch: input.Epoch, ClientId: "client-a", Reason: "binding boundary row 0 has divergent active records", StartActive: true, CloseActive: true, HeadExcluded: true})
	}
	return self.fakeLedgerBuilder.Build(ctx, input)
}

// The epoch step with one contradictory row: before its window's midpoint
// the build's failure is retried and nothing is committed; past it the step
// builds again quarantined, writes the record (a ledger object listing the
// row and a v2quarantine row naming it), alerts and counts once, and commits.
// A retry after the publish reuses the recorded rows and quarantines nothing.
func TestStLedgerV2EpochStepQuarantinesAndCommitsPastTheMidpoint(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2Fixture(t)
		builder := &quarantineFakeBuilder{fakeLedgerBuilder: f.builder}
		SetStLedgerBuilder(builder)
		a := ledgerV2Coldkey(1)
		f.chain.emission[5] = 1_000
		f.builder.earners[5] = [][32]byte{a}
		counted := testutil.ToFloat64(stLedgerV2QuarantinedRows)

		// a quarter into the window: retried, nothing committed
		f.chain.head = f.chain.end(5) + f.chain.window/4
		outcome := f.run(StLedgerV2StepEpoch, 5, 0, 0)
		if outcome.Status != model.StPublishStatusFailed || !outcome.Retry || !strings.Contains(outcome.Reason, "divergent active records") || f.chain.pending != nil {
			t.Fatalf("before the midpoint: %+v, pending %+v", outcome, f.chain.pending)
		}
		if builder.quarantinedBuilds != 0 {
			t.Fatal("a build was quarantined before the midpoint")
		}

		// past the midpoint: quarantined, recorded, committed
		f.chain.head = f.chain.end(5) + f.chain.window/2 + 1
		requireLedgerV2Outcome(t, f.run(StLedgerV2StepEpoch, 5, 0, 0), model.StPublishStatusConfirmed, false, "")
		if builder.quarantinedBuilds != 1 || f.chain.pending == nil || f.chain.pending.Epoch != 5 {
			t.Fatalf("quarantined builds %d, pending %+v", builder.quarantinedBuilds, f.chain.pending)
		}
		var record *model.StPublish
		for _, publish := range model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 5) {
			if publish.Kind == StPublishKindV2Quarantine {
				record = publish
			}
		}
		if record == nil || record.Status != model.StPublishStatusConfirmed || record.Error == nil || !strings.HasPrefix(*record.Error, "the root of epoch 5 quarantined 1 rows past its window's midpoint") {
			t.Fatalf("record row %+v", record)
		}
		ref := strings.Fields(strings.SplitN(*record.Error, "record ", 2)[1])[0]
		ref = strings.TrimSuffix(ref, ";")
		object, err := GetStLedgerV2Object(f.ctx, ref)
		if err != nil {
			t.Fatalf("record object %s: %v", ref, err)
		}
		var listed stLedgerV2QuarantineRecord
		if err := json.Unmarshal(object, &listed); err != nil || listed.Kind != stLedgerV2QuarantineObjectKind || listed.RootEpoch != 5 || len(listed.Rows) != 1 || listed.Rows[0].ClientId != "client-a" || !listed.Rows[0].HeadExcluded {
			t.Fatalf("record %+v, %v", listed, err)
		}
		if got := testutil.ToFloat64(stLedgerV2QuarantinedRows) - counted; got != 1 {
			t.Fatalf("quarantined rows counted %v", got)
		}
		if !reflect.DeepEqual(*f.alerts, []string{StLedgerV2AlertRowsQuarantined + " epoch 5"}) {
			t.Fatalf("alerts %v", *f.alerts)
		}
		// the report serves the record on every task worker
		report := stPublishStepReportAt(server.NowUtc(), 6, []*stPublishStepEpoch{{epoch: 5, start: server.NowUtc().Add(-8 * 24 * time.Hour), end: server.NowUtc().Add(-24 * time.Hour), publishes: model.GetStPublishes(f.ctx, f.cfg.DeploymentKey(), 5)}}, 48*time.Hour)
		if recorded, ok := report.quarantines[5]; !ok || !recorded.Equal(record.UpdateTime) {
			t.Fatalf("report quarantines %v", report.quarantines)
		}
	})
}

// The quarantined root is the one the validators approve. Mid epoch 2 the
// head-bound client's binding answers name a validity that grows between the
// boundaries (20 at the start, 30 at the provisional end), which the epoch
// step's merge refuses as contradictory: the shadow close fails at the build.
// Built quarantined, the row is head excluded, as the validators' head oracle
// ORs the answers, and the root passes the commitment checks, the validators'
// ledger audit and the deposit audit of its statement, with the row recorded.
func TestStLedgerV2QuarantinedRootPassesTheValidatorsAudit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		answerAt := func(clientIds [][16]byte, epoch uint64, block uint64) []*StFleetBindingState {
			answers := make([]*StFleetBindingState, len(clientIds))
			for index, clientId := range clientIds {
				validTo := uint64(20)
				if epoch == 2 && block == 250 {
					validTo = 30
				}
				answers[index] = quarantineBinding(server.Id(clientId) == f.p.head, validTo)
			}
			return answers
		}
		f.chain.answers = func(clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error) {
			return answerAt(clientIds, epoch, block), nil
		}
		f.chain.bindings = func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
			return stMergeBindingBoundaries(answerAt(clientIds, epoch, startBlock), answerAt(clientIds, epoch, closeBlock), epoch)
		}
		strict := f.shadow(t, &StLedgerV2ShadowCloseOptions{Budget: 80 * time.Minute})
		if strict.Status != StLedgerV2ShadowFail || strict.FirstFailure == nil || strict.FirstFailure.Name != StLedgerV2ShadowCheckBuild || !strings.Contains(strict.FirstFailure.Detail, "divergent active records") {
			t.Fatalf("the strict build: %s %+v", strict.Status, strict.FirstFailure)
		}

		resetLedgerV2Caches()
		quarantine := &stLedgerV2Quarantine{}
		server.RequirePgReadOnly()
		report, err := StLedgerV2ShadowClose(withStLedgerV2Quarantine(f.ctx, quarantine), &StLedgerV2ShadowCloseOptions{Budget: 80 * time.Minute})
		server.Testing_ReleasePgReadOnly()
		if err != nil {
			t.Fatal(err)
		}
		if report.Status != StLedgerV2ShadowPass || report.AuditAction != "approve" || report.Statement == nil || report.Statement.AuditStatus != "compliant" {
			t.Fatalf("the quarantined build: %s\n%s", report.Status, StLedgerV2ShadowSummary(report))
		}
		if two := report.Epochs[1]; two.Epoch != 2 || two.HeadExcluded != 1 || two.Rows != 2 {
			t.Fatalf("epoch 2 read as %+v", two)
		}
		rows := quarantine.list()
		if len(rows) != 1 || rows[0].Epoch != 2 || rows[0].ClientId != f.p.head.String() || !rows[0].HeadExcluded || !strings.Contains(rows[0].Reason, "divergent active records") {
			t.Fatalf("quarantined %+v", rows)
		}
		f.requireNothingWritten(t)
	})
}
