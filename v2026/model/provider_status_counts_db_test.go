package model

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The status pages and the counts by reason code against the database and
// redis. Run with
// `cd server/model && ../test.sh -run 'ProviderStatusPages|ProviderStatusCount'`.

// The settings of a count with batches of batchSize.
func testingProviderStatusCountSettings(batchSize int) *providerStatusCountSettings {
	settings := defaultProviderStatusCountSettings()
	settings.batchSize = batchSize
	return settings
}

// Every number of the counts, and that they add up to the providers counted.
func testingAssertProviderStatusCounts(t testing.TB, name string, counts *ProviderStatusCounts, codeCounts map[string]int, truncated bool) {
	t.Helper()
	providers := 0
	for _, code := range ProviderStatusCodes {
		count, ok := counts.ReasonCodes[code]
		if !ok || count != codeCounts[code] {
			t.Errorf("%s: %s counted %d (%t), want %d", name, code, count, ok, codeCounts[code])
		}
		providers += count
	}
	if len(counts.ReasonCodes) != len(ProviderStatusCodes) || counts.Providers != providers || counts.Truncated != truncated {
		t.Errorf("%s: %+v, want the %d codes, %d providers, truncated %t", name, counts, len(ProviderStatusCodes), providers, truncated)
	}
	if counts.EvaluateTime.IsZero() {
		t.Errorf("%s: no evaluate time", name)
	}
}

// The counts are the tally of the reason codes the providers' own statuses
// give, for one provider of each kind the status tells apart, whatever the
// batches: every anti-abuse signal is in the one number withheld, a code no
// provider has is 0, and a client that is not a provider is not counted.
func TestProviderStatusCountsAreTheTallyOfTheStatuses(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		fleet := newProviderStatusTestFleet(ctx, t)
		// all in one network
		networkId := server.NewId()
		clientIds := []server.Id{}
		for _, provider := range fleet.nameProviders {
			clientIds = append(clientIds, provider.clientId)
		}
		notProvidingClientId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET network_id = $1 WHERE client_id = ANY($2)`, networkId, clientIds))
		})
		Testing_CreateDevice(ctx, networkId, server.NewId(), notProvidingClientId, "", "")

		codeCounts := map[string]int{}
		for _, status := range GetProviderStatuses(ctx, networkId, clientIds) {
			codeCounts[status.ReasonCode] += 1
		}
		// arin risk, arin non-quality and the url security quarantine
		if codeCounts[ProviderStatusCodeWithheld] != 3 {
			t.Fatalf("withheld %d, want 3 in %v", codeCounts[ProviderStatusCodeWithheld], codeCounts)
		}
		if len(codeCounts) < 7 {
			t.Fatalf("the providers have too few codes: %v", codeCounts)
		}

		for _, batchSize := range []int{1, 5, len(clientIds), 500} {
			counts, err := countNetworkProviderStatuses(ctx, networkId, testingProviderStatusCountSettings(batchSize))
			if err != nil {
				t.Fatal(err)
			}
			testingAssertProviderStatusCounts(t, "every batch size", counts, codeCounts, false)
			if counts.Providers != len(clientIds) {
				t.Fatalf("batches of %d: %d providers counted, want %d", batchSize, counts.Providers, len(clientIds))
			}
		}
		counts, err := CountNetworkProviderStatuses(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		testingAssertProviderStatusCounts(t, "under a slot", counts, codeCounts, false)

		// up to the bound, the lowest client ids, and said to be cut off
		// only when there are more
		slices.SortFunc(clientIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
		for _, maxClients := range []int{1, 4, len(clientIds) - 1, len(clientIds)} {
			settings := testingProviderStatusCountSettings(3)
			settings.maxClients = maxClients
			lowestCodeCounts := map[string]int{}
			for _, status := range GetProviderStatuses(ctx, networkId, clientIds[:maxClients]) {
				lowestCodeCounts[status.ReasonCode] += 1
			}
			counts, err := countNetworkProviderStatuses(ctx, networkId, settings)
			if err != nil {
				t.Fatal(err)
			}
			testingAssertProviderStatusCounts(t, "up to the bound", counts, lowestCodeCounts, maxClients < len(clientIds))
		}

		empty, err := countNetworkProviderStatuses(ctx, server.NewId(), testingProviderStatusCountSettings(500))
		if err != nil {
			t.Fatal(err)
		}
		testingAssertProviderStatusCounts(t, "a network without providers", empty, map[string]int{}, false)
	})
}

// The evidence of a count is read in the count's own transaction, the country
// reserve's too: it holds what only that transaction has written, and a read
// with a connection of its own doesn't. A read that takes a second connection
// inside the transaction would hold two at once.
func TestProviderStatusCountReadsItsEvidenceInItsTransaction(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId := server.NewId()
		clientIds := []server.Id{clientId}
		server.Tx(ctx, func(tx server.PgTx) {
			expireTime := server.NowUtc().Add(time.Hour)
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO provider_country_reserve (client_id, serving, expire_time) VALUES ($1, true, $2)`, clientId, expireTime))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO provider_zero_carry (client_id, create_time, expire_time, contract_count, network_count, carried_byte_count)
				VALUES ($1, $2, $3, 1, 1, 0)
			`, clientId, server.NowUtc(), expireTime))
			db := func(ctx context.Context, read func(conn server.PgCanQuery)) {
				read(tx)
			}
			inTx := newProviderCommonFilterForClientsIn(ctx, db, clientIds)
			if !inTx.countryReserve[clientId] {
				t.Errorf("the country reserve wasn't read in the count's transaction")
			}
			if !inTx.zeroCarry[clientId] {
				t.Errorf("the zero carry findings weren't read in the count's transaction")
			}
			apart := newProviderCommonFilterForClients(ctx, clientIds)
			if apart.countryReserve[clientId] || apart.zeroCarry[clientId] {
				t.Errorf("a read apart from the transaction saw what it hasn't committed: %v, %v", apart.countryReserve, apart.zeroCarry)
			}
		})
	})
}

// A provider the client limit just closed is not connected in the counts as in
// its own status, while the rollup still says connected, and the others keep
// their codes.
func TestProviderStatusCountTellsAClientLimitClose(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetEnforceConcurrentClients(true)()
		ctx := t.Context()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		closed := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		other := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestPasses(ctx, t)
		networkId := server.NewId()
		clientIds := []server.Id{closed.clientId, other.clientId}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET network_id = $1 WHERE client_id = ANY($2)`, networkId, clientIds))
		})
		// counted as the statuses tell it, in one batch and in two
		check := func(name string, notConnected int) {
			t.Helper()
			codeCounts := map[string]int{}
			for _, status := range GetProviderStatuses(ctx, networkId, clientIds) {
				codeCounts[status.ReasonCode] += 1
			}
			if codeCounts[ProviderStatusCodeNotConnected] != notConnected {
				t.Fatalf("%s: the statuses give %v, want %d not connected", name, codeCounts, notConnected)
			}
			for _, batchSize := range []int{1, 500} {
				counts, err := countNetworkProviderStatuses(ctx, networkId, testingProviderStatusCountSettings(batchSize))
				if err != nil {
					t.Fatal(err)
				}
				testingAssertProviderStatusCounts(t, name, counts, codeCounts, false)
			}
		}
		check("before the close", 0)

		now := server.NowUtc()
		testingSetProviderIntentState(t, ctx, networkId, closed.clientId, &ProviderIntentState{
			Status:      ProviderIntentStatusOverLimit,
			AttemptTime: now,
			CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
			LimitHolds:  providerIntentLimitHoldsTurnedAway(nil, now),
		}, 0, now)
		check("after the close", 1)
	})
}

// A count whose statement runs out its bound ends with an error and no
// counts, though its first batch was read: the evidence of the second batch
// waits for a table another transaction holds. Free again, the same count
// finishes. A count whose context ends returns an error too, not a panic.
func TestProviderStatusCountEndsAtItsStatementBound(t *testing.T) {
	useSyntheticIpDb(t)

	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		city := egressTestCity(ctx, "Palo Alto", "California", "United States", "us")
		provider := egressTestConnect(ctx, t, city, egressTestFast, nil, nil)
		egressTestPasses(ctx, t)
		// an offline provider before the connected one, a batch of its own
		// that reads no evidence
		offlineClientId := server.Id{}
		offlineClientId[len(offlineClientId)-1] = 1
		Testing_CreateDevice(ctx, provider.networkId, server.NewId(), offlineClientId, "", "")
		SetProvide(ctx, offlineClientId, egressTestPublicAndNetwork)

		settings := testingProviderStatusCountSettings(1)
		settings.statementTimeout = 200 * time.Millisecond

		held := make(chan struct{})
		release := make(chan struct{})
		released := make(chan struct{})
		go func() {
			defer close(released)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE provider_egress_location IN ACCESS EXCLUSIVE MODE`))
				close(held)
				<-release
			}, server.OptNoRetry())
		}()
		<-held
		counts, err := countNetworkProviderStatuses(ctx, provider.networkId, settings)
		if counts != nil || !errors.Is(err, ErrProviderStatusCountTimeout) {
			t.Errorf("a statement past its bound: %+v %v, want no counts and the timeout", counts, err)
		}
		endedCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		settings.statementTimeout = 10 * time.Second
		counts, err = countNetworkProviderStatuses(endedCtx, provider.networkId, settings)
		cancel()
		if counts != nil || err == nil || errors.Is(err, ErrProviderStatusCountTimeout) {
			t.Errorf("an ended context: %+v %v, want no counts and the context's end", counts, err)
		}
		close(release)
		<-released

		counts, err = countNetworkProviderStatuses(ctx, provider.networkId, settings)
		if err != nil || counts.Providers != 2 || counts.ReasonCodes[ProviderStatusCodeNotConnected] != 1 {
			t.Fatalf("with the table free: %+v %v", counts, err)
		}
	})
}

// All processes together run at most providerStatusCountSlotLimit counts: one
// more is refused at once and counts nothing, until a slot is given back, or
// lapses because its process never gave it back.
func TestProviderStatusCountSlotsBoundTheFleet(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		giveBacks := []func(){}
		for range providerStatusCountSlotLimit {
			giveBack, ok := takeProviderStatusCountSlot(ctx)
			if !ok {
				t.Fatal("a free slot was refused")
			}
			giveBacks = append(giveBacks, giveBack)
		}
		if counts, err := CountNetworkProviderStatuses(ctx, networkId); counts != nil || !errors.Is(err, ErrProviderStatusCountBusy) {
			t.Fatalf("past the slots: %+v %v", counts, err)
		}

		// a slot is given back after the end of its count's context, once
		endedCtx, cancel := context.WithCancel(ctx)
		giveBacks[0]()
		giveBack, ok := takeProviderStatusCountSlot(endedCtx)
		if !ok {
			t.Fatal("a slot given back was refused")
		}
		cancel()
		giveBack()
		giveBacks[0]()
		// a finished count gives its slot back
		for range providerStatusCountSlotLimit + 1 {
			if _, err := CountNetworkProviderStatuses(ctx, networkId); err != nil {
				t.Fatalf("with a free slot: %v", err)
			}
		}

		// the slots of processes that ended without giving them back
		server.Redis(ctx, func(r server.RedisClient) {
			for range providerStatusCountSlotLimit {
				server.Raise(r.ZAdd(ctx, providerStatusCountSlotsKey, redis.Z{
					Score:  float64(server.NowUtc().Add(-time.Second).UnixMilli()),
					Member: server.NewId().String(),
				}).Err())
			}
		})
		if _, err := CountNetworkProviderStatuses(ctx, networkId); err != nil {
			t.Fatalf("with lapsed slots: %v", err)
		}
		giveBacks[1]()
	})
}

// A walk of the pages reads each provider client of the network once in
// client id order, whatever the page size, and none that the network's answer
// would not draw from. A client removed or added during the walk moves no
// other client's place.
func TestProviderStatusPagesWalkEveryProviderClientOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		otherNetworkId := server.NewId()
		newClient := func(networkId server.Id, provider bool) server.Id {
			clientId := server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
			if provider {
				SetProvide(ctx, clientId, egressTestPublicAndNetwork)
			}
			return clientId
		}
		deactivate := func(clientId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, clientId))
			})
		}
		providerClientIds := []server.Id{}
		for range 7 {
			providerClientIds = append(providerClientIds, newClient(networkId, true))
			// between the providers, clients no status lists
			newClient(networkId, false)
			newClient(otherNetworkId, true)
			deactivate(newClient(networkId, true))
			childClientId := newClient(networkId, true)
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET source_client_id = $2 WHERE client_id = $1`, childClientId, providerClientIds[0]))
			})
		}
		slices.SortFunc(providerClientIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })

		// the client ids of each page, as a caller walks them; onPage runs
		// after each page
		walk := func(limit int, onPage func(page int)) [][]server.Id {
			pages := [][]server.Id{}
			cursor := ""
			for {
				afterClientId, ok := DecodeProviderStatusCursor(networkId, cursor)
				if !ok {
					t.Fatalf("limit %d: the cursor %q of page %d is refused", limit, cursor, len(pages))
				}
				page := GetNetworkProviderStatusesPage(ctx, networkId, afterClientId, limit)
				clientIds := []server.Id{}
				for _, status := range page.Providers {
					clientIds = append(clientIds, status.ClientId)
				}
				pages = append(pages, clientIds)
				if onPage != nil {
					onPage(len(pages))
				}
				if page.NextCursor == "" {
					return pages
				}
				cursor = page.NextCursor
			}
		}
		for _, test := range []struct {
			limit int
			pages int
		}{{1, 7}, {3, 3}, {6, 2}, {7, 1}, {MaxProviderStatusPageLimit, 1}} {
			pages := walk(test.limit, nil)
			if len(pages) != test.pages || !slices.Equal(slices.Concat(pages...), providerClientIds) {
				t.Errorf("limit %d: %d pages %v, want %d of %v", test.limit, len(pages), pages, test.pages, providerClientIds)
			}
			for i, clientIds := range pages {
				if test.limit < len(clientIds) || i < len(pages)-1 && len(clientIds) != test.limit {
					t.Errorf("limit %d: page %d has %d providers", test.limit, i, len(clientIds))
				}
			}
		}

		// the last client of the first page is removed, and so is one ahead;
		// a new client, whose id is the highest, is read by the same walk
		addedClientId := server.Id{}
		pages := walk(3, func(page int) {
			if page == 1 {
				deactivate(providerClientIds[2])
				deactivate(providerClientIds[4])
				addedClientId = newClient(networkId, true)
			}
		})
		walked := []server.Id{}
		for i, clientId := range providerClientIds {
			if i != 4 {
				walked = append(walked, clientId)
			}
		}
		if walked = append(walked, addedClientId); !slices.Equal(slices.Concat(pages...), walked) {
			t.Fatalf("a walk while clients come and go: %v, want %v", pages, walked)
		}

		empty := GetNetworkProviderStatusesPage(ctx, server.NewId(), server.Id{}, 3)
		if empty.Providers == nil || len(empty.Providers) != 0 || empty.NextCursor != "" {
			t.Fatalf("a network without providers: %+v", empty)
		}
	})
}

// A page and a batch of a count can read the network's clients in the order of
// an index from where they start: without a sort, and with the place in the
// index condition, so the clients before it are not read.
func TestProviderStatusPagesReadTheIndexFromTheirPlace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			// the test's tables are too small for the planner to prefer an
			// index by cost
			for _, setting := range []string{"enable_seqscan", "enable_bitmapscan", "enable_sort"} {
				server.RaisePgResult(tx.Exec(ctx, `SET LOCAL `+setting+` = off`))
			}
			rows, err := tx.Query(ctx, `EXPLAIN `+networkProviderClientIdsAfterSql, networkId, server.NewId(), MaxProviderStatusPageLimit+1)
			plan := []string{}
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var line string
					server.Raise(rows.Scan(&line))
					plan = append(plan, line)
				}
			})
			planText := strings.Join(plan, "\n")
			placed := slices.ContainsFunc(plan, func(line string) bool {
				return strings.Contains(line, "Index Cond:") && strings.Contains(line, "client_id > ")
			})
			if strings.Contains(planText, "Sort") || !placed {
				t.Fatalf("plan:\n%s", planText)
			}
		})
	})
}
