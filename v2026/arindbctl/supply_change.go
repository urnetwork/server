package main

// The supply-change command: how much a new ARIN database changes the address
// space the database in force classifies, for the release runner's supply
// gate (the build repository's all/ip-databases.zsh). Risk removes a provider
// from every bucket and always follows the latest database, so the canary
// (ARINDB.md, "Dual-database canary") cannot fall back from a release that
// marks providers' addresses risky; only a corrected release repairs it. The
// gate measures the new build before it is published instead.
//
// Raw provider addresses are never stored (server ip.go, ClientIpHash), so
// the measure is address space, not providers. Two classes are measured in
// each address family:
//
//	risk     the space the database in force marks risky, and the space the
//	         new build marks risky that it does not
//	quality  the space the database in force marks quality-verified, and the
//	         space of it the new build no longer verifies
//
// Each class's change is the changed space over the space in force, and the
// command reports the largest of the four. IPv4 counts addresses; IPv6 counts
// /64 networks, a longer prefix counting its share of one. Space with no
// record is neither risky nor quality-verified, as at runtime (server
// ArinInfo.QualityVerified).
//
// The database in force is the file a process of the environment opens now:
// the runtime resolver over --previous-config and --previous-env, as update's
// copy-forward resolves it, or a file named by --previous-database. Without
// one nothing is compared and the change is 0. The command prints one JSON
// document and publishes nothing.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/netip"
	"slices"
	"strings"

	mmdb "github.com/oschwald/maxminddb-golang/v2"

	"github.com/urnetwork/server/v2026"
)

// The version of the document supply-change prints.
const supplyChangeVersion = 1

// The newly risky sources the document names, largest first.
const supplyChangeSourceCount = 5

// The record fields the measure reads (ARINDB.md, "Output and provenance").
type supplyChangeRecord struct {
	Risk                 bool     `maxminddb:"risk"`
	NonQuality           bool     `maxminddb:"non_quality"`
	ClassifierVersion    uint32   `maxminddb:"classifier_version"`
	QualityPolicyVersion uint32   `maxminddb:"quality_policy_version"`
	QualityState         string   `maxminddb:"quality_state"`
	AddressRiskSourceIDs []string `maxminddb:"address_risk_source_ids"`
	NetworkRisk          bool     `maxminddb:"network_risk"`
	GeographicRisk       bool     `maxminddb:"geographic_risk"`
}

// As server ArinInfo.QualityVerified, for a record of the database.
func (self *supplyChangeRecord) qualityVerified() bool {
	return self.ClassifierVersion == 1 && self.QualityPolicyVersion == 2 && self.QualityState == "subscriber" && !self.NonQuality && !self.Risk
}

// The source a newly risky record is attributed to: its address-risk sources,
// else the kind of rule that marked it.
func (self *supplyChangeRecord) riskSource() string {
	switch {
	case 0 < len(self.AddressRiskSourceIDs):
		ids := slices.Clone(self.AddressRiskSourceIDs)
		slices.Sort(ids)
		return strings.Join(slices.Compact(ids), "+")
	case self.NetworkRisk:
		return "network-risk"
	case self.GeographicRisk:
		return "geographic-risk"
	default:
		return "other-risk"
	}
}

// Address space in each family: IPv4 addresses and IPv6 /64 networks.
type supplyChangeSpace struct {
	ipv4 float64
	ipv6 float64
}

func supplyChangeSpaceOf(prefix netip.Prefix) supplyChangeSpace {
	if prefix.Addr().Is4() {
		return supplyChangeSpace{ipv4: math.Ldexp(1, 32-prefix.Bits())}
	}
	return supplyChangeSpace{ipv6: math.Ldexp(1, 64-prefix.Bits())}
}

func (self *supplyChangeSpace) add(space supplyChangeSpace) {
	self.ipv4 += space.ipv4
	self.ipv6 += space.ipv6
}

func (self supplyChangeSpace) minus(space supplyChangeSpace) supplyChangeSpace {
	return supplyChangeSpace{ipv4: self.ipv4 - space.ipv4, ipv6: self.ipv6 - space.ipv6}
}

type SupplyChangeFamily struct {
	// the class's space in the database in force
	Previous float64 `json:"previous"`
	// the space the new build adds to risk, or takes from quality
	Changed float64 `json:"changed"`
	// Changed over Previous; 1 when Previous is empty and Changed is not
	Change float64 `json:"change"`
}

func newSupplyChangeFamily(previous float64, changed float64) SupplyChangeFamily {
	family := SupplyChangeFamily{Previous: previous, Changed: changed}
	switch {
	case 0 < previous:
		family.Change = changed / previous
	case 0 < changed:
		family.Change = 1
	}
	return family
}

type SupplyChangeClass struct {
	Ipv4 SupplyChangeFamily `json:"ipv4"`
	Ipv6 SupplyChangeFamily `json:"ipv6"`
}

type SupplyChangeSource struct {
	Source string  `json:"source"`
	Ipv4   float64 `json:"ipv4"`
	Ipv6   float64 `json:"ipv6"`
}

type SupplyChangeDatabase struct {
	Path       string `json:"path"`
	BuildEpoch int64  `json:"build_epoch"`
}

// The document supply-change prints.
type SupplyChangeReport struct {
	Version  int                   `json:"version"`
	Database SupplyChangeDatabase  `json:"database"`
	Previous *SupplyChangeDatabase `json:"previous"`
	Risk     SupplyChangeClass     `json:"risk"`
	Quality  SupplyChangeClass     `json:"quality"`
	// the largest of the four changes, and which one it is ("risk ipv4")
	Change  float64 `json:"change"`
	Largest string  `json:"largest"`
	// where the newly risky space comes from, largest first
	Sources []SupplyChangeSource `json:"sources"`
	// one line for the release message
	Summary string `json:"summary"`
}

func runSupplyChange(args []string, output io.Writer) error {
	flags := flag.NewFlagSet("arindbctl supply-change", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	database := flags.String("database", "", "the new arin.mmdb")
	configRoot := flags.String("previous-config", "", "config root whose selected arindb/arin.mmdb is the database in force")
	env := flags.String("previous-env", "", "environment whose resource selection --previous-config follows")
	previousDatabase := flags.String("previous-database", "", "the database in force, named instead of resolved")
	if err := flags.Parse(args); err != nil {
		return err
	}
	switch {
	case flags.NArg() != 0 || *database == "":
		return errors.New("supply-change requires database and accepts no positional arguments")
	case *previousDatabase != "" && (*configRoot != "" || *env != ""):
		return errors.New("previous-database names the database in force itself; it cannot be combined with previous-config")
	case *previousDatabase == "" && (*configRoot == "" || *env == ""):
		return errors.New("supply-change requires previous-config and previous-env, or previous-database")
	}
	previous := *previousDatabase
	if previous == "" {
		paths, err := server.ResolveResourcePaths(*configRoot, *env, "arindb/arin.mmdb")
		switch {
		case errors.Is(err, server.ErrResourceNotFound):
			// nothing is in force, so nothing is compared
		case err != nil:
			return fmt.Errorf("resolve the database in force: %w", err)
		default:
			previous = paths[0]
		}
	}
	report, err := measureSupplyChange(previous, *database)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	return encoder.Encode(report)
}

// An ARIN database opened for the measure, with its records decoded once.
type supplyChangeReader struct {
	reader  *mmdb.Reader
	records map[uintptr]*supplyChangeRecord
}

func openSupplyChangeReader(path string) (*supplyChangeReader, error) {
	reader, err := mmdb.Open(path)
	if err != nil {
		return nil, err
	}
	if reader.Metadata.DatabaseType != "urnetwork arindb" {
		reader.Close()
		return nil, fmt.Errorf("%s is a %q database, not an urnetwork arindb", path, reader.Metadata.DatabaseType)
	}
	return &supplyChangeReader{reader: reader, records: map[uintptr]*supplyChangeRecord{}}, nil
}

func (self *supplyChangeReader) record(result mmdb.Result) (*supplyChangeRecord, error) {
	offset := result.Offset()
	if record, ok := self.records[offset]; ok {
		return record, nil
	}
	record := &supplyChangeRecord{}
	if err := result.Decode(record); err != nil {
		return nil, fmt.Errorf("decode %s: %w", result.Prefix(), err)
	}
	self.records[offset] = record
	return record, nil
}

// Visits every network of the database with its record, until visit fails.
func (self *supplyChangeReader) networks(visit func(netip.Prefix, *supplyChangeRecord) error) error {
	for result := range self.reader.Networks() {
		if err := result.Err(); err != nil {
			return err
		}
		record, err := self.record(result)
		if err != nil {
			return err
		}
		if err := visit(result.Prefix(), record); err != nil {
			return err
		}
	}
	return nil
}

// Visits the pieces of this database's networks that lie within prefix, each
// with its record, and returns the space of prefix no record covers.
func (self *supplyChangeReader) within(prefix netip.Prefix, visit func(supplyChangeSpace, *supplyChangeRecord)) (supplyChangeSpace, error) {
	uncovered := supplyChangeSpaceOf(prefix)
	for result := range self.reader.NetworksWithin(prefix) {
		if err := result.Err(); err != nil {
			return supplyChangeSpace{}, err
		}
		record, err := self.record(result)
		if err != nil {
			return supplyChangeSpace{}, err
		}
		piece := result.Prefix()
		// a network that contains prefix is visited as prefix itself
		if piece.Bits() < prefix.Bits() {
			piece = prefix
		}
		space := supplyChangeSpaceOf(piece)
		uncovered = uncovered.minus(space)
		visit(space, record)
	}
	return uncovered, nil
}

// Measures databasePath against previousPath, exactly over the overlay of the
// two trees: each newly risky network of the new build is split along the
// previous database's networks within it, and each quality-verified network of
// the previous database along the new build's. An empty previousPath compares
// nothing.
func measureSupplyChange(previousPath string, databasePath string) (*SupplyChangeReport, error) {
	database, err := openSupplyChangeReader(databasePath)
	if err != nil {
		return nil, fmt.Errorf("open the new database: %w", err)
	}
	defer database.reader.Close()
	report := &SupplyChangeReport{
		Version:  supplyChangeVersion,
		Database: SupplyChangeDatabase{Path: databasePath, BuildEpoch: int64(database.reader.Metadata.BuildEpoch)},
		Sources:  []SupplyChangeSource{},
	}
	if previousPath == "" {
		report.Summary = "no database is in force, so nothing is compared"
		return report, nil
	}
	previous, err := openSupplyChangeReader(previousPath)
	if err != nil {
		return nil, fmt.Errorf("open the database in force: %w", err)
	}
	defer previous.reader.Close()
	report.Previous = &SupplyChangeDatabase{Path: previousPath, BuildEpoch: int64(previous.reader.Metadata.BuildEpoch)}

	var previousRisk, previousQuality, addedRisk, removedQuality supplyChangeSpace
	sources := map[string]*supplyChangeSpace{}
	// risk the new build adds, by source
	err = database.networks(func(prefix netip.Prefix, record *supplyChangeRecord) error {
		if !record.Risk {
			return nil
		}
		added := supplyChangeSpace{}
		uncovered, err := previous.within(prefix, func(space supplyChangeSpace, old *supplyChangeRecord) {
			if !old.Risk {
				added.add(space)
			}
		})
		if err != nil {
			return err
		}
		added.add(uncovered)
		if added.ipv4 <= 0 && added.ipv6 <= 0 {
			return nil
		}
		addedRisk.add(added)
		source := record.riskSource()
		if sources[source] == nil {
			sources[source] = &supplyChangeSpace{}
		}
		sources[source].add(added)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the new database: %w", err)
	}
	// the space in force, and the quality the new build takes away
	err = previous.networks(func(prefix netip.Prefix, record *supplyChangeRecord) error {
		if record.Risk {
			previousRisk.add(supplyChangeSpaceOf(prefix))
		}
		if !record.qualityVerified() {
			return nil
		}
		previousQuality.add(supplyChangeSpaceOf(prefix))
		uncovered, err := database.within(prefix, func(space supplyChangeSpace, latest *supplyChangeRecord) {
			if !latest.qualityVerified() {
				removedQuality.add(space)
			}
		})
		if err != nil {
			return err
		}
		removedQuality.add(uncovered)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the database in force: %w", err)
	}

	report.Risk = SupplyChangeClass{
		Ipv4: newSupplyChangeFamily(previousRisk.ipv4, addedRisk.ipv4),
		Ipv6: newSupplyChangeFamily(previousRisk.ipv6, addedRisk.ipv6),
	}
	report.Quality = SupplyChangeClass{
		Ipv4: newSupplyChangeFamily(previousQuality.ipv4, removedQuality.ipv4),
		Ipv6: newSupplyChangeFamily(previousQuality.ipv6, removedQuality.ipv6),
	}
	for _, c := range []struct {
		name   string
		family SupplyChangeFamily
	}{
		{"risk ipv4", report.Risk.Ipv4},
		{"risk ipv6", report.Risk.Ipv6},
		{"quality ipv4", report.Quality.Ipv4},
		{"quality ipv6", report.Quality.Ipv6},
	} {
		if report.Largest == "" || report.Change < c.family.Change {
			report.Change = c.family.Change
			report.Largest = c.name
		}
	}
	for source, space := range sources {
		report.Sources = append(report.Sources, SupplyChangeSource{Source: source, Ipv4: space.ipv4, Ipv6: space.ipv6})
	}
	slices.SortFunc(report.Sources, func(a SupplyChangeSource, b SupplyChangeSource) int {
		switch {
		case a.Ipv4 != b.Ipv4:
			return compareDescending(a.Ipv4, b.Ipv4)
		case a.Ipv6 != b.Ipv6:
			return compareDescending(a.Ipv6, b.Ipv6)
		default:
			return strings.Compare(a.Source, b.Source)
		}
	})
	if supplyChangeSourceCount < len(report.Sources) {
		report.Sources = report.Sources[:supplyChangeSourceCount]
	}
	report.Summary = supplyChangeSummary(report)
	return report, nil
}

func compareDescending(a float64, b float64) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	default:
		return 0
	}
}

func supplyChangePercent(change float64) string {
	return fmt.Sprintf("%.2f%%", 100*change)
}

// One line for the release message: each class's change in both families,
// then the largest sources of newly risky space.
func supplyChangeSummary(report *SupplyChangeReport) string {
	var summary strings.Builder
	fmt.Fprintf(&summary, "risky space +%s IPv4 (%.0f new of %.0f addresses), +%s IPv6 (%.4g new of %.4g /64s); quality-verified space -%s IPv4 (%.0f of %.0f addresses), -%s IPv6 (%.4g of %.4g /64s)",
		supplyChangePercent(report.Risk.Ipv4.Change), report.Risk.Ipv4.Changed, report.Risk.Ipv4.Previous,
		supplyChangePercent(report.Risk.Ipv6.Change), report.Risk.Ipv6.Changed, report.Risk.Ipv6.Previous,
		supplyChangePercent(report.Quality.Ipv4.Change), report.Quality.Ipv4.Changed, report.Quality.Ipv4.Previous,
		supplyChangePercent(report.Quality.Ipv6.Change), report.Quality.Ipv6.Changed, report.Quality.Ipv6.Previous)
	if 0 < len(report.Sources) {
		names := []string{}
		for _, source := range report.Sources {
			names = append(names, fmt.Sprintf("%s %.0f IPv4 %.4g IPv6", source.Source, source.Ipv4, source.Ipv6))
		}
		fmt.Fprintf(&summary, "; newly risky by source: %s", strings.Join(names, ", "))
	}
	return summary.String()
}
