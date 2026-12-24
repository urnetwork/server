package monitor

// Which versions of the migration list own no contract, exactly. A registered version always owns one. A pending group
// (server's db_migrations_sidecar_pending.go, linked by the sidecar_pending tag alone) may still lack some, and each of
// those waits for its own group to be registered: local/sidecar-migrations promote moves the group into the release
// list, where every version needs its contract. So the list below only gets shorter. A version that is new, in a listed
// group or after all of them, fails here until it has a contract.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// A pending group and its versions that wait for its registration.
type migrationSuffixWaitingGroup struct {
	// the code migration that ends the group, and with it the steps appended before it since the group ahead
	markerId string
	// the places in the group of the versions with no contract, from 1: "1-4, 6"; "" where none waits
	places string
}

// The pending groups in the order they apply.
var migrationSuffixWaitingGroups = []migrationSuffixWaitingGroup{
	// 5 widens the competition's source guards
	{markerId: "sidecar_mg0", places: "1-4, 6"},
	{markerId: "sidecar_mg1", places: "1-18"},
	{markerId: "sidecar_mg2", places: "1-25"},
	{markerId: "sidecar_mg5", places: "1-106"},
	{markerId: "sidecar_mg6", places: "1-40"},
	{markerId: "sidecar_mg7", places: "1-10"},
	{markerId: "sidecar_mg8", places: "1-6"},
	{markerId: "sidecar_mg9", places: "1-14"},
	// metered billing and the direct providers' overruns have theirs
	{markerId: "sidecar_mg_c1", places: "1-41, 43-46, 55-60"},
	// so have the TEE grants, the direct accounts and the payment stop
	{markerId: "sidecar_mg_c2", places: "1-5, 9-21, 27-31"},
	// and the enclaves' balance stop
	{markerId: "sidecar_mg_c3", places: "1-8, 10"},
	{markerId: "sidecar_abuse_flagger_attribution", places: "1-5"},
	// from here on one contract at the marker holds the whole group
	{markerId: "sidecar_mail_dns", places: "1-10"},
	{markerId: "sidecar_mg_f1", places: "1-19"},
	{markerId: "sidecar_feedback_triage", places: "1-2"},
	{markerId: "sidecar_mail_dns_policy", places: "1"},
	{markerId: "sidecar_mail_dns_observation", places: "1-2"},
	{markerId: "sidecar_team_charges", places: "1"},
	{markerId: "services_inquiry", places: "1"},
}

// Places in ascending order as migrationSuffixWaitingGroup writes them.
func migrationSuffixPlaces(places []int) string {
	runs := []string{}
	for i := 0; i < len(places); {
		end := i
		for end+1 < len(places) && places[end+1] == places[end]+1 {
			end++
		}
		if end == i {
			runs = append(runs, fmt.Sprint(places[i]))
		} else {
			runs = append(runs, fmt.Sprintf("%d-%d", places[i], places[end]))
		}
		i = end + 1
	}
	return strings.Join(runs, ", ")
}

// What is wrong with the contracts' versions for a list of compiled versions, the first registered of them in the
// release list: a contract out of order or off the list, a registered version without one, a group whose waiting
// versions are not the listed ones, and a version after the last group without one. markerVersion answers 0 for a group
// the build does not link.
func migrationSuffixWaitingFaults(versions []int, registered, compiled int, groups []migrationSuffixWaitingGroup, markerVersion func(string) int) []string {
	faults := []string{}
	owned := map[int]bool{}
	previous := migrationCurrentSuffixFirstVersion - 1
	for _, version := range versions {
		if version <= previous || compiled < version {
			faults = append(faults, fmt.Sprintf("the contract of version %d follows version %d in a list of %d", version, previous, compiled))
		}
		owned[version] = true
		previous = version
	}
	for version := migrationCurrentSuffixFirstVersion; version <= registered; version++ {
		if !owned[version] {
			faults = append(faults, fmt.Sprintf("registered version %d owns no contract", version))
		}
	}
	start := registered
	for _, group := range groups {
		marker := markerVersion(group.markerId)
		if marker <= registered {
			// registered, so held above, or not in this build
			continue
		}
		if marker <= start {
			faults = append(faults, fmt.Sprintf("group %s ends at version %d, before the group listed ahead of it", group.markerId, marker))
			continue
		}
		waiting := []int{}
		for version := start + 1; version <= marker; version++ {
			if !owned[version] {
				waiting = append(waiting, version-start)
			}
		}
		if places := migrationSuffixPlaces(waiting); places != group.places {
			faults = append(faults, fmt.Sprintf("group %s, versions %d to %d: no contract at %q, listed as waiting %q", group.markerId, start+1, marker, places, group.places))
		}
		start = marker
	}
	for version := start + 1; version <= compiled; version++ {
		if !owned[version] {
			faults = append(faults, fmt.Sprintf("version %d owns no contract and no listed group ends after it", version))
		}
	}
	return faults
}

// The coherence query emits one column per version, so each contract sits in its version's column, also one whose
// version comes from the server's list and moves as a merge appends other migrations.
func TestMigrationsCurrentSuffixContractsFollowTheMigrationList(t *testing.T) {
	versions := []int{}
	for _, contract := range migrationCurrentSuffixContracts() {
		if version := contract.artifact.requiredVersion; contract.artifact.rowColumn != version-589 {
			t.Errorf("version %d reads column %d", version, contract.artifact.rowColumn)
		}
		versions = append(versions, contract.artifact.requiredVersion)
	}
	for _, fault := range migrationSuffixWaitingFaults(versions, server.RegisteredMigrationCount(), server.MigrationCount(), migrationSuffixWaitingGroups, server.CodeMigrationVersion) {
		t.Error(fault)
	}
}

// No version gets by without a contract because others wait for theirs.
func TestMigrationsWaitingListLetsNoOtherVersionThrough(t *testing.T) {
	first := migrationCurrentSuffixFirstVersion
	// two registered versions, a group of three whose first waits, a group of two that waits whole, one version after them
	markers := map[string]int{"one": first + 4, "two": first + 6}
	groups := []migrationSuffixWaitingGroup{{markerId: "one", places: "1"}, {markerId: "absent", places: "1-9"}, {markerId: "two", places: "1-2"}}
	whole := []int{first, first + 1, first + 3, first + 4, first + 7}
	faults := func(versions []int, registered int, compiled int) []string {
		return migrationSuffixWaitingFaults(versions, registered, compiled, groups, func(id string) int { return markers[id] })
	}
	if got := faults(whole, first+1, first+7); len(got) != 0 {
		t.Fatalf("the listed gaps are faults: %q", got)
	}
	without := func(version int) []int {
		return slices.DeleteFunc(slices.Clone(whole), func(owned int) bool { return owned == version })
	}
	for _, test := range []struct {
		name string
		got  []string
	}{
		{"a registered version", faults(without(first+1), first+1, first+7)},
		{"another version of a listed group", faults(without(first+3), first+1, first+7)},
		{"a version after the groups", faults(without(first+7), first+1, first+7)},
		{"a new version", faults(whole, first+1, first+8)},
		{"a listed version that has its contract now", faults(slices.Insert(slices.Clone(whole), 2, first+2), first+1, first+7)},
		{"a group once it is registered", faults(whole, first+4, first+7)},
		{"a contract out of order", faults([]int{first + 1, first, first + 3, first + 4, first + 7}, first+1, first+7)},
		{"a contract off the list", faults(append(slices.Clone(whole), first+9), first+1, first+7)},
	} {
		if len(test.got) == 0 {
			t.Errorf("%s passed", test.name)
		}
	}
	for _, test := range []struct {
		places []int
		want   string
	}{{nil, ""}, {[]int{3}, "3"}, {[]int{1, 2, 3, 5, 7, 8}, "1-3, 5, 7-8"}} {
		if got := migrationSuffixPlaces(test.places); got != test.want {
			t.Errorf("places %v read %q, want %q", test.places, got, test.want)
		}
	}
}
