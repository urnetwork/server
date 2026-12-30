// The address group cap of the failed providers' exemption: where the control
// allows it (provider_failed_exempt_control.go), a declared provider that
// failed qualification stays exempt from its network's client limit only while
// it is one of the first providerIntentFailedExemptPerAddressGroup failed
// clients of its network in its address group (the /29 of its IPv4 address, the
// /56 of its IPv6 one); past them it takes the normal slot decision. Pending and
// qualified providers stay exempt whatever their group holds.
package model

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The address group of a synthetic client address; fails the test when the
// address does not parse.
func testingProviderIntentAddressGroup(t testing.TB, clientAddress string) string {
	t.Helper()
	addressGroup := ProviderIntentAddressGroup(clientAddress)
	if addressGroup == "" {
		t.Fatalf("no address group for %s", clientAddress)
	}
	return addressGroup
}

// A synthetic client address in 192.0.2.0/29, one group, distinct per index.
func testingProviderIntentSharedSiteAddress(index int) string {
	return fmt.Sprintf("192.0.2.%d:%d", 1+index%6, 40000+index)
}

// A synthetic client address in the index's own /29 of 198.51.100.0/24.
func testingProviderIntentOwnSiteAddress(index int) string {
	return fmt.Sprintf("198.51.100.%d:%d", 8*index+1, 40000+index)
}

// The connect group of the tests' intent connections.
const testingProviderIntentConnectGroup = "g1"

// Sets the control's two fields until the returned restore.
func testingAllowProviderFailedExempt(t testing.TB, connectGroups string, sharePercent int) func() {
	t.Helper()
	if _, err := SetProviderFailedExemptControl(context.Background(), connectGroups, sharePercent); err != nil {
		t.Fatal(err)
	}
	return func() {
		RemoveProviderFailedExemptControl(context.Background())
	}
}

// Creates a connected top-level client of the network whose qualification
// failed with no intent connection yet: its next intent connection decides its
// slot.
func testingProviderIntentFailedClient(t testing.TB, ctx context.Context, networkId server.Id, now time.Time) server.Id {
	clientId := testingProviderIntentConnectedClient(ctx, networkId)
	testingSetProviderIntentState(t, ctx, networkId, clientId, &ProviderIntentState{
		Status:      ProviderIntentStatusNormal,
		AttemptTime: now,
		CheckTime:   now.Add(DefaultProviderIntentSettings().AttemptAllowance),
	}, 0, now)
	return clientId
}

// An intent connection of a client from a client address at `now`.
func testingProviderIntentConnectFrom(t testing.TB, ctx context.Context, networkId server.Id, clientId server.Id, clientAddress string, presenceTimeout time.Duration, now time.Time) *ProviderIntentState {
	t.Helper()
	result := connectProviderIntent(ctx, networkId, clientId, "", testingProviderIntentAddressGroup(t, clientAddress), testingProviderIntentConnectGroup, presenceTimeout, now, DefaultProviderIntentSettings())
	if result.State == nil {
		t.Fatalf("no state for the connection from %s", clientAddress)
	}
	return result.State
}

// Requires a failed client exempt in its address group.
func testingRequireProviderIntentGroupExempt(t testing.TB, state *ProviderIntentState, name string) {
	t.Helper()
	if state.Status != ProviderIntentStatusNormal || !state.GroupExempt || !state.Exempt() {
		t.Fatalf("%s: not exempt in its address group: %+v", name, state)
	}
}

// The groups are the /29 of an IPv4 address and the /56 of an IPv6 one, keyed
// as network_client_connection keys a providing connection's address: any two
// addresses in one network share a group, and an IPv4 address in its IPv6 form
// is grouped as IPv4. An address that does not parse has none.
func TestProviderIntentAddressGroupIsTheSlash29OrSlash56(t *testing.T) {
	defer server.Vault.PushSimpleResource("client.yml", []byte("client_ip_hash_pepper: synthetic-provider-intent-pepper\n"))()

	sameGroups := [][]string{
		{"192.0.2.0:1", "192.0.2.1:443", "192.0.2.7:65535", "[::ffff:192.0.2.5]:443", "192.0.2.3"},
		{"[2001:db8:0:100::1]:443", "[2001:db8:0:1ff:ffff:ffff:ffff:ffff]:443", "[2001:db8:0:1a0::5]:1"},
	}
	for _, addresses := range sameGroups {
		for _, address := range addresses {
			connect.AssertEqual(t, testingProviderIntentAddressGroup(t, address), testingProviderIntentAddressGroup(t, addresses[0]))
		}
	}
	otherGroups := []string{
		"192.0.2.1:443",
		"192.0.2.8:443",
		"198.51.100.1:443",
		"[2001:db8:0:100::1]:443",
		"[2001:db8:0:200::1]:443",
		"[2001:db8:1:100::1]:443",
	}
	seen := map[string]string{}
	for _, address := range otherGroups {
		addressGroup := testingProviderIntentAddressGroup(t, address)
		if other, ok := seen[addressGroup]; ok {
			t.Fatalf("%s and %s share a group", address, other)
		}
		seen[addressGroup] = address
	}
	for _, address := range []string{"", "192.0.2.300:443", "not an address:443"} {
		connect.AssertEqual(t, ProviderIntentAddressGroup(address), "")
	}
}

// A failed client exempt in its group is recorded with the token the redis
// scripts judge the exemption by, while its json keeps the normal status, so a
// release without groups reads it as failed with a normal slot. Pending and
// qualified clients are exempt by status; a failed client only with its group
// exemption, and a client over the limit never.
func TestProviderIntentGroupExemptRecordLeadsWithItsToken(t *testing.T) {
	state := &ProviderIntentState{
		Status:       ProviderIntentStatusNormal,
		AttemptTime:  providerIntentTestStart,
		CheckTime:    providerIntentTestStart.Add(DefaultProviderIntentSettings().AttemptAllowance),
		AddressGroup: "a1b2",
		GroupExempt:  true,
	}
	record := state.record()
	connect.AssertEqual(t, record[:len(providerIntentGroupExemptToken)+1], providerIntentGroupExemptToken+" ")
	parsed, err := parseProviderIntentRecord(record)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, *parsed, *state)
	// a release without groups reads the json alone
	connect.AssertEqual(t, parsed.Status, ProviderIntentStatusNormal)

	for _, c := range []struct {
		status      ProviderIntentStatus
		groupExempt bool
		exempt      bool
		token       string
	}{
		{status: ProviderIntentStatusPending, exempt: true, token: "pending"},
		{status: ProviderIntentStatusQualified, exempt: true, token: "qualified"},
		{status: ProviderIntentStatusNormal, exempt: false, token: "normal"},
		{status: ProviderIntentStatusNormal, groupExempt: true, exempt: true, token: providerIntentGroupExemptToken},
		{status: ProviderIntentStatusOverLimit, exempt: false, token: "over_limit"},
	} {
		state := &ProviderIntentState{Status: c.status, GroupExempt: c.groupExempt}
		if state.Exempt() != c.exempt {
			t.Errorf("%s group exempt %t: exempt %t", c.status, c.groupExempt, state.Exempt())
		}
		record := state.record()
		if record[:len(c.token)+1] != c.token+" " {
			t.Errorf("%s group exempt %t: record %s", c.status, c.groupExempt, record)
		}
	}
}

// A connection records its address group. A failed client exempt in its group
// keeps that group while another intent connection of it is live (its IPv4
// and IPv6 connections arrive from two groups); otherwise a connection from
// another group moves the client there without its exemption. An unknown
// group changes nothing.
func TestProviderIntentConnectKeepsTheGroupOfALiveExemption(t *testing.T) {
	now := providerIntentTestStart
	settings := DefaultProviderIntentSettings()
	exempt := &ProviderIntentState{
		Status:       ProviderIntentStatusNormal,
		AttemptTime:  now.Add(-time.Hour),
		CheckTime:    now.Add(time.Hour),
		AddressGroup: "group4",
		GroupExempt:  true,
	}

	next, started, _ := nextProviderIntentConnectState(exempt, "", "group6", "", true, now, settings)
	connect.AssertEqual(t, started, false)
	connect.AssertEqual(t, next.AddressGroup, "group4")
	connect.AssertEqual(t, next.GroupExempt, true)

	next, _, _ = nextProviderIntentConnectState(exempt, "", "group6", "", false, now, settings)
	connect.AssertEqual(t, next.AddressGroup, "group6")
	connect.AssertEqual(t, next.GroupExempt, false)

	next, _, _ = nextProviderIntentConnectState(exempt, "", "", "", false, now, settings)
	connect.AssertEqual(t, next.AddressGroup, "group4")
	connect.AssertEqual(t, next.GroupExempt, true)

	notExempt := *exempt
	notExempt.GroupExempt = false
	next, _, _ = nextProviderIntentConnectState(&notExempt, "", "group6", "", true, now, settings)
	connect.AssertEqual(t, next.AddressGroup, "group6")

	// a new client, and a new attempt, keep the connection's group
	next, started, _ = nextProviderIntentConnectState(nil, "", "group6", "", false, now, settings)
	connect.AssertEqual(t, started, true)
	connect.AssertEqual(t, next.AddressGroup, "group6")
	next, started, _ = nextProviderIntentConnectState(exempt, "", "", "", false, exempt.AttemptTime.Add(settings.AttemptAllowance), settings)
	connect.AssertEqual(t, started, true)
	connect.AssertEqual(t, next.Status, ProviderIntentStatusPending)
	connect.AssertEqual(t, next.AddressGroup, "group4")
	connect.AssertEqual(t, next.GroupExempt, false)
}

// One synthetic network at its client limit, with 20 failed providers behind
// one /29 and 20 each behind its own: the first providerIntentFailedExemptPerAddressGroup
// of the shared group are exempt and the rest are over the limit, as before
// the exemption, while every provider alone in its group is exempt. The
// exempt providers stay out of the normal count, and reconnecting changes no
// decision. Without the cap all 40 would be exempt.
func TestProviderIntentFailedClientsExemptUpToTheCapPerAddressGroup(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup, 100)()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		presenceTimeout := 10 * time.Minute

		// the network's one normal slot is taken
		testingProviderIntentConnectedClient(ctx, networkId)

		groupExemptDecisions := providerIntentSlotDecisionsCounter.WithLabelValues(providerIntentSlotDecisionGroupExempt, "enforced")
		overLimitDecisions := providerIntentSlotDecisionsCounter.WithLabelValues(providerIntentSlotDecisionOverLimit, "enforced")
		groupExemptBefore := testutil.ToFloat64(groupExemptDecisions)
		overLimitBefore := testutil.ToFloat64(overLimitDecisions)

		siteCount := 20
		sharedIds := []server.Id{}
		for i := range siteCount {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			sharedIds = append(sharedIds, clientId)
			state := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, testingProviderIntentSharedSiteAddress(i), presenceTimeout, now)
			if i < providerIntentFailedExemptPerAddressGroup {
				testingRequireProviderIntentGroupExempt(t, state, fmt.Sprintf("shared site provider %d", i))
			} else if state.Status != ProviderIntentStatusOverLimit {
				t.Fatalf("shared site provider %d past the cap: %+v", i, state)
			}
		}
		for i := range siteCount {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			state := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, testingProviderIntentOwnSiteAddress(i), presenceTimeout, now)
			testingRequireProviderIntentGroupExempt(t, state, fmt.Sprintf("own site provider %d", i))
		}

		groupExemptCount := providerIntentFailedExemptPerAddressGroup + siteCount
		overLimitCount := siteCount - providerIntentFailedExemptPerAddressGroup
		connect.AssertEqual(t, testutil.ToFloat64(groupExemptDecisions), groupExemptBefore+float64(groupExemptCount))
		connect.AssertEqual(t, testutil.ToFloat64(overLimitDecisions), overLimitBefore+float64(overLimitCount))
		// the over limit providers' connections close; until then they count
		normalCount, providerIntentCount := getNetworkConnectedClientCountsAt(ctx, networkId, now)
		connect.AssertEqual(t, normalCount, 1+overLimitCount)
		connect.AssertEqual(t, providerIntentCount, groupExemptCount)

		// a reconnect is decided again, the same way
		later := now.Add(time.Minute)
		for i, clientId := range sharedIds {
			state := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, testingProviderIntentSharedSiteAddress(i), presenceTimeout, later)
			connect.AssertEqual(t, state.Exempt(), i < providerIntentFailedExemptPerAddressGroup)
		}
	})
}

// Pending and qualified providers stay exempt whatever their group holds, and
// take none of the group's exemptions: in a group with one failed provider
// exempt and five pending or qualified ones, one more failed provider is
// exempt, and the next is over the limit. They reconnect as they were.
func TestProviderIntentGroupCapLeavesPendingAndQualifiedProvidersExempt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup, 100)()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		presenceTimeout := 10 * time.Minute
		testingProviderIntentConnectedClient(ctx, networkId)

		addressIndex := 0
		nextAddress := func() string {
			addressIndex += 1
			return testingProviderIntentSharedSiteAddress(addressIndex)
		}

		firstFailedId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, firstFailedId, nextAddress(), presenceTimeout, now), "first failed provider")

		pendingIds := []server.Id{}
		for range 3 {
			clientId := testingProviderIntentConnectedClient(ctx, networkId)
			pendingIds = append(pendingIds, clientId)
			connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, nextAddress(), presenceTimeout, now).Status, ProviderIntentStatusPending)
		}
		qualifiedIds := []server.Id{}
		for range 2 {
			clientId := testingProviderIntentConnectedClient(ctx, networkId)
			qualifiedIds = append(qualifiedIds, clientId)
			testingSetProviderIntentState(t, ctx, networkId, clientId, &ProviderIntentState{
				Status:       ProviderIntentStatusQualified,
				AttemptTime:  now.Add(-2 * time.Hour),
				GraceEndTime: now.Add(-time.Hour),
				CheckTime:    now.Add(time.Hour),
			}, 0, now)
			connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, nextAddress(), presenceTimeout, now).Status, ProviderIntentStatusQualified)
		}

		for i := 1; i < providerIntentFailedExemptPerAddressGroup; i += 1 {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, nextAddress(), presenceTimeout, now), fmt.Sprintf("failed provider %d", i))
		}
		pastCapId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, pastCapId, nextAddress(), presenceTimeout, now).Status, ProviderIntentStatusOverLimit)

		// the full group changes nothing for them
		later := now.Add(time.Minute)
		for _, clientId := range pendingIds {
			connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, nextAddress(), presenceTimeout, later).Status, ProviderIntentStatusPending)
		}
		for _, clientId := range qualifiedIds {
			connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, nextAddress(), presenceTimeout, later).Status, ProviderIntentStatusQualified)
		}
		normalCount, providerIntentCount := getNetworkConnectedClientCountsAt(ctx, networkId, later)
		connect.AssertEqual(t, normalCount, 2)
		connect.AssertEqual(t, providerIntentCount, len(pendingIds)+len(qualifiedIds)+providerIntentFailedExemptPerAddressGroup)
	})
}

// IPv6 providers are grouped by their /56: three failed providers in one /56
// leave the third over the limit, and one in the next /56 is exempt.
func TestProviderIntentGroupCapGroupsIpv6BySlash56(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup, 100)()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		presenceTimeout := 10 * time.Minute
		testingProviderIntentConnectedClient(ctx, networkId)

		sharedAddresses := []string{
			"[2001:db8:0:100::1]:443",
			"[2001:db8:0:1ff:ffff:ffff:ffff:ffff]:443",
			"[2001:db8:0:1a0::5]:443",
		}
		for i, address := range sharedAddresses {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			state := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, address, presenceTimeout, now)
			if i < providerIntentFailedExemptPerAddressGroup {
				testingRequireProviderIntentGroupExempt(t, state, address)
			} else if state.Status != ProviderIntentStatusOverLimit {
				t.Fatalf("%s past the cap: %+v", address, state)
			}
		}
		clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, "[2001:db8:0:200::1]:443", presenceTimeout, now), "the next /56")
	})
}

// A failed provider's exemption in its group ends with its last intent
// connection: once its presence lapses, the next failed provider of the group
// takes the exemption, and the provider that left finds the group full when it
// returns.
func TestProviderIntentGroupExemptionEndsWithTheLastIntentConnection(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup, 100)()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		presenceTimeout := 5 * time.Minute
		testingProviderIntentConnectedClient(ctx, networkId)

		exemptIds := []server.Id{}
		for i := range providerIntentFailedExemptPerAddressGroup {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			exemptIds = append(exemptIds, clientId)
			testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, testingProviderIntentSharedSiteAddress(i), presenceTimeout, now), fmt.Sprintf("failed provider %d", i))
		}
		waitingId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, waitingId, testingProviderIntentSharedSiteAddress(10), presenceTimeout, now).Status, ProviderIntentStatusOverLimit)

		// every exempt provider but the first keeps observing; the first's
		// intent connections ended
		observeTime := now.Add(presenceTimeout - time.Minute)
		for _, clientId := range exemptIds[1:] {
			testingRequireProviderIntentGroupExempt(t, observeProviderIntentAt(ctx, networkId, clientId, presenceTimeout, observeTime), "observed provider")
		}
		later := now.Add(presenceTimeout + time.Minute)
		testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, waitingId, testingProviderIntentSharedSiteAddress(10), presenceTimeout, later), "waiting provider")
		connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, exemptIds[0], testingProviderIntentSharedSiteAddress(0), presenceTimeout, later.Add(time.Second)).Status, ProviderIntentStatusOverLimit)
	})
}

// A failed provider exempt in its IPv4 group keeps that exemption when its
// IPv6 connection arrives from a full /56, while its IPv4 connection is live.
// Once all its connections ended, a connection from the /56 moves it there, and
// its IPv4 group's exemption is free for others.
func TestProviderIntentGroupExemptClientKeepsItsGroupOverBothFamilies(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup, 100)()
		defer Testing_SetEnforceConcurrentClients(true)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		now := server.NowUtc()
		presenceTimeout := 5 * time.Minute
		testingProviderIntentConnectedClient(ctx, networkId)

		v4Address := "192.0.2.9:40000"
		v6Address := func(index int) string {
			return fmt.Sprintf("[2001:db8:0:300::%d]:443", 1+index)
		}
		// the /56 is full of other failed providers, which keep observing
		for i := range providerIntentFailedExemptPerAddressGroup {
			clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, v6Address(i), 30*time.Minute, now), fmt.Sprintf("v6 provider %d", i))
		}

		clientId := testingProviderIntentFailedClient(t, ctx, networkId, now)
		testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, v4Address, presenceTimeout, now), "v4 connection")
		dualStack := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, v6Address(10), presenceTimeout, now.Add(time.Second))
		testingRequireProviderIntentGroupExempt(t, dualStack, "v6 connection")
		connect.AssertEqual(t, dualStack.AddressGroup, testingProviderIntentAddressGroup(t, v4Address))

		later := now.Add(presenceTimeout + time.Minute)
		moved := testingProviderIntentConnectFrom(t, ctx, networkId, clientId, v6Address(10), presenceTimeout, later)
		connect.AssertEqual(t, moved.Status, ProviderIntentStatusOverLimit)
		connect.AssertEqual(t, moved.AddressGroup, testingProviderIntentAddressGroup(t, v6Address(10)))
		for i := range providerIntentFailedExemptPerAddressGroup {
			otherId := testingProviderIntentFailedClient(t, ctx, networkId, now)
			testingRequireProviderIntentGroupExempt(t, testingProviderIntentConnectFrom(t, ctx, networkId, otherId, fmt.Sprintf("192.0.2.%d:40001", 10+i), presenceTimeout, later), fmt.Sprintf("v4 group provider %d", i))
		}
	})
}

// The taskworker check decides the same way: providers of one group whose grace
// ends with failing probes fail into the group's exemptions while it has room,
// and the next is over the limit.
func TestProviderIntentCheckFailureDecidesTheGroupExemption(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer Testing_SetProviderIntentShadowSampling(true)()
		ctx := t.Context()
		defer testingAllowProviderFailedExempt(t, testingProviderIntentConnectGroup, 100)()
		defer Testing_SetConcurrentClientsLimit(1, 1)()
		networkId := testingProviderIntentNetwork(ctx)
		testingProviderIntentConnectedClient(ctx, networkId)
		start := server.NowUtc().Truncate(time.Microsecond)
		presenceTimeout := 24 * time.Hour

		for i := range providerIntentFailedExemptPerAddressGroup + 1 {
			clientId := testingProviderIntentConnectedClient(ctx, networkId)
			SetProvide(ctx, clientId, map[ProvideMode][]byte{ProvideModePublic: make([]byte, 32)})
			connect.AssertEqual(t, testingProviderIntentConnectFrom(t, ctx, networkId, clientId, testingProviderIntentSharedSiteAddress(i), presenceTimeout, start).Status, ProviderIntentStatusPending)
			checkTime := checkProviderIntentAt(ctx, networkId, clientId, start)
			for checkTime.Before(start.Add(providerIntentGraceTimeout)) {
				checkTime = checkProviderIntentAt(ctx, networkId, clientId, *checkTime)
			}
			testingProviderIntentUrlProbe(ctx, clientId, start.Add(10*time.Minute), false)
			testingProviderIntentUrlProbe(ctx, clientId, start.Add(40*time.Minute), false)
			checkProviderIntentAt(ctx, networkId, clientId, *checkTime)

			state := getProviderIntentStateAt(ctx, networkId, clientId, *checkTime)
			if i < providerIntentFailedExemptPerAddressGroup {
				testingRequireProviderIntentGroupExempt(t, state, fmt.Sprintf("provider %d", i))
			} else {
				connect.AssertEqual(t, state.Status, ProviderIntentStatusOverLimit)
			}
		}
	})
}
