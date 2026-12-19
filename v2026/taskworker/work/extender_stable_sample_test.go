package work

// The stability rule of the samples the operator draws for clients
// (model.ExtenderSampleSettings.StableTimeout): the geo dns sets and the seed
// cohort take stable extenders first, and an unstable one -- a new identity, an
// identity revoked within the timeout, an address that failed its latest
// probe -- only where the stable ones cannot fill them, oldest identity first.
// On 2026-12-10 one provider network made a new identity every minute or so,
// each living about 70 minutes; three of the ten records one dns location
// answered were its, and the weekly seed cohort drew one of them twenty
// minutes old. Pure sampler runs under the fixed secret and epoch, on
// documentation addresses; no database.

import (
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A time the unstable fixtures are created relative to, so their order by age
// is fixed.
var testStableSampleTime = time.Date(2026, 12, 10, 7, 0, 0, 0, time.UTC)

// Marks the rows unstable, the identity of the i-th row created i minutes
// after createTime, so the first row is the oldest.
func testUnstableDnsAddresses(addresses []*model.NetworkExtenderDnsAddress, createTime time.Time) []*model.NetworkExtenderDnsAddress {
	for i, address := range addresses {
		address.Unstable = true
		address.CreateTime = createTime.Add(time.Duration(i) * time.Minute)
	}
	return addresses
}

// The addresses of every set of one family, by set identifier.
func testStableSampleSetIps(desiredSets []*extenderDnsRecordSet, ipVersion int) map[string][]string {
	setIps := map[string][]string{}
	for _, desiredSet := range desiredSets {
		if desiredSet.ipVersion == ipVersion && desiredSet.countryCode == "" {
			setIps[desiredSet.setIdentifier()] = desiredSet.ips
		}
	}
	return setIps
}

// Europe holds only a churning network's new identities and North America
// stable extenders: every set, Europe's included, answers the stable ones, and
// no set answers a new identity while the stable ones fill it. Before, a
// continent's set took its own addresses first, so Europe was answered with
// the churn alone.
func TestExtenderDnsSetsAnswerStableExtendersBeforeUnstableOnes(t *testing.T) {
	const sampleCount = 3
	stable := testExtenderDnsAddresses("US", 4, 1, 2, 3, 4)
	unstable := testUnstableDnsAddresses(testExtenderDnsAddresses("DE", 4, 11, 12, 13, 14, 15), testStableSampleTime)
	churnNetworkId := server.NewId()
	for _, address := range unstable {
		address.NetworkId = churnNetworkId
	}
	for _, address := range stable {
		address.NetworkId = server.NewId()
	}
	stableIps := testExtenderDnsIps(4, 1, 2, 3, 4)

	sets := testStableSampleSetIps(sampleTestExtenderDnsRecordSets(append(slices.Clone(stable), unstable...), sampleCount), 4)
	for _, setIdentifier := range []string{"extender-EU-A", "extender-NA-A", "extender-default-A"} {
		ips, ok := sets[setIdentifier]
		if !ok {
			t.Fatalf("there is no %s set", setIdentifier)
		}
		if len(ips) != sampleCount {
			t.Fatalf("%s answers %d addresses, want %d", setIdentifier, len(ips), sampleCount)
		}
		for _, ip := range ips {
			if !slices.Contains(stableIps, ip) {
				t.Fatalf("%s answers %s, an unstable extender's, while stable ones fill it: %v", setIdentifier, ip, ips)
			}
		}
	}
}

// Unstable addresses move no placement: with the stable pool able to fill
// every set, the sets are exactly those of the stable pool alone, however many
// new identities come and go beside it.
func TestExtenderDnsUnstableAddressesMoveNoPlacement(t *testing.T) {
	const sampleCount = 8
	stable := []*model.NetworkExtenderDnsAddress{}
	for i := range 40 {
		stable = append(stable, testSampleNetworkDnsAddresses(server.NewId(), "DE", 4, 1+i)...)
	}
	alone := testStableSampleSetIps(sampleTestExtenderDnsRecordSets(stable, sampleCount), 4)

	churnNetworkId := server.NewId()
	unstable := testUnstableDnsAddresses(testSampleNetworkDnsAddresses(churnNetworkId, "DE", 4, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111, 112, 113, 114, 115, 116, 117, 118, 119, 120), testStableSampleTime)
	beside := testStableSampleSetIps(sampleTestExtenderDnsRecordSets(append(slices.Clone(stable), unstable...), sampleCount), 4)
	if len(alone) == 0 || len(alone) != len(beside) {
		t.Fatalf("%d sets alone, %d beside new identities", len(alone), len(beside))
	}
	for setIdentifier, ips := range alone {
		if !slices.Equal(ips, beside[setIdentifier]) {
			t.Fatalf("%s answered %v from the stable pool and %v beside new identities", setIdentifier, ips, beside[setIdentifier])
		}
	}
}

// Where the stable addresses cannot fill a set, the unstable ones fill it, the
// location's own first and then the family's, each oldest identity first: a
// set is never smaller than the pool allows.
func TestExtenderDnsSetFillsFromUnstableAddressesOldestFirst(t *testing.T) {
	const sampleCount = 4
	stable := testExtenderDnsAddresses("US", 4, 1)
	stable[0].NetworkId = server.NewId()
	// listed newest first, so the order the rows arrive in is not the order
	// by age
	unstable := testExtenderDnsAddresses("US", 4, 15, 14, 13, 12, 11)
	for i, address := range unstable {
		address.NetworkId = server.NewId()
		address.Unstable = true
		address.CreateTime = testStableSampleTime.Add(-time.Duration(i) * time.Hour)
	}
	// the oldest are the last listed: 11, then 12, then 13
	want := testExtenderDnsIps(4, 1, 11, 12, 13)

	sets := testStableSampleSetIps(sampleTestExtenderDnsRecordSets(append(slices.Clone(stable), unstable...), sampleCount), 4)
	for _, setIdentifier := range []string{"extender-NA-A", "extender-default-A"} {
		if !slices.Equal(sets[setIdentifier], want) {
			t.Fatalf("%s answers %v, want the stable address and then the three oldest identities %v", setIdentifier, sets[setIdentifier], want)
		}
	}

	// a continent's own unstable addresses come before the family's
	europe := testUnstableDnsAddresses(testExtenderDnsAddresses("DE", 4, 21, 22), testStableSampleTime.Add(time.Hour))
	for _, address := range europe {
		address.NetworkId = server.NewId()
	}
	sets = testStableSampleSetIps(sampleTestExtenderDnsRecordSets(append(append(slices.Clone(stable), unstable...), europe...), sampleCount), 4)
	connect.AssertEqual(t, sets["extender-EU-A"], testExtenderDnsIps(4, 1, 21, 22, 11))
}

// Where a stable and an unstable extender share an address, a set that answers
// the address vouches for the stable one: its TXT set carries the stable
// extender's record. Before, the extender listed last claimed the address,
// which is the newest identity in the reader's order.
func TestExtenderDnsVouchesForTheStableExtenderOfASharedAddress(t *testing.T) {
	stable := testExtenderDnsAddresses("US", 4, 1)[0]
	stable.NetworkId = server.NewId()
	newer := testExtenderDnsAddresses("US", 4, 1)[0]
	newer.PublicKey = testExtenderDnsKey("newer identity at a shared address")
	newer.NetworkId = stable.NetworkId
	newer.Unstable = true
	newer.CreateTime = testStableSampleTime

	signed := map[server.Id]bool{}
	desiredSets := sampleExtenderDnsRecordSets(
		[]*model.NetworkExtenderDnsAddress{stable, newer},
		3,
		testExtenderDnsSecret,
		testExtenderDnsEpoch,
		func(extenderId server.Id) (string, bool) {
			signed[extenderId] = true
			return "record-" + extenderId.String(), true
		},
	)
	found := false
	for _, desiredSet := range desiredSets {
		if desiredSet.ipVersion != 0 || desiredSet.countryCode != "" {
			continue
		}
		found = true
		connect.AssertEqual(t, desiredSet.records, []string{"record-" + stable.ExtenderId.String()})
	}
	if !found || signed[newer.ExtenderId] {
		t.Fatalf("the shared address was vouched for by the newer identity, or by no one")
	}
}

// The seed cohort is drawn from the stable candidates whenever they can fill
// it: a pool of as many new identities as stable extenders yields a cohort of
// stable extenders only, and the same cohort as the stable pool alone, since
// the partitions are cut from the stable candidates.
func TestExtenderSeedCohortTakesStableCandidatesFirst(t *testing.T) {
	pool := newTestExtenderSeedPool()
	stable := map[server.Id]bool{}
	for range 60 {
		stable[pool.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6)] = true
	}
	alone := selectExtenderSeedCohort(slices.Clone(pool.addresses), testExtenderSeedSecret, 3, nil, ExtenderSeedMaxRecordCount)
	start := len(pool.addresses)
	for range 60 {
		pool.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6)
	}
	testUnstableDnsAddresses(pool.addresses[start:], testStableSampleTime)

	for epoch := uint64(1); epoch <= 20; epoch += 1 {
		cohort := selectExtenderSeedCohort(pool.addresses, testExtenderSeedSecret, epoch, nil, ExtenderSeedMaxRecordCount)
		if len(cohort) != ExtenderSeedMaxRecordCount {
			t.Fatalf("epoch %d: cohort %d, want %d", epoch, len(cohort), ExtenderSeedMaxRecordCount)
		}
		for _, extenderId := range cohort {
			if !stable[extenderId] {
				t.Fatalf("epoch %d: the cohort holds an unstable candidate while stable ones fill it", epoch)
			}
		}
	}
	beside := selectExtenderSeedCohort(pool.addresses, testExtenderSeedSecret, 3, nil, ExtenderSeedMaxRecordCount)
	if !slices.Equal(alone, beside) {
		t.Fatalf("the new identities moved the cohort: %v alone, %v beside them", alone, beside)
	}
}

// A previous member that turned unstable is not kept over a stable candidate
// when the bundle is next drawn; the stable previous members keep their places.
func TestExtenderSeedCohortReplacesAPreviousMemberThatTurnedUnstable(t *testing.T) {
	pool := newTestExtenderSeedPool()
	for range 60 {
		pool.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6)
	}
	first := selectExtenderSeedCohort(pool.addresses, testExtenderSeedSecret, 5, nil, ExtenderSeedMaxRecordCount)
	flapped := first[2]
	for _, address := range pool.addresses {
		if address.ExtenderId == flapped {
			address.Unstable = true
			address.CreateTime = testStableSampleTime
		}
	}
	next := selectExtenderSeedCohort(pool.addresses, testExtenderSeedSecret, 5, pool.keyHexesOf(first), ExtenderSeedMaxRecordCount)
	if len(next) != ExtenderSeedMaxRecordCount || slices.Contains(next, flapped) {
		t.Fatalf("the cohort %v kept the member that turned unstable", next)
	}
	stayed := slices.DeleteFunc(slices.Clone(first), func(extenderId server.Id) bool { return extenderId == flapped })
	if !slices.Equal(next[:len(stayed)], stayed) {
		t.Fatalf("the stable previous members did not keep their order")
	}
}

// Where the stable candidates cannot fill the cohort, the unstable ones fill
// it, oldest identity first, so the cohort is as full as the pool allows.
func TestExtenderSeedCohortFillsFromUnstableCandidatesOldestFirst(t *testing.T) {
	pool := newTestExtenderSeedPool()
	stable := []server.Id{}
	for range 3 {
		stable = append(stable, pool.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6))
	}
	unstable := []server.Id{}
	for range 10 {
		unstable = append(unstable, pool.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6))
	}
	// the later added, the older the identity
	for _, address := range pool.addresses {
		if i := slices.Index(unstable, address.ExtenderId); 0 <= i {
			address.Unstable = true
			address.CreateTime = testStableSampleTime.Add(-time.Duration(i) * time.Hour)
		}
	}

	cohort := selectExtenderSeedCohort(pool.addresses, testExtenderSeedSecret, 9, nil, ExtenderSeedMaxRecordCount)
	if len(cohort) != ExtenderSeedMaxRecordCount {
		t.Fatalf("cohort %d, want %d", len(cohort), ExtenderSeedMaxRecordCount)
	}
	head := slices.Clone(cohort[:len(stable)])
	slices.SortFunc(head, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	sortedStable := slices.Clone(stable)
	slices.SortFunc(sortedStable, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	if !slices.Equal(head, sortedStable) {
		t.Fatalf("the cohort %v does not start with the three stable candidates", cohort)
	}
	// then the five oldest identities, oldest first
	connect.AssertEqual(t, cohort[len(stable):], []server.Id{unstable[9], unstable[8], unstable[7], unstable[6], unstable[5]})
}

// A seed candidate is unstable when any of its addresses is: the record it
// would carry lists every active address.
func TestExtenderSeedCandidateIsUnstableWhenAnyAddressIs(t *testing.T) {
	pool := newTestExtenderSeedPool()
	extenderId := pool.add(t, connect.ExtenderDirectoryTierOpen, "", 4, 6)
	for _, address := range pool.addresses {
		if address.IpVersion == 6 {
			address.Unstable = true
		}
	}
	candidates, pools := extenderSeedCandidates(pool.addresses)
	keyHex := hex.EncodeToString(testExtenderSeedPublicKey(0))
	candidate, ok := candidates[keyHex]
	if !ok || candidate.extenderId != extenderId || !candidate.unstable || !candidate.ipv4 || !candidate.ipv6 {
		t.Fatalf("candidate %+v, want the dual-stack extender, unstable", candidate)
	}
	if 0 < len(pools[4]) || 0 < len(pools[6]) {
		t.Fatalf("an unstable candidate is in the ranked pools %v", pools)
	}
}

// The stability cutoff: a day before the draw by default; with a non-positive
// timeout, the draw's own time, so only the probes judge.
func TestExtenderSampleSettingsStableBefore(t *testing.T) {
	settings := model.DefaultExtenderSampleSettings()
	connect.AssertEqual(t, settings.StableTimeout, 24*time.Hour)
	connect.AssertEqual(t, settings.StableBefore(testStableSampleTime), testStableSampleTime.Add(-24*time.Hour))
	settings.StableTimeout = 0
	connect.AssertEqual(t, settings.StableBefore(testStableSampleTime), testStableSampleTime)
}
