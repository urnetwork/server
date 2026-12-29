package model

// A return companion whose forward contract passed its deadline has no origin,
// and old clients keep asking for it. Its absence used to be decided inside a
// read committed write transaction: BEGIN, the plain and the chained origin
// reads, COMMIT. These tests drive the real companion creation against the
// test database and record the statements it issues.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

func isTransactionStatement(statement string) bool {
	statement = strings.ToLower(statement)
	return strings.HasPrefix(statement, "begin") || statement == "commit" || statement == "rollback"
}

// Without an origin the companion is refused after one read, and no
// transaction is opened for it.
func TestCompanionWithoutOriginReadsOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		clients := newEscrowSelectionTestClients(t, ctx)
		addContractPayoutTestBalance(ctx, clients.payerNetworkId, 8192)

		observed, statements, closeScope := observePgStatements(t, ctx)
		defer closeScope()
		// the provider's return companion; its origin, payer to provider, is gone
		escrow, err := clients.create(observed, 1024, true)
		if escrow != nil || !errors.Is(err, ErrMissingCompanionOrigin) {
			t.Fatalf("a companion without an origin = %+v, %v", escrow, err)
		}
		reads := statements.take()
		if len(reads) != 1 {
			t.Fatalf("a companion without an origin used %d statements, want 1: %q", len(reads), reads)
		}
		if isTransactionStatement(reads[0]) {
			t.Fatalf("a companion without an origin opened a transaction: %q", reads)
		}
	})
}

// With an origin the existence read comes first, then the origin selection,
// both outside any transaction. The write transaction that follows only
// rechecks the selected origin's deadline, after the client lifecycle fence,
// before creating the companion on it.
func TestCompanionWithOriginSelectsItBeforeTransaction(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		clients := newEscrowSelectionTestClients(t, ctx)
		addContractPayoutTestBalance(ctx, clients.payerNetworkId, 8192)
		addContractPayoutTestBalance(ctx, clients.providerNetworkId, 8192)
		origin, err := clients.create(ctx, 1024, false)
		if err != nil || origin == nil {
			t.Fatalf("origin creation failed: %v", err)
		}

		observed, statements, closeScope := observePgStatements(t, ctx)
		defer closeScope()
		companion, err := clients.create(observed, 1024, true)
		if err != nil || companion == nil || companion.CompanionContractId == nil || *companion.CompanionContractId != origin.ContractId {
			t.Fatalf("a companion with an origin = %+v, %v", companion, err)
		}
		reads := statements.take()
		deadlineQuery := strings.Join(strings.Fields(renderContractIdDays(companionContractUnexpiredSql, origin.ContractId)), " ")
		if !strings.Contains(deadlineQuery, "AND COALESCE(expiration_time, create_time + interval '60 minutes') > clock_timestamp() AT TIME ZONE 'UTC'") {
			t.Fatalf("want the origin expiration predicate: %q", deadlineQuery)
		}
		begin, end, selection, recheck, fence, publish := -1, -1, -1, -1, -1, -1
		for i, statement := range reads {
			lower := strings.ToLower(statement)
			switch {
			case begin < 0 && strings.HasPrefix(lower, "begin"):
				begin = i
			case 0 <= begin && end < 0 && (lower == "commit" || lower == "rollback"):
				end = i
			}
			if strings.Contains(statement, "AS earliest_origin") {
				if selection < 0 {
					selection = i
				}
				if 0 <= begin && end < 0 {
					t.Fatalf("the transaction selected the origin: %q", reads)
				}
			}
			if strings.Contains(statement, "contract_lifecycle_write_boundary") {
				fence = i
			}
			target, _, hasColumns := strings.Cut(lower, "(")
			if publish < 0 && hasColumns && strings.TrimSpace(target) == "insert into transfer_escrow" {
				publish = i
			}
			if statement == deadlineQuery {
				if 0 <= recheck {
					t.Fatalf("the transaction rechecked the origin deadline more than once: %q", reads)
				}
				recheck = i
			}
		}
		if len(reads) == 0 || !strings.HasPrefix(reads[0], "SELECT EXISTS") || selection < 1 || begin < selection {
			t.Fatalf("want the existence read, then the origin selection, then BEGIN: %q", reads)
		}
		if fence <= begin || recheck <= fence || publish <= recheck || end <= publish {
			t.Fatalf("want the origin deadline recheck between the client fence and the reservation insert, inside the transaction: %q", reads)
		}
	})
}

// The stream state the companion's insert binds is read after the existence
// read and before the origin selection, holding no payer turn, on the Redis
// and the PostgreSQL ledger admission paths (contract_stream_binding.go).
func TestCompanionReadsStreamStateBeforeSelectingItsOrigin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		clients := newEscrowSelectionTestClients(t, ctx)
		addContractPayoutTestBalance(ctx, clients.payerNetworkId, 8192)
		addContractPayoutTestBalance(ctx, clients.providerNetworkId, 8192)
		origin, err := clients.create(ctx, 1024, false)
		if err != nil || origin == nil {
			t.Fatalf("origin creation failed: %v", err)
		}

		// each statement's leading words, enough to name it in a failure
		summarize := func(statements []string) []string {
			summaries := []string{}
			for _, statement := range statements {
				summaries = append(summaries, statement[:min(len(statement), 48)])
			}
			return summaries
		}

		observed, statements, closeScope := observePgStatements(t, ctx)
		defer closeScope()
		for _, public := range []bool{true, false} {
			// statements issued before each stream state read, and the
			// companion payer's turn references at that read
			var readStatements [][]string
			var readTurns []int
			bound := context.WithValue(observed, contractStreamBindingContextKey{}, &contractStreamBinding{
				read: func(context.Context) *server.Id {
					readStatements = append(readStatements, statements.take())
					readTurns = append(readTurns, payerQueueReferences(&transferEscrowAdmissionQueue, clients.payerNetworkId))
					return nil
				},
			})
			var companion *TransferEscrow
			if public {
				companion, err = clients.create(bound, 1024, true)
			} else {
				companion, err = createCompanionTransferEscrow(bound, clients.providerNetworkId, clients.providerId,
					clients.payerNetworkId, clients.payerId, 1024, time.Hour)
			}
			afterRead := statements.take()
			if err != nil || companion == nil || companion.CompanionContractId == nil || *companion.CompanionContractId != origin.ContractId {
				t.Fatalf("public=%t: a companion with an origin = %+v, %v", public, companion, err)
			}
			if len(readStatements) != 1 {
				t.Fatalf("public=%t: the stream state was read %d times, want once", public, len(readStatements))
			}
			if before := readStatements[0]; len(before) != 1 || !strings.HasPrefix(before[0], "SELECT EXISTS") {
				t.Fatalf("public=%t: want only the existence read before the stream state read: %q", public, summarize(before))
			}
			if readTurns[0] != 0 {
				t.Fatalf("public=%t: the stream state was read holding the payer's turn", public)
			}
			selection := -1
			for i, statement := range afterRead {
				if selection < 0 && strings.Contains(statement, "AS earliest_origin") {
					selection = i
				}
			}
			if selection < 0 {
				t.Fatalf("public=%t: the origin was not selected after the stream state read: %q", public, summarize(afterRead))
			}
		}
	})
}

// A closed forward contract stays an origin for the linger timeout after its
// close. The existence read must find it through its closed branch, and must
// not find it once the close is older than the timeout. The origin settled
// 20 minutes ago within its 60 minute deadline; the margins on both sides
// are minutes, so the database and process clocks need not agree closely.
func TestCompanionLingeringOriginPassesExistenceRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := WithProviderWorkSessionSource(t.Context(), nil)
		clients := newEscrowSelectionTestClients(t, ctx)
		addContractPayoutTestBalance(ctx, clients.payerNetworkId, 8192)
		originId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO transfer_contract (
					contract_id, source_network_id, source_id,
					destination_network_id, destination_id,
					transfer_byte_count, payer_network_id,
					create_time, close_time, outcome, provider_usage
				) VALUES (
					$1, $2, $3, $4, $5, 1024, $2,
					clock_timestamp() AT TIME ZONE 'UTC' - interval '30 minutes',
					clock_timestamp() AT TIME ZONE 'UTC' - interval '20 minutes',
					$6, '{"version":1,"byte_count":0,"providers":[]}'::jsonb
				)
			`, originId, clients.payerNetworkId, clients.payerId, clients.providerNetworkId, clients.providerId, ContractOutcomeSettled))
		})

		observed, statements, closeScope := observePgStatements(t, ctx)
		defer closeScope()
		// a 10 minute linger has passed since the close
		escrow, err := CreateCompanionTransferEscrow(observed, clients.providerNetworkId, clients.providerId,
			clients.payerNetworkId, clients.payerId, 1024, 10*time.Minute)
		if escrow != nil || !errors.Is(err, ErrMissingCompanionOrigin) {
			t.Fatalf("a companion on an origin closed past its linger = %+v, %v", escrow, err)
		}
		if reads := statements.take(); len(reads) != 1 {
			t.Fatalf("a companion on an origin closed past its linger used %d statements, want 1: %q", len(reads), reads)
		}

		// a one hour linger still holds the origin
		companion, err := CreateCompanionTransferEscrow(observed, clients.providerNetworkId, clients.providerId,
			clients.payerNetworkId, clients.payerId, 1024, time.Hour)
		if err != nil || companion == nil || companion.CompanionContractId == nil || *companion.CompanionContractId != originId {
			t.Fatalf("a companion on a lingering origin = %+v, %v", companion, err)
		}
		if reads := statements.take(); len(reads) == 0 || !strings.HasPrefix(reads[0], "SELECT EXISTS") {
			t.Fatalf("a companion on a lingering origin did not start with the existence read: %q", reads)
		}
	})
}
