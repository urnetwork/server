// The unlink at the close on a real database: after any way a contract closes
// its row no longer names its user, and money, earnings, the weekly settlement
// and return traffic are what they are with the names kept.
package model

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The unlink on, as an operator turns it on; its measurement payers published.
func setContractUnlinkTest(t testing.TB, ctx context.Context, unlink ContractUserCutSwitch) {
	t.Helper()
	publishUsageAnswerTestMeasurement(t, ctx)
	contractPlatformEndpoints.forget()
	t.Cleanup(contractPlatformEndpoints.forget)
	setContractUserCutTest(t, ctx, &ContractUserCutChange{UnlinkAtClose: unlink})
}

type contractUnlinkTestParties struct {
	userNetworkId, userId         server.Id
	providerNetworkId, providerId server.Id
	balance                       *TransferBalance
}

// A user of their own and one provider, whose ids are the same in every
// database, so that two runs can be compared.
func newContractUnlinkTestParties(ctx context.Context, user byte) *contractUnlinkTestParties {
	id := contractPayoutTestId
	parties := &contractUnlinkTestParties{userNetworkId: id(100 + user), userId: id(user), providerNetworkId: id(200), providerId: id(201)}
	addContractPayoutTestClients(ctx, map[server.Id]server.Id{parties.userId: parties.userNetworkId, parties.providerId: parties.providerNetworkId})
	parties.balance = addContractPayoutTestBalance(ctx, parties.userNetworkId, 1_000_000)
	return parties
}

func (self *contractUnlinkTestParties) create(t testing.TB, ctx context.Context) server.Id {
	t.Helper()
	escrow, err := CreateTransferEscrow(ctx, self.userNetworkId, self.userId, self.providerNetworkId, self.providerId, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	return escrow.ContractId
}

func contractUnlinkTestReport(t testing.TB, ctx context.Context, contractId server.Id, checkpoint bool, clientIdBytes map[server.Id]ByteCount) {
	t.Helper()
	for clientId, bytes := range clientIdBytes {
		if err := CloseContract(ctx, contractId, clientId, bytes, checkpoint); err != nil {
			t.Fatal(err)
		}
	}
}

// Every way a contract ends takes its user out of its row in the write that
// sets the outcome: two final reports, funded or not; the deadline, with and
// without a retained proof, and with nothing reported; a forced close whose
// billing fails; a dispute, once it is resolved and not before; a return
// contract; and a contract between two devices of one user, which keeps neither.
// The provider's side stays. What each charges and what each provider earns is the same as
// with the names kept, and so is the week's settlement.
func TestContractCloseTakesTheUserOutOfItsRow(t *testing.T) {
	type closing struct {
		name string
		// which ends the closed row still names
		source, destination bool
		close               func(t testing.TB, ctx context.Context, parties *contractUnlinkTestParties) server.Id
	}
	atDeadline := func(t testing.TB, ctx context.Context, contractId server.Id) {
		t.Helper()
		if _, err := ReconcileContractAtDeadline(ctx, contractId, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
	}
	closings := []closing{
		{name: "two final reports", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, contractId, false, map[server.Id]ByteCount{p.userId: 701, p.providerId: 701})
			return contractId
		}},
		{name: "two final reports without a balance", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId, err := CreateContractNoEscrow(ctx, p.userNetworkId, p.userId, p.providerNetworkId, p.providerId, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			contractUnlinkTestReport(t, ctx, contractId, false, map[server.Id]ByteCount{p.userId: 702, p.providerId: 702})
			return contractId
		}},
		{name: "the deadline", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, contractId, true, map[server.Id]ByteCount{p.userId: 703, p.providerId: 703})
			atDeadline(t, ctx, contractId)
			return contractId
		}},
		{name: "the deadline from a retained proof", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, contractId, true, map[server.Id]ByteCount{p.userId: 704, p.providerId: 704})
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := prepareContractExpiryInTx(ctx, tx, contractId, server.NowUtc().Add(time.Hour))
				server.Raise(err)
			})
			atDeadline(t, ctx, contractId)
			return contractId
		}},
		{name: "the deadline with one side silent", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, contractId, true, map[server.Id]ByteCount{p.userId: 705})
			atDeadline(t, ctx, contractId)
			return contractId
		}},
		{name: "the deadline with nothing reported", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			atDeadline(t, ctx, contractId)
			return contractId
		}},
		{name: "a resolved dispute", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			// two finals too far apart open it
			contractUnlinkTestReport(t, ctx, contractId, false, map[server.Id]ByteCount{p.userId: 100, p.providerId: 101 + AcceptableTransfersByteDifference})
			server.Db(ctx, func(conn server.PgConn) {
				var disputed bool
				server.Raise(conn.QueryRow(ctx, `SELECT dispute AND outcome IS NULL FROM transfer_contract WHERE contract_id = $1`, contractId).Scan(&disputed))
				if !disputed {
					t.Fatal("two finals far apart opened no dispute")
				}
				var sourceId server.Id
				server.Raise(conn.QueryRow(ctx, `SELECT source_id FROM transfer_contract WHERE contract_id = $1`, contractId).Scan(&sourceId))
				if sourceId != p.userId {
					t.Fatal("a contract in dispute lost its user")
				}
			})
			if err := SettleEscrow(ctx, contractId, ContractOutcomeDisputeResolvedToSource); err != nil {
				t.Fatal(err)
			}
			return contractId
		}},
		{name: "a return contract", source: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			forward := p.create(t, ctx)
			returnId, _, err := CreateCompanionContract(ctx, p.providerNetworkId, p.providerId, p.userNetworkId, p.userId, 10_000, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			contractUnlinkTestReport(t, ctx, returnId, false, map[server.Id]ByteCount{p.userId: 706, p.providerId: 706})
			contractUnlinkTestReport(t, ctx, forward, false, map[server.Id]ByteCount{p.userId: 707, p.providerId: 707})
			return returnId
		}},
		{name: "two devices of one user", close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			own := contractPayoutTestId(p.userId[15] + 50)
			addContractPayoutTestClients(ctx, map[server.Id]server.Id{own: p.userNetworkId})
			escrow, err := CreateTransferEscrow(ctx, p.userNetworkId, p.userId, p.userNetworkId, own, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			contractUnlinkTestReport(t, ctx, escrow.ContractId, false, map[server.Id]ByteCount{p.userId: 708, own: 708})
			return escrow.ContractId
		}},
		// last: it takes the balances away
		{name: "a forced close whose billing fails", destination: true, close: func(t testing.TB, ctx context.Context, p *contractUnlinkTestParties) server.Id {
			contractId := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, contractId, true, map[server.Id]ByteCount{p.userId: 709, p.providerId: 709})
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_balance WHERE balance_id = $1`, p.balance.BalanceId))
			})
			_, _ = ForceCloseOpenContractIds(ctx, server.NowUtc().Add(time.Hour), 100, 1, 0, 0)
			return contractId
		}},
	}
	run := func(t *testing.T, unlink ContractUserCutSwitch) (result string) {
		env := server.DefaultTestEnv()
		env.RerunCount = 0
		env.Run(t, func(t testing.TB) {
			ctx := t.Context()
			start := server.NowUtc().Add(-time.Minute)
			setContractUnlinkTest(t, ctx, unlink)
			result = ""
			for i, c := range closings {
				parties := newContractUnlinkTestParties(ctx, byte(i+1))
				contractId := c.close(t, ctx, parties)
				if i != len(closings)-1 {
					flushContractUserCutTestDebits(t, ctx, parties.balance.BalanceId)
				}
				var source, sourceNetwork, destination, destinationNetwork server.Id
				var payer *server.Id
				var outcome string
				var balance *int64
				var earned string
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `
						SELECT source_id, source_network_id, destination_id, destination_network_id, payer_network_id, outcome,
							(SELECT balance_byte_count FROM transfer_balance WHERE balance_id = $2),
							(SELECT coalesce(string_agg(concat_ws(':', network_id, payout_byte_count, payout_net_revenue_nano_cents, provider_payouts::text), ' ' ORDER BY network_id, payout_byte_count), '')
								FROM transfer_escrow_sweep WHERE contract_id = $1)
						FROM transfer_contract WHERE contract_id = $1
					`, contractId, parties.balance.BalanceId).Scan(&source, &sourceNetwork, &destination, &destinationNetwork, &payer, &outcome, &balance, &earned))
				})
				zero := server.Id{}
				if unlink == ContractUserCutOn {
					if (source != zero) != c.source || (sourceNetwork != zero) != c.source || (destination != zero) != c.destination || (destinationNetwork != zero) != c.destination || payer != nil && *payer != zero {
						t.Errorf("%s: the row names %s of %s, %s of %s, paid by %v", c.name, source, sourceNetwork, destination, destinationNetwork, payer)
					}
					// nor does anything else beside the return list, whose rows go
					// at the contract's deadline
					// between two devices of one user, the usage names the other as the
					// provider, with its network; it earns nothing
					wantNaming := []string(nil)
					if !c.source && !c.destination {
						wantNaming = []string{"transfer_contract"}
					}
					if i == len(closings)-1 {
						// its debit waits, and will: this test took the balance away
						wantNaming = []string{"transfer_debit_journal", "transfer_escrow"}
					}
					naming := slices.DeleteFunc(contractTablesNaming(t, ctx, parties.userId, parties.userNetworkId, parties.balance.BalanceId), func(table string) bool {
						return table == "contract_origin_linger"
					})
					if !slices.Equal(naming, wantNaming) {
						t.Errorf("%s: %v name the user, want %v", c.name, naming, wantNaming)
					}
				}
				if HasOpenContractHole(ctx, parties.userId, parties.providerId) {
					t.Errorf("%s: the pair may still send", c.name)
				}
				if balance == nil {
					result += fmt.Sprintf("%s: %s, no balance, earned %q\n", c.name, outcome, earned)
				} else {
					result += fmt.Sprintf("%s: %s, balance %d, earned %q\n", c.name, outcome, *balance, earned)
				}
			}
			usages, pool, err := GetStEpochAmendedUsageAtEpoch(ctx, 8, start, server.NowUtc().Add(time.Minute), StExtenderAmendment{FirstEpoch: 8}, nil)
			if err != nil {
				t.Fatal(err)
			}
			result += string(encodeUsageAnswerTestEpoch(t, usages, pool))
			named := GetContractNamedCloses(ctx, server.NowUtc().Add(time.Minute), &ContractNamedClosesSettings{Span: time.Hour, Limit: 1000})
			// the forward contract of the return one closed too
			if closed := int64(len(closings) + 1); named.Sampled != closed || unlink == ContractUserCutOn && (named.User != 0 || named.Payer != 0) || unlink == ContractUserCutOff && named.User != closed {
				t.Errorf("the unlink %s: %+v", unlink, named)
			}
		})
		return
	}
	named := run(t, ContractUserCutOff)
	if unlinked := run(t, ContractUserCutOn); unlinked != named {
		t.Fatalf("with the user taken out:\n%s\nwith the names kept:\n%s", unlinked, named)
	}
}

// Return traffic finds the forward contract by its pair after that closed early
// and lost its user, as it does with the names kept, until the contract's
// deadline and not longer; and an anchor of an anchor still says who pays.
func TestReturnTrafficFindsAContractWithoutItsUser(t *testing.T) {
	for _, unlink := range []ContractUserCutSwitch{ContractUserCutOff, ContractUserCutOn} {
		env := server.DefaultTestEnv()
		env.RerunCount = 0
		env.Run(t, func(t testing.TB) {
			ctx := t.Context()
			setContractUnlinkTest(t, ctx, unlink)
			p := newContractUnlinkTestParties(ctx, 1)
			companionOf := func(contractId server.Id) (companion server.Id, payer server.Id) {
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `SELECT companion_contract_id, payer_network_id FROM transfer_contract WHERE contract_id = $1`, contractId).Scan(&companion, &payer))
				})
				return
			}
			forward := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, forward, false, map[server.Id]ByteCount{p.userId: 500, p.providerId: 500})
			returnId, _, err := CreateCompanionContract(ctx, p.providerNetworkId, p.providerId, p.userNetworkId, p.userId, 10_000, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if companion, payer := companionOf(returnId); companion != forward || payer != p.userNetworkId {
				t.Fatalf("the return contract answers %s, paid by %s", companion, payer)
			}
			// the reply's carrier: its anchor is the closed return contract,
			// and the user pays for it as for the anchor
			contractUnlinkTestReport(t, ctx, returnId, false, map[server.Id]ByteCount{p.userId: 300, p.providerId: 300})
			replyId, _, err := CreateCompanionContract(ctx, p.userNetworkId, p.userId, p.providerNetworkId, p.providerId, 10_000, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if companion, payer := companionOf(replyId); companion != returnId || payer != p.userNetworkId {
				t.Fatalf("the reply answers %s, paid by %s", companion, payer)
			}

			// another device never finds it
			stranger := newContractUnlinkTestParties(ctx, 2)
			if _, _, err := CreateCompanionContract(ctx, p.providerNetworkId, p.providerId, stranger.userNetworkId, stranger.userId, 10_000, time.Hour); err == nil {
				t.Fatal("a stranger's return contract was anchored")
			}

			// once all are closed and past their deadlines the list says nothing more
			contractUnlinkTestReport(t, ctx, replyId, false, map[server.Id]ByteCount{p.userId: 200, p.providerId: 200})
			flushContractUserCutTestDebits(t, ctx, p.balance.BalanceId)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_origin_linger SET prune_time = (clock_timestamp() AT TIME ZONE 'UTC') - interval '1 second'`))
			})
			if _, _, err := CreateCompanionContract(ctx, p.providerNetworkId, p.providerId, p.userNetworkId, p.userId, 10_000, time.Hour); err == nil {
				t.Fatal("a contract past its deadline anchored a return contract")
			}
			if report, err := RemoveExpiredContractOriginLinger(ctx, DefaultContractOriginLingerSweepSettings()); err != nil || report.Deleted == 0 {
				t.Fatalf("the return list was not swept: %v", err)
			}
			if unlink == ContractUserCutOn {
				if naming := contractTablesNaming(t, ctx, p.userId, p.userNetworkId); len(naming) != 0 {
					t.Fatalf("%v still name the user", naming)
				}
			}
		})
	}
}

// Who may keep a name: the payer of the prober's own contracts, by which it
// finds its finished work, and the payer of a contract with a platform
// endpoint's share, whom the epoch counts and nothing else tells.
func TestContractUnlinkKeepsThePayersItMust(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setContractUnlinkTest(t, ctx, ContractUserCutOn)
		prober, ordinary := newContractUnlinkTestParties(ctx, 1), newContractUnlinkTestParties(ctx, 2)
		endpointClientId := contractPayoutTestId(210)
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{endpointClientId: contractPayoutTestId(211)})
		now := server.NowUtc()
		// no contract is opened for a run that is over
		closedRun := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO prober_shard_run (task_id, epoch, shard_index, shard_count, network_id, user_id, client_id, device_id, balance_id, state, create_time, deadline, next_cleanup_time, close_time)
					VALUES ($1, $2, 0, 1, $3, $4, $5, $6, $7, 'closed', $8, $8, $8, $8)
				`, server.NewId(), server.NewId(), prober.userNetworkId, server.NewId(), prober.userId, server.NewId(), prober.balance.BalanceId, now))
			})
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO st_platform_endpoint (client_id, network_id, kind, register_time, registered_by) VALUES ($1, $2, $3, $4, 'test')
			`, endpointClientId, contractPayoutTestId(211), string(StPlatformEndpointTlsEdge), now.Add(-time.Hour)))
		})
		contractPlatformEndpoints.forget()
		payerOf := func(name string, p *contractUnlinkTestParties, providerNetworkId server.Id, providerId server.Id, want server.Id, opened func()) {
			t.Helper()
			escrow, err := CreateTransferEscrow(ctx, p.userNetworkId, p.userId, providerNetworkId, providerId, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			if opened != nil {
				opened()
			}
			contractUnlinkTestReport(t, ctx, escrow.ContractId, false, map[server.Id]ByteCount{p.userId: 500, providerId: 500})
			var source, payer server.Id
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT source_id, payer_network_id FROM transfer_contract WHERE contract_id = $1`, escrow.ContractId).Scan(&source, &payer))
			})
			if source != (server.Id{}) || payer != want {
				t.Errorf("%s: names %s, paid by %s, want %s", name, source, payer, want)
			}
		}
		payerOf("an ordinary contract", ordinary, ordinary.providerNetworkId, ordinary.providerId, server.Id{}, nil)
		payerOf("the prober's", prober, prober.providerNetworkId, prober.providerId, prober.userNetworkId, closedRun)
		payerOf("one with a platform endpoint", ordinary, contractPayoutTestId(211), endpointClientId, ordinary.userNetworkId, nil)
	})
}

// An operator that keeps the signed originals of its providers' work keeps the
// names in the row, on the way every close takes and on the forced one that
// writes its outcome by a statement of its own, before the operation has pinned
// its source.
func TestContractUnlinkLeavesTheRowWholeBesideSignedWork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setContractUnlinkTest(t, ctx, ContractUserCutOn)
		source := newProviderWorkSessionTestSource(t)
		signedCtx := context.WithValue(ctx, providerWorkSessionSourceLoaderContextKey{}, func() (*ProviderWorkSessionSource, error) {
			return source, nil
		})
		userOf := func(contractId server.Id) (sourceId server.Id, unverified bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT source_id, coalesce(usage_unverified, false) FROM transfer_contract WHERE contract_id = $1 AND outcome IS NOT NULL
				`, contractId).Scan(&sourceId, &unverified))
			})
			return
		}
		for i, closeCtx := range []context.Context{signedCtx, ctx} {
			whole := closeCtx == signedCtx
			p := newContractUnlinkTestParties(ctx, byte(i+1))
			reported := p.create(t, ctx)
			contractUnlinkTestReport(t, closeCtx, reported, false, map[server.Id]ByteCount{p.userId: 710, p.providerId: 710})
			if userId, _ := userOf(reported); (userId == p.userId) != whole {
				t.Errorf("signed work %t, two reports: the row names the user: %t", whole, userId == p.userId)
			}
			flushContractUserCutTestDebits(t, ctx, p.balance.BalanceId)
			forced := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, forced, true, map[server.Id]ByteCount{p.userId: 711, p.providerId: 711})
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM transfer_balance WHERE balance_id = $1`, p.balance.BalanceId))
			})
			_, _ = ForceCloseOpenContractIds(closeCtx, server.NowUtc().Add(time.Hour), 100, 1, 0, 0)
			userId, unverified := userOf(forced)
			if !unverified {
				t.Fatal("the forced close did not take the way of a malformed contract")
			}
			if (userId == p.userId) != whole {
				t.Errorf("signed work %t, a forced close: the row names the user: %t", whole, userId == p.userId)
			}
		}
	})
}

// A client that asks for the state of its own contracts is answered after they
// closed and lost its name as before.
func TestContractNoRecordStatesWithoutTheUser(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		states := map[ContractUserCutSwitch][]ContractNoRecordState{}
		for i, unlink := range []ContractUserCutSwitch{ContractUserCutOff, ContractUserCutOn} {
			setContractUnlinkTest(t, ctx, unlink)
			p := newContractUnlinkTestParties(ctx, byte(i+1))
			contractId := p.create(t, ctx)
			contractUnlinkTestReport(t, ctx, contractId, false, map[server.Id]ByteCount{p.userId: 500, p.providerId: 500})
			for _, clientId := range []server.Id{p.userId, p.providerId} {
				states[unlink] = append(states[unlink], GetContractNoRecordStates(ctx, clientId, []server.Id{contractId})[contractId])
			}
		}
		if !slices.Equal(states[ContractUserCutOn], states[ContractUserCutOff]) || states[ContractUserCutOff][0].Report == ContractNoRecordReportUnknown {
			t.Fatalf("without the user %+v, with it %+v", states[ContractUserCutOn], states[ContractUserCutOff])
		}
	})
}

// A reservation token that Redis brings back, with its writer's marker, after its
// contract closed, was charged and lost its escrow row belongs to nothing, and the
// recovery releases it instead of holding the user's credit until the lease ends.
func TestRedisRecoveryReleasesAChargedContractsToken(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		setContractUnlinkTest(t, ctx, ContractUserCutOn)
		p := newContractUnlinkTestParties(ctx, 1)
		contractId := p.create(t, ctx)
		contractUnlinkTestReport(t, ctx, contractId, false, map[server.Id]ByteCount{p.userId: 500, p.providerId: 500})
		flushContractUserCutTestDebits(t, ctx, p.balance.BalanceId)
		reserved := func() ByteCount {
			return readRedisContractReservations(ctx, []server.Id{p.balance.BalanceId})[p.balance.BalanceId]
		}
		if reserved() != 0 {
			t.Fatalf("%d bytes are reserved after the charge", reserved())
		}
		if _, err := redisContractReservation(ctx, "reserve-owned", p.balance.BalanceId, contractId, 1_000_000, 10_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		if reserved() == 0 {
			t.Fatal("the fixture restored no token")
		}
		if err := recoverRedisReservationRequest(ctx, p.balance.BalanceId, contractId); err != nil {
			t.Fatal(err)
		}
		if reserved() != 0 {
			t.Fatalf("%d bytes stay reserved for a charged contract", reserved())
		}
	})
}
