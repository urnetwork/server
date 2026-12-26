// A creation reads whether its contract exists only after an attempt of the same
// request noted a publication.
package model

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/urnetwork/server/v2026"
)

// Counts the statements one marked creation sends, alone or in a batch.
type redisAdmissionCustodyTrace struct {
	*redisPublicationObserver
	stateLock       sync.Mutex
	admissionFences int
	contractReads   int
	contractInserts int
}

func (self *redisAdmissionCustodyTrace) observe(ctx context.Context, sql string) {
	if ctx.Value(self.redisPublicationObserver) != true {
		return
	}
	sql = strings.Join(strings.Fields(sql), " ")
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if sql == "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))" {
		self.admissionFences++
	}
	if strings.HasPrefix(sql, "SELECT EXISTS(SELECT 1 FROM transfer_contract WHERE") {
		self.contractReads++
	}
	if strings.Contains(sql, "INSERT INTO transfer_contract(") {
		self.contractInserts++
	}
}

func (self *redisAdmissionCustodyTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = self.redisPublicationObserver.TraceQueryStart(ctx, conn, data)
	self.observe(ctx, data.SQL)
	return ctx
}

func (self *redisAdmissionCustodyTrace) TraceBatchStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	for _, query := range data.Batch.QueuedQueries {
		self.observe(ctx, query.SQL)
	}
	return ctx
}

// Results remain unchanged.
func (self *redisAdmissionCustodyTrace) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {
}

// The creation owns and joins its batch.
func (self *redisAdmissionCustodyTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {
}

// The contracts and escrow rows a payer's balance holds.
func redisAdmissionCustodyRowsForTest(ctx context.Context, fixture netEscrowOrderingTestFixture) (contracts int64, escrows int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM transfer_contract WHERE payer_network_id=$1),
			(SELECT count(*) FROM transfer_escrow WHERE balance_id=$2)`, fixture.sourceNetworkId, fixture.balanceId).Scan(&contracts, &escrows))
	})
	return
}

// Every contract creation sent an existence read for an id it had just made.
// No one else has that id, so the read never found a contract, and it waited
// for the newest page of the contract id index behind the inserts of the day.
func TestRedisAdmissionFirstAttemptSendsNoContractRead(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		fixture := newNetEscrowOrderingTestFixture(t, ctx)
		trace := &redisAdmissionCustodyTrace{redisPublicationObserver: &redisPublicationObserver{}}
		scope, err := server.NewTestPgQueryScope(ctx, trace)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := scope.Close(); err != nil {
				t.Error(err)
			}
		}()
		observed := context.WithValue(ctx, trace.redisPublicationObserver, true)
		escrow, err := CreateTransferEscrow(observed, fixture.sourceNetworkId, fixture.sourceId, fixture.destinationNetworkId, fixture.destinationId, 23)
		if err != nil || escrow == nil {
			t.Fatal("creation failed", err)
		}
		trace.stateLock.Lock()
		fences, reads, inserts := trace.admissionFences, trace.contractReads, trace.contractInserts
		trace.stateLock.Unlock()
		if fences != 1 || inserts != 1 {
			t.Fatalf("the creation's own statements were not observed: fences=%d inserts=%d; want 1/1", fences, inserts)
		}
		if reads != 0 {
			t.Fatalf("a first attempt read its new contract id %d times; want 0", reads)
		}
		if contracts, escrows := redisAdmissionCustodyRowsForTest(ctx, fixture); contracts != 1 || escrows != 1 {
			t.Fatal("creation did not publish one contract", contracts, escrows)
		}
		if reserved := Testing_NetEscrowByteCount(ctx, fixture.balanceId); reserved != 23 {
			t.Fatal("creation did not reserve its bytes", reserved)
		}
	})
}

// A contract id that is already stored without a note, which no request can
// make, is still refused: the keys of the escrow and the contract hold one row.
func TestRedisAdmissionStoredIdWithoutNoteIsRefusedByItsKey(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		fixture := newNetEscrowOrderingTestFixture(t, ctx)
		prior := createRedisAdmissionTest(ctx, fixture, 23)
		// without its token the same id can reserve again
		server.Redis(ctx, func(client server.RedisClient) {
			server.Raise(client.Del(ctx, redisContractReservationKeys(fixture.balanceId)...).Err())
		})
		duplicate := withRedisContractAdmission(ctx)
		redisAdmissionFromContext(duplicate).contractId = prior.ContractId
		var escrow *TransferEscrow
		var returnErr error
		panicErr := redisPublicationHandleError(func() {
			escrow, returnErr = CreateTransferEscrow(duplicate, fixture.sourceNetworkId, fixture.sourceId, fixture.destinationNetworkId, fixture.destinationId, 23)
		})
		var refusal *pgconn.PgError
		if escrow != nil || !errors.As(errors.Join(returnErr, panicErr), &refusal) || refusal.Code != "23505" {
			t.Fatal("a stored contract id was not refused by its key", escrow, returnErr, panicErr)
		}
		if contracts, escrows := redisAdmissionCustodyRowsForTest(ctx, fixture); contracts != 1 || escrows != 1 {
			t.Fatal("the refused duplicate changed the stored contract", contracts, escrows)
		}
		if reserved := Testing_NetEscrowByteCount(ctx, fixture.balanceId); reserved != 23 {
			t.Fatal("the refused duplicate changed the stored contract's reservation", reserved)
		}
	})
}
