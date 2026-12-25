// The daily offline review of the public Featured list (§43.14). The release
// job supplies today's default-branch inventory and the release scanners'
// reports for the pinned tree. This command never reads a member's imports,
// signs a policy, fetches a repository, or executes any file in an inventory.
package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/urnetwork/sidecar"
)

// The command's registration.
func init() {
	registerSidecarctlCommand(&sidecarctlCommand{
		words:   "compute policy review-skills",
		usage:   "< <daily scan reports>",
		summary: "Compare the default branches with the release's Featured pins and queue public changes for review.",
		run:     runComputePolicyReviewSkills,
	})
}

// A bad input never identifies a file, a path, or a value in diagnostics.
var errFeaturedScan = errors.New("incomplete or invalid daily Featured review")

// The canonical leaf format used by the installed reader, with paths
// relative to the exact revision. No repository bytes need be executed.
type featuredLeaf struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Sha256 string `json:"sha256"`
}

// The authenticated release job supplies both independent scanner results.
// Each is bound to this pin, date and input tree. Results never change a
// release pin or an installed skill.
type featuredFinding struct {
	Scanner    string `json:"scanner"`
	Version    string `json:"version"`
	Date       string `json:"date"`
	Commit     string `json:"commit"`
	TreeSha256 string `json:"tree_sha256"`
	Security   bool   `json:"security"`
}

// Public evidence, one row for each repository, even a repository that has
// since disappeared. A disappeared branch still requires both pin scans.
type featuredObservation struct {
	Name          string            `json:"name"`
	Repository    string            `json:"repository"`
	Date          string            `json:"date"`
	Pinned        []featuredLeaf    `json:"pinned"`
	Scans         []featuredFinding `json:"scans"`
	DefaultCommit string            `json:"default_commit"`
	Current       []featuredLeaf    `json:"current"`
	Signals       []string          `json:"signals"`
}

// The queue contains just the public paths, hashes, changed default-branch
// commit and a suggested category. A maintainer reviews evidence and writes
// the actual explanation and advice through the separate signing pipeline.
type featuredReviewItem struct {
	Name           string   `json:"name"`
	Pin            string   `json:"pin"`
	Date           string   `json:"date"`
	DefaultCommit  string   `json:"default_commit"`
	Changed        []string `json:"changed"`
	LicenceChanged bool     `json:"licence_changed"`
	Reason         string   `json:"reason,omitempty"`
}

// Reads the daily scan reports on standard input and prints what a maintainer has to review.
func runComputePolicyReviewSkills(args []string, out io.Writer) error {
	if len(args) != 0 {
		return sidecarctlUsageErrorf("review-skills reads the public scan bundle on standard input")
	}
	pins, err := sidecar.ProgramFeaturedSources()
	if err != nil {
		return err
	}
	settings := defaultComputePolicyCommandSettings()
	return reviewFeaturedSkills(os.Stdin, out, pins, settings.clock.Now().UTC(), settings.scanMaxInputByteCount)
}

// Read a complete bounded bundle. A round trip refuses unknown keys,
// duplicate or missing fields and substitutions of absent evidence with null.
func reviewFeaturedSkills(input io.Reader, out io.Writer, pins []sidecar.ProgramFeaturedSource, now time.Time, limit int64) error {
	if limit <= 0 {
		return errFeaturedScan
	}
	data, err := io.ReadAll(io.LimitReader(input, limit+1))
	if err != nil || int64(len(data)) > limit {
		return errFeaturedScan
	}
	canonical, err := sidecar.CanonicalJson(data)
	var observations []featuredObservation
	if err != nil || json.Unmarshal(canonical, &observations) != nil || observations == nil || len(observations) != len(pins) {
		return errFeaturedScan
	}
	typed, err := json.Marshal(observations)
	if err != nil {
		return errFeaturedScan
	}
	check, err := sidecar.CanonicalJson(typed)
	if err != nil || !bytes.Equal(canonical, check) {
		return errFeaturedScan
	}
	pending := map[string]featuredObservation{}
	for _, observation := range observations {
		if _, ok := pending[observation.Name]; ok {
			return errFeaturedScan
		}
		pending[observation.Name] = observation
	}
	queue := make([]featuredReviewItem, 0, len(pins))
	for _, pin := range pins {
		observation, ok := pending[pin.Name]
		if !ok {
			return errFeaturedScan
		}
		delete(pending, pin.Name)
		item, err := observation.compare(pin, now.UTC().Format(time.DateOnly))
		if err != nil {
			return err
		}
		if len(item.Changed) > 0 || item.Reason != "" || item.DefaultCommit != item.Pin {
			queue = append(queue, item)
		}
	}
	return json.NewEncoder(out).Encode(queue)
}

// Whether value is a lowercase hex digest of size bytes and not all zeros.
func featuredEvidenceDigest(value string, size int) bool {
	data, err := hex.DecodeString(value)
	return err == nil && len(data) == size && hex.EncodeToString(data) == value && strings.Trim(value, "0") != ""
}

// The leaf order is part of the imported tree's lock. A malicious path
// cannot inject a line in a maintainer's review.
func featuredInventory(leaves []featuredLeaf) (map[string]featuredLeaf, string, error) {
	if leaves == nil {
		return nil, "", errFeaturedScan
	}
	byPath := map[string]featuredLeaf{}
	for i, leaf := range leaves {
		if !fs.ValidPath(leaf.Path) || leaf.Path == "." || strings.ContainsAny(leaf.Path, "\\:") || strings.IndexFunc(leaf.Path, unicode.IsControl) >= 0 ||
			(i > 0 && leaves[i-1].Path >= leaf.Path) || (leaf.Mode != "100644" && leaf.Mode != "100755") || !featuredEvidenceDigest(leaf.Sha256, 32) {
			return nil, "", errFeaturedScan
		}
		for dir := path.Dir(leaf.Path); dir != "."; dir = path.Dir(dir) {
			if _, ok := byPath[dir]; ok {
				return nil, "", errFeaturedScan
			}
		}
		byPath[leaf.Path] = leaf
	}
	data, err := json.Marshal(leaves)
	if err != nil {
		return nil, "", errFeaturedScan
	}
	canonical, err := sidecar.CanonicalJson(data)
	if err != nil {
		return nil, "", errFeaturedScan
	}
	return byPath, computePolicySha256(canonical), nil
}

// Licence edits inform the next candidate pin only. A separate security
// result or ownership change still triggers a review on that same day.
func (self featuredObservation) compare(pin sidecar.ProgramFeaturedSource, date string) (featuredReviewItem, error) {
	item := featuredReviewItem{Name: pin.Name, Pin: pin.Commit, Date: date, DefaultCommit: self.DefaultCommit, Changed: []string{}}
	if pin.Name != self.Name || pin.Repository != self.Repository || self.Date != date || len(self.Scans) != 2 || self.Signals == nil || len(self.Pinned) == 0 {
		return item, errFeaturedScan
	}
	before, digest, err := featuredInventory(self.Pinned)
	if err != nil || digest != pin.TreeSha256 {
		return item, errFeaturedScan
	}
	missing := map[string]bool{"skills": true, "mcp": true}
	for _, finding := range self.Scans {
		if !missing[finding.Scanner] || finding.Version == "" || finding.Date != date || finding.Commit != pin.Commit || finding.TreeSha256 != digest {
			return item, errFeaturedScan
		}
		delete(missing, finding.Scanner)
		if finding.Security {
			item.Reason = "security"
		}
	}
	seen := map[string]bool{}
	for _, signal := range self.Signals {
		if seen[signal] {
			return item, errFeaturedScan
		}
		seen[signal] = true
		switch signal {
		case "dead-repository":
		case "owner-changed", "renamed":
			if item.Reason == "" {
				item.Reason = "ownership"
			}
		case "new-binary", "new-install-script", "advisory", "popularity-jump", "look-alikes", "directory-removal":
			item.Reason = "security"
		default:
			return item, errFeaturedScan
		}
	}
	if seen["dead-repository"] {
		if self.DefaultCommit != "" || self.Current == nil || len(self.Current) != 0 {
			return item, errFeaturedScan
		}
		if item.Reason == "" {
			item.Reason = "dead-repository"
		}
		return item, nil
	}
	if !featuredEvidenceDigest(self.DefaultCommit, 20) {
		return item, errFeaturedScan
	}
	current, headDigest, err := featuredInventory(self.Current)
	if err != nil || self.DefaultCommit == pin.Commit && headDigest != digest {
		return item, errFeaturedScan
	}
	changes := map[string]bool{}
	for name, leaf := range before {
		if current[name] != leaf {
			changes[name] = true
		}
	}
	for name, leaf := range current {
		if before[name] != leaf {
			changes[name] = true
		}
	}
	item.Changed = slices.Sorted(maps.Keys(changes))
	for _, name := range item.Changed {
		base := strings.ToLower(path.Base(name))
		if strings.HasPrefix(base, "license") || strings.HasPrefix(base, "licence") || base == "copying" {
			item.LicenceChanged = true
		}
	}
	return item, nil
}
