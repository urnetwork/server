package model

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// §20.4's tier keys, Community / Pro / Team, typed from the design and not from pro.yml.
// §14's smtp_burst_window is plan-SMTP-small-readings' item 6.
var proSidecarDesignTierLimits = []struct {
	limitKey string
	free     int64
	pro      int64
	team     int64
}{
	// Stored with us without credit: nothing on Community, whose stores are its own devices' (owner decision 816),
	// 10 decimal GB on Pro (owner decision 1341), and team's value for a Team sold before the seats were
	{limitKey: "storage", free: 0, pro: 10_000_000_000, team: 200 * Gib},
	// no limit on any plan: a device counts once, in concurrent_clients (owner decision 1515)
	{limitKey: "sidecar_clients", free: -1, pro: -1, team: -1},
	// nor of how many devices are signed in (owner decision 1530)
	{limitKey: "top_level_client_limit", free: -1, pro: -1, team: -1},
	{limitKey: "dns_entries", free: 5, pro: 200, team: 2000},
	{limitKey: "tls_endpoints", free: 1, pro: 20, team: 200},
	{limitKey: "config_admissions", free: 50, pro: 500, team: 5000},
	{limitKey: "config_statements_per_min", free: 60, pro: 60, team: 60},
	{limitKey: "config_statements_burst", free: 600, pro: 600, team: 600},
	{limitKey: "config_statements_per_day", free: 2000, pro: 2000, team: 20000},
	{limitKey: "config_bases_per_min", free: 1, pro: 1, team: 1},
	{limitKey: "config_bases_per_day", free: 200, pro: 200, team: 200},
	{limitKey: "store_weight", free: 1, pro: 4, team: 16},
	{limitKey: "evs_drops_per_day", free: 20, pro: 100, team: 1000},
	{limitKey: "acl_rules", free: 50, pro: 500, team: 5000},
	{limitKey: "acl_groups", free: 0, pro: 1, team: 1},
	{limitKey: "acl_requests", free: 1, pro: 1, team: 1},
	{limitKey: "acl_approvers_two", free: 0, pro: 0, team: 1},
	{limitKey: "acl_network_shares", free: 1, pro: 1, team: 1},
	{limitKey: "smtp_connections_per_day", free: 5, pro: 200, team: 20000},
	{limitKey: "smtp_bytes_per_day", free: 5 * Mib, pro: 1 * Gib, team: 20 * Gib},
	{limitKey: "smtp_recipients_per_message", free: 5, pro: 50, team: 100},
	{limitKey: "smtp_recipients_per_day", free: 25, pro: 1000, team: 100000},
	{limitKey: "smtp_message_bytes", free: 5 * Mib, pro: 25 * Mib, team: 35 * Mib},
	{limitKey: "smtp_burst", free: 5, pro: 50, team: 2000},
	{
		limitKey: "smtp_burst_window",
		free:     (10 * time.Minute).Milliseconds(),
		pro:      (10 * time.Minute).Milliseconds(),
		team:     time.Hour.Milliseconds(),
	},
	{limitKey: "smtp_concurrent_connections", free: 1, pro: 4, team: 32},
	{limitKey: "mail_inbound_message_bytes", free: 25 * Mib, pro: 50 * Mib, team: 50 * Mib},
	{limitKey: "mail_burners_active", free: 10, pro: 500, team: -1},
	{limitKey: "mail_burner_creates_per_day", free: 3, pro: 50, team: -1},
	{limitKey: "tls_endpoint_concurrent", free: 256, pro: 2048, team: 8192},
	{limitKey: "tls_endpoint_new_per_s", free: 50, pro: 200, team: 1000},
	{limitKey: "tls_endpoint_mbit_per_s", free: 20, pro: 200, team: 1000},
}

// §20.4's sidecar_abuse: keys, and the caps it only cites (plan-QUOTA-small-readings' reading
// 1): §11.10, §11.12, §12.7, §13.9 and §14.7, with the keys later readings added for them:
// plan-EVS1-subscription-caps #3's receipt pair, plan-TLS-small-readings #10's aggregate,
// plan-MAIL-small-readings #16's repos per message, plan-SMTP-shared-counters #3's
// concurrency and plan-SMTP-small-readings #8's bounce pair. An area adding an abuse key need
// not add it here: TestProYmlBlocksMatchTheTable holds pro.yml to the table.
var proSidecarDesignAbuseLimits = []struct {
	limitKey string
	value    int64
}{
	{limitKey: "mail_group_members", value: 100},
	{limitKey: "mail_inbound_recipients", value: 100},
	{limitKey: "mail_inbound_repos_per_message", value: 8},
	{limitKey: "probation_dns_entries", value: 5},
	{limitKey: "evs_closure_bytes_per_day", value: 64 * Mib},
	{limitKey: "evs_closure_bytes_floor", value: 4 * Mib},
	{limitKey: "evs_closure_uploads_per_s", value: 4},
	{limitKey: "evs_closure_uploads_per_min", value: 60},
	{limitKey: "evs_erasure_pushes_per_min", value: 60},
	{limitKey: "evs_drop_previews_per_day", value: 20},
	{limitKey: "evs_drop_upload_bytes_per_day", value: 1 * Gib},
	{limitKey: "evs_subscribers_per_repo", value: 1000},
	{limitKey: "evs_repos_per_client", value: 500},
	{limitKey: "evs_read_receipts_per_repo_day", value: 256},
	{limitKey: "evs_read_receipt_bytes", value: 4 * Kib},
	{limitKey: "dns_changes_per_hour", value: 60},
	{limitKey: "dns_challenges_per_name_hour", value: 10},
	{limitKey: "dns_dkim_selectors", value: 64},
	{limitKey: "tls_visitor_concurrent", value: 64},
	{limitKey: "tls_visitor_new_per_s", value: 20},
	{limitKey: "tls_visitor_aggregate_multiple", value: 4},
	{limitKey: "smtp_community_connections_per_hour", value: 500},
	{limitKey: "smtp_community_median_multiple", value: 3},
	{limitKey: "smtp_destination_connections_per_hour", value: 200},
	{limitKey: "smtp_destination_concurrency", value: 10},
	{limitKey: "smtp_hard_bounce_percent", value: 10},
	{limitKey: "smtp_hard_bounce_floor", value: 10},
	// §21.5's breakers: 0.10%, 0.20%, 0.30% and 0.08% of recipients in parts per million, and 3 clean days
	{limitKey: "breaker_restrict_rate", value: 1000},
	{limitKey: "breaker_community_rate", value: 2000},
	{limitKey: "breaker_all_rate", value: 3000},
	{limitKey: "breaker_clear_rate", value: 800},
	{limitKey: "breaker_clear_days", value: 3},
	{limitKey: "directory_requests_pending", value: 20},
	{limitKey: "directory_requests_per_day", value: 50},
	{limitKey: "directory_requests_per_run", value: 5},
	{limitKey: "directory_target_pending", value: 100},
	{limitKey: "directory_card_bytes", value: 16 * Kib},
}

var proSidecarEveryTier = []NetworkTier{NetworkTierFree, NetworkTierPro, NetworkTierTeam}

// What a key reads when pro.yml gives it nothing usable.
func proSidecarUnusableReading(limitKey string) int64 {
	switch limitKey {
	case "sidecar_clients", "top_level_client_limit":
		// they limit nothing any more, whatever the file says (owner decisions 1515, 1530)
		return -1
	case "evs_closure_bytes_floor", "evs_closure_bytes_per_day":
		return 1088 * Kib
	case "evs_drop_upload_bytes_per_day":
		return 8 * Mib
	case "evs_closure_uploads_per_s":
		return 4
	case "evs_closure_uploads_per_min", "evs_erasure_pushes_per_min":
		return 60
	default:
		return 0
	}
}

// Parses pro.yml's content into an otherwise empty config, as loadProConfig does.
func parseProSidecarYml(proYml string) *ProConfig {
	c := &ProConfig{}
	parseProSidecarConfig([]byte(proYml), c)
	return c
}

// Fails on any key that does not read as nothing usable, on every tier of c.
func assertProSidecarInert(t *testing.T, label string, c *ProConfig) {
	t.Helper()
	for _, tier := range proSidecarEveryTier {
		limits := &c.TierFor(tier).Sidecar
		for i := range proSidecarLimitRows {
			limitKey := proSidecarLimitRows[i].key
			if value := limits.Limit(limitKey); value != proSidecarUnusableReading(limitKey) {
				t.Errorf("%s: %s %s reads %d", label, tier, limitKey, value)
			}
		}
	}
}

func TestProSidecarTiersMatchDesign(t *testing.T) {
	skipWithoutProYml(t)
	c := Pro()

	tierLimitKeys := map[string]bool{}
	for _, l := range proSidecarDesignTierLimits {
		tierLimitKeys[l.limitKey] = true
		for _, tierValue := range []struct {
			tier  NetworkTier
			value int64
		}{
			{tier: NetworkTierFree, value: l.free},
			{tier: NetworkTierPro, value: l.pro},
			{tier: NetworkTierTeam, value: l.team},
		} {
			limits := &c.TierFor(tierValue.tier).Sidecar
			if tierValue.tier == NetworkTierTeam {
				// team's own values are those of a Team sold before the seats were; with seats, what each
				// seat adds is Pro's (TestTeamTierPoolsBySeats)
				limits = &c.TeamTierFor(TeamSeatsFixed).Sidecar
			}
			if value := limits.Limit(l.limitKey); value != tierValue.value {
				t.Errorf("%s %s reads %d, and §20.4 says %d", tierValue.tier, l.limitKey, value, tierValue.value)
			}
			if value := limits.Limits()[l.limitKey]; value != tierValue.value {
				t.Errorf("%s %s lists %d, and §20.4 says %d", tierValue.tier, l.limitKey, value, tierValue.value)
			}
		}
	}
	for i := range proSidecarLimitRows {
		row := &proSidecarLimitRows[i]
		if row.block == proSidecarBlockTier && !tierLimitKeys[row.key] {
			t.Errorf("%s is a tier key with no row in this test", row.key)
		}
	}

	for _, l := range proSidecarDesignAbuseLimits {
		if value := c.SidecarAbuse.Limit(l.limitKey); value != l.value {
			t.Errorf("sidecar_abuse %s reads %d, and the design says %d", l.limitKey, value, l.value)
		}
		for _, tier := range proSidecarEveryTier {
			if value := c.TierFor(tier).Sidecar.Limit(l.limitKey); value != l.value {
				t.Errorf("%s %s reads %d, and the design says %d", tier, l.limitKey, value, l.value)
			}
		}
	}

	// owner decision 1496
	connect.AssertEqual(t, true, c.EnforceSidecarLimits)
	connect.AssertEqual(t, 1*Mib, c.EvsUnpaidReadRate)
	for _, tier := range proSidecarEveryTier {
		connect.AssertEqual(t, 1*Mib, c.TierFor(tier).Sidecar.Limit("evs_unpaid_read_rate"))
	}

	// owner decision 911
	connect.AssertEqual(t, 10.0, c.Team.PriceBaseUsd)
	connect.AssertEqual(t, 80.0, c.Team.PriceBaseYearUsd)
	connect.AssertEqual(t, 10.0, c.Team.PriceSeatUsd)
	connect.AssertEqual(t, 80.0, c.Team.PriceSeatYearUsd)
	connect.AssertEqual(t, int64(3), c.Team.IncludedSeats)
	connect.AssertEqual(t, []string{"data", "storage", "smtp_connections_per_day", "dns_entries", "tls_endpoints"}, c.Team.SeatQuotas)
	// owner decision 1341: Pro's amount for each paid seat, together
	connect.AssertEqual(t, int64(10_000_000_000), c.TeamSeatStorageByteCount())
	connect.AssertEqual(t, int64(30_000_000_000), c.TeamTierFor(3).Sidecar.Limit("storage"))
	connect.AssertEqual(t, int64(0), c.TeamTierFor(0).Sidecar.Limit("storage"))
	connect.AssertEqual(t, 200*Gib, c.TeamTierFor(TeamSeatsFixed).Sidecar.Limit("storage"))
	connect.AssertEqual(t, 2*Tib, c.Team.StorageOverageMax)
	connect.AssertEqual(t, 10*Tib, c.Team.CreditLine)
	transferTibUsd, transferPriced := c.Team.OverageTransferTibUsd()
	connect.AssertEqual(t, 3.0, transferTibUsd)
	connect.AssertEqual(t, true, transferPriced)
	// owner decision 122: unset until priced, so withheld and never $0
	_, storagePriced := c.Team.OverageStorageGibMonthUsd()
	connect.AssertEqual(t, false, storagePriced)
}

// Owner decision 930: each paid seat adds Pro's own value to the pool of the keys pro.yml names,
// the monthly data among them; every other key is team's own whatever the seats; and a Team sold
// before the seats were keeps team's values and Pro's data once.
func TestTeamTierPoolsBySeats(t *testing.T) {
	skipWithoutProYml(t)
	c := Pro()
	pro := c.TierFor(NetworkTierPro)
	fixed := c.TeamTierFor(TeamSeatsFixed)
	connect.AssertEqual(t, pro.Data, fixed.Data)
	for _, seatCount := range []int64{3, 4, 40, 1000} {
		team := c.TeamTierFor(seatCount)
		connect.AssertEqual(t, pro.Data*ByteCount(seatCount), team.Data)
		for i := range proSidecarLimitRows {
			key := proSidecarLimitRows[i].key
			want := fixed.Sidecar.Limit(key)
			if c.Team.SeatQuota(key) {
				if want = pro.Sidecar.Limit(key); want != proSidecarLimitNone {
					want *= seatCount
				}
			}
			if value := team.Sidecar.Limit(key); value != want {
				t.Errorf("%d seats: %s reads %d, want %d", seatCount, key, value, want)
			}
		}
	}
	// the first price's seats are what a plan reads with no team at hand
	connect.AssertEqual(t, c.TeamTierFor(3).Sidecar.Limits(), c.TierFor(NetworkTierTeam).Sidecar.Limits())
	// no seat paid for adds nothing
	connect.AssertEqual(t, int64(0), c.TeamTierFor(0).Sidecar.Limit("dns_entries"))

	// a name no seat adds to is dropped, never sold
	for _, name := range []string{"storage_overage_max", "acl_groups", "smtp_burst_window", "directory_requests_pending", "seats"} {
		parsed := parseProSidecarYml("team: {seat_quotas: [data, " + name + ", dns_entries, data]}")
		connect.AssertEqual(t, []string{"data", "dns_entries"}, parsed.Team.SeatQuotas)
	}
	connect.AssertEqual(t, int64(math.MaxInt64), pooledSeatLimit(math.MaxInt64/2, 3))
	connect.AssertEqual(t, int64(proSidecarLimitNone), pooledSeatLimit(proSidecarLimitNone, 3))
}

// A key in pro.yml that no row names would silently read zero, and a row with no value in
// pro.yml would too. Either way the table and the file have drifted. A retired key limits
// nothing, so the file does not name it.
func TestProYmlBlocksMatchTheTable(t *testing.T) {
	skipWithoutProYml(t)
	resource, err := server.Config.SimpleResource("pro.yml")
	if err != nil {
		t.Fatal(err)
	}
	var y proSidecarConfigYaml
	if err := yaml.Unmarshal(resource.Bytes(), &y); err != nil {
		t.Fatal(err)
	}

	for _, b := range []struct {
		blockName     string
		block         proSidecarBlock
		yamlKeyValues map[string]any
	}{
		{blockName: "free.sidecar", block: proSidecarBlockTier, yamlKeyValues: y.Free.Sidecar},
		{blockName: "pro.sidecar", block: proSidecarBlockTier, yamlKeyValues: y.Pro.Sidecar},
		{blockName: "team.sidecar", block: proSidecarBlockTier, yamlKeyValues: y.Team.Sidecar},
		{blockName: "sidecar_abuse", block: proSidecarBlockAbuse, yamlKeyValues: y.SidecarAbuse},
	} {
		for limitKey, yamlValue := range b.yamlKeyValues {
			row, ok := proSidecarLimitRowForKey(limitKey)
			if !ok || row.block != b.block {
				t.Errorf("%s.%s is no row of that block", b.blockName, limitKey)
				continue
			}
			if row.retired {
				t.Errorf("%s.%s limits nothing any more", b.blockName, limitKey)
			}
			if _, ok := parseProSidecarValue(row.kind, yamlValue); !ok {
				t.Errorf("%s.%s is unusable: %v", b.blockName, limitKey, yamlValue)
			}
		}
		for i := range proSidecarLimitRows {
			row := &proSidecarLimitRows[i]
			if row.block != b.block || row.retired {
				continue
			}
			if _, ok := b.yamlKeyValues[row.key]; !ok {
				t.Errorf("%s has no %s", b.blockName, row.key)
			}
		}
	}
}

// D-QUOTA-7: quotas and what derives from them grow with the tier. `none` is the most a key
// can read.
func TestProSidecarTierLimitsGrowWithTheTier(t *testing.T) {
	skipWithoutProYml(t)
	c := Pro()

	atMost := func(lower int64, upper int64) bool {
		return upper == proSidecarLimitNone || (lower != proSidecarLimitNone && lower <= upper)
	}
	for i := range proSidecarLimitRows {
		row := &proSidecarLimitRows[i]
		if row.block != proSidecarBlockTier {
			continue
		}
		freeValue := c.TierFor(NetworkTierFree).Sidecar.Limit(row.key)
		proValue := c.TierFor(NetworkTierPro).Sidecar.Limit(row.key)
		teamValue := c.TierFor(NetworkTierTeam).Sidecar.Limit(row.key)
		// a tier's burst sits on a window of its own, so the two read together
		if row.key == "smtp_burst_window" {
			continue
		}
		if !atMost(freeValue, proValue) || !atMost(proValue, teamValue) {
			t.Errorf("%s falls with the tier: %d / %d / %d", row.key, freeValue, proValue, teamValue)
		}
	}
}

// Both harnesses: the product's file enforces the limits (owner decision 1496), and with no file
// nothing is enforced.
func TestSidecarLimitEnforcementIsTheFiles(t *testing.T) {
	c := Pro()
	connect.AssertEqual(t, 0 < c.MaxConcurrentClients(true), c.EnforceSidecarLimits)
}

func TestProSidecarEnforceSwitchReadsTheFile(t *testing.T) {
	connect.AssertEqual(t, true, parseProSidecarYml("enforce_sidecar_limits: true").EnforceSidecarLimits)
	connect.AssertEqual(t, false, parseProSidecarYml("enforce_sidecar_limits: false").EnforceSidecarLimits)
	connect.AssertEqual(t, false, parseProSidecarYml("").EnforceSidecarLimits)
	// garbage stays dark: a switch that cannot be read refuses nothing
	connect.AssertEqual(t, false, parseProSidecarYml("enforce_sidecar_limits: maybe").EnforceSidecarLimits)
	connect.AssertEqual(t, false, parseProSidecarYml("enforce_sidecar_limits: [true]").EnforceSidecarLimits)
}

// A store sells a Team by the products of sidecar's one catalogue, a month and a year in both stores (§20.9, owner
// decision 922), and pro.yml names none: a file that does changes no product and no price.
func TestTeamStoreProductsAreTheCataloguesAlone(t *testing.T) {
	products := sidecar.TeamStoreProducts()
	connect.AssertEqual(t, len(products), 2)
	connect.AssertEqual(t, products[0].Year == products[1].Year, false)
	for _, product := range products {
		if held, ok := sidecar.TeamStoreProductOf(product.ProductId); !ok || held != product || product.ProductId == "" || product.SeatCount <= 0 {
			t.Errorf("the catalogue's %+v reads %+v, %t", product, held, ok)
		}
	}
	for _, productId := range []string{"supporter_monthly", "team.month", "team.year", ""} {
		_, ok := sidecar.TeamStoreProductOf(productId)
		connect.AssertEqual(t, ok, false)
	}

	plain := parseProSidecarYml("team: {price_usd: {seats: 10, seats_year: 80, seat: 10}}").Team
	for _, storeProducts := range []string{"{month: 3, year: [a]}", "[a]", `{month: "", year: ""}`, "{month: team.month, year: team.year}"} {
		connect.AssertEqual(t, parseProSidecarYml("team: {price_usd: {seats: 10, seats_year: 80, seat: 10}, store_products: "+storeProducts+"}").Team, plain)
	}
}

func TestProSidecarLimitForms(t *testing.T) {
	c := parseProSidecarYml(`
free:
  sidecar:
    storage: 1gib
    smtp_bytes_per_day: 4096
    smtp_message_bytes: 512b
    mail_inbound_message_bytes: none
    config_admissions: 50
    sidecar_clients: 20
    mail_burners_active: none
    mail_burner_creates_per_day: none
    acl_requests: true
    acl_groups: false
    smtp_burst_window: 10m
    dns_entries: ~
`)
	limits := &c.TierFor(NetworkTierFree).Sidecar

	// bytes are binary: 1gib, 7.4% above PLAN.md's GB (§20.13)
	connect.AssertEqual(t, int64(1024*1024*1024), limits.Limit("storage"))
	connect.AssertEqual(t, int64(4096), limits.Limit("smtp_bytes_per_day"))
	connect.AssertEqual(t, int64(512), limits.Limit("smtp_message_bytes"))
	// `none` reads -1 on counts, rates and bytes, as QuotaLimits defines it
	connect.AssertEqual(t, int64(-1), limits.Limit("mail_inbound_message_bytes"))
	connect.AssertEqual(t, int64(50), limits.Limit("config_admissions"))
	// a file's number for it is ignored: it limits nothing any more (owner decision 1515)
	connect.AssertEqual(t, int64(-1), limits.Limit("sidecar_clients"))
	connect.AssertEqual(t, int64(-1), limits.Limits()["sidecar_clients"])
	connect.AssertEqual(t, int64(-1), limits.Limit("mail_burners_active"))
	connect.AssertEqual(t, int64(-1), limits.Limit("mail_burner_creates_per_day"))
	// a bool reads 1 or 0
	connect.AssertEqual(t, int64(1), limits.Limit("acl_requests"))
	connect.AssertEqual(t, int64(0), limits.Limit("acl_groups"))
	connect.AssertEqual(t, int64(600000), limits.Limit("smtp_burst_window"))
	// `~` is a missing value: zero, "not included"
	connect.AssertEqual(t, int64(0), limits.Limit("dns_entries"))
}

func TestProSidecarLimitsListsEveryRow(t *testing.T) {
	c := parseProSidecarYml(`
evs_unpaid_read_rate: 1mib
free:
  sidecar:
    config_admissions: 50
sidecar_abuse:
  directory_requests_pending: 20
`)
	limits := &c.TierFor(NetworkTierFree).Sidecar
	limitKeyValues := limits.Limits()
	connect.AssertEqual(t, len(proSidecarLimitRows), len(limitKeyValues))
	for limitKey, value := range limitKeyValues {
		if value != limits.Limit(limitKey) {
			t.Errorf("%s lists %d and reads %d", limitKey, value, limits.Limit(limitKey))
		}
	}
	connect.AssertEqual(t, int64(50), limitKeyValues["config_admissions"])
	// listed as none, for a program that reads an absent key as "not included"
	connect.AssertEqual(t, int64(-1), limitKeyValues["sidecar_clients"])
	// §16.11's daemons and readers apply the directory keys, so they ride this map
	connect.AssertEqual(t, int64(20), limitKeyValues["directory_requests_pending"])
	// evs has no pro.yml and reads the unpaid rate through this map too
	connect.AssertEqual(t, 1*Mib, limitKeyValues["evs_unpaid_read_rate"])
}

// A limit this build does not know fails closed, even if something wrote it.
func TestProSidecarUnknownKeyReadsZero(t *testing.T) {
	limits := ProSidecarLimits{}
	connect.AssertEqual(t, int64(0), limits.Limit("no_such_limit"))
	limits = limits.withLimit("no_such_limit", 5)
	connect.AssertEqual(t, int64(0), limits.Limit("no_such_limit"))
	connect.AssertEqual(t, ProSidecarLimits{}, limits)
	_, listed := limits.Limits()["no_such_limit"]
	connect.AssertEqual(t, false, listed)

	abuse := ProSidecarAbuse{}
	connect.AssertEqual(t, int64(0), abuse.Limit("no_such_limit"))
	// a tier's key is no abuse limit
	c := parseProSidecarYml("free: {sidecar: {storage: 1gib}}")
	connect.AssertEqual(t, int64(0), c.SidecarAbuse.Limit("storage"))
}

// Values no kind can hold, by the kind that must refuse them.
var proSidecarKindUnusableYamls = map[proSidecarKind][]string{
	proSidecarKindCount: {
		"abc", "-5", "1.5", "1e3", "1gib", "true", "[1, 2]", "{a: 1}", "~", `""`, "2,000",
		"99999999999999999999",
	},
	proSidecarKindRate: {
		"abc", "-5", "1.5", "1e3", "1gib", "true", "[1, 2]", "{a: 1}", "~", `""`, "2,000",
		"99999999999999999999",
	},
	proSidecarKindBytes: {
		"abc", "-5", "1.5", "true", "[1, 2]", "{a: 1}", "~", `""`, "-1gib", "+1gib", "1gb", "1 gib",
		"nangib", "infgib", "-infgib", "1e30gib", "99999999999tib", "gib",
	},
	proSidecarKindBool: {
		"abc", "1", "0", "none", "[1, 2]", "{a: 1}", "~", `""`, "yes",
	},
	proSidecarKindDuration: {
		"abc", "-1h", "0s", "5", "none", "true", "[1, 2]", "{a: 1}", "~", `""`,
	},
}

func TestProSidecarUnusableValuesAreRefusedByKind(t *testing.T) {
	for kind, yamlForms := range proSidecarKindUnusableYamls {
		for _, yamlForm := range yamlForms {
			var yamlValue any
			if err := yaml.Unmarshal([]byte(yamlForm), &yamlValue); err != nil {
				t.Fatalf("%s: %s", yamlForm, err)
			}
			if value, ok := parseProSidecarValue(kind, yamlValue); ok || value != 0 {
				t.Errorf("kind %d took %s as %d", kind, yamlForm, value)
			}
		}
	}
}

// R-QUOTA-5: every key at once holding garbage neither panics nor enforces anything, and each
// reads as nothing usable.
func TestProSidecarGarbageValuesReadZero(t *testing.T) {
	formCount := 0
	for _, yamlForms := range proSidecarKindUnusableYamls {
		formCount = max(formCount, len(yamlForms))
	}

	for formIndex := range formCount {
		yamlForm := func(row *proSidecarLimitRow) string {
			yamlForms := proSidecarKindUnusableYamls[row.kind]
			return yamlForms[formIndex%len(yamlForms)]
		}
		var tierBlock strings.Builder
		var abuseBlock strings.Builder
		var topBlock strings.Builder
		for i := range proSidecarLimitRows {
			row := &proSidecarLimitRows[i]
			switch row.block {
			case proSidecarBlockTier:
				fmt.Fprintf(&tierBlock, "    %s: %s\n", row.key, yamlForm(row))
			case proSidecarBlockAbuse:
				fmt.Fprintf(&abuseBlock, "  %s: %s\n", row.key, yamlForm(row))
			case proSidecarBlockTop:
				fmt.Fprintf(&topBlock, "%s: %s\n", row.key, yamlForm(row))
			}
		}
		proYml := fmt.Sprintf(
			"%sfree:\n  sidecar:\n%spro:\n  sidecar:\n%steam:\n  sidecar:\n%ssidecar_abuse:\n%s",
			topBlock.String(), tierBlock.String(), tierBlock.String(), tierBlock.String(), abuseBlock.String(),
		)

		c := parseProSidecarYml(proYml)
		assertProSidecarInert(t, fmt.Sprintf("form %d", formIndex), c)
		connect.AssertEqual(t, false, c.EnforceSidecarLimits)
		connect.AssertEqual(t, ByteCount(0), c.EvsUnpaidReadRate)
	}
}

// A block of the wrong shape fails only itself, and reads as nothing usable.
func TestProSidecarGarbageBlocksReadZero(t *testing.T) {
	for _, proYml := range []string{
		"",
		"free: 5",
		"free: {sidecar: 5}",
		"free: {sidecar: [1, 2]}",
		"free: {sidecar: text}",
		"free: {sidecar: {storage: 1gib, storage: 2gib}}",
		"free: {sidecar: {1: 2}}",
		"pro: {sidecar: 5}",
		"team: 5",
		"team: text",
		"team: {sidecar: 5}",
		"team: {price_usd: 7}",
		"team: {price_usd: {monthly: 5, yearly: 40}}",
		"team: {overage_usd: 3}",
		"sidecar_abuse: 5",
		"sidecar_abuse: [1, 2]",
		"evs_unpaid_read_rate: {a: 1}",
		"free: [",
	} {
		c := parseProSidecarYml(proYml)
		assertProSidecarInert(t, proYml, c)
		connect.AssertEqual(t, false, c.EnforceSidecarLimits)
		connect.AssertEqual(t, 0.0, c.Team.PriceBaseUsd)
		connect.AssertEqual(t, 0.0, c.Team.PriceSeatUsd)
	}

	c := parseProSidecarYml(`
free: {sidecar: 5}
pro: {sidecar: {config_admissions: 500}}
team: {credit_line: 10tib, price_usd: 7}
sidecar_abuse: {directory_requests_pending: 20}
`)
	connect.AssertEqual(t, int64(0), c.TierFor(NetworkTierFree).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, int64(500), c.TierFor(NetworkTierPro).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, 10*Tib, c.Team.CreditLine)
	connect.AssertEqual(t, 0.0, c.Team.PriceBaseUsd)
	connect.AssertEqual(t, int64(20), c.TierFor(NetworkTierFree).Sidecar.Limit("directory_requests_pending"))
}

// The real load path: proConfigYaml's decode panics on a type error, so a sidecar value it
// never reads must not reach it. With no sidecar keys at all, a pro.yml from before them stays
// inert.
func TestProLoadSurvivesGarbageSidecarBlocks(t *testing.T) {
	legacyYml := `
free: {concurrent_clients: 2, data: 30gib, data_period: 24h}
pro: {concurrent_clients: 1000, data: 10tib, data_period: 720h}
referral: {bonus_per_referral: 3gib, period: 24h}
data_code: {duration: 8760h}
`
	for _, proYml := range []string{
		legacyYml,
		legacyYml + "enforce_sidecar_limits: maybe\nevs_unpaid_read_rate: [1]\nteam: 5\nsidecar_abuse: 5\n",
		`
free: {concurrent_clients: 2, data: 30gib, data_period: 24h, sidecar: 5}
pro: {concurrent_clients: 1000, data: 10tib, data_period: 720h, sidecar: {storage: garbage}}
team: {price_usd: {base: abc}, sidecar: [1]}
referral: {bonus_per_referral: 3gib, period: 24h}
data_code: {duration: 8760h}
`,
	} {
		func() {
			defer server.Config.PushSimpleResource("pro.yml", []byte(proYml))()
			c := loadProConfig()
			connect.AssertEqual(t, 2, c.MaxConcurrentClients(false))
			connect.AssertEqual(t, 1000, c.MaxConcurrentClients(true))
			connect.AssertEqual(t, false, c.EnforceSidecarLimits)
			assertProSidecarInert(t, proYml, c)
		}()
	}
}

// A present block must leave the required decode alone, and team:'s price is no pro.price_usd.
func TestProSidecarBlocksParse(t *testing.T) {
	proYml := `
enforce_sidecar_limits: true
evs_unpaid_read_rate: 1mib
free: {concurrent_clients: 2, data: 30gib, data_period: 24h, sidecar: {config_admissions: 50}}
pro: {concurrent_clients: 1000, data: 10tib, data_period: 720h, sidecar: {config_admissions: 500}}
team:
  price_usd: {seats: 10, seats_year: 80, seat: 11, seat_year: 81}
  included_seats: 3
  storage_overage_max: 2tib
  credit_line: 10tib
  overage_usd: {transfer_tib: 3, storage_gib_month: ~}
  sidecar: {config_admissions: 5000}
referral: {bonus_per_referral: 3gib, period: 24h}
data_code: {duration: 8760h}
sidecar_abuse: {evs_closure_bytes_floor: 4mib}
`
	defer server.Config.PushSimpleResource("pro.yml", []byte(proYml))()
	c := loadProConfig()

	connect.AssertEqual(t, true, c.EnforceSidecarLimits)
	connect.AssertEqual(t, 1*Mib, c.EvsUnpaidReadRate)
	connect.AssertEqual(t, int64(50), c.TierFor(NetworkTierFree).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, int64(500), c.TierFor(NetworkTierPro).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, int64(5000), c.TierFor(NetworkTierTeam).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, 10.0, c.Team.PriceBaseUsd)
	connect.AssertEqual(t, 80.0, c.Team.PriceBaseYearUsd)
	connect.AssertEqual(t, 11.0, c.Team.PriceSeatUsd)
	connect.AssertEqual(t, 81.0, c.Team.PriceSeatYearUsd)
	connect.AssertEqual(t, int64(3), c.Team.IncludedSeats)
	connect.AssertEqual(t, 2*Tib, c.Team.StorageOverageMax)
	connect.AssertEqual(t, 10*Tib, c.Team.CreditLine)
	connect.AssertEqual(t, 4*Mib, c.SidecarAbuse.Limit("evs_closure_bytes_floor"))
	connect.AssertEqual(t, 4*Mib, c.TierFor(NetworkTierTeam).Sidecar.Limit("evs_closure_bytes_floor"))
}

// §20.4's Team prices as owner decision 922 has them, and the older name of the included seats' month beside them.
func TestProTeamSeatPricesParse(t *testing.T) {
	c := parseProSidecarYml("team: {price_usd: {seats: 10, seats_year: 80, seat: 10, seat_year: 80}, included_seats: 3}")
	connect.AssertEqual(t, 10.0, c.Team.PriceBaseUsd)
	connect.AssertEqual(t, 80.0, c.Team.PriceBaseYearUsd)
	connect.AssertEqual(t, 10.0, c.Team.PriceSeatUsd)
	connect.AssertEqual(t, 80.0, c.Team.PriceSeatYearUsd)
	connect.AssertEqual(t, int64(3), c.Team.IncludedSeats)

	c = parseProSidecarYml("team: {price_usd: {base: 100, seat: 20}}")
	connect.AssertEqual(t, 100.0, c.Team.PriceBaseUsd)
	connect.AssertEqual(t, 0.0, c.Team.PriceBaseYearUsd)
	connect.AssertEqual(t, 20.0, c.Team.PriceSeatUsd)

	// a value that is no price is none, and never falls back to the older name
	c = parseProSidecarYml("team: {price_usd: {seats: free, base: 100}}")
	connect.AssertEqual(t, 0.0, c.Team.PriceBaseUsd)
}

// Owner decision 146: an unusable value, a low floor or a row cannot take erasure's allowance
// below one full re-key.
func TestProSidecarClosureFloor(t *testing.T) {
	for _, l := range []struct {
		yamlFloor     string
		floorValue    int64
		yamlAllowance string
		allowance     int64
	}{
		{yamlFloor: "4mib", floorValue: 4 * Mib, yamlAllowance: "64mib", allowance: 64 * Mib},
		// a floor at, under and just over 1,088 KiB
		{yamlFloor: "1088kib", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		{yamlFloor: "1087kib", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		{yamlFloor: "1089kib", floorValue: 1089 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		{yamlFloor: "1mib", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		{yamlFloor: "0", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		// an unusable floor, which no form of it escapes
		{yamlFloor: "garbage", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		{yamlFloor: "none", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		{yamlFloor: "~", floorValue: 1088 * Kib, yamlAllowance: "64mib", allowance: 64 * Mib},
		// an allowance under the floor, or unusable, reads the floor
		{yamlFloor: "4mib", floorValue: 4 * Mib, yamlAllowance: "1mib", allowance: 4 * Mib},
		{yamlFloor: "4mib", floorValue: 4 * Mib, yamlAllowance: "0", allowance: 4 * Mib},
		{yamlFloor: "4mib", floorValue: 4 * Mib, yamlAllowance: "garbage", allowance: 4 * Mib},
		{yamlFloor: "garbage", floorValue: 1088 * Kib, yamlAllowance: "garbage", allowance: 1088 * Kib},
		// none is no cap, which is above any floor
		{yamlFloor: "4mib", floorValue: 4 * Mib, yamlAllowance: "none", allowance: -1},
	} {
		c := parseProSidecarYml(fmt.Sprintf(
			"sidecar_abuse: {evs_closure_bytes_floor: %s, evs_closure_bytes_per_day: %s}",
			l.yamlFloor, l.yamlAllowance,
		))
		for _, tier := range proSidecarEveryTier {
			limits := &c.TierFor(tier).Sidecar
			if value := limits.Limit("evs_closure_bytes_floor"); value != l.floorValue {
				t.Errorf("%s floor %s reads %d", tier, l.yamlFloor, value)
			}
			if value := limits.Limit("evs_closure_bytes_per_day"); value != l.allowance {
				t.Errorf("%s allowance %s over floor %s reads %d", tier, l.yamlAllowance, l.yamlFloor, value)
			}
		}
		if value := c.SidecarAbuse.Limit("evs_closure_bytes_floor"); value != l.floorValue {
			t.Errorf("sidecar_abuse floor %s reads %d", l.yamlFloor, value)
		}
		if value := c.SidecarAbuse.Limit("evs_closure_bytes_per_day"); value != l.allowance {
			t.Errorf("sidecar_abuse allowance %s reads %d", l.yamlAllowance, value)
		}
	}

	// a value set after the file, as a network_sidecar_limit row sets one, reads no lower
	c := parseProSidecarYml("sidecar_abuse: {evs_closure_bytes_floor: 4mib, evs_closure_bytes_per_day: 64mib}")
	tightened := c.TierFor(NetworkTierFree).Sidecar.withLimit("evs_closure_bytes_per_day", 1)
	connect.AssertEqual(t, 4*Mib, tightened.Limit("evs_closure_bytes_per_day"))
	connect.AssertEqual(t, 4*Mib, tightened.Limits()["evs_closure_bytes_per_day"])
	connect.AssertEqual(t, 64*Mib, c.TierFor(NetworkTierFree).Sidecar.Limit("evs_closure_bytes_per_day"))
}

// §20.7's wait bounds are stated at 4 a second, and zero would stop erasure at the limit.
func TestProSidecarClosurePacing(t *testing.T) {
	for _, l := range []struct {
		yamlValue string
		value     int64
	}{
		{yamlValue: "4", value: 4},
		{yamlValue: "8", value: 8},
		{yamlValue: "1", value: 4},
		{yamlValue: "0", value: 4},
		{yamlValue: "none", value: 4},
		{yamlValue: "garbage", value: 4},
		{yamlValue: "~", value: 4},
	} {
		c := parseProSidecarYml(fmt.Sprintf("sidecar_abuse: {evs_closure_uploads_per_s: %s}", l.yamlValue))
		if value := c.SidecarAbuse.Limit("evs_closure_uploads_per_s"); value != l.value {
			t.Errorf("%s reads %d", l.yamlValue, value)
		}
		for _, tier := range proSidecarEveryTier {
			if value := c.TierFor(tier).Sidecar.Limit("evs_closure_uploads_per_s"); value != l.value {
				t.Errorf("%s %s reads %d", tier, l.yamlValue, value)
			}
		}
	}
}

// Owner decision 524: the two erasure rates read their sidecar_abuse: rows, a row above 60
// raising them, and read 60 for a configured 10, anything under 60, zero, none, garbage or no
// value, on every tier and as the rate key grammar reads what GET /sidecar/limits serves. No
// tier's block sets them, no row sets them, and a value set as a row sets one reads no lower.
func TestProSidecarErasureRates(t *testing.T) {
	sidecarId := connect.NewId()
	for _, rate := range []struct {
		limitKey string
		rateKey  string
	}{
		{limitKey: "evs_closure_uploads_per_min", rateKey: sidecar.QuotaRateKeyClosureUpload(sidecarId)},
		{limitKey: "evs_erasure_pushes_per_min", rateKey: sidecar.QuotaRateKeyErasurePush},
	} {
		rule, err := sidecar.ParseQuotaRateKey(rate.rateKey)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range []struct {
			yamlValue string
			value     int64
		}{
			{yamlValue: "60", value: 60},
			{yamlValue: "61", value: 61},
			{yamlValue: "120", value: 120},
			{yamlValue: "59", value: 60},
			{yamlValue: "10", value: 60},
			{yamlValue: "0", value: 60},
			{yamlValue: "none", value: 60},
			{yamlValue: "garbage", value: 60},
			{yamlValue: "~", value: 60},
		} {
			c := parseProSidecarYml(fmt.Sprintf("sidecar_abuse: {%s: %s}", rate.limitKey, l.yamlValue))
			if value := c.SidecarAbuse.Limit(rate.limitKey); value != l.value {
				t.Errorf("sidecar_abuse %s %s reads %d", rate.limitKey, l.yamlValue, value)
			}
			for _, tier := range proSidecarEveryTier {
				limits := &c.TierFor(tier).Sidecar
				if value := limits.Limit(rate.limitKey); value != l.value {
					t.Errorf("%s %s %s reads %d", tier, rate.limitKey, l.yamlValue, value)
				}
				served := &sidecar.QuotaLimits{Tier: string(tier), Limits: limits.Limits()}
				if value := rule.Limit(served); value != l.value {
					t.Errorf("%s %s %s: the grammar reads %d", tier, rate.limitKey, l.yamlValue, value)
				}
			}
		}

		c := parseProSidecarYml("sidecar_abuse: {}")
		connect.AssertEqual(t, int64(60), c.TierFor(NetworkTierFree).Sidecar.Limit(rate.limitKey))

		// a tier's block sets neither (D-QUOTA-7)
		c = parseProSidecarYml(fmt.Sprintf("free: {sidecar: {%s: 120}}\nsidecar_abuse: {%s: 90}", rate.limitKey, rate.limitKey))
		connect.AssertEqual(t, int64(90), c.TierFor(NetworkTierFree).Sidecar.Limit(rate.limitKey))

		// no row sets either, and one written to the table directly is ignored
		for _, limitValue := range []int64{120, 10, -1} {
			err := ValidateNetworkSidecarLimit(rate.limitKey, limitValue, "ops: change 1")
			if !errors.Is(err, ErrNetworkSidecarLimitRefused) {
				t.Errorf("a row setting %s to %d: %v", rate.limitKey, limitValue, err)
			}
			if usableNetworkSidecarLimitRow(rate.limitKey, limitValue) {
				t.Errorf("a direct row setting %s to %d applies", rate.limitKey, limitValue)
			}
		}
		tightened := c.TierFor(NetworkTierFree).Sidecar.withLimit(rate.limitKey, 1)
		connect.AssertEqual(t, int64(60), tightened.Limit(rate.limitKey))
	}
}

// The floor, the pacing, the two erasure rates and the retired sidecar_clients are the only keys a
// network_sidecar_limit row may not set, and the allowance is the one key held at the floor (owner
// decisions 146, 524 and 1515).
func TestProSidecarOnlyErasureAndRetiredKeysAreFixed(t *testing.T) {
	fixedLimitKeys := map[string]bool{
		"sidecar_clients":             true,
		"top_level_client_limit":      true,
		"evs_closure_bytes_floor":     true,
		"evs_closure_uploads_per_s":   true,
		"evs_closure_uploads_per_min": true,
		"evs_erasure_pushes_per_min":  true,
	}
	for i := range proSidecarLimitRows {
		row := &proSidecarLimitRows[i]
		fixed := fixedLimitKeys[row.key]
		if row.fixed != fixed {
			t.Errorf("%s fixed is %t", row.key, row.fixed)
		}
		if row.retired != (row.key == "sidecar_clients" || row.key == "top_level_client_limit") {
			t.Errorf("%s retired is %t", row.key, row.retired)
		}
		if (row.minValueKey != "") != (row.key == "evs_closure_bytes_per_day") {
			t.Errorf("%s minValueKey is %q", row.key, row.minValueKey)
		}
	}
}

// D-QUOTA-7: sidecar_abuse: is equal on every tier, and no tier's block can change it.
func TestProSidecarAbuseIsEqualOnEveryTier(t *testing.T) {
	c := parseProSidecarYml(`
free:
  sidecar:
    directory_requests_pending: 1
    evs_closure_bytes_floor: 8mib
    evs_closure_uploads_per_s: 8
    evs_unpaid_read_rate: 2mib
pro:
  sidecar:
    directory_requests_pending: 2
team:
  sidecar:
    directory_requests_pending: 3
sidecar_abuse:
  directory_requests_pending: 20
  evs_closure_bytes_floor: 4mib
  evs_closure_uploads_per_s: 4
`)
	for _, tier := range proSidecarEveryTier {
		limits := &c.TierFor(tier).Sidecar
		connect.AssertEqual(t, int64(20), limits.Limit("directory_requests_pending"))
		connect.AssertEqual(t, 4*Mib, limits.Limit("evs_closure_bytes_floor"))
		connect.AssertEqual(t, int64(4), limits.Limit("evs_closure_uploads_per_s"))
		connect.AssertEqual(t, ByteCount(0), limits.Limit("evs_unpaid_read_rate"))
	}

	// and the reverse: a quota in sidecar_abuse: sets nothing
	c = parseProSidecarYml("free: {sidecar: {storage: 1gib}}\nsidecar_abuse: {storage: 5gib}")
	connect.AssertEqual(t, 1*Gib, c.TierFor(NetworkTierFree).Sidecar.Limit("storage"))
}

// Owner decision 66, R-QUOTA-2: forwarding and sockets are unlimited, so no key may exist.
func TestProSidecarHasNoForwardingOrSocketKey(t *testing.T) {
	for i := range proSidecarLimitRows {
		limitKey := proSidecarLimitRows[i].key
		for _, word := range []string{"forward", "socket", "bridge", "port"} {
			if strings.Contains(limitKey, word) {
				t.Errorf("%s limits %s", limitKey, word)
			}
		}
	}
}

func TestProTierForTeamInheritsPro(t *testing.T) {
	c := parseProSidecarYml("team: {sidecar: {config_admissions: 5000}}\nfree: {sidecar: {config_admissions: 50}}")
	c.Pro.ConcurrentClients = 1000
	c.Pro.Data = 10 * Tib
	c.Pro.DataPeriod = 720 * time.Hour
	c.Pro.PriceMonthlyUsd = 5
	c.Pro.PriceYearlyUsd = 40
	c.Pro.HttpProxy = true
	c.Pro.HttpsProxy = true
	c.Pro.SocksProxy = true
	c.Pro.WireguardProxy = true

	tier := c.TierFor(NetworkTierTeam)
	connect.AssertEqual(t, 1000, tier.ConcurrentClients)
	connect.AssertEqual(t, 10*Tib, tier.Data)
	connect.AssertEqual(t, 720*time.Hour, tier.DataPeriod)
	connect.AssertEqual(t, true, tier.HttpProxy)
	connect.AssertEqual(t, true, tier.HttpsProxy)
	connect.AssertEqual(t, true, tier.SocksProxy)
	connect.AssertEqual(t, true, tier.WireguardProxy)
	connect.AssertEqual(t, int64(5000), tier.Sidecar.Limit("config_admissions"))
	// Team sells at its own prices, and a zero price is never sellable
	connect.AssertEqual(t, 0.0, tier.PriceMonthlyUsd)
	connect.AssertEqual(t, 0.0, tier.PriceYearlyUsd)

	// read live from Pro, and handing the tier out changes nothing of Pro's
	c.Pro.ConcurrentClients = 7
	connect.AssertEqual(t, 7, c.TierFor(NetworkTierTeam).ConcurrentClients)
	tier.ConcurrentClients = 9
	connect.AssertEqual(t, 7, c.Pro.ConcurrentClients)
	connect.AssertEqual(t, 5.0, c.Pro.PriceMonthlyUsd)
	connect.AssertEqual(t, int64(0), c.Pro.Sidecar.Limit("config_admissions"))
}

func TestProTierForOlderTiersAreTier(t *testing.T) {
	c := &ProConfig{}
	connect.AssertEqual(t, true, c.TierFor(NetworkTierFree) == c.Tier(false))
	connect.AssertEqual(t, true, c.TierFor(NetworkTierPro) == c.Tier(true))
}

func TestProTierForUnknownTierAnswersFree(t *testing.T) {
	c := parseProSidecarYml("free: {sidecar: {config_admissions: 50}}\npro: {sidecar: {config_admissions: 500}}")
	for _, tier := range []NetworkTier{"", "enterprise", "FREE", "Pro", "team "} {
		connect.AssertEqual(t, true, c.TierFor(tier) == &c.Free)
		connect.AssertEqual(t, int64(50), c.TierFor(tier).Sidecar.Limit("config_admissions"))
	}
}

// D-QUOTA-2: a missing price withholds that overage, and must never read as $0.
func TestProTeamOverageWithheldWithoutAPrice(t *testing.T) {
	for _, l := range []struct {
		yamlPrice string
		usd       float64
		priced    bool
	}{
		{yamlPrice: "3", usd: 3, priced: true},
		{yamlPrice: "0.25", usd: 0.25, priced: true},
		{yamlPrice: "~", usd: 0, priced: false},
		{yamlPrice: "0", usd: 0, priced: false},
		{yamlPrice: "0.0", usd: 0, priced: false},
		{yamlPrice: "-3", usd: 0, priced: false},
		{yamlPrice: "abc", usd: 0, priced: false},
		{yamlPrice: "none", usd: 0, priced: false},
		{yamlPrice: ".nan", usd: 0, priced: false},
		{yamlPrice: ".inf", usd: 0, priced: false},
		{yamlPrice: "[3]", usd: 0, priced: false},
	} {
		c := parseProSidecarYml(fmt.Sprintf(
			"team: {overage_usd: {transfer_tib: %s, storage_gib_month: %s}}",
			l.yamlPrice, l.yamlPrice,
		))
		for _, read := range []func() (float64, bool){
			c.Team.OverageTransferTibUsd,
			c.Team.OverageStorageGibMonthUsd,
		} {
			if usd, priced := read(); usd != l.usd || priced != l.priced {
				t.Errorf("%s reads %g, %t", l.yamlPrice, usd, priced)
			}
		}
	}

	// a key that is simply missing
	c := parseProSidecarYml("team: {overage_usd: {}}")
	_, priced := c.Team.OverageTransferTibUsd()
	connect.AssertEqual(t, false, priced)
	_, priced = c.Team.OverageStorageGibMonthUsd()
	connect.AssertEqual(t, false, priced)
	team := ProTeamConfig{}
	_, priced = team.OverageStorageGibMonthUsd()
	connect.AssertEqual(t, false, priced)
}

// None of team:'s amounts means anything as `none`, and a garbage one reads zero.
func TestProTeamAmountsReadZeroWhenUnusable(t *testing.T) {
	for _, yamlValue := range []string{"abc", "none", "~", "-5", "[1]", "{a: 1}", "1.5"} {
		c := parseProSidecarYml(fmt.Sprintf(
			"team: {included_seats: %s, storage_overage_max: %s, credit_line: %s, seat_quotas: %s, price_usd: {seats_year: %s, seat_year: %s}}",
			yamlValue, yamlValue, yamlValue, yamlValue, yamlValue, yamlValue,
		))
		connect.AssertEqual(t, 0, len(c.Team.SeatQuotas))
		if yamlValue != "1.5" {
			connect.AssertEqual(t, 0.0, c.Team.PriceBaseYearUsd)
			connect.AssertEqual(t, 0.0, c.Team.PriceSeatYearUsd)
		}
		connect.AssertEqual(t, int64(0), c.Team.IncludedSeats)
		connect.AssertEqual(t, ByteCount(0), c.Team.StorageOverageMax)
		connect.AssertEqual(t, ByteCount(0), c.Team.CreditLine)
	}
}

func TestTestingSetEnforceSidecarLimits(t *testing.T) {
	c := Pro()
	enforced := c.EnforceSidecarLimits
	restore := Testing_SetEnforceSidecarLimits(!enforced)
	connect.AssertEqual(t, !enforced, c.EnforceSidecarLimits)
	restore()
	connect.AssertEqual(t, enforced, c.EnforceSidecarLimits)
}

func TestTestingSetSidecarLimits(t *testing.T) {
	c := Pro()
	freeLimits := c.Free.Sidecar
	freeAdmissions := freeLimits.Limit("config_admissions")
	proAdmissions := c.TierFor(NetworkTierPro).Sidecar.Limit("config_admissions")
	teamAdmissions := c.TierFor(NetworkTierTeam).Sidecar.Limit("config_admissions")
	pending := c.SidecarAbuse.Limit("directory_requests_pending")
	readRate := c.EvsUnpaidReadRate

	restoreTier := Testing_SetSidecarLimits(NetworkTierPro, map[string]int64{"config_admissions": 3})
	connect.AssertEqual(t, int64(3), c.TierFor(NetworkTierPro).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, freeAdmissions, c.TierFor(NetworkTierFree).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, teamAdmissions, c.TierFor(NetworkTierTeam).Sidecar.Limit("config_admissions"))

	restoreTeam := Testing_SetSidecarLimits(NetworkTierTeam, map[string]int64{"config_admissions": 4})
	connect.AssertEqual(t, int64(4), c.TierFor(NetworkTierTeam).Sidecar.Limit("config_admissions"))

	restoreFree := Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"config_admissions": 2})
	connect.AssertEqual(t, int64(2), c.TierFor(NetworkTierFree).Sidecar.Limit("config_admissions"))
	// a change is a copy: limits already handed out keep their values
	connect.AssertEqual(t, freeAdmissions, freeLimits.Limit("config_admissions"))

	// a retired key takes a test's number no more than a file's
	restoreRetired := Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"sidecar_clients": 2})
	connect.AssertEqual(t, int64(-1), c.TierFor(NetworkTierFree).Sidecar.Limit("sidecar_clients"))
	restoreRetired()

	restoreShared := Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{
		"directory_requests_pending": 7,
		"evs_unpaid_read_rate":       9,
	})
	for _, tier := range proSidecarEveryTier {
		connect.AssertEqual(t, int64(7), c.TierFor(tier).Sidecar.Limit("directory_requests_pending"))
		connect.AssertEqual(t, int64(9), c.TierFor(tier).Sidecar.Limit("evs_unpaid_read_rate"))
	}
	connect.AssertEqual(t, int64(7), c.SidecarAbuse.Limit("directory_requests_pending"))
	connect.AssertEqual(t, ByteCount(9), c.EvsUnpaidReadRate)

	restoreShared()
	restoreFree()
	restoreTeam()
	restoreTier()
	connect.AssertEqual(t, freeAdmissions, c.TierFor(NetworkTierFree).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, proAdmissions, c.TierFor(NetworkTierPro).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, teamAdmissions, c.TierFor(NetworkTierTeam).Sidecar.Limit("config_admissions"))
	connect.AssertEqual(t, pending, c.SidecarAbuse.Limit("directory_requests_pending"))
	connect.AssertEqual(t, readRate, c.EvsUnpaidReadRate)
}

func TestTestingSetSidecarLimitsRefusesAnUnknownKey(t *testing.T) {
	panicValue := func() (panicValue any) {
		defer func() { panicValue = recover() }()
		Testing_SetSidecarLimits(NetworkTierFree, map[string]int64{"no_such_limit": 1})()
		return nil
	}()
	connect.AssertEqual(t, true, panicValue != nil)
}

// Skips a test that asserts the configured product spec's sidecar and Team
// lines where this environment has no pro.yml (see TestProAbsent).
func skipWithoutProYml(t testing.TB) {
	if Pro().MaxConcurrentClients(true) == 0 {
		t.Skip("pro.yml is not present in this environment; see TestProAbsent")
	}
}

// What a closed plan_limits lifts, key by key (owner decision 1496): what a plan counts or includes, and none of the
// guards against abuse, of the rates our servers take, or of what goes out as internet mail. `storage` keeps its
// reading, which says where a network stores too. A new tier key takes its side here.
func TestPlanLimitsLiftedKeys(t *testing.T) {
	lifted := map[string]int64{
		"dns_entries": -1, "tls_endpoints": -1, "config_admissions": -1, "evs_drops_per_day": -1, "acl_rules": -1,
		"mail_burners_active": -1, "mail_burner_creates_per_day": -1,
		"acl_groups": 1, "acl_requests": 1, "acl_approvers_two": 1, "acl_network_shares": 1,
	}
	kept := map[string]bool{
		"storage": true, "sidecar_clients": true, "top_level_client_limit": true, "store_weight": true,
		"config_statements_per_min": true, "config_statements_burst": true, "config_statements_per_day": true,
		"config_bases_per_min": true, "config_bases_per_day": true,
		"smtp_connections_per_day": true, "smtp_bytes_per_day": true, "smtp_recipients_per_message": true,
		"smtp_recipients_per_day": true, "smtp_message_bytes": true, "smtp_burst": true, "smtp_burst_window": true,
		"smtp_concurrent_connections": true, "mail_inbound_message_bytes": true,
		"tls_endpoint_concurrent": true, "tls_endpoint_new_per_s": true, "tls_endpoint_mbit_per_s": true,
	}
	limits := ProSidecarLimits{}
	for index := range proSidecarLimitRows {
		limits = limits.withLimit(proSidecarLimitRows[index].key, 0)
	}
	open := limits.lifted()
	for index := range proSidecarLimitRows {
		row := &proSidecarLimitRows[index]
		want, ok := lifted[row.key]
		switch {
		case ok:
			if got := open.Limit(row.key); got != want {
				t.Errorf("%s reads %d while plan_limits is closed, want %d", row.key, got, want)
			}
		case open.Limit(row.key) != limits.Limit(row.key):
			t.Errorf("%s is lifted while plan_limits is closed", row.key)
		case row.block == proSidecarBlockTier && !kept[row.key]:
			t.Errorf("%s is on neither side: say here whether a closed plan_limits lifts it", row.key)
		}
	}
	if limits.Limit("dns_entries") != 0 {
		t.Error("the tier's own limits changed")
	}
}
