// The settlement sends the statements of the one statement at a time
// settlement kept at the end of this file, with the same arguments and in the
// same order, in fewer round trips, and it leaves the same rows, totals,
// checks, returned values and commit effects, alone and under concurrent
// closes. All data is synthetic.
package model

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/task"
)

// Settles with the kept sequential settlement through the whole close path.
func withSequentialSettlement(ctx context.Context) context.Context {
	return context.WithValue(ctx, contractSettlementTestKey{}, contractSettlementFunc(settleEscrowWithOptionsInTxSequential))
}

type settlementTraceKey struct{}

// One exchange with the server: a statement sent alone, or a batch.
type settlementRoundTrip struct {
	batch      bool
	statements []settlementStatement
}

// A statement as it was sent.
type settlementStatement struct {
	sql  string
	args []any
}

// Records the round trips made under its marked context, so other users of
// the fixture pools add none. Statement preparation, which pgx does once per
// connection and statement, is not a round trip of the close and is not
// recorded. Safe for concurrent use.
type settlementTrace struct {
	stateLock sync.Mutex
	trips     []settlementRoundTrip
}

func (self *settlementTrace) mark(ctx context.Context) context.Context {
	return context.WithValue(ctx, settlementTraceKey{}, self)
}

func (self *settlementTrace) record(ctx context.Context, trip settlementRoundTrip) {
	if marker, _ := ctx.Value(settlementTraceKey{}).(*settlementTrace); marker != self {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.trips = append(self.trips, trip)
}

func (self *settlementTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	self.record(ctx, settlementRoundTrip{statements: []settlementStatement{{sql: data.SQL, args: slices.Clone(data.Args)}}})
	return ctx
}

func (self *settlementTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (self *settlementTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	trip := settlementRoundTrip{batch: true}
	for _, queued := range data.Batch.QueuedQueries {
		trip.statements = append(trip.statements, settlementStatement{sql: queued.SQL, args: slices.Clone(queued.Arguments)})
	}
	self.record(ctx, trip)
	return ctx
}

func (self *settlementTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (self *settlementTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

// Returns and forgets the round trips recorded so far.
func (self *settlementTrace) take() []settlementRoundTrip {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	trips := self.trips
	self.trips = nil
	return trips
}

// Reads the value and keeps it until the returned release, however long that takes.
func holdContractTxCache[T any](ctx context.Context, cache *contractTxCache[T]) (release func()) {
	start, clock := time.Now(), cache.now
	cache.now = func() time.Time { return start }
	cache.forget()
	server.Db(ctx, func(conn server.PgConn) { cache.get(ctx, conn) })
	return func() { cache.now = clock }
}

// Installs the trace on the fixture pools. The caller defers the returned
// close inside its environment callback, as server.TestPgQueryScope requires.
// Until then the process keeps what it reads every 30 seconds and not at every
// close, its switches and what it knows of the networks: read again in between,
// it would be one statement more of whichever close came first.
func traceSettlementRoundTrips(t testing.TB, ctx context.Context) (*settlementTrace, func()) {
	t.Helper()
	releases := []func(){
		holdContractTxCache(ctx, contractUserCuts),
		holdContractTxCache(ctx, contractMeasurementNetworks),
		holdContractTxCache(ctx, contractPlatformEndpoints),
	}
	trace := &settlementTrace{}
	scope, err := server.NewTestPgQueryScope(ctx, trace)
	if err != nil {
		t.Fatal(err)
	}
	return trace, func() {
		for _, release := range releases {
			release()
		}
		if err := scope.Close(); err != nil {
			t.Error(err)
		}
	}
}

// The first words of a statement, for logs.
func settlementStatementName(sql string) string {
	name := strings.Join(strings.Fields(sql), " ")
	if 72 < len(name) {
		name = name[:72] + "…"
	}
	return name
}

func settlementRoundTripLog(trips []settlementRoundTrip) string {
	lines := []string{}
	for index, trip := range trips {
		names := []string{}
		for _, statement := range trip.statements {
			names = append(names, settlementStatementName(statement.sql))
		}
		if trip.batch {
			lines = append(lines, fmt.Sprintf("%2d batch of %d: %s", index+1, len(names), strings.Join(names, " | ")))
		} else {
			lines = append(lines, fmt.Sprintf("%2d %s", index+1, names[0]))
		}
	}
	return strings.Join(lines, "\n")
}

func settlementStatementsOf(trips []settlementRoundTrip) []settlementStatement {
	statements := []settlementStatement{}
	for _, trip := range trips {
		statements = append(statements, trip.statements...)
	}
	return statements
}

// The signed outcome's close time and the signature over it.
var (
	settlementSignedCloseTimePattern = regexp.MustCompile(`"closed_at_unix_micro":[0-9]+`)
	settlementSignaturePattern       = regexp.MustCompile(`"signature":\[[0-9,]*\]`)
)

// A statement's text and arguments as text that compares across two runs:
// each time is a marker, since the runs read the clock at different moments;
// each named id is its name, since the runs may use different contracts and
// reports; and a new task row's id, which each run draws afresh, is a marker.
// So are the signed outcome's close time, its signature and its hash, which
// follow the outcome's clock. Every other id is the same row's in both runs
// and stays. Pointers show what they point to, and bytes that are not text
// show as hex. Consecutive statements of the same text, such as payouts
// queued from a map, are put in one order.
func settlementComparableStatements(statements []settlementStatement, names map[server.Id]string) []string {
	replacer := []string{}
	for id, name := range names {
		replacer = append(replacer, id.String(), name)
	}
	replace := strings.NewReplacer(replacer...)
	var format func(arg any) string
	format = func(arg any) string {
		switch v := arg.(type) {
		case nil:
			return "nil"
		case time.Time, *time.Time:
			return "time"
		case *contractUsageSnapshot:
			// as it is sent: what its close answers from is not
			sent, err := json.Marshal(v)
			server.Raise(err)
			return replace.Replace(string(sent))
		case []byte:
			if !utf8.Valid(v) {
				return hex.EncodeToString(v)
			}
			text := settlementSignedCloseTimePattern.ReplaceAllString(string(v), `"closed_at_unix_micro":time`)
			text = settlementSignaturePattern.ReplaceAllString(text, `"signature":signed`)
			return replace.Replace(text)
		}
		value := reflect.ValueOf(arg)
		if value.Kind() == reflect.Pointer {
			if value.IsNil() {
				return "nil"
			}
			return format(value.Elem().Interface())
		}
		return replace.Replace(fmt.Sprintf("%v", arg))
	}
	comparable := []string{}
	for _, statement := range statements {
		args := []string{}
		sql := strings.TrimSpace(statement.sql)
		for index, arg := range statement.args {
			switch {
			case index == 0 && strings.HasPrefix(sql, "INSERT INTO pending_task"):
				args = append(args, "new task")
			case index == 1 && strings.HasPrefix(sql, "INSERT INTO provider_work_outcome_original"):
				args = append(args, "receipt hash")
			default:
				args = append(args, format(arg))
			}
		}
		comparable = append(comparable, replace.Replace(statement.sql)+" ("+strings.Join(args, ", ")+")")
	}
	for start := 0; start < len(comparable); {
		end := start + 1
		for end < len(statements) && statements[end].sql == statements[start].sql {
			end++
		}
		slices.Sort(comparable[start:end])
		start = end
	}
	return comparable
}

// Two synthetic parties in different networks. The source's network pays,
// from grants that fund in the order given.
type settlementTestParties struct {
	sourceNetworkId      server.Id
	sourceId             server.Id
	destinationNetworkId server.Id
	destinationId        server.Id
	balanceIds           []server.Id
}

func newSettlementTestParties(t testing.TB, ctx context.Context, grants ...ByteCount) *settlementTestParties {
	t.Helper()
	parties := &settlementTestParties{
		sourceNetworkId: server.NewId(), sourceId: server.NewId(),
		destinationNetworkId: server.NewId(), destinationId: server.NewId(),
	}
	testingCreatePaymentClient(ctx, parties.sourceNetworkId, parties.sourceId)
	testingCreatePaymentClient(ctx, parties.destinationNetworkId, parties.destinationId)
	parties.addGrants(t, ctx, grants...)
	return parties
}

// Each grant ends an hour after the one before, so it funds after it.
func (self *settlementTestParties) addGrants(t testing.TB, ctx context.Context, grants ...ByteCount) {
	t.Helper()
	now := server.NowUtc()
	for index, grant := range grants {
		AddBasicTransferBalance(ctx, self.sourceNetworkId, grant, now.Add(-time.Hour), now.Add(time.Duration(index+1)*time.Hour))
	}
	self.balanceIds = nil
	for _, balance := range GetActiveTransferBalances(ctx, self.sourceNetworkId) {
		self.balanceIds = append(self.balanceIds, balance.BalanceId)
	}
	if len(self.balanceIds) != len(grants) {
		t.Fatalf("payer grants = %d, want %d", len(self.balanceIds), len(grants))
	}
}

// A paid contract, reserved in Redis as every public admission does.
func (self *settlementTestParties) nativeContract(t testing.TB, ctx context.Context, amount ByteCount) server.Id {
	t.Helper()
	escrow, err := CreateTransferEscrow(ctx, self.sourceNetworkId, self.sourceId, self.destinationNetworkId, self.destinationId, amount)
	if err != nil {
		t.Fatal(err)
	}
	return escrow.ContractId
}

// A paid contract with an unmarked (legacy) reservation.
func (self *settlementTestParties) legacyContract(t testing.TB, ctx context.Context, amount ByteCount) server.Id {
	t.Helper()
	var escrow *TransferEscrow
	var posts []func() any
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		escrow, posts, err = createTransferEscrowInTx(ctx, tx, self.sourceNetworkId, self.sourceId,
			self.destinationNetworkId, self.destinationId, self.sourceNetworkId, amount, nil)
		server.Raise(err)
	}, server.TxReadCommitted, server.OptNoRetry())
	server.RunPosts(ctx, posts...)
	return escrow.ContractId
}

// The contract's own id and the ids made from it, which stand where a row named the
// user. Each is replaced by its side or place, so one of another contract, or one in
// another place, stays and differs.
func settlementContractNames(contractId server.Id) map[server.Id]string {
	names := map[server.Id]string{contractId: "contract"}
	for _, party := range []ContractParty{ContractPartySource, ContractPartyDestination} {
		names[contractNamelessReporterId(contractId, party)] = "reporter of the " + string(party)
	}
	for place := range 4 {
		names[contractNamelessId("sweep balance", contractId, strconv.Itoa(place))] = fmt.Sprintf("sweep balance %d", place)
	}
	return names
}

// The rows a settlement can write for one contract and its grants, each
// without its time columns, which the clock decides, and with the contract's
// own id, the ids made from it and its reports' ids replaced, so twin contracts
// compare.
func settlementStateIn(ctx context.Context, query server.PgCanQuery, contractId server.Id, balanceIds []server.Id) []string {
	state := []string{}
	replaced := []string{}
	for id, name := range settlementContractNames(contractId) {
		replaced = append(replaced, id.String(), name)
	}
	names := strings.NewReplacer(replaced...)
	read := func(label string, sql string, args ...any) {
		rows, err := query.Query(ctx, sql, args...)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var value string
				server.Raise(rows.Scan(&value))
				state = append(state, label+" "+names.Replace(value))
			}
		})
	}
	withoutTimes := func(table string) string {
		return `(to_jsonb(t) - 'report_id' - ARRAY(SELECT column_name::text FROM information_schema.columns
			WHERE table_name='` + table + `' AND data_type LIKE 'timestamp%'))::text`
	}
	for _, table := range []string{"transfer_contract", "contract_close", "contract_close_report", "contract_close_report_evidence",
		"transfer_escrow", "transfer_debit_journal", "transfer_escrow_sweep"} {
		read(table, `SELECT `+withoutTimes(table)+` FROM `+table+` t WHERE contract_id=$1 ORDER BY 1`, contractId)
	}
	for _, table := range []string{"transfer_balance", "transfer_balance_net_escrow_snapshot"} {
		read(table, `SELECT `+withoutTimes(table)+` FROM `+table+` t WHERE balance_id=ANY($1) ORDER BY 1`, balanceIds)
	}
	keys := []string{ScheduledContractCloseRunOnce(contractId).String()}
	for _, balanceId := range balanceIds {
		keys = append(keys, task.RunOnce("legacy_net_escrow_mirror", balanceId).String())
	}
	read("pending_task", `SELECT run_once_key FROM pending_task WHERE run_once_key=ANY($1) ORDER BY 1`, keys)
	// a signed outcome carries the close time, so only its presence compares
	read("provider_work_outcome_original", `SELECT count(*)::text FROM provider_work_outcome_original WHERE contract_id=$1`, contractId)
	return state
}

// The kind of each returned post, by the function that made it.
func settlementPostKinds(posts []func() any) []string {
	kinds := []string{}
	for _, post := range posts {
		name := runtime.FuncForPC(reflect.ValueOf(post).Pointer()).Name()
		switch {
		case strings.Contains(name, "transferDebitWakePost"):
			kinds = append(kinds, "wake")
		case strings.Contains(name, "legacySettlementClockPost"), strings.Contains(name, "clockTransferPost"):
			kinds = append(kinds, "clock")
		case strings.Contains(name, "legacySettlementMirrorPost"):
			kinds = append(kinds, "mirror")
		default:
			// the metering post and the legacy metadata and payout posts
			kinds = append(kinds, "other")
		}
	}
	return kinds
}

// A sequential and a batched paid close of twin contracts, as connect sends
// them: the sender's final report, then the receiver's, which settles. Each
// report path is the same, and the receiver's settlement sends the same
// statements in 4 round trips between BEGIN and COMMIT instead of 12. The
// counts fail if the batching is undone.
func TestContractCloseSettlementRoundTrips(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		// no provider work source, so no close resolves one
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		trace, closeTrace := traceSettlementRoundTrips(t, ctx)
		defer closeTrace()
		parties := newSettlementTestParties(t, ctx, 64*Mib)
		type closeTrips struct {
			sender, receiver []settlementRoundTrip
			names            map[server.Id]string
			state            []string
		}
		run := func(sequential bool) closeTrips {
			contractId := parties.nativeContract(t, ctx, 4*Mib)
			sender := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: parties.sourceId, AckedByteCount: 3 * Mib, UnackedByteCount: 5}
			receiver := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: parties.destinationId, AckedByteCount: 3*Mib + 17}
			traced := trace.mark(ctx)
			if sequential {
				traced = withSequentialSettlement(traced)
			}
			trips := closeTrips{names: settlementContractNames(contractId)}
			trips.names[sender.ReportId], trips.names[receiver.ReportId] = "sender-report", "receiver-report"
			trace.take()
			if applied, err := CloseContractWithReport(traced, sender); !applied || err != nil {
				t.Fatal("sender's final was not admitted", applied, err)
			}
			trips.sender = trace.take()
			if applied, err := CloseContractWithReport(traced, receiver); !applied || err != nil {
				t.Fatal("receiver's final was not admitted", applied, err)
			}
			trips.receiver = trace.take()
			server.Db(ctx, func(conn server.PgConn) {
				trips.state = settlementStateIn(ctx, conn, contractId, parties.balanceIds[:0])
			})
			return trips
		}
		sequential := run(true)
		batched := run(false)
		t.Logf("sender's final, sequential settlement:\n%s", settlementRoundTripLog(sequential.sender))
		t.Logf("receiver's final, sequential settlement:\n%s", settlementRoundTripLog(sequential.receiver))
		t.Logf("receiver's final, batched settlement:\n%s", settlementRoundTripLog(batched.receiver))

		if !reflect.DeepEqual(sequential.state, batched.state) {
			t.Fatalf("closed contracts differ:\nsequential %v\nbatched    %v", sequential.state, batched.state)
		}
		if !slices.ContainsFunc(batched.state, func(row string) bool {
			return strings.HasPrefix(row, "transfer_contract ") && strings.Contains(row, `"outcome": "settled"`)
		}) {
			t.Fatalf("the receiver's final did not settle the contract: %v", batched.state)
		}
		for _, side := range []struct {
			name                string
			sequential, batched []settlementRoundTrip
		}{
			{"sender's final", sequential.sender, batched.sender},
			{"receiver's final", sequential.receiver, batched.receiver},
		} {
			sequentialStatements := settlementComparableStatements(settlementStatementsOf(side.sequential), sequential.names)
			batchedStatements := settlementComparableStatements(settlementStatementsOf(side.batched), batched.names)
			if !slices.Equal(sequentialStatements, batchedStatements) {
				t.Fatalf("%s sent different statements:\nsequential\n%s\nbatched\n%s", side.name,
					strings.Join(sequentialStatements, "\n"), strings.Join(batchedStatements, "\n"))
			}
		}
		// The sender's final: BEGIN, the admission's locked reads, the
		// reservation, the increment, COMMIT. Unchanged.
		if len(sequential.sender) != 5 || len(batched.sender) != 5 {
			t.Fatalf("sender's final round trips = %d sequential, %d batched; want 5 and 5", len(sequential.sender), len(batched.sender))
		}
		// The receiver's final: the same 5, the unlocked hint of the closes,
		// then the settlement: BEGIN, the escrow probe, 12 statements one at
		// a time or 4 round trips, COMMIT.
		if len(sequential.receiver) != 5+1+15 || len(batched.receiver) != 5+1+7 {
			t.Fatalf("receiver's final round trips = %d sequential, %d batched; want %d and %d",
				len(sequential.receiver), len(batched.receiver), 5+1+15, 5+1+7)
		}
	})
}

// One generated settlement input: how the contract was reserved, its parties'
// closes and the facts a settlement reads.
type settlementScenario struct {
	Escrow                string // native, legacy or none
	Evidence              bool   // provider work evidence on the contract
	TwoGrants             bool
	Amount                ByteCount
	Source                ByteCount // the sender's close, when HasSource
	HasSource             bool
	SourceCheckpoint      bool
	Destination           ByteCount // the receiver's close, when HasDestination
	HasDestination        bool
	DestinationCheckpoint bool
	Outcome               ContractOutcome
	PriorOutcome          bool
	Payer                 string // kept, null or stranger
	UsageOrigin           string // kept, null or flipped
	Unverified            string // "", excluded or null
	StreamMembers         int    // -1: no stream
	Extenders             string // kept, none, extra or conflict
	SourceInContext       bool   // a provider work source in the settlement's context
	Inline, Wake          bool
}

func newSettlementScenario(rng *rand.Rand) settlementScenario {
	chance := func(percent int) bool { return rng.IntN(100) < percent }
	pick := func(choices ...string) string { return choices[rng.IntN(len(choices))] }
	scenario := settlementScenario{
		Escrow:        "native",
		Amount:        ByteCount(1 + rng.IntN(4*1024*1024)),
		Outcome:       ContractOutcomeSettled,
		Payer:         "kept",
		UsageOrigin:   "kept",
		StreamMembers: -1,
		Extenders:     "kept",
		Inline:        chance(85),
		Wake:          chance(70),
	}
	switch roll := rng.IntN(100); {
	case roll < 20:
		scenario.Escrow = "legacy"
	case roll < 30:
		scenario.Escrow = "none"
	}
	scenario.TwoGrants = scenario.Escrow != "none" && chance(20)
	scenario.Evidence = scenario.Escrow == "native" && !scenario.TwoGrants && chance(15)
	count := func() ByteCount {
		if chance(5) {
			// more than the contract's capacity
			return scenario.Amount + ByteCount(1+rng.IntN(1024))
		}
		return ByteCount(rng.IntN(int(scenario.Amount) + 1))
	}
	scenario.HasSource, scenario.HasDestination = true, true
	switch roll := rng.IntN(100); {
	case roll < 70:
	case roll < 80:
		scenario.SourceCheckpoint = chance(50)
		scenario.DestinationCheckpoint = !scenario.SourceCheckpoint
	case roll < 85:
		scenario.SourceCheckpoint, scenario.DestinationCheckpoint = true, true
	case roll < 90:
		scenario.HasDestination = false
	case roll < 95:
		scenario.HasSource = false
	default:
		scenario.HasSource, scenario.HasDestination = false, false
	}
	scenario.Source = count()
	scenario.Destination = scenario.Source
	if chance(40) {
		scenario.Destination = count()
	}
	switch roll := rng.IntN(100); {
	case roll < 7:
		scenario.Outcome = ContractOutcomeDisputeResolvedToSource
	case roll < 14:
		scenario.Outcome = ContractOutcomeDisputeResolvedToDestination
	}
	scenario.PriorOutcome = chance(5)
	if chance(10) {
		scenario.Payer = pick("null", "stranger")
	}
	if chance(10) {
		scenario.UsageOrigin = pick("null", "flipped")
	}
	if chance(8) {
		scenario.Unverified = pick("excluded", "null")
	}
	if chance(15) {
		scenario.StreamMembers = rng.IntN(4)
	}
	if chance(20) {
		scenario.Extenders = pick("none", "extra", "extra", "conflict")
	}
	scenario.SourceInContext = scenario.Evidence || chance(15)
	return scenario
}

// The contract and its grants, with the scenario's closes and facts written
// in one transaction after an ordinary admission.
func (self settlementScenario) setUp(t testing.TB, ctx context.Context, evidence *settlementEvidenceParties) (server.Id, []server.Id) {
	t.Helper()
	var parties *settlementTestParties
	var contractId server.Id
	switch {
	case self.Evidence:
		parties = evidence.parties
		contractId = evidence.contract(t, self.Amount)
	default:
		grants := []ByteCount{64 * Mib}
		if self.TwoGrants {
			// the first grant funds part of the contract, the second the rest
			grants = []ByteCount{1 + self.Amount/3, 64 * Mib}
		}
		parties = newSettlementTestParties(t, ctx, grants...)
		switch self.Escrow {
		case "native":
			contractId = parties.nativeContract(t, ctx, self.Amount)
		case "legacy":
			contractId = parties.legacyContract(t, ctx, self.Amount)
		default:
			var err error
			contractId, err = CreateContractNoEscrow(ctx, parties.sourceNetworkId, parties.sourceId, parties.destinationNetworkId, parties.destinationId, self.Amount)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	server.Tx(ctx, func(tx server.PgTx) {
		exec := func(sql string, args ...any) {
			server.RaisePgResult(tx.Exec(ctx, sql, args...))
		}
		closeAt := server.NowUtc()
		if self.HasSource {
			exec(`INSERT INTO contract_close(contract_id,party,used_transfer_byte_count,close_time,checkpoint) VALUES($1,'source',$2,$3,$4)`,
				contractId, self.Source, closeAt, self.SourceCheckpoint)
		}
		if self.HasDestination {
			exec(`INSERT INTO contract_close(contract_id,party,used_transfer_byte_count,close_time,checkpoint) VALUES($1,'destination',$2,$3,$4)`,
				contractId, self.Destination, closeAt, self.DestinationCheckpoint)
		}
		switch self.Payer {
		case "null":
			exec(`UPDATE transfer_contract SET payer_network_id=NULL WHERE contract_id=$1`, contractId)
		case "stranger":
			exec(`UPDATE transfer_contract SET payer_network_id=$2 WHERE contract_id=$1`, contractId, server.NewId())
		}
		switch self.UsageOrigin {
		case "null":
			exec(`UPDATE transfer_contract SET usage_origin_is_source=NULL WHERE contract_id=$1`, contractId)
		case "flipped":
			exec(`UPDATE transfer_contract SET usage_origin_is_source=NOT COALESCE(usage_origin_is_source,true) WHERE contract_id=$1`, contractId)
		}
		switch self.Unverified {
		case "excluded":
			exec(`UPDATE transfer_contract SET usage_unverified=true,
				provider_usage='{"version":1,"byte_count":0,"providers":[],"excluded_reason":"expired_unconfirmed"}' WHERE contract_id=$1`, contractId)
		case "null":
			exec(`UPDATE transfer_contract SET usage_unverified=true WHERE contract_id=$1`, contractId)
		}
		if 0 <= self.StreamMembers {
			streamId := server.NewId()
			exec(`UPDATE transfer_contract SET stream_id=$2 WHERE contract_id=$1`, contractId, streamId)
			for member := 0; member < self.StreamMembers; member++ {
				clientId, networkId := server.NewId(), server.NewId()
				if member == 1 {
					// the receiver itself, in its own network
					clientId, networkId = parties.destinationId, parties.destinationNetworkId
				}
				exec(`INSERT INTO contract_participant(stream_id,client_id,network_id) VALUES($1,$2,$3)`, streamId, clientId, networkId)
			}
		}
		switch self.Extenders {
		case "none":
			exec(`DELETE FROM contract_extender WHERE contract_id=$1`, contractId)
		case "extra":
			exec(`INSERT INTO contract_extender(contract_id,extender_id,party,client_id,network_id) VALUES($1,$2,'source',$3,$4)`,
				contractId, server.NewId(), server.NewId(), server.NewId())
		case "conflict":
			// the receiver again, in another network
			exec(`INSERT INTO contract_extender(contract_id,extender_id,party,client_id,network_id) VALUES($1,$2,'destination',$3,$4)`,
				contractId, server.NewId(), parties.destinationId, server.NewId())
		}
		if self.PriorOutcome {
			exec(`UPDATE transfer_contract SET outcome='settled',close_time=$2,
				provider_usage=COALESCE(provider_usage,'{"version":1,"byte_count":0,"providers":[]}') WHERE contract_id=$1`, contractId, closeAt)
		}
	}, server.TxReadCommitted, server.OptNoRetry())
	return contractId, parties.balanceIds
}

// What one settlement attempt did, read in its own transaction, which is then
// rolled back so the other settlement starts from the same rows.
type settlementResult struct {
	Closed     bool
	Err        string
	Raised     string
	Posts      []string
	PostKeys   []string
	Counts     map[*server.TxCommitCounter]uint64
	State      []string
	Statements []settlementStatement
	RoundTrips int
}

// The rollback that ends every compared settlement attempt.
type settlementRollback struct{}

func settleRolledBack(t testing.TB, ctx context.Context, trace *settlementTrace, scenario settlementScenario, contractId server.Id, balanceIds []server.Id, settle contractSettlementFunc) (result settlementResult) {
	t.Helper()
	traced := trace.mark(ctx)
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if _, ok := recovered.(settlementRollback); !ok {
					result.Raised = fmt.Sprint(recovered)
				}
			}
		}()
		server.Tx(traced, func(tx server.PgTx) {
			// BEGIN is the transaction's, not the settlement's
			trace.take()
			posts, closed, err := settle(traced, tx, contractId, scenario.Outcome, scenario.Inline, scenario.Wake)
			trips := trace.take()
			result.Statements = settlementStatementsOf(trips)
			result.RoundTrips = len(trips)
			result.Closed = closed
			if err != nil {
				result.Err = err.Error()
			}
			result.Posts = settlementPostKinds(posts)
			result.PostKeys, result.Counts = server.Testing_TxEffects(tx)
			// read on the unmarked context: the reads are the test's
			result.State = settlementStateIn(ctx, tx, contractId, balanceIds)
			panic(settlementRollback{})
		}, server.TxReadCommitted, server.OptNoRetry())
	}()
	trace.take()
	return
}

// Parties whose contracts carry provider work evidence, with a grant and a
// provider work source, from the provider work session fixture.
type settlementEvidenceParties struct {
	fixture *providerWorkSessionFixture
	parties *settlementTestParties
}

func newSettlementEvidenceParties(t testing.TB) *settlementEvidenceParties {
	t.Helper()
	fixture := newProviderWorkSessionFixture(t)
	parties := &settlementTestParties{
		sourceNetworkId: fixture.sourceNetworkId, sourceId: fixture.sourceId,
		destinationNetworkId: fixture.destinationNetworkId, destinationId: fixture.destinationId,
	}
	parties.addGrants(t, fixture.ctx, Gib)
	return &settlementEvidenceParties{fixture: fixture, parties: parties}
}

func (self *settlementEvidenceParties) contract(t testing.TB, amount ByteCount) server.Id {
	t.Helper()
	return self.parties.nativeContract(t, self.fixture.requestContext(t, nil), amount)
}

// Settlements of generated contracts and closes, from the same committed rows,
// once by the kept sequential settlement and once by the batched one. Both
// return the same values and posts, register the same commit effects and
// leave the same rows. Each sends the same statements, with the same
// arguments, in the same order, but for two additions: a legacy close's plain
// reads in the first round trip, and in a refused settlement whatever of the
// second round trip followed the point where it refused.
//
// A contract that has its outcome is left alone by both: no error, no close,
// no post, no changed row. The batched settlement sees the outcome in its first
// round trip, so a legacy contract's grants are not locked for it.
func TestSettlementMatchesSequentialSettlement(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		trace, closeTrace := traceSettlementRoundTrips(t, ctx)
		defer closeTrace()
		evidence := newSettlementEvidenceParties(t)
		// a fixed seed, so a failing scenario is generated again on a rerun
		rng := rand.New(rand.NewPCG(20261204, 9))
		paths := map[string]int{}
		roundTrips := map[string][2]int{}
		const scenarios = 300
		for index := range scenarios {
			scenario := newSettlementScenario(rng)
			contractId, balanceIds := scenario.setUp(t, ctx, evidence)
			settleCtx := WithProviderWorkSessionSource(ctx, nil)
			if scenario.SourceInContext {
				settleCtx = WithProviderWorkSessionSource(ctx, evidence.fixture.source)
			}
			var before []string
			if scenario.PriorOutcome {
				server.Db(ctx, func(conn server.PgConn) {
					before = settlementStateIn(ctx, conn, contractId, balanceIds)
				})
			}
			sequential := settleRolledBack(t, settleCtx, trace, scenario, contractId, balanceIds, settleEscrowWithOptionsInTxSequential)
			batched := settleRolledBack(t, settleCtx, trace, scenario, contractId, balanceIds, settleEscrowWithOptionsInTx)

			path := scenario.Escrow
			switch {
			case sequential.Raised != "":
				path += " raised"
			case sequential.Err != "":
				path += " refused"
			case sequential.Closed:
				path += " closed"
			default:
				path += " open"
			}
			if slices.Contains(sequential.State, "provider_work_outcome_original 1") {
				path += " signed"
			}
			paths[path]++
			trips := roundTrips[path]
			roundTrips[path] = [2]int{trips[0] + sequential.RoundTrips, trips[1] + batched.RoundTrips}

			names := settlementContractNames(contractId)
			sequentialStatements := settlementComparableStatements(sequential.Statements, names)
			batchedStatements := settlementComparableStatements(batched.Statements, names)
			batchedRaw := batched.Statements
			sequential.Statements, batched.Statements = nil, nil
			sequential.RoundTrips, batched.RoundTrips = 0, 0
			if !reflect.DeepEqual(sequential, batched) {
				t.Fatalf("scenario %d %+v settled differently:\nsequential %+v\nbatched    %+v", index, scenario, sequential, batched)
			}
			if scenario.PriorOutcome && (batched.Raised != "" || batched.Err != "" || batched.Closed ||
				len(batched.Posts) != 0 || len(batched.PostKeys) != 0 || len(batched.Counts) != 0 ||
				!slices.Equal(before, batched.State)) {
				t.Fatalf("scenario %d %+v settled a contract that had its outcome:\nbefore %v\nafter  %+v", index, scenario, before, batched)
			}
			if sequential.Raised != "" {
				// a failed statement ends its batch; what was sent after it never ran
				continue
			}
			want := sequentialStatements
			got := batchedStatements
			if scenario.Escrow != "native" && 2 <= len(got) {
				// a legacy close's balance and owner reads in the first round trip
				got = slices.Delete(slices.Clone(got), 2, min(5, len(got)))
				if scenario.PriorOutcome {
					// they already show the outcome, before the grants' locks
					want = want[:min(2, len(want))]
				}
			}
			if sequential.Err != "" && len(want) < len(got) && slices.Equal(want, got[:len(want)]) {
				// A refusal between the second round trip's statements comes
				// after all of them (readSettlementRowsInTx); only those may
				// follow what the sequential settlement sent.
				second := []string{}
				for _, sql := range []string{contractParticipantStreamSql, contractParticipantExtenderSql, settlementReservationRowsSQL, settlementEscrowReadSql} {
					second = append(second, renderContractIdDays(sql, contractId))
				}
				for _, statement := range batchedRaw[len(batchedRaw)-(len(got)-len(want)):] {
					if !slices.Contains(second, statement.sql) {
						t.Fatalf("scenario %d %+v refused (%s) after sending %s", index, scenario, sequential.Err, settlementStatementName(statement.sql))
					}
				}
				got = got[:len(want)]
			}
			if !slices.Equal(want, got) {
				t.Fatalf("scenario %d %+v sent different statements:\nsequential\n%s\nbatched\n%s", index, scenario,
					strings.Join(sequentialStatements, "\n"), strings.Join(batchedStatements, "\n"))
			}
		}
		for path, count := range paths {
			trips := roundTrips[path]
			t.Logf("%-24s %3d settlements, round trips per settlement: %.2f sequential, %.2f batched",
				path, count, float64(trips[0])/float64(count), float64(trips[1])/float64(count))
		}
		// A contract without escrow settles through the free path; here, where
		// only direct callers bring one, it is refused.
		for _, path := range []string{"native closed", "native closed signed", "native open", "native refused", "native raised", "legacy closed", "legacy open", "legacy refused", "none refused"} {
			if paths[path] == 0 {
				t.Fatalf("no generated scenario took the path %q: %v", path, paths)
			}
		}
	})
}

// Both parties' finals and an exact retry of each race on many paid
// contracts at once, all through the close path. The batched settlement
// leaves exactly the rows the sequential one leaves on twin contracts, every
// contract settles once, and both count the same closes.
func TestSettlementConcurrentClosesMatchSequential(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		parties := newSettlementTestParties(t, ctx, Gib)
		const contracts = 24
		run := func(sequential bool) (states [][]string, closedCount uint64) {
			contractIds := []server.Id{}
			for index := range contracts {
				contractIds = append(contractIds, parties.nativeContract(t, ctx, ByteCount(64*1024*(index+1))))
			}
			closeCtx := ctx
			if sequential {
				closeCtx = withSequentialSettlement(ctx)
			}
			before := contractClosedCounter.ConfirmedCount()
			var wait sync.WaitGroup
			errs := make(chan error, 4*contracts)
			start := make(chan struct{})
			for index, contractId := range contractIds {
				sender := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: parties.sourceId,
					AckedByteCount: ByteCount(1000 * (index + 1)), UnackedByteCount: uint64(index)}
				receiver := ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: parties.destinationId,
					AckedByteCount: ByteCount(1000*(index+1) + index%3)}
				for _, report := range []ContractCloseReport{sender, receiver, sender, receiver} {
					wait.Add(1)
					go func() {
						defer wait.Done()
						<-start
						if _, err := CloseContractWithReport(closeCtx, report); err != nil {
							errs <- err
						}
					}()
				}
			}
			close(start)
			wait.Wait()
			close(errs)
			for err := range errs {
				t.Fatal(err)
			}
			closedCount = contractClosedCounter.ConfirmedCount() - before
			server.Db(ctx, func(conn server.PgConn) {
				for _, contractId := range contractIds {
					states = append(states, settlementStateIn(ctx, conn, contractId, nil))
				}
			})
			return
		}
		sequential, sequentialClosed := run(true)
		batched, batchedClosed := run(false)
		for index := range sequential {
			if !reflect.DeepEqual(sequential[index], batched[index]) {
				t.Fatalf("contract %d closed differently:\nsequential %v\nbatched    %v", index, sequential[index], batched[index])
			}
			settled, journal := 0, 0
			for _, row := range batched[index] {
				if strings.HasPrefix(row, "transfer_contract ") && strings.Contains(row, `"outcome": "settled"`) {
					settled++
				}
				if strings.HasPrefix(row, "transfer_debit_journal ") {
					journal++
				}
			}
			if settled != 1 || journal != 1 {
				t.Fatalf("contract %d: settled %d times with %d debits, want once with one: %v", index, settled, journal, batched[index])
			}
		}
		// other tests in the package may close contracts at the same time, so
		// the counter's deltas are at least the contracts settled here
		if sequentialClosed < contracts || batchedClosed < contracts {
			t.Fatalf("closed counts %d sequential, %d batched; want at least %d each", sequentialClosed, batchedClosed, contracts)
		}
	})
}

// This process's CPU time so far, user and system.
func settlementProcessCpuTime() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		panic(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// Measures the settlement of a paid contract whose two finals are in, one
// statement at a time and batched, in alternating rounds on twin contracts:
// round trips, wall time and this process's CPU time per settlement. The
// contracts are made outside the timed part. It asserts nothing about time.
// Opt in with URNETWORK_SETTLEMENT_BENCH=1 (rounds and contracts per round in
// URNETWORK_SETTLEMENT_BENCH_ROUNDS and URNETWORK_SETTLEMENT_BENCH_CONTRACTS).
func TestSettlementRoundTripCost(t *testing.T) {
	if os.Getenv("URNETWORK_SETTLEMENT_BENCH") == "" {
		t.Skip("set URNETWORK_SETTLEMENT_BENCH=1 to measure the settlement's cost")
	}
	setting := func(name string, value int) int {
		if text := os.Getenv(name); text != "" {
			parsed, err := strconv.Atoi(text)
			if err != nil || parsed <= 0 {
				t.Fatalf("%s=%q is not a positive count", name, text)
			}
			return parsed
		}
		return value
	}
	rounds := setting("URNETWORK_SETTLEMENT_BENCH_ROUNDS", 8)
	contracts := setting("URNETWORK_SETTLEMENT_BENCH_CONTRACTS", 40)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		trace, closeTrace := traceSettlementRoundTrips(t, ctx)
		defer closeTrace()
		parties := newSettlementTestParties(t, ctx, 64*Gib)
		type cost struct {
			wall, cpu          time.Duration
			settlements, trips int
		}
		costs := map[bool]*cost{true: {}, false: {}}
		for round := range rounds {
			for _, sequential := range []bool{round%2 == 0, round%2 != 0} {
				contractIds := make([]server.Id, contracts)
				for index := range contractIds {
					contractIds[index] = parties.nativeContract(t, ctx, 4*Mib)
				}
				server.Tx(ctx, func(tx server.PgTx) {
					for _, contractId := range contractIds {
						server.RaisePgResult(tx.Exec(ctx, `INSERT INTO contract_close(contract_id,party,used_transfer_byte_count,close_time,checkpoint)
							VALUES($1,'source',$2,$3,false),($1,'destination',$2,$3,false)`, contractId, 3*Mib, server.NowUtc()))
					}
				})
				settleCtx := trace.mark(ctx)
				if sequential {
					settleCtx = withSequentialSettlement(settleCtx)
				}
				trace.take()
				cpuBefore := settlementProcessCpuTime()
				start := time.Now()
				for _, contractId := range contractIds {
					if closed, err := settleContract(settleCtx, contractId); !closed || err != nil {
						t.Fatal("settlement did not close the contract", closed, err)
					}
				}
				measured := costs[sequential]
				measured.wall += time.Since(start)
				measured.cpu += settlementProcessCpuTime() - cpuBefore
				measured.settlements += contracts
				measured.trips += len(trace.take())
			}
		}
		for _, sequential := range []bool{true, false} {
			measured := costs[sequential]
			name := "batched"
			if sequential {
				name = "sequential"
			}
			per := func(d time.Duration) float64 { return float64(d.Microseconds()) / float64(measured.settlements) }
			t.Logf("%-10s %d settlements: %.2f round trips, %.0f µs wall, %.0f µs of this process's CPU per settlement",
				name, measured.settlements, float64(measured.trips)/float64(measured.settlements), per(measured.wall), per(measured.cpu))
		}
	})
}

// settleEscrowWithOptionsInTx as it was before its statements were batched
// (main 25a774caa): one statement per round trip. The tests above compare the
// batched settlement with it. It differs from that code in its name and in one
// rule that both have since then: a contract that has its outcome is left
// alone as soon as its row is read.
func settleEscrowWithOptionsInTxSequential(ctx context.Context, tx server.PgTx, contractId server.Id, outcome ContractOutcome, inlineFinancial bool, wakeDebitFlush bool) (posts []func() any, closed bool, returnErr error) {
	// CloseContract already owns this lock; direct and recovery settlement
	// must acquire it before balance locks to keep the same lock order.
	server.RaisePgResult(tx.Exec(ctx, renderContractIdDays(settleEscrowContractLockSql, contractId), contractId))
	// The immutable reservation mode is read under the owning contract lock.
	// Current contracts must never queue behind another contract's grant debit.
	var asyncDebit, hasEscrow bool
	server.Raise(tx.QueryRow(ctx, renderContractIdDays(settleEscrowModeSql, contractId), contractId).Scan(&asyncDebit, &hasEscrow))
	var result pgx.Rows
	var err error
	if asyncDebit {
		// Native close writes no shared grant and publishes no queued task, so
		// it needs no ownership beyond the contract lock it holds.
		result, err = tx.Query(ctx, renderContractIdDays(settleEscrowBalanceIdsSql, contractId), contractId)
	} else {
		admitted, ownershipErr := tryLegacyFinancialOwnershipInTx(ctx, tx, []server.Id{contractId})
		if ownershipErr != nil {
			return nil, false, ownershipErr
		}
		if !admitted {
			return nil, false, errTransferBalanceOwnershipBusy
		}
		result, err = tx.Query(ctx, renderContractIdDays(settleEscrowLegacyBalanceLockSql, contractId), contractId)
	}
	lockedBalanceIds := []server.Id{}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var balanceId server.Id
			server.Raise(result.Scan(&balanceId))
			lockedBalanceIds = append(lockedBalanceIds, balanceId)
		}
	})
	var usedTransferByteCount ByteCount
	var clockTransferByteCount ByteCount
	settlementRows, err := readContractSettlementRowsInTx(ctx, tx, contractId)
	if err != nil {
		return nil, false, err
	}
	if settlementRows.priorOutcome != nil {
		return nil, false, nil
	}
	settlementOwner, err := resolveContractSettlementOwnerInTx(ctx, tx, contractId, settlementRows)
	if err != nil {
		return nil, false, err
	}

	usedTransferByteCount, clockTransferByteCount, returnErr = contractSettlementReportAmounts(settlementOwner.reports, outcome)
	if returnErr != nil {
		return
	}
	usedTransferByteCount = contractCountedByteCount(settlementOwner.capacity, usedTransferByteCount)
	clockTransferByteCount = contractCountedByteCount(settlementOwner.capacity, clockTransferByteCount)

	contractParticipants, originNetworkId, err := contractParticipantsFromOwnerInTx(ctx, tx, contractId, settlementOwner.participants, nil)
	if err != nil {
		returnErr = err
		return
	}

	// Keep each positive reservation's exact tuple stable through the outcome
	// transition, including when a legacy writer does not take balance locks.
	positiveReservations, redisReservations := lockSettlementReservations(ctx, tx, contractId, lockedBalanceIds)

	// order balances in the funding order: paid Pro grants first, then by end
	// date, ascending; take from the earlier before the later
	result, err = tx.Query(
		ctx,
		renderContractIdDays(settlementEscrowReadSql, contractId),
		contractId,
	)

	escrows := []contractSettlementEscrow{}
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var escrow contractSettlementEscrow
			server.Raise(result.Scan(&escrow.balanceId, &escrow.amount, &escrow.start, &escrow.revenue))
			escrows = append(escrows, escrow)
		}
	})
	sweepPayouts, returnErr := contractSettlementSweepPayouts(usedTransferByteCount, escrows)
	if returnErr != nil {
		return
	}

	participantSweepPayouts := allocateContractParticipantPayouts(
		contractParticipants,
		originNetworkId,
		sweepPayouts,
	)

	reservationSnapshots := readSettlementNetEscrowSnapshots(ctx, tx, settlementReservationIds(positiveReservations))
	usage, err := settlementOwner.usageSnapshotInTx(ctx, tx, contractId, outcome)
	if err != nil {
		return nil, false, err
	}
	closed, returnErr = claimContractOutcomeWithUsageInTx(ctx, tx, contractId, outcome, usage)
	if returnErr != nil || !closed {
		return
	}
	// The outcome claim runs once per contract, so the paying client's billable
	// bytes are metered once (network_client_data_cap_model.go): a redis
	// increment after the commit, for the client billing pays from. A crash
	// before the post under-counts; nothing re-meters a contract.
	if hasEscrow && 0 < usedTransferByteCount {
		if payerClientId, _, _, err := contractOrigin(contractId, settlementOwner.participants, nil); err == nil {
			meteredByteCount := usedTransferByteCount
			posts = append(posts, func() any {
				RecordClientDataUsage(ctx, payerClientId, meteredByteCount, server.NowUtc())
				return nil
			})
		}
	}
	if asyncDebit {
		// Journal insertion and outcome claim share a commit. No provider payout
		// row is used as a proxy for payer consumption or as the replay fence.
		for _, balanceId := range lockedBalanceIds {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO transfer_debit_journal
                (contract_id,balance_id,debit_byte_count,shard) VALUES($1,$2,$3,$4)`,
				contractId, balanceId, sweepPayouts[balanceId].payoutByteCount, transferDebitShard(balanceId)))
		}
		if wakeDebitFlush && 0 < len(lockedBalanceIds) {
			// After the commit, a backed-off flush chain of these partitions
			// is kicked; an active one is not touched.
			posts = append(posts, transferDebitWakePost(ctx, lockedBalanceIds))
		}
	} else {
		for _, balanceId := range lockedBalanceIds {
			if payout := sweepPayouts[balanceId].payoutByteCount; payout > 0 {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance
                    SET balance_byte_count=balance_byte_count-$2 WHERE balance_id=$1`, balanceId, payout))
			}
		}
	}
	publishSettlementNetEscrowSnapshots(ctx, tx, reservationSnapshots, positiveReservations, true)
	if 0 < clockTransferByteCount {
		posts = append(posts, legacySettlementClockPost(ctx, clockTransferByteCount))
	}

	// run all the posts in parallel in as small blocks as reasonable to minimize the work for serialization errors

	if 0 < len(sweepPayouts) {
		metadataPost := func() any {
			server.Tx(ctx, func(tx server.PgTx) {
				settleEscrowMetadataInTx(ctx, tx, contractId, server.NowUtc(), sweepPayouts)
			}, server.TxReadCommitted, server.OptNoRetry())
			return nil
		}
		if inlineFinancial && !asyncDebit {
			// Only the synchronous branch actually owns the grant rows. Reuse
			// its exact reservation locks and already-advanced snapshots when
			// they cover every metadata target; unusual sets retain fresh locks.
			if !settleEscrowOwnedMetadataInTx(ctx, tx, contractId, server.NowUtc(), sweepPayouts, positiveReservations, reservationSnapshots) {
				settleEscrowMetadataInTx(ctx, tx, contractId, server.NowUtc(), sweepPayouts)
			}
			metadataPost = func() any { return nil }
		}

		if 0 < len(participantSweepPayouts) {
			writePayouts := func(tx server.PgTx) {
				server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
					for _, sweep := range contractSweeps(contractId, participantSweepPayouts, contractUserCuts.get(ctx, tx).SideRecords) {
						payout := sweep.participantSweepPayout
						batch.Queue(participantSweepInsertSQL, contractId, sweep.balanceId, sweep.networkId,
							payout.payoutByteCount, payout.payout, payout.providerPayouts)
					}
				})
			}
			if inlineFinancial || asyncDebit {
				// Required earnings commit with the outcome and debit authority.
				// The Redis debit worker cannot reconstruct a lost payout callback;
				// these per-contract rows do not lock a shared payer or provider.
				writePayouts(tx)
			} else {
				posts = append(posts, func() any {
					server.Tx(ctx, writePayouts, server.TxReadCommitted)
					return nil
				})
			}
		}

		mirrorBalanceIds := make([]server.Id, 0, len(sweepPayouts))
		for balanceId, sweepPayout := range sweepPayouts {
			if 0 < sweepPayout.escrowBalanceByteCount && positiveReservations[balanceId] > 0 {
				mirrorBalanceIds = append(mirrorBalanceIds, balanceId)
			}
		}
		if len(mirrorBalanceIds) > 0 {
			mirrorPost := func() any {
				refreshNetEscrow(ctx, mirrorBalanceIds)
				return nil
			}
			if inlineFinancial {
				// One durable owner per balance coalesces every close, including a
				// cache hit that can be invalidated before this post gets to run.
				queueLegacyNetEscrowMirrorsInTx(ctx, tx, mirrorBalanceIds)
				mirrorPost = legacySettlementMirrorPost(ctx, mirrorBalanceIds)
			}
			if len(reservationSnapshots) < len(positiveReservations) {
				// A cold mirror must follow this metadata attempt: otherwise it
				// can warm the preceding revision after metadata already read a
				// cache miss, only to be invalidated by its harmless settled flag.
				// Keep both in one independently replayable post, with no channel
				// dependency on another callback that could be lost. As with the
				// separate posts, report metadata errors and still try the mirror.
				posts = append(posts, func() any {
					server.HandleError(func() { metadataPost() })
					return mirrorPost()
				})
			} else {
				posts = append(posts, metadataPost, mirrorPost)
			}
		} else if !asyncDebit {
			posts = append(posts, metadataPost)
		}
	}

	// The durable debit worker alone updates marked escrow metadata and releases
	// its Redis reservation after the debit commit. A foreground metadata post
	// can race that same row; releasing earlier also duplicates its cleanup work.
	// Retain the original reservation until the worker confirms consumption.
	// Unusual mixed-mode reservations keep their existing reconciliation path.
	if len(redisReservations) > 0 && !asyncDebit {
		posts = append(posts, func() any {
			ReconcileRedisContractReservation(ctx, contractId)
			return nil
		})
	}

	// Exact earnings remain in the sweep ledger. Settlement no longer adds
	// them to lifetime provider totals (account_balance.provided_* and the
	// {account_balance_<id>} Redis counters): nothing read those totals, and
	// each settled contract queued one task row to write them.
	return
}
