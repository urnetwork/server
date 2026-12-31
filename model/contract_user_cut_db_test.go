// The rows beside a contract that leave its user out, on a real database: what
// they hold, that money and earnings are what they were, and that late, exact
// and changed reports are answered as before.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func setContractUserCutTest(t testing.TB, ctx context.Context, change *ContractUserCutChange) {
	t.Helper()
	if _, err := SetContractUserCut(ctx, change); err != nil {
		t.Fatal(err)
	}
	Testing_ForgetContractUserCut()
	t.Cleanup(Testing_ForgetContractUserCut)
}

// The tables that hold contracts (backup_contract_table) in which a row's text
// has one of ids, in order.
func contractTablesNaming(t testing.TB, ctx context.Context, ids ...server.Id) (naming []string) {
	t.Helper()
	tables := []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT format('%I.%I', schema_name, table_name) FROM backup_contract_table ORDER BY 1`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
		if len(tables) < 10 {
			t.Fatalf("only %d tables hold contracts", len(tables))
		}
		texts := []string{}
		for _, id := range ids {
			texts = append(texts, id.String())
		}
		for _, table := range tables {
			var found bool
			server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` AS scanned WHERE scanned::text ~ $1)`, strings.Join(texts, "|")).Scan(&found))
			if found {
				naming = append(naming, strings.TrimPrefix(table, "public."))
			}
		}
	})
	return
}

func flushContractUserCutTestDebits(t testing.TB, ctx context.Context, balanceIds ...server.Id) {
	t.Helper()
	for _, balanceId := range balanceIds {
		if _, _, busy, err := flushTransferDebitBalance(ctx, balanceId); err != nil || busy {
			t.Fatalf("the debit flush: busy %t, %v", busy, err)
		}
	}
}

// A funded contract from a user's network to a provider's, reported by both and
// charged, names its user nowhere but in the contract row and the return list,
// which later steps clear; with the switch off its sweep, its escrow and the
// user's report name it too. The charge and the provider's earnings are the
// same either way.
func TestContractSideRecordsLeaveTheUserOut(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		type result struct {
			balance, sweptBytes, sweptPayout int64
			providerPayouts                  string
		}
		results := map[ContractUserCutSwitch]result{}
		for _, side := range []ContractUserCutSwitch{ContractUserCutOff, ContractUserCutOn} {
			setContractUserCutTest(t, ctx, &ContractUserCutChange{SideRecords: side})
			userNetworkId, providerNetworkId, userId := server.NewId(), contractPayoutTestId(200), server.NewId()
			providerId := contractPayoutTestId(201)
			addContractPayoutTestClients(ctx, map[server.Id]server.Id{userId: userNetworkId, providerId: providerNetworkId})
			balance := addContractPayoutTestBalance(ctx, userNetworkId, 100_000)
			escrow, err := CreateTransferEscrow(ctx, userNetworkId, userId, providerNetworkId, providerId, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			for _, clientId := range []server.Id{userId, providerId} {
				report := ContractCloseReport{ReportId: server.NewId(), ContractId: escrow.ContractId, ClientId: clientId, AckedByteCount: 9000}
				if applied, err := CloseContractWithReport(ctx, report); err != nil || !applied {
					t.Fatalf("a final report: %t, %v", applied, err)
				}
			}
			flushContractUserCutTestDebits(t, ctx, balance.BalanceId)

			// the return list holds a pair whose contract closed early
			naming := slices.DeleteFunc(contractTablesNaming(t, ctx, userNetworkId, userId, balance.BalanceId), func(table string) bool {
				return table == "transfer_contract" || table == "contract_origin_linger"
			})
			want := []string{}
			if side == ContractUserCutOff {
				want = []string{"contract_close_report_evidence", "transfer_escrow", "transfer_escrow_sweep"}
			}
			if !slices.Equal(naming, want) {
				t.Fatalf("side records %s: %v name the user, want %v", side, naming, want)
			}
			var r result
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT balance_byte_count FROM transfer_balance WHERE balance_id = $1`, balance.BalanceId).Scan(&r.balance))
				server.Raise(conn.QueryRow(ctx, `
					SELECT sum(payout_byte_count)::bigint, sum(payout_net_revenue_nano_cents)::bigint, string_agg(provider_payouts::text, ' ')
					FROM transfer_escrow_sweep WHERE contract_id = $1 AND network_id = $2
				`, escrow.ContractId, providerNetworkId).Scan(&r.sweptBytes, &r.sweptPayout, &r.providerPayouts))
				var journaled int
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM transfer_debit_journal WHERE contract_id = $1`, escrow.ContractId).Scan(&journaled))
				if journaled != 0 {
					t.Fatalf("%d debits are left", journaled)
				}
			})
			if r.balance != 91_000 || r.sweptBytes != 9000 {
				t.Fatalf("side records %s: balance %d, swept %d", side, r.balance, r.sweptBytes)
			}
			results[side] = r
			// a debit pass that finds nothing charges nothing
			flushContractUserCutTestDebits(t, ctx, balance.BalanceId)
		}
		if results[ContractUserCutOn] != results[ContractUserCutOff] {
			t.Fatalf("the money differs: %+v and %+v", results[ContractUserCutOn], results[ContractUserCutOff])
		}
	})
}

// The user's report retained without the user: its exact retry is known again
// before and after the settlement, one with other facts is refused, and none
// counts twice. A provider's report keeps its client.
func TestContractCloseEvidenceWithoutTheUser(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		userNetworkId, providerNetworkId, userId, providerId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{userId: userNetworkId, providerId: providerNetworkId})
		contractId, err := CreateContractNoEscrow(ctx, userNetworkId, userId, providerNetworkId, providerId, 10_000)
		if err != nil {
			t.Fatal(err)
		}
		checkpoint := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: userId, AckedByteCount: 500, UnackedByteCount: 9, Checkpoint: true}
		final := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: userId, AckedByteCount: 300}
		provider := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: providerId, AckedByteCount: 800}
		send := func(name string, report ContractCloseReport, wantApplied bool, wantErr error) {
			t.Helper()
			applied, err := CloseContractWithReport(ctx, report)
			if applied != wantApplied || !errors.Is(err, wantErr) {
				t.Fatalf("%s: applied %t, %v; want %t, %v", name, applied, err, wantApplied, wantErr)
			}
		}
		retries := func(when string) {
			t.Helper()
			send(when+": the checkpoint again", checkpoint, false, nil)
			changed := checkpoint
			changed.AckedByteCount++
			send(when+": other bytes under its id", changed, false, ErrContractCloseReportConflict)
			changed = checkpoint
			changed.Checkpoint = false
			send(when+": a final under its id", changed, false, ErrContractCloseReportConflict)
		}
		send("the checkpoint", checkpoint, true, nil)
		retries("open")
		send("the final", final, true, nil)
		send("the provider's final", provider, true, nil)
		retries("settled")
		send("the final again", final, false, nil)
		send("the provider's final again", provider, false, nil)

		reporters := map[string]server.Id{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT party, client_id FROM contract_close_report_evidence WHERE contract_id = $1`, contractId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var party string
					var clientId server.Id
					server.Raise(result.Scan(&party, &clientId))
					reporters[party] = clientId
				}
			})
			var used ByteCount
			server.Raise(conn.QueryRow(ctx, `SELECT used_transfer_byte_count FROM contract_close WHERE contract_id = $1 AND party = 'source'`, contractId).Scan(&used))
			if used != 800 {
				t.Fatalf("the user's reports count %d bytes, want 800", used)
			}
		})
		if reporters["source"] != contractNamelessReporterId(contractId, ContractPartySource) || reporters["destination"] != providerId {
			t.Fatalf("the evidence names %v", reporters)
		}

		// the user leaves the row, as the close will do it
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET source_id = $2, source_network_id = $2 WHERE contract_id = $1`, contractId, server.Id{}))
		})
		retries("without the user")
		late := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: userId, AckedByteCount: 1}
		var resolved *ContractResolvedCloseError
		if _, err := CloseContractWithReport(ctx, late); !errors.As(err, &resolved) || resolved.Outcome != ContractOutcomeSettled {
			t.Fatalf("a late report: %v", err)
		}
		// and without a report id, as older clients close
		if err := CloseContract(ctx, contractId, userId, 1, false); !errors.As(err, &resolved) || resolved.Party != ContractPartySource {
			t.Fatalf("an older client's late close: %v", err)
		}
		for _, id := range []server.Id{userId, userNetworkId, providerId, providerNetworkId} {
			if strings.Contains(resolved.Error(), id.String()) {
				t.Fatalf("the text names a party: %v", resolved)
			}
		}
	})
}

// An operator that keeps the signed originals of its providers' work keeps the
// user's report whole too, also when the operation has not pinned its source
// yet: a validator compares the reporter with the client in the originals.
func TestContractCloseEvidenceStaysWholeBesideSignedWork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		source := newProviderWorkSessionTestSource(t)
		userNetworkId, providerNetworkId, userId, providerId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{userId: userNetworkId, providerId: providerNetworkId})
		for name, c := range map[string]struct {
			ctx   context.Context
			whole bool
		}{
			"pinned": {ctx: WithProviderWorkSessionSource(ctx, source), whole: true},
			"not pinned yet": {ctx: context.WithValue(ctx, providerWorkSessionSourceLoaderContextKey{}, func() (*ProviderWorkSessionSource, error) {
				return source, nil
			}), whole: true},
			"no originals": {ctx: WithProviderWorkSessionSource(ctx, nil)},
		} {
			contractId, err := CreateContractNoEscrow(ctx, userNetworkId, userId, providerNetworkId, providerId, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			report := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: userId, AckedByteCount: 500, Checkpoint: true}
			if applied, err := CloseContractWithReport(c.ctx, report); err != nil || !applied {
				t.Fatalf("%s: applied %t, %v", name, applied, err)
			}
			var reporterId server.Id
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT client_id FROM contract_close_report_evidence WHERE contract_id = $1`, contractId).Scan(&reporterId))
			})
			if (reporterId == userId) != c.whole {
				t.Errorf("%s: the evidence names the user: %t", name, reporterId == userId)
			}
		}
	})
}

// A stranger to an open contract is still refused, by a text that names the
// contract alone.
func TestContractCloseRefusesAStrangerWithoutNames(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		f := newCloseReportFixture(t)
		stranger := server.NewId()
		report := f.report()
		report.ClientId = stranger
		_, reportErr := CloseContractWithReport(f.ctx, report)
		for name, err := range map[string]error{"with a report": reportErr, "without": CloseContract(f.ctx, f.contractId, stranger, 1, false)} {
			if err == nil || !strings.Contains(err.Error(), "is not a party to the contract: "+f.contractId.String()) {
				t.Fatalf("%s: %v", name, err)
			}
			for _, id := range []server.Id{stranger, f.sourceId, f.destinationId} {
				if strings.Contains(err.Error(), id.String()) {
					t.Fatalf("%s names a client: %v", name, err)
				}
			}
		}
	})
}

// A contract open while the switch changed has reports of its user in both
// forms. The census that validators read presents one client for the side, the
// one that names nobody, and no original beside it.
func TestContractCloseCensusPresentsOneReporterASide(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		start := server.NowUtc().Add(-time.Minute)
		userNetworkId, providerNetworkId, userId, providerId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{userId: userNetworkId, providerId: providerNetworkId})
		contractId, err := CreateContractNoEscrow(ctx, userNetworkId, userId, providerNetworkId, providerId, 10_000)
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			side   ContractUserCutSwitch
			report ContractCloseReport
		}{
			{ContractUserCutOff, ContractCloseReport{ClientId: userId, AckedByteCount: 100, Checkpoint: true}},
			{ContractUserCutOn, ContractCloseReport{ClientId: userId, AckedByteCount: 200, Checkpoint: true}},
			{ContractUserCutOff, ContractCloseReport{ClientId: userId, AckedByteCount: 300}},
			{ContractUserCutOn, ContractCloseReport{ClientId: providerId, AckedByteCount: 600}},
		} {
			setContractUserCutTest(t, ctx, &ContractUserCutChange{SideRecords: step.side})
			step.report.ContractId, step.report.ReportId = contractId, server.NewId()
			if applied, err := CloseContractWithReport(ctx, step.report); err != nil || !applied {
				t.Fatal(applied, err)
			}
		}
		_, census, err := GetStEpochProviderUsageCensus(ctx, 1, start, server.NowUtc().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if len(census.Records) != 1 {
			t.Fatalf("%d records", len(census.Records))
		}
		var body struct {
			Count   int `json:"count"`
			Reports []struct {
				ClientId string `json:"client_id"`
				ReportId string `json:"report_id"`
				Party    string `json:"party"`
				Acked    int64  `json:"acked_bytes"`
				Original []byte `json:"original"`
			} `json:"reports"`
		}
		server.Raise(json.Unmarshal(census.Records[0].OriginalReports, &body))
		clients := map[string]map[string]bool{}
		acked, previous := map[string]int64{}, ""
		for _, report := range body.Reports {
			if clients[report.Party] == nil {
				clients[report.Party] = map[string]bool{}
			}
			clients[report.Party][report.ClientId] = true
			acked[report.Party] += report.Acked
			// the order a validator requires
			if key := report.ClientId + "/" + report.ReportId; key <= previous {
				t.Fatal("the reports are not in the order of their owners")
			} else {
				previous = key
			}
		}
		if body.Count != 4 || acked["source"] != 600 || acked["destination"] != 600 {
			t.Fatalf("%d reports with %v bytes", body.Count, acked)
		}
		server.Db(ctx, func(conn server.PgConn) {
			for _, party := range []ContractParty{ContractPartySource, ContractPartyDestination} {
				var id server.Id
				server.Raise(conn.QueryRow(ctx, `SELECT `+contractNamelessIdSql(contractNamelessReporterUse, "$1::uuid", "$2::text"), contractId, string(party)).Scan(&id))
				if want := contractNamelessReporterId(contractId, party); id != want {
					t.Fatalf("a statement makes %s of the %s, the code %s", id, party, want)
				}
			}
		})
		if len(clients["source"]) != 1 || !clients["source"][contractNamelessReporterId(contractId, ContractPartySource).String()] || len(clients["destination"]) != 1 || !clients["destination"][providerId.String()] {
			t.Fatalf("the census names %v", clients)
		}
	})
}

// The user's report is kept without the device. While the contract names its ends, it
// answers for the user alone: the provider's report under the same id and with the
// same amounts is counted as the provider's, and a stranger is refused. Once the close
// took the user out, a repeat from either side is known, and nothing counts again.
func TestContractReportWithoutTheDeviceIsTheUsersAlone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setContractUnlinkTest(t, ctx, ContractUserCutOn)
		p := newContractUnlinkTestParties(ctx, 1)
		contractId := p.create(t, ctx)
		report := func(clientId server.Id) ContractCloseReport {
			return ContractCloseReport{ContractId: contractId, ReportId: contractPayoutTestId(77), ClientId: clientId, AckedByteCount: 600}
		}
		used := func() (source ByteCount, destination ByteCount) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT coalesce(sum(used_transfer_byte_count) FILTER (WHERE party = 'source'), 0)::bigint,
						coalesce(sum(used_transfer_byte_count) FILTER (WHERE party = 'destination'), 0)::bigint
					FROM contract_close WHERE contract_id = $1
				`, contractId).Scan(&source, &destination))
			})
			return
		}
		if applied, err := CloseContractWithReport(ctx, report(p.userId)); err != nil || !applied {
			t.Fatal(applied, err)
		}
		if applied, err := CloseContractWithReport(ctx, report(server.NewId())); applied || err == nil || !strings.Contains(err.Error(), "Client is not a party") {
			t.Fatalf("a stranger with the user's report: applied %t, %v", applied, err)
		}
		if applied, err := CloseContractWithReport(ctx, report(p.providerId)); err != nil || !applied {
			t.Fatalf("the provider's report under the user's id: applied %t, %v", applied, err)
		}
		if source, destination := used(); source != 600 || destination != 600 {
			t.Fatalf("the sides count %d and %d bytes", source, destination)
		}
		// the second final settled the contract, and its row names the user no more
		for _, clientId := range []server.Id{p.userId, p.providerId} {
			if applied, err := CloseContractWithReport(ctx, report(clientId)); applied || err != nil {
				t.Errorf("a repeat after the close: applied %t, %v", applied, err)
			}
		}
		if source, destination := used(); source != 600 || destination != 600 {
			t.Fatalf("after the repeats the sides count %d and %d bytes", source, destination)
		}
	})
}

// A switch is on, off or the code's own, one step never runs without the one
// before it, and a process follows a change within its interval.
func TestContractUserCutSwitches(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		if cut := GetContractUserCut(ctx); *cut != *DefaultContractUserCut() {
			t.Fatalf("without a row: %+v", *cut)
		}
		// nothing says yet which payers measure, so no close would have an answer
		if _, err := SetContractUserCut(ctx, &ContractUserCutChange{UnlinkAtClose: "on"}); err == nil || !strings.Contains(err.Error(), "published (false)") {
			t.Fatalf("the unlink without published payers: %v", err)
		}
		PublishStMeasurementNetworks(ctx, map[server.Id]bool{})
		listComplete := func(complete string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_origin_linger_state SET complete_time = (clock_timestamp() AT TIME ZONE 'UTC') + $1::interval`, complete))
			})
		}
		listComplete("1 hour")
		if _, err := SetContractUserCut(ctx, &ContractUserCutChange{UnlinkAtClose: "on"}); err == nil || !strings.Contains(err.Error(), "complete (false)") {
			t.Fatalf("the unlink before the return list is complete: %v", err)
		}
		listComplete("-1 hour")
		clock := time.Now()
		process := newContractTxCache(defaultContractTxCacheSettings(), readContractUserCut)
		process.now = func() time.Time { return clock }
		read := func() (cut ContractUserCut) {
			server.Tx(ctx, func(tx server.PgTx) { cut = *process.get(ctx, tx) })
			return
		}
		read()
		for _, step := range []struct {
			change  ContractUserCutChange
			want    ContractUserCut
			refused bool
		}{
			{change: ContractUserCutChange{UnlinkAtClose: "on"}, want: ContractUserCut{SideRecords: true, UnlinkAtClose: true}},
			{change: ContractUserCutChange{SideRecords: "off"}, refused: true},
			{change: ContractUserCutChange{UnlinkAtClose: "yes"}, refused: true},
			{change: ContractUserCutChange{UnlinkAtClose: "default"}, want: *DefaultContractUserCut()},
			{change: ContractUserCutChange{SideRecords: "off"}, want: ContractUserCut{}},
			{change: ContractUserCutChange{SideRecords: "default"}, want: *DefaultContractUserCut()},
		} {
			before := *GetContractUserCut(ctx)
			held := read()
			cut, err := SetContractUserCut(ctx, &step.change)
			if step.refused {
				if err == nil || *GetContractUserCut(ctx) != before {
					t.Fatalf("%+v: accepted, or changed something: %v", step.change, err)
				}
				continue
			}
			if err != nil || *cut != step.want || *GetContractUserCut(ctx) != step.want {
				t.Fatalf("%+v: %+v, %v", step.change, cut, err)
			}
			if read() != held {
				t.Fatal("a process read the switches before its interval")
			}
			clock = clock.Add(defaultContractTxCacheSettings().RefreshInterval)
			if got := read(); got != step.want {
				t.Fatalf("a process follows %+v", got)
			}
		}
	})
}

// The judge of zero-carry providers reaches the same verdicts once the
// contracts no longer name their networks, from the answers their closes
// stored: a zombie is excluded; contracts of the prober, of young networks, of
// too few networks and of a provider that carried exclude nobody. Networks that
// share a mark count as one: then there is no verdict, never a wrong one.
func TestZeroCarryJudgeReadsTheAnswersAlone(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		city := egressTestCity(ctx, "Almaty", "Almaty", "Kazakhstan", "kz")
		setContractUserCutTest(t, ctx, &ContractUserCutChange{})
		Testing_ForgetContractUserKeys()
		judgedContractUserNetworks.forget()
		t.Cleanup(Testing_ForgetContractUserKeys)
		t.Cleanup(judgedContractUserNetworks.forget)
		key, err := contractUserJudgeKeys.sealKey(ctx)
		server.Raise(err)

		judge := func(clientId server.Id, networkId server.Id) (judgement contractUserJudgement) {
			server.Tx(ctx, func(tx server.PgTx) {
				judgement = judgeContractUserInTx(ctx, tx, &contractUsageOrigin{networkId: networkId, judgedClientId: &clientId})
			})
			return
		}
		// networks whose marks for the provider are all different, or all one
		networks := func(provider *egressTestProvider, count int, distinct bool, createdAgo time.Duration) []server.Id {
			chosen, marks := []server.Id{}, map[uint8]bool{}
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
			zeroCarryTestAgeNetworks(ctx, server.NowUtc().Add(-createdAgo), chosen...)
			return chosen
		}
		const old, young = 30 * 24 * time.Hour, 24 * time.Hour
		zombie := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryTestContracts(ctx, t, zombie, networks(zombie, 3, true, old), 8, 0, time.Hour)
		oneMark := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryTestContracts(ctx, t, oneMark, networks(oneMark, 3, false, old), 8, 0, time.Hour)
		few := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryTestContracts(ctx, t, few, networks(few, 2, true, old), 12, 0, time.Hour)
		fresh := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryTestContracts(ctx, t, fresh, networks(fresh, 5, true, young), 8, 0, time.Hour)
		probed := zeroCarryTestCandidate(ctx, t, city)
		zeroCarryTestContracts(ctx, t, probed, zeroCarryTestProberNetworks(ctx, 30), 1, 0, time.Hour)
		carried := zeroCarryTestCandidate(ctx, t, city)
		carriedNetworks := networks(carried, 4, true, old)
		zeroCarryTestContracts(ctx, t, carried, carriedNetworks, 8, 0, time.Hour)
		zeroCarryTestContracts(ctx, t, carried, carriedNetworks[:1], 1, 15*1024, 2*time.Hour)

		held := func() (verdicts []bool) {
			for _, provider := range []*egressTestProvider{zombie, oneMark, few, fresh, probed, carried} {
				verdicts = append(verdicts, zeroCarryTestHeld(ctx, provider))
			}
			return
		}
		// the judge reads the providers that a pass has measured
		egressTestPasses(ctx, t)
		JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, zeroCarryTestSettings())
		if got := held(); !slices.Equal(got, []bool{true, true, false, false, false, false}) {
			t.Fatalf("by the names: %v", got)
		}

		// the closes' answers, and then no names
		type contract struct{ contractId, clientId, networkId server.Id }
		contracts := []contract{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT contract_id, destination_id, source_network_id FROM transfer_contract`)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var c contract
					server.Raise(result.Scan(&c.contractId, &c.clientId, &c.networkId))
					contracts = append(contracts, c)
				}
			})
		})
		answers := map[server.Id]int64{}
		for _, c := range contracts {
			judgement := judge(c.clientId, c.networkId)
			if judgement.state == contractUserNotJudged {
				t.Fatal("a contract was not judged")
			}
			answers[c.contractId] = (&contractUsageAnswer{funding: contractUsageFunded, judgement: judgement}).encode()
		}
		server.Tx(ctx, func(tx server.PgTx) {
			for contractId, answer := range answers {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE transfer_contract SET source_id = $2, source_network_id = $2, usage_answer = $3 WHERE contract_id = $1
				`, contractId, server.Id{}, answer))
			}
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM provider_zero_carry`))
		})
		JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, zeroCarryTestSettings())
		if got := held(); !slices.Equal(got, []bool{true, false, false, false, false, false}) {
			t.Fatalf("by the answers: %v", got)
		}
		if verdict := GetProviderZeroCarryVerdict(ctx, zombie.clientId, server.NowUtc()); verdict.ContractCount != 24 || verdict.NetworkCount != 3 {
			t.Fatalf("the zombie's verdict is %+v", verdict)
		}

		// without an answer a contract is no evidence at all
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET usage_answer = NULL`))
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM provider_zero_carry`))
		})
		JudgeProviderZeroCarry(ctx, server.NowUtc(), server.Id{}, zeroCarryTestSettings())
		if got := held(); slices.Contains(got, true) {
			t.Fatalf("without names and answers: %v", got)
		}
	})
}
