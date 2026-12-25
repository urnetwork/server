package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
)

// One network of a synthetic ARIN database and its classification.
type testSupplyChangeNetwork struct {
	cidr    string
	state   string
	risk    bool
	sources []string
}

// An ARIN-shaped database holding networks, written to a temporary file.
func writeTestSupplyChangeDatabase(t *testing.T, epoch int64, networks ...testSupplyChangeNetwork) string {
	t.Helper()
	writer, err := mmdbwriter.New(mmdbwriter.Options{
		BuildEpoch: epoch, DatabaseType: "urnetwork arindb", IncludeReservedNetworks: true, RecordSize: 32,
		Description: map[string]string{"en": "synthetic supply change"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, network := range networks {
		_, prefix, err := net.ParseCIDR(network.cidr)
		if err != nil {
			t.Fatal(err)
		}
		record := mmdbtype.Map{
			"classifier_version": mmdbtype.Uint32(1), "quality_policy_version": mmdbtype.Uint32(2),
			"quality_state": mmdbtype.String(network.state), "non_quality": mmdbtype.Bool(network.state != "subscriber"),
			"risk": mmdbtype.Bool(network.risk),
		}
		if 0 < len(network.sources) {
			sources := mmdbtype.Slice{}
			for _, source := range network.sources {
				sources = append(sources, mmdbtype.String(source))
			}
			record["address_risk_source_ids"] = sources
		}
		if err := writer.Insert(prefix, record); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if _, err := writer.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "arin.mmdb")
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// The database in force for the measure tests:
//   - 10.0.0.0/9 and 10.128.0.0/11 risky: 10485760 IPv4 addresses;
//   - 20.0.0.0/8 quality-verified subscriber space;
//   - 30.0.0.0/9 risky and 30.128.0.0/10 clean, 30.192.0.0/10 without a record;
//   - 2001:db8:1::/48 risky: 65536 /64s;
//   - 2001:db8:2::/48 quality-verified.
func testSupplyChangePrevious(t *testing.T) string {
	return writeTestSupplyChangeDatabase(t, testPreviousOldEpoch,
		testSupplyChangeNetwork{cidr: "10.0.0.0/9", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "10.128.0.0/11", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "20.0.0.0/8", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "30.0.0.0/9", state: "excluded", risk: true, sources: []string{"pia-servers"}},
		testSupplyChangeNetwork{cidr: "30.128.0.0/10", state: "unknown"},
		testSupplyChangeNetwork{cidr: "2001:db8:1::/48", state: "excluded", risk: true, sources: []string{"pia-servers"}},
		testSupplyChangeNetwork{cidr: "2001:db8:2::/48", state: "subscriber"},
	)
}

func requireSupplyChangeFamily(t *testing.T, name string, got SupplyChangeFamily, previous float64, changed float64, change float64) {
	t.Helper()
	if got.Previous != previous || got.Changed != changed || got.Change != change {
		t.Errorf("%s = %+v, want previous %v changed %v change %v", name, got, previous, changed, change)
	}
}

// A build that marks a tenth of the risky space in force anew, part of it
// from a relay geofeed over subscriber space, and splits networks
// differently from the database in force, is measured exactly over the
// overlay of both trees: only the space that was not risky counts, space
// without a record counts as clean, and quality lost to risk counts as lost.
func TestSupplyChangeMeasuresNewlyRiskySpaceOverTheOverlay(t *testing.T) {
	previous := testSupplyChangePrevious(t)
	database := writeTestSupplyChangeDatabase(t, testPreviousNewEpoch,
		testSupplyChangeNetwork{cidr: "10.0.0.0/9", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "10.128.0.0/11", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		// 2^20 of the subscriber space, newly risky from the geofeed
		testSupplyChangeNetwork{cidr: "20.0.0.0/12", state: "subscriber", risk: true, sources: []string{"cloudflare-warp"}},
		testSupplyChangeNetwork{cidr: "20.16.0.0/12", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.32.0.0/11", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.64.0.0/10", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.128.0.0/9", state: "subscriber"},
		// one coarse network over the finer networks in force: only its
		// clean 30.128.0.0/10 and its unrecorded 30.192.0.0/10 are new
		testSupplyChangeNetwork{cidr: "30.0.0.0/8", state: "excluded", risk: true, sources: []string{"pia-servers", "cloudflare-warp"}},
		testSupplyChangeNetwork{cidr: "2001:db8:1::/48", state: "excluded", risk: true, sources: []string{"pia-servers"}},
		// three quarters of the verified IPv6 space lose their subscriber state
		testSupplyChangeNetwork{cidr: "2001:db8:2::/50", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "2001:db8:2:4000::/50", state: "unknown"},
		testSupplyChangeNetwork{cidr: "2001:db8:2:8000::/49", state: "unknown"},
	)
	report, err := measureSupplyChange(previous, database)
	if err != nil {
		t.Fatal(err)
	}
	if report.Version != supplyChangeVersion || report.Previous == nil || report.Previous.Path != previous || report.Previous.BuildEpoch != testPreviousOldEpoch || report.Database.BuildEpoch != testPreviousNewEpoch {
		t.Fatalf("report identifies %+v and %+v", report.Previous, report.Database)
	}
	// 2^20 from 20.0.0.0/12 and 2^23 from the second half of 30.0.0.0/8, of
	// 10485760 + 2^23 risky addresses in force
	requireSupplyChangeFamily(t, "risk ipv4", report.Risk.Ipv4, 10485760+8388608, 1048576+8388608, 0.5)
	requireSupplyChangeFamily(t, "risk ipv6", report.Risk.Ipv6, 65536, 0, 0)
	requireSupplyChangeFamily(t, "quality ipv4", report.Quality.Ipv4, 16777216, 1048576, 0.0625)
	requireSupplyChangeFamily(t, "quality ipv6", report.Quality.Ipv6, 65536, 49152, 0.75)
	if report.Largest != "quality ipv6" || report.Change != 0.75 {
		t.Errorf("largest change %q %v, want quality ipv6 0.75", report.Largest, report.Change)
	}
	if len(report.Sources) != 2 ||
		report.Sources[0] != (SupplyChangeSource{Source: "cloudflare-warp+pia-servers", Ipv4: 8388608}) ||
		report.Sources[1] != (SupplyChangeSource{Source: "cloudflare-warp", Ipv4: 1048576}) {
		t.Errorf("sources %+v", report.Sources)
	}
	for _, want := range []string{"risky space +50.00% IPv4 (9437184 new of 18874368 addresses)", "quality-verified space -6.25% IPv4", "-75.00% IPv6", "newly risky by source: cloudflare-warp+pia-servers 8388608 IPv4"} {
		if !strings.Contains(report.Summary, want) {
			t.Errorf("summary %q lacks %q", report.Summary, want)
		}
	}
}

// A tenth of the risky space in force, newly marked, reads as a change of
// exactly 0.1; an unchanged classification reads as 0 although the build
// splits its networks differently.
func TestSupplyChangeOfATenthAndOfNone(t *testing.T) {
	previous := writeTestSupplyChangeDatabase(t, testPreviousOldEpoch,
		testSupplyChangeNetwork{cidr: "10.0.0.0/9", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "10.128.0.0/11", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "20.0.0.0/8", state: "subscriber"},
	)
	tenth := writeTestSupplyChangeDatabase(t, testPreviousNewEpoch,
		testSupplyChangeNetwork{cidr: "10.0.0.0/9", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "10.128.0.0/11", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "20.0.0.0/12", state: "subscriber", risk: true, sources: []string{"cloudflare-warp"}},
		testSupplyChangeNetwork{cidr: "20.16.0.0/12", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.32.0.0/11", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.64.0.0/10", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.128.0.0/9", state: "subscriber"},
	)
	report, err := measureSupplyChange(previous, tenth)
	if err != nil {
		t.Fatal(err)
	}
	requireSupplyChangeFamily(t, "risk ipv4", report.Risk.Ipv4, 10485760, 1048576, 0.1)
	if report.Largest != "risk ipv4" || report.Change != 0.1 {
		t.Errorf("largest change %q %v, want risk ipv4 0.1", report.Largest, report.Change)
	}
	resplit := writeTestSupplyChangeDatabase(t, testPreviousNewEpoch,
		testSupplyChangeNetwork{cidr: "10.0.0.0/10", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "10.64.0.0/10", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "10.128.0.0/11", state: "excluded", risk: true, sources: []string{"tor-exit-addresses"}},
		testSupplyChangeNetwork{cidr: "20.0.0.0/9", state: "subscriber"},
		testSupplyChangeNetwork{cidr: "20.128.0.0/9", state: "subscriber"},
	)
	report, err = measureSupplyChange(previous, resplit)
	if err != nil {
		t.Fatal(err)
	}
	if report.Change != 0 || report.Risk.Ipv4.Changed != 0 || report.Quality.Ipv4.Changed != 0 || len(report.Sources) != 0 {
		t.Errorf("a resplit unchanged classification reads %+v", report)
	}
}

// The command resolves the database in force exactly as a process of the
// environment opens it, the newest release directory, and prints one
// document; without a database in force nothing is compared.
func TestSupplyChangeCommandResolvesTheDatabaseInForce(t *testing.T) {
	root := t.TempDir()
	older := writeTestSupplyChangeDatabase(t, testPreviousOldEpoch-86400,
		testSupplyChangeNetwork{cidr: "20.0.0.0/8", state: "subscriber", risk: true, sources: []string{"cloudflare-warp"}},
	)
	selected := testSupplyChangePrevious(t)
	for version, source := range map[string]string{"1.0.0": older, "1.1.0": selected} {
		content, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		writeTestPreviousRelease(t, filepath.Join(root, "all", "arindb", version), content, nil)
	}
	database := writeTestSupplyChangeDatabase(t, testPreviousNewEpoch,
		testSupplyChangeNetwork{cidr: "10.0.0.0/8", state: "excluded", risk: true, sources: []string{"spamhaus-drop-v4"}},
	)
	var out bytes.Buffer
	if err := runCommand(context.Background(), []string{"supply-change", "--database", database, "--previous-config", root, "--previous-env", "main"}, &out); err != nil {
		t.Fatal(err)
	}
	var report SupplyChangeReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if report.Previous == nil || report.Previous.Path != filepath.Join(root, "all", "arindb", "1.1.0", "arin.mmdb") || report.Previous.BuildEpoch != testPreviousOldEpoch {
		t.Fatalf("database in force %+v, want the newest release's", report.Previous)
	}
	// 10.0.0.0/9 and 10.128.0.0/11 were risky; the rest of 10.0.0.0/8 is new
	requireSupplyChangeFamily(t, "risk ipv4", report.Risk.Ipv4, 10485760+8388608, 16777216-10485760, (16777216.0-10485760.0)/(10485760.0+8388608.0))
	if report.Sources[0].Source != "spamhaus-drop-v4" {
		t.Errorf("sources %+v", report.Sources)
	}

	out.Reset()
	if err := runCommand(context.Background(), []string{"supply-change", "--database", database, "--previous-config", t.TempDir(), "--previous-env", "main"}, &out); err != nil {
		t.Fatal(err)
	}
	report = SupplyChangeReport{}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Previous != nil || report.Change != 0 || !strings.Contains(report.Summary, "no database is in force") {
		t.Errorf("without a database in force: %s", out.String())
	}

	out.Reset()
	if err := runCommand(context.Background(), []string{"supply-change", "--database", database, "--previous-database", selected}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"build_epoch": `) || !strings.Contains(out.String(), selected) {
		t.Errorf("a named database in force is not measured: %s", out.String())
	}
}

// A database that is not an ARIN database, in either place, fails the
// command rather than reading as no change, and the flags must name both
// databases one way.
func TestSupplyChangeRefusesWhatItCannotMeasure(t *testing.T) {
	database := testSupplyChangePrevious(t)
	geo := filepath.Join(t.TempDir(), "geolite2.mmdb")
	if err := os.WriteFile(geo, testGeoDatabase(t), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--database", geo, "--previous-database", database},
		{"--database", database, "--previous-database", geo},
		{"--database", filepath.Join(t.TempDir(), "missing.mmdb"), "--previous-database", database},
		{"--previous-database", database},
		{"--database", database},
		{"--database", database, "--previous-config", t.TempDir()},
		{"--database", database, "--previous-database", database, "--previous-config", t.TempDir(), "--previous-env", "main"},
		{"--database", database, "--previous-database", database, "extra"},
	} {
		var out bytes.Buffer
		if err := runCommand(context.Background(), append([]string{"supply-change"}, args...), &out); err == nil {
			t.Errorf("supply-change %v succeeded: %s", args, out.String())
		}
	}
}
