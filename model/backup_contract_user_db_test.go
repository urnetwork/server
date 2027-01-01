// The contracts file of a database backup names no user (server
// backup_contract_user_schema.go), and a database restored from it settles the
// contracts that were open at the copy without the part that was left out.
package model

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Runs the backup's statements as the backup does, in one transaction with the
// contract tables' triggers off, and returns how many there were. The backup's
// role turns all triggers off by session_replication_role, which a test's role
// may not.
func removeBackupContractUsers(t testing.TB, ctx context.Context) (count int) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		statements := []string{}
		result, err := tx.Query(ctx, `SELECT statement FROM backup_contract_user_statements() ORDER BY statement_order`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var statement string
				server.Raise(result.Scan(&statement))
				statements = append(statements, statement)
			}
		})
		tables := []string{"transfer_contract", "transfer_escrow", "transfer_debit_journal", "contract_origin_linger"}
		for _, table := range tables {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+table+` DISABLE TRIGGER USER`))
		}
		for _, statement := range statements {
			server.RaisePgResult(tx.Exec(ctx, statement))
		}
		for _, table := range tables {
			server.RaisePgResult(tx.Exec(ctx, `ALTER TABLE `+table+` ENABLE TRIGGER USER`))
		}
		server.RaisePgResult(tx.Exec(ctx, `DROP TABLE IF EXISTS backup_contract_named`))
		count = len(statements)
	})
	return
}

// What the backup asks before it names the contracts file.
func backupContractsAreDestinationOnly(ctx context.Context) (destinationOnly bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT backup_contracts_destination_only()`).Scan(&destinationOnly))
	})
	return
}

// Contracts in every state a copy can catch, all of one user: open with
// nothing reported, with checkpoints of both sides or of one, without a
// balance, as a return contract, in dispute, and to a second device of the
// user; closed with the debit still pending, charged, with a payer that had to
// stay named, with no answer, and between the user's own devices.
type backupContractUserFixture struct {
	parties                    *contractUnlinkTestParties
	ownId, endpointId          server.Id
	open, closed, removed      []server.Id
	openOwn, unanswered, owned server.Id
}

func newBackupContractUserFixture(t testing.TB, ctx context.Context) *backupContractUserFixture {
	t.Helper()
	setContractUnlinkTest(t, ctx, ContractUserCutOn)
	p := newContractUnlinkTestParties(ctx, 1)
	f := &backupContractUserFixture{parties: p, ownId: contractPayoutTestId(51), endpointId: contractPayoutTestId(210)}
	endpointNetworkId := contractPayoutTestId(211)
	addContractPayoutTestClients(ctx, map[server.Id]server.Id{f.ownId: p.userNetworkId, f.endpointId: endpointNetworkId})
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO st_platform_endpoint (client_id, network_id, kind, register_time, registered_by) VALUES ($1, $2, $3, $4, 'test')
		`, f.endpointId, endpointNetworkId, StPlatformEndpointTlsEdge, server.NowUtc().Add(-time.Hour)))
		// every contract below is minted after the unlink's first five minutes
		server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_user_cut SET unlink_at_close_time = unlink_at_close_time - interval '1 hour'`))
	})
	contractPlatformEndpoints.forget()
	create := func(destinationNetworkId server.Id, destinationId server.Id) server.Id {
		escrow, err := CreateTransferEscrow(ctx, p.userNetworkId, p.userId, destinationNetworkId, destinationId, 10_000)
		if err != nil {
			t.Fatal(err)
		}
		return escrow.ContractId
	}

	charged := p.create(t, ctx)
	contractUnlinkTestReport(t, ctx, charged, false, map[server.Id]ByteCount{p.userId: 700, p.providerId: 700})
	flushContractUserCutTestDebits(t, ctx, p.balance.BalanceId)
	endpoint := create(endpointNetworkId, f.endpointId)
	contractUnlinkTestReport(t, ctx, endpoint, false, map[server.Id]ByteCount{p.userId: 710, f.endpointId: 710})
	f.owned = create(p.userNetworkId, f.ownId)
	contractUnlinkTestReport(t, ctx, f.owned, false, map[server.Id]ByteCount{p.userId: 720, f.ownId: 720})
	f.unanswered = p.create(t, ctx)
	contractUnlinkTestReport(t, ctx, f.unanswered, false, map[server.Id]ByteCount{p.userId: 730, p.providerId: 730})
	server.Tx(ctx, func(tx server.PgTx) {
		// as a close leaves one that it has no answer for
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE transfer_contract SET usage_answer = NULL, source_id = $2, source_network_id = $3, payer_network_id = $3 WHERE contract_id = $1
		`, f.unanswered, p.userId, p.userNetworkId))
	})
	pending := p.create(t, ctx)
	contractUnlinkTestReport(t, ctx, pending, false, map[server.Id]ByteCount{p.userId: 740, p.providerId: 740})
	f.closed = []server.Id{charged, endpoint, pending}

	silent, reported := p.create(t, ctx), p.create(t, ctx)
	contractUnlinkTestReport(t, ctx, reported, true, map[server.Id]ByteCount{p.userId: 750, p.providerId: 750})
	userAlone, providerAlone := p.create(t, ctx), p.create(t, ctx)
	contractUnlinkTestReport(t, ctx, userAlone, true, map[server.Id]ByteCount{p.userId: 770})
	contractUnlinkTestReport(t, ctx, providerAlone, true, map[server.Id]ByteCount{p.providerId: 780})
	unfunded, err := CreateContractNoEscrow(ctx, p.userNetworkId, p.userId, p.providerNetworkId, p.providerId, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	contractUnlinkTestReport(t, ctx, unfunded, true, map[server.Id]ByteCount{p.userId: 760, p.providerId: 760})
	returned, _, err := CreateCompanionContract(ctx, p.providerNetworkId, p.providerId, p.userNetworkId, p.userId, 10_000, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	disputed := p.create(t, ctx)
	contractUnlinkTestReport(t, ctx, disputed, true, map[server.Id]ByteCount{p.userId: 100, p.providerId: 9000})
	SetContractDispute(ctx, disputed, true)
	f.open = []server.Id{silent, reported, userAlone, providerAlone, unfunded, returned, disputed}
	f.openOwn = create(p.userNetworkId, f.ownId)
	f.removed = []server.Id{f.owned, f.unanswered, f.openOwn}
	return f
}

func (self *backupContractUserFixture) naming(t testing.TB, ctx context.Context) []string {
	t.Helper()
	return contractTablesNaming(t, ctx, self.parties.userId, self.parties.userNetworkId, self.parties.balance.BalanceId, self.ownId)
}

// After the statements no table of the contracts file names the user, their
// network, their balance or their other device, and what the file is kept for
// is still there: every other contract with its provider, its usage and its
// answer.
func TestBackupContractsFileNamesNoUser(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newBackupContractUserFixture(t, ctx)
		naming := f.naming(t, ctx)
		for _, table := range []string{"contract_origin_linger", "transfer_contract", "transfer_debit_journal", "transfer_escrow"} {
			if !slices.Contains(naming, table) {
				t.Fatalf("the fixture names the user in %v, not in %s", naming, table)
			}
		}
		kept := append(slices.Clone(f.closed), f.open...)
		providers := func() (texts []string) {
			server.Db(ctx, func(conn server.PgConn) {
				result, err := conn.Query(ctx, `
					SELECT concat_ws(' ', contract_id, outcome, close_time, provider_usage::text, usage_answer, dispute,
						CASE WHEN usage_origin_is_source THEN destination_id ELSE source_id END,
						CASE WHEN usage_origin_is_source THEN destination_network_id ELSE source_network_id END)
					FROM transfer_contract WHERE contract_id = ANY($1) ORDER BY contract_id
				`, kept)
				server.WithPgResult(result, err, func() {
					for result.Next() {
						var text string
						server.Raise(result.Scan(&text))
						texts = append(texts, text)
					}
				})
			})
			return
		}
		before := providers()
		if backupContractsAreDestinationOnly(ctx) {
			t.Fatal("a copy that still names the user is called destination-only")
		}

		if removeBackupContractUsers(t, ctx) == 0 {
			t.Fatal("no statement to run")
		}
		if !backupContractsAreDestinationOnly(ctx) {
			t.Fatal("a copy that names no sender is not called destination-only")
		}

		if naming := f.naming(t, ctx); len(naming) != 0 {
			t.Fatalf("%v name the user", naming)
		}
		if after := providers(); len(after) != len(kept) || !slices.Equal(after, before) {
			t.Fatalf("the providers' side was\n%v\nand is\n%v", before, after)
		}
		var left int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM transfer_contract WHERE contract_id = ANY($1)`, f.removed).Scan(&left))
		})
		if left != 0 {
			t.Fatalf("%d contracts that cannot be kept without a name are still there", left)
		}
	})
}

// While the unlink is off, or was turned on a moment ago, closed contracts name
// their users in every row: there is no statement, and the backup says so.
func TestBackupLeavesContractsAloneWhileTheUnlinkIsOff(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newBackupContractUserFixture(t, ctx)
		setContractUserCutTest(t, ctx, &ContractUserCutChange{UnlinkAtClose: ContractUserCutOff})
		before := f.naming(t, ctx)
		if count := removeBackupContractUsers(t, ctx); count != 0 {
			t.Fatalf("%d statements with the unlink off", count)
		}
		if backupContractsAreDestinationOnly(ctx) {
			t.Fatal("a copy is called destination-only with the unlink off")
		}
		if after := f.naming(t, ctx); !slices.Equal(after, before) {
			t.Fatalf("%v named the user before and %v after", before, after)
		}

		// turned on again, it counts from now: these contracts are older
		setContractUserCutTest(t, ctx, &ContractUserCutChange{UnlinkAtClose: ContractUserCutOn})
		if removeBackupContractUsers(t, ctx) == 0 {
			t.Fatal("no statement with the unlink on")
		}
		var ownLeft bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transfer_contract WHERE contract_id = $1)`, f.owned).Scan(&ownLeft))
		})
		if !ownLeft {
			t.Fatal("a contract from before the unlink was looked at")
		}
		if backupContractsAreDestinationOnly(ctx) {
			t.Fatal("a copy with contracts from before the unlink is called destination-only")
		}
	})
}

// In a database restored from the files, whose deadlines are long over, every
// contract that was open at the copy closes. It is settled as it stands: no
// balance or earnings row changes. A provider is credited for what the reports
// say, exactly as where the names were kept, and nobody for more: the contracts
// that the file leaves out are all that is missing.
func TestRestoredOpenContractsSettleWithoutTheLeftOutPart(t *testing.T) {
	const unansweredByteCount = 730
	run := func(remove bool) (clientIdByteCounts map[server.Id]int64) {
		env := server.DefaultTestEnv()
		env.RerunCount = 0
		env.Run(t, func(t testing.TB) {
			ctx := t.Context()
			start := server.NowUtc().Add(-time.Hour)
			f := newBackupContractUserFixture(t, ctx)
			if remove {
				removeBackupContractUsers(t, ctx)
			}
			money := func() (text string) {
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `
						SELECT concat_ws(' ',
							(SELECT string_agg(concat_ws(':', balance_id, balance_byte_count, active), ',' ORDER BY balance_id) FROM transfer_balance),
							(SELECT string_agg(sweep::text, ',' ORDER BY contract_id, balance_id, network_id) FROM transfer_escrow_sweep AS sweep),
							(SELECT count(*) FROM transfer_debit_journal))
					`).Scan(&text))
				})
				return
			}
			before := money()

			for _, contractId := range f.open {
				if _, err := ReconcileContractAtDeadline(ctx, contractId, server.NowUtc()); err != nil {
					t.Errorf("%s: %v", contractId, err)
				}
			}
			// and what a start finds still open
			if _, err := ForceCloseOpenContractIds(ctx, server.NowUtc().Add(time.Hour), 100, 1, 0, 0); err != nil {
				t.Fatal(err)
			}

			var open int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM transfer_contract WHERE outcome IS NULL`).Scan(&open))
			})
			if open != 0 {
				t.Errorf("%d contracts stay open", open)
			}
			after := money()
			if remove && after != before {
				t.Errorf("the money was\n%s\nand is\n%s", before, after)
			}
			if !remove && after == before {
				t.Error("the fixture charges nothing where the names are kept")
			}
			if naming := f.naming(t, ctx); remove && len(naming) != 0 {
				t.Errorf("%v name the user again", naming)
			}
			// the week's settlement reads the restored week whole
			usages, _, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, start, server.NowUtc().Add(time.Hour), StExtenderAmendment{FirstEpoch: 8}, nil)
			if err != nil {
				t.Fatal(err)
			}
			clientIdByteCounts = map[server.Id]int64{}
			for _, usage := range usages {
				clientIdByteCounts[usage.ClientId] = usage.PayoutByteCount
			}
		})
		return
	}
	named, removed := run(false), run(true)
	providerId := contractPayoutTestId(201)
	if named[providerId] <= unansweredByteCount || removed[providerId] != named[providerId]-unansweredByteCount {
		t.Errorf("the provider is credited %d bytes, with the names kept %d", removed[providerId], named[providerId])
	}
	for clientId, byteCount := range removed {
		if named[clientId] < byteCount {
			t.Errorf("%s is credited %d bytes, with the names kept %d", clientId, byteCount, named[clientId])
		}
	}
}
