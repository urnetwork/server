// The week proof over a small closed week on a real database
// (st_week_proof.go): real closes of every kind beside contracts with extender
// parties, platform endpoints and payers of their own. The proof is equal when
// the answers are right, its nameless side is what the settlement reads once
// the names are gone, and each planted fault is found.
package model

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/server"
)

// A closed week, its contracts by name.
type weekProofTestWeek struct {
	spec        *StWeekProofSpec
	contractIds map[string]server.Id
	// the contract that closed after the week's end
	after server.Id
}

const (
	weekProofForeign     = "another network's provider"
	weekProofOwn         = "the user's own provider"
	weekProofUnfunded    = "no balance"
	weekProofMeasuring   = "a measurement network"
	weekProofReturn      = "a return contract"
	weekProofDeadline    = "the deadline"
	weekProofForced      = "a forced close"
	weekProofExtender    = "an extender's share"
	weekProofOwnExtender = "the user's own provider behind an extender"
	weekProofPlatform    = "a platform endpoint's share"
	weekProofThird       = "somebody else pays"
	weekProofEmpty       = "nothing carried"
)

// Closes a week of contracts, each with the answer its close stores: the first
// seven by the real closes, the others as rows, with the answer the closes'
// function gives.
func newWeekProofTestWeek(t testing.TB, ctx context.Context) *weekProofTestWeek {
	t.Helper()
	id := contractPayoutTestId
	now := server.NowUtc().Truncate(time.Second)
	userNetwork, providerNetwork, ownNetwork, measuringNetwork, forcedNetwork := id(101), id(102), id(103), id(104), id(105)
	user, provider, ownUser, ownProvider, measuringUser, measuringProvider, forcedUser := id(1), id(2), id(3), id(4), id(5), id(6), id(7)
	addContractPayoutTestClients(ctx, map[server.Id]server.Id{user: userNetwork, provider: providerNetwork, ownUser: ownNetwork, ownProvider: ownNetwork,
		measuringUser: measuringNetwork, measuringProvider: measuringNetwork, forcedUser: forcedNetwork})
	for _, networkId := range []server.Id{userNetwork, ownNetwork, measuringNetwork, forcedNetwork} {
		addContractPayoutTestBalance(ctx, networkId, 1_000_000)
	}
	platform := id(30)
	week := &weekProofTestWeek{contractIds: map[string]server.Id{}, spec: &StWeekProofSpec{
		Epoch: 8, StartTime: now.Add(-3 * time.Hour), Answers: StWeekProofStoredAnswers,
		MeasurementNetworkIds: publishUsageAnswerTestMeasurement(t, ctx, measuringNetwork),
		Amendment: StExtenderAmendment{FirstEpoch: 8, PlatformEndpoints: StPlatformEndpointSet{
			platform: {{ClientId: platform, NetworkId: id(130), Kind: StPlatformEndpointTlsEdge, RegisterTime: now.AddDate(0, 0, -1)}},
		}},
	}}

	funded := func(sourceNetwork server.Id, source server.Id, destinationNetwork server.Id, destination server.Id) server.Id {
		t.Helper()
		escrow, err := CreateTransferEscrow(ctx, sourceNetwork, source, destinationNetwork, destination, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return escrow.ContractId
	}
	report := func(contractId server.Id, checkpoint bool, bytes ByteCount, clientIds ...server.Id) {
		t.Helper()
		for _, clientId := range clientIds {
			if err := CloseContract(ctx, contractId, clientId, bytes, checkpoint); err != nil {
				t.Fatal(err)
			}
		}
	}
	foreign := funded(userNetwork, user, providerNetwork, provider)
	report(foreign, false, 701, user, provider)
	week.contractIds[weekProofForeign] = foreign

	own := funded(ownNetwork, ownUser, ownNetwork, ownProvider)
	report(own, false, 702, ownUser, ownProvider)
	week.contractIds[weekProofOwn] = own

	unfunded, err := CreateContractNoEscrow(ctx, ownNetwork, ownUser, ownNetwork, ownProvider, 1000)
	if err != nil {
		t.Fatal(err)
	}
	report(unfunded, false, 703, ownUser, ownProvider)
	week.contractIds[weekProofUnfunded] = unfunded

	measuring := funded(measuringNetwork, measuringUser, measuringNetwork, measuringProvider)
	report(measuring, false, 704, measuringUser, measuringProvider)
	week.contractIds[weekProofMeasuring] = measuring

	forward := funded(userNetwork, user, providerNetwork, provider)
	returned, _, err := CreateCompanionContract(ctx, providerNetwork, provider, userNetwork, user, 1000, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	report(returned, false, 705, provider, user)
	week.contractIds[weekProofReturn] = returned

	report(forward, true, 706, user, provider)
	if _, err := ReconcileContractAtDeadline(ctx, forward, server.NowUtc()); err != nil {
		t.Fatal(err)
	}
	week.contractIds[weekProofDeadline] = forward

	forced := funded(forcedNetwork, forcedUser, providerNetwork, provider)
	report(forced, true, 707, forcedUser, provider)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_balance WHERE network_id=$1`, forcedNetwork))
	})
	// its billing error is reported, and the contract closes all the same
	_, _ = ForceCloseOpenContractIds(ctx, server.NowUtc().Add(time.Hour), 10, 1, 0, 0)
	week.contractIds[weekProofForced] = forced

	extender := ContractParticipant{ClientId: id(20), NetworkId: id(120)}
	outcome := stRelayDbOutcome(string(ContractOutcomeSettled))
	row := func(closed time.Time, origin server.Id, payer *server.Id, bytes ByteCount, hops ...ContractParticipant) server.Id {
		t.Helper()
		snapshot, err := newContractUsageSnapshot(bytes, hops)
		if err != nil {
			t.Fatal(err)
		}
		parties := []server.Id{}
		for _, hop := range hops {
			if hop == extender {
				parties = append(parties, hop.ClientId)
			}
		}
		contractId := addStRelayDbContract(t, ctx, stRelayDbContract{created: closed.Add(-5 * time.Minute), closed: closed, outcome: outcome,
			origin: origin, payer: payer, providers: snapshot.Providers, parties: parties})
		week.setAnswer(ctx, contractId, new(newContractUsageAnswer(&contractUsageOrigin{networkId: origin, payerNetworkId: payer}, snapshot.Providers, week.spec.MeasurementNetworkIds).encode()))
		return contractId
	}
	ago := func(duration time.Duration) time.Time { return now.Add(-duration) }
	someoneElse := id(140)
	week.contractIds[weekProofExtender] = row(ago(170*time.Minute), userNetwork, &userNetwork, 1001, ContractParticipant{ClientId: provider, NetworkId: providerNetwork}, extender)
	week.contractIds[weekProofOwnExtender] = row(ago(100*time.Minute), ownNetwork, &ownNetwork, 2003, ContractParticipant{ClientId: ownProvider, NetworkId: ownNetwork}, extender)
	week.contractIds[weekProofPlatform] = row(ago(90*time.Minute), userNetwork, &userNetwork, 3001, ContractParticipant{ClientId: platform, NetworkId: id(130)})
	week.contractIds[weekProofThird] = row(ago(40*time.Minute), ownNetwork, &someoneElse, 4001, ContractParticipant{ClientId: ownProvider, NetworkId: ownNetwork}, extender)
	week.contractIds[weekProofEmpty] = row(ago(30*time.Minute), userNetwork, &userNetwork, 0, ContractParticipant{ClientId: provider, NetworkId: providerNetwork})

	week.spec.EndTime = server.NowUtc().Truncate(time.Second).Add(2 * time.Second)
	week.after = row(week.spec.EndTime.Add(time.Minute), ownNetwork, &ownNetwork, 9_000_001, ContractParticipant{ClientId: ownProvider, NetworkId: ownNetwork}, extender)
	return week
}

// Writes the answer of a closed contract, nil for none.
func (self *weekProofTestWeek) setAnswer(ctx context.Context, contractId server.Id, answer *int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_answer = $2 WHERE contract_id = $1`, contractId, answer))
		if tag.RowsAffected() != 1 {
			panic(fmt.Errorf("%d contracts got the answer", tag.RowsAffected()))
		}
	})
}

func (self *weekProofTestWeek) settings() *StWeekProofSettings {
	settings := DefaultStWeekProofSettings()
	settings.ReadShare = 1
	settings.Span, settings.RelaySpan = 20*time.Minute, 5*time.Hour
	return settings
}

// Runs a proof of the week in a process that PostgreSQL lets write nothing.
func (self *weekProofTestWeek) prove(t testing.TB, ctx context.Context, answers StWeekProofAnswers, settings *StWeekProofSettings) *StWeekProof {
	t.Helper()
	server.RequirePgReadOnly()
	defer server.Testing_ReleasePgReadOnly()
	spec := *self.spec
	spec.Answers = answers
	proof, err := NewStWeekProof(&spec, settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := proof.Run(ctx, nil); err != nil {
		t.Fatal(err)
	}
	return proof
}

func weekProofTestText(usages []*StProviderUsage, pool *StEpochExtenderPool, relay *StEpochExtenderRelay) string {
	text := ""
	for _, usage := range usages {
		text += fmt.Sprintf("%s of %s: %d\n", usage.ClientId, usage.NetworkId, usage.PayoutByteCount)
	}
	return text + fmt.Sprintf("%+v\n%+v", *pool, *relay)
}

// The week as the settlement reads it from the database now.
func (self *weekProofTestWeek) settled(t testing.TB, ctx context.Context) string {
	t.Helper()
	usages, pool, err := GetStEpochAmendedUsageInSlices(ctx, self.spec.Epoch, self.spec.StartTime, self.spec.EndTime, self.spec.Amendment, self.spec.MeasurementNetworkIds, StEpochUsageSlices{Span: time.Hour, Attempts: 1})
	if err != nil {
		t.Fatal(err)
	}
	relay, err := GetStEpochExtenderRelay(ctx, self.spec.Epoch, self.spec.StartTime, self.spec.EndTime, self.spec.Amendment, self.spec.MeasurementNetworkIds, DefaultStEpochRelaySettings())
	if err != nil {
		t.Fatal(err)
	}
	return weekProofTestText(usages, pool, relay)
}

func weekProofTestSides(proof *StWeekProof) (named string, nameless string) {
	usages, pool := proof.nameless.result()
	named = weekProofTestText(proof.Named())
	return named, weekProofTestText(usages, pool, &proof.namelessRelay.relay)
}

// The proof of a right week is equal with derived and with stored answers, in
// slices of any length; its named side is the settlement of today; and once the
// closes' own statement has taken the names out of the rows, the settlement
// reads what the nameless side read before, from rows with exactly the names
// the proof had left. The proof of such rows says that there is nothing left to
// compare.
func TestStWeekProofIsTheSettlementWithAndWithoutNames(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		week := newWeekProofTestWeek(t, ctx)
		settled := week.settled(t, ctx)
		for _, answers := range []StWeekProofAnswers{StWeekProofDerivedAnswers, StWeekProofStoredAnswers} {
			for _, span := range []time.Duration{20 * time.Minute, 7 * time.Minute, 5 * time.Hour} {
				settings := week.settings()
				settings.Span, settings.RelaySpan = span, 3*span
				proof := week.prove(t, ctx, answers, settings)
				result := proof.Result()
				if !result.Equal || !result.Complete || result.First != nil {
					t.Fatalf("%s answers in slices of %s: %v, left out %v, answers %v", answers, span, result.Differences, StWeekProofKinds(result.Counts.LeftOut), StWeekProofKinds(result.Counts.AnswersDiffer))
				}
				if named, nameless := weekProofTestSides(proof); named != settled || nameless != settled {
					t.Fatalf("%s answers in slices of %s: with names\n%s\nwithout\n%s\nthe settlement\n%s", answers, span, named, nameless, settled)
				}
				counts := result.Counts
				if counts.Read.Contracts != uint64(len(week.contractIds)) || counts.Carried.Contracts != uint64(len(week.contractIds)-1) ||
					counts.OtherPayers != (StWeekProofContracts{Contracts: 1, Bytes: 4001}) || counts.PlatformPayers != (StWeekProofContracts{Contracts: 1, Bytes: 3001}) ||
					(counts.AnswersSame != uint64(len(week.contractIds))) != (answers == StWeekProofDerivedAnswers) {
					t.Fatalf("%s answers in slices of %s: %+v", answers, span, counts)
				}
				// every part of the comparison has something to compare
				if sum := result.Named; sum.ProviderBytes == 0 || sum.IntraNetworkBytes == 0 || sum.IntraPlatformBytes != 3001 || sum.UnfundedBytes != 703 || sum.MeasurementBytes != 704 || sum.PoolPayers != 3 || sum.RelayContracts != 3 {
					t.Fatalf("the week misses a case: %+v", sum)
				}
			}
		}

		// the closes' own assignments, on each row
		type names struct{ origin, payer server.Id }
		want, got := map[string]names{}, map[string]names{}
		read := func(name string, contractId server.Id) (*stEpochUsageRow, *contractUsageSnapshot, names) {
			row, snapshot := readUsageAnswerTestRow(t, ctx, contractId)
			held := names{origin: *row.originNetworkId}
			if row.payerNetworkId != nil {
				held.payer = *row.payerNetworkId
			}
			return row, snapshot, held
		}
		for name, contractId := range week.contractIds {
			row, snapshot, _ := read(name, contractId)
			nameless, leftOut := week.spec.withoutNames(row, snapshot, nil)
			if leftOut != "" {
				t.Fatalf("%s: left out, %s", name, leftOut)
			}
			held := names{origin: *nameless.originNetworkId}
			if nameless.payerNetworkId != nil {
				held.payer = *nameless.payerNetworkId
			}
			want[name] = held
			answer, err := decodeContractUsageAnswer(*row.answer, len(snapshot.Providers))
			if err != nil {
				t.Fatal(err)
			}
			unlink := contractUnlinkOf(snapshot.Providers, answer, func() StPlatformEndpointSet { return week.spec.Amendment.PlatformEndpoints })
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET `+contractUnlinkAssignmentsSql("$2")+` WHERE contract_id = $1`, contractId, unlink.keepPayer))
			})
			_, _, got[name] = read(name, contractId)
		}
		if !maps.Equal(got, want) {
			t.Fatalf("the unlink leaves %v, the proof %v", got, want)
		}
		if without := week.settled(t, ctx); without != settled {
			t.Fatalf("without the names the settlement reads\n%s\nwith them\n%s", without, settled)
		}
		result := week.prove(t, ctx, StWeekProofStoredAnswers, week.settings()).Result()
		if left := result.Counts.LeftOut[StWeekProofAlreadyNameless]; result.Equal || left == nil || left.Contracts != uint64(len(week.contractIds)-1) {
			t.Fatalf("a week without names: equal %t, left out %v", result.Equal, StWeekProofKinds(result.Counts.LeftOut))
		}
	})
}

// Each fault planted in the closed week is found, with its kind and its size,
// and is gone once it is taken out again: an answer missing, another class of
// payer, a return contract answered as if its receiver provided, a forced close
// with an answer that can't be, and an extender's share said to be the user's
// own. A fault in a contract that closed after the week's end is none of the
// week's, and is found as soon as the window holds it.
func TestStWeekProofFindsPlantedFaults(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		week := newWeekProofTestWeek(t, ctx)
		answerOf := func(contractId server.Id) (answer *int64) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT usage_answer FROM transfer_contract WHERE contract_id = $1`, contractId).Scan(&answer))
			})
			return
		}
		changed := func(name string, change func(answer *contractUsageAnswer, snapshot *contractUsageSnapshot)) *int64 {
			row, snapshot := readUsageAnswerTestRow(t, ctx, week.contractIds[name])
			answer, err := decodeContractUsageAnswer(*row.answer, len(snapshot.Providers))
			if err != nil {
				t.Fatal(err)
			}
			change(answer, snapshot)
			return new(answer.encode())
		}
		for _, c := range []struct {
			fault    string
			contract string
			answer   *int64
			first    string
			bytes    uint64
			leftOut  string
			differ   string
		}{
			{fault: "no answer", contract: weekProofForeign, leftOut: StWeekProofNoAnswer, bytes: 701},
			{fault: "another class of payer", contract: weekProofOwn, first: StWeekProofIntraNetworkBytes, bytes: 702, differ: StWeekProofAnswerFunding,
				answer: changed(weekProofOwn, func(answer *contractUsageAnswer, _ *contractUsageSnapshot) { answer.funding = contractUsageMeasurement })},
			{fault: "a return contract answered from its source", contract: weekProofReturn, first: StWeekProofProviderBytes, bytes: 705, differ: StWeekProofAnswerShares,
				answer: changed(weekProofReturn, func(answer *contractUsageAnswer, snapshot *contractUsageSnapshot) {
					*answer = *newContractUsageAnswer(&contractUsageOrigin{networkId: contractPayoutTestId(102), payerNetworkId: new(contractPayoutTestId(101))}, snapshot.Providers, nil)
				})},
			{fault: "a forced close with a damaged answer", contract: weekProofForced, first: StWeekProofRefused, bytes: 707, differ: StWeekProofAnswerDamaged, answer: new(int64(0))},
			{fault: "an extender's share said to be the user's own", contract: weekProofExtender, first: StWeekProofProviderBytes, bytes: 500, differ: StWeekProofAnswerShares,
				answer: changed(weekProofExtender, func(answer *contractUsageAnswer, snapshot *contractUsageSnapshot) {
					answer.ownShares = 1 << slices.IndexFunc(snapshot.Providers, func(provider contractProviderUsage) bool { return provider.ClientId == contractPayoutTestId(20) })
				})},
		} {
			contractId := week.contractIds[c.contract]
			right := answerOf(contractId)
			week.setAnswer(ctx, contractId, c.answer)
			result := week.prove(t, ctx, StWeekProofStoredAnswers, week.settings()).Result()
			week.setAnswer(ctx, contractId, right)
			if result.Equal || !result.Complete {
				t.Errorf("%s: equal %t, complete %t", c.fault, result.Equal, result.Complete)
			}
			if c.leftOut != "" {
				if left := result.Counts.LeftOut[c.leftOut]; left == nil || left.Contracts != 1 || left.Bytes != c.bytes || result.First != nil {
					t.Errorf("%s: left out %v, first difference %v", c.fault, StWeekProofKinds(result.Counts.LeftOut), result.First)
				}
				continue
			}
			if result.First == nil || result.First.Kind != c.first || result.First.Bytes != c.bytes || result.Counts.AnswersDiffer[c.differ] == nil {
				t.Errorf("%s: first difference %v, answers %v", c.fault, result.First, StWeekProofKinds(result.Counts.AnswersDiffer))
			}
			if relayed := slices.ContainsFunc(result.TotalDifferences, func(difference *StWeekProofDifference) bool {
				return difference.Kind == StWeekProofRelayBytes && difference.Bytes == c.bytes
			}); relayed != (c.contract == weekProofExtender) {
				t.Errorf("%s: the relayed bytes differ: %t", c.fault, relayed)
			}
		}

		week.setAnswer(ctx, week.after, nil)
		if result := week.prove(t, ctx, StWeekProofStoredAnswers, week.settings()).Result(); !result.Equal || result.Counts.Read.Contracts != uint64(len(week.contractIds)) {
			t.Fatalf("a contract after the week's end is in the week: %+v", result.Counts)
		}
		longer := *week.spec
		longer.EndTime = longer.EndTime.Add(2 * time.Minute)
		if result := (&weekProofTestWeek{spec: &longer}).prove(t, ctx, StWeekProofStoredAnswers, week.settings()).Result(); result.Equal || result.Counts.LeftOut[StWeekProofNoAnswer] == nil {
			t.Fatalf("a window that holds it: equal %t, %+v", result.Equal, result.Counts)
		}
	})
}

// A proof cut off in any slice saves what it has, and the next one goes on from
// there to the same result as one that was never cut, reading no slice twice.
// A statement past its bound ends the run, and is no difference.
func TestStWeekProofGoesOnWhereItStopped(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		week := newWeekProofTestWeek(t, ctx)
		wantNamed, wantNameless := weekProofTestSides(week.prove(t, ctx, StWeekProofStoredAnswers, week.settings()))

		server.RequirePgReadOnly()
		defer server.Testing_ReleasePgReadOnly()
		// every read of a window is cut once, by turns by a stop and by a
		// statement past its bound
		cut, reads := map[time.Time]bool{}, map[time.Time]int{}
		var stop context.CancelFunc
		t.Cleanup(Testing_SetStEpochUsageWindowHook(func(epoch uint64, windowStart time.Time, windowEnd time.Time) error {
			if cut[windowStart] {
				reads[windowStart]++
				return nil
			}
			cut[windowStart] = true
			if len(cut)%2 == 0 {
				return &pgconn.PgError{Code: pgerrcode.QueryCanceled, Message: "canceling statement due to statement timeout"}
			}
			stop()
			return context.Canceled
		}))
		var state []byte
		runs, stopped, bounded := 0, 0, 0
		var proof *StWeekProof
		for {
			var err error
			if proof, err = NewStWeekProof(week.spec, week.settings(), state); err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithCancel(ctx)
			stop = cancel
			err = proof.Run(runCtx, func(saved []byte) error {
				state = saved
				return nil
			})
			cancel()
			runs++
			if err == nil {
				break
			}
			switch {
			case errors.Is(err, ErrStWeekProofStopped):
				stopped++
			case isPgStatementTimeout(err):
				bounded++
			default:
				t.Fatal(err)
			}
			if result := proof.Result(); result.Complete || result.Equal || result.First != nil {
				t.Fatalf("a proof cut off: %+v", result)
			}
			if 100 < runs {
				t.Fatal("the proof does not go on")
			}
		}
		if stopped < 3 || bounded < 3 || runs != 1+stopped+bounded {
			t.Fatalf("%d runs, %d stopped, %d past a bound", runs, stopped, bounded)
		}
		for start, count := range reads {
			if count != 1 {
				t.Fatalf("the slice from %s was read %d times", start, count)
			}
		}
		if named, nameless := weekProofTestSides(proof); named != wantNamed || nameless != wantNameless || !proof.Result().Equal {
			t.Fatalf("cut off %d times:\n%s\nin one run:\n%s", runs-1, named, wantNamed)
		}
	})
}

// The plans of every day's first slice are read without running a statement,
// by the indexes on the close and creation times.
func TestStWeekProofPlansItsStatements(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		server.RequirePgReadOnly()
		defer server.Testing_ReleasePgReadOnly()
		spec := weekProofTestSpec(StWeekProofDerivedAnswers)
		spec.EndTime = spec.StartTime.Add(49 * time.Hour)
		plans, err := StWeekProofPlans(ctx, spec, DefaultStWeekProofSettings())
		if err != nil {
			t.Fatal(err)
		}
		if len(plans) != 9 {
			t.Fatalf("%d plans of three days", len(plans))
		}
		for _, plan := range plans {
			if err := plan.check(DefaultStWeekProofSettings().MaxScanCost); err != nil {
				t.Error(err)
			}
			contracts := false
			plan.root.walk(0, func(_ int, node *stWeekProofPlanNode) {
				contracts = contracts || slices.ContainsFunc(stWeekProofContractTables, func(table string) bool {
					return len(table) <= len(node.Relation) && node.Relation[:len(table)] == table
				})
			})
			if !contracts {
				t.Errorf("no contract table in\n%s", plan)
			}
		}
	})
}

// The judge of zero-carry providers asked by the names and by the answers
// beside them: a verdict both give, one that needs more networks than the
// answers tell apart, and none that only the answers give. Contracts between a
// provider and its own network are no evidence on either side. Nothing is judged
// for good.
func TestStWeekProofComparesTheJudge(t *testing.T) {
	useSyntheticIpDb(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Almaty", "Almaty", "Kazakhstan", "kz")
		setContractUserCutTest(t, ctx, &ContractUserCutChange{})
		Testing_ForgetContractUserKeys()
		judgedContractUserNetworks.forget()
		t.Cleanup(Testing_ForgetContractUserKeys)
		t.Cleanup(judgedContractUserNetworks.forget)
		key, err := contractUserJudgeKeys.sealKey(ctx)
		server.Raise(err)
		// old networks whose marks for the provider are all different, or all one
		networks := func(provider *egressTestProvider, count int, distinct bool) (chosen []server.Id) {
			marks := map[uint8]bool{}
			for len(chosen) < count {
				networkId := server.NewId()
				mark, err := key.mark("judge", provider.clientId, networkId)
				server.Raise(err)
				value := mark[0] % contractUserJudgementMarks
				if 0 < len(chosen) && marks[value] == distinct {
					continue
				}
				marks[value] = true
				chosen = append(chosen, networkId)
			}
			zeroCarryTestAgeNetworks(ctx, server.NowUtc().AddDate(0, 0, -30), chosen...)
			return
		}
		both, namesOnly, carried := zeroCarryTestCandidate(ctx, t, city), zeroCarryTestCandidate(ctx, t, city), zeroCarryTestCandidate(ctx, t, city)
		zeroCarryTestContracts(ctx, t, both, networks(both, 3, true), 8, 0, time.Hour)
		zeroCarryTestContracts(ctx, t, namesOnly, networks(namesOnly, 3, false), 8, 0, time.Hour)
		carriedNetworks := networks(carried, 4, true)
		zeroCarryTestContracts(ctx, t, carried, carriedNetworks, 8, 0, time.Hour)
		zeroCarryTestContracts(ctx, t, carried, carriedNetworks[:1], 1, 15*1024, 2*time.Hour)
		// what the provider's own network carried through it says nothing
		zeroCarryTestContracts(ctx, t, both, []server.Id{both.networkId}, 1, 15*1024, 2*time.Hour)

		type contract struct {
			contractId, clientId, networkId server.Id
			own                             bool
		}
		contracts := []contract{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT contract_id, destination_id, source_network_id, source_network_id = destination_network_id FROM transfer_contract`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var c contract
					server.Raise(result.Scan(&c.contractId, &c.clientId, &c.networkId, &c.own))
					contracts = append(contracts, c)
				}
			})
		})
		server.Tx(ctx, func(tx server.PgTx) {
			for _, c := range contracts {
				answer := &contractUsageAnswer{funding: contractUsageFunded}
				if !c.own {
					answer.judgement = judgeContractUserInTx(ctx, tx, &contractUsageOrigin{networkId: c.networkId, judgedClientId: &c.clientId})
				}
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_answer = $2, usage_origin_is_source = true WHERE contract_id = $1`, c.contractId, answer.encode()))
			}
		})

		// the judge reads the providers a pass has measured
		egressTestPasses(ctx, t)

		server.RequirePgReadOnly()
		defer server.Testing_ReleasePgReadOnly()
		settings := DefaultStWeekProofSettings()
		settings.ReadShare = 1
		judge := zeroCarryTestSettings()
		// one provider a page and a batch
		judge.PageSize, judge.EvidenceBatchSize = 1, 1
		judgement, err := CompareStWeekProofJudge(ctx, server.NowUtc(), judge, settings)
		if err != nil {
			t.Fatal(err)
		}
		if judgement.Providers != 3 || judgement.Candidates != 3 || judgement.Both != 1 || judgement.Names != 1 || judgement.Answers != 0 || judgement.Undecided != 0 {
			t.Fatalf("%+v", judgement)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var verdicts int
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM provider_zero_carry`).Scan(&verdicts))
			if verdicts != 0 {
				t.Fatalf("%d verdicts were made", verdicts)
			}
		})

		// its page, and two statements on each side; over the view of the
		// contracts the plans walk the index they walk over the table
		statements := stWeekProofJudgeStatements(server.NowUtc(), DefaultProviderZeroCarrySettings())
		for _, statement := range statements {
			// so few rows would be read whole
			statement.settings = append(statement.settings, `SET LOCAL enable_seqscan = off`)
		}
		plans, err := stWeekProofExplain(ctx, statements)
		if err != nil {
			t.Fatal(err)
		}
		indexes := map[string][]string{}
		for _, plan := range plans {
			used := []string{}
			plan.root.walk(0, func(_ int, node *stWeekProofPlanNode) {
				if node.IndexName != "" && node.Relation == "transfer_contract" {
					used = append(used, node.IndexName)
				}
			})
			indexes[plan.Statement] = used
		}
		for _, name := range []string{"judge's evidence ", "judge's confirmation "} {
			named, nameless := indexes[name+"with names"], indexes[name+"without names"]
			if len(plans) != 5 || len(named) == 0 || !slices.Equal(named, nameless) {
				t.Errorf("%d plans; %sreads contracts by %q with names and by %q without", len(plans), name, named, nameless)
			}
		}
	})
}
