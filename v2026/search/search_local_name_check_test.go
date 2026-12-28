package search

// Without the database: a check for names near another one looks them up, and
// does not read them all.

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026/lookalike"
)

// The digits fold to letters that are not there yet (o, l, s and t), so two
// different names have different folded forms.
const nameCheckLetters = "acdfhk0157"

// Different names of the same letters, in a fixed order.
func anagramNames(letters string, count int) []string {
	names := []string{}
	name := []byte(letters)
	var fill func(position int)
	fill = func(position int) {
		if position == len(name) {
			names = append(names, string(name))
			return
		}
		for i := position; i < len(name) && len(names) < count; i += 1 {
			name[position], name[i] = name[i], name[position]
			fill(position + 1)
			name[position], name[i] = name[i], name[position]
		}
	}
	fill(0)
	return names
}

// A name check compares the name with a few names, however many there are and
// however alike they are. Each search used to compare it with all of them.
func TestNameCheckComparesFewNames(t *testing.T) {
	ctx := context.Background()

	// the digits are letters in the folded form, so each name is there twice
	names := anagramNames(nameCheckLetters, 20001)
	freeName, takenName := names[len(names)-1], names[len(names)/2]
	names = names[:len(names)-1]

	searchLocal := snapshotTestSearchType(8, SearchTypeFull, 1)
	defer searchLocal.Close()
	searchLocal.fold = lookalike.Skeleton
	for i, name := range names {
		searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: syntheticValueId(i), Value: name}})
	}

	// a name is next to others in a block, which are compared with it
	maxCandidateCount := 2 * searchLocal.settings.BlockValueCount
	for _, c := range []struct {
		name  string
		found bool
	}{
		{name: freeName, found: false},
		{name: takenName, found: true},
	} {
		for _, query := range []string{c.name, lookalike.Skeleton(c.name)} {
			stats := OptStats()
			results := searchLocal.AroundIdsRaw(ctx, query, 1, stats)
			if found := 0 < len(results); found != c.found || searchLocal.AnyAround(ctx, query, 1) != c.found {
				t.Errorf("%q: found is %t, not %t", query, found, c.found)
			}
			if maxCandidateCount < stats.CandidateCount {
				t.Errorf("%q: compared with %d of %d names, the most is %d", query, stats.CandidateCount, len(names), maxCandidateCount)
			}
		}
	}
}

// The premise of TestNameCheckComparesFewNames: a name of the same letters is
// never within one edit of another one, so the free name is free.
func TestAnagramNamesAreMoreThanOneEditApart(t *testing.T) {
	names := anagramNames(nameCheckLetters, 300)
	seen := map[string]bool{}
	for _, a := range names {
		if seen[a] {
			t.Fatalf("%q is there twice", a)
		}
		seen[a] = true
		for _, b := range names {
			if a != b && (EditDistance(a, b) < 2 || EditDistance(lookalike.Skeleton(a), lookalike.Skeleton(b)) < 2) {
				t.Fatalf("%q and %q are one edit apart", a, b)
			}
		}
	}
}
