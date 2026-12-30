package search

// Without the database: a folding search keeps each value's folded form beside
// it in its index (NewSearchLocalWithFold).

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A fold for the tests: rn reads as m.
func foldTestFold(value string) string {
	return strings.ReplaceAll(value, "rn", "m")
}

// A local search with no update loop and no database that folds its values
// with foldTestFold. The tests change the index directly.
func foldTestSearch() *SearchLocal {
	searchLocal := snapshotTestSearchType(1, SearchTypeFull, 0)
	searchLocal.fold = foldTestFold
	return searchLocal
}

// A search for a value's folded form finds the value, two edits from the form:
// the index keeps the form beside the value. A search that does not fold finds
// nothing there.
func TestFoldingSearchFindsAValueByItsFoldedForm(t *testing.T) {
	ctx := context.Background()
	folding := foldTestSearch()
	defer folding.Close()
	plain := snapshotTestSearchType(1, SearchTypeFull, 0)
	defer plain.Close()

	valueId := server.NewId()
	for _, searchLocal := range []*SearchLocal{folding, plain} {
		searchLocal.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: valueId, ValueVariant: 0, Value: "harbor-lantern"}})
	}

	if !folding.AnyAround(ctx, "harbor-lantem", 1) {
		t.Errorf("the folding search does not find the value by its folded form")
	}
	if _, found := folding.AroundIds(ctx, "harbor-lantem", 1)[valueId]; !found {
		t.Errorf("the folding search does not answer the value's id for its folded form")
	}
	if !folding.AnyAround(ctx, "harbor-lantern", 0) {
		t.Errorf("the folding search does not find the value itself")
	}
	if plain.AnyAround(ctx, "harbor-lantem", 1) {
		t.Errorf("a search that does not fold finds the value two edits away")
	}
}

// The folded form follows its value: a new value of the variant replaces it, a
// value that is its own folded form leaves none, and a removal takes both.
func TestFoldingSearchFoldedFormFollowsItsValue(t *testing.T) {
	ctx := context.Background()
	folding := foldTestSearch()
	defer folding.Close()

	valueId := server.NewId()
	folding.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: valueId, ValueVariant: 0, Value: "harbor-lantern"}})
	folding.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: valueId, ValueVariant: 0, Value: "copper-kettle"}})
	if folding.AnyAround(ctx, "harbor-lantem", 1) {
		t.Errorf("the folded form of the replaced value is still found")
	}
	if !folding.AnyAround(ctx, "copper-kettle", 0) {
		t.Errorf("the new value is not found")
	}

	folding.index(&SearchValueUpdate{SearchValue: SearchValue{ValueId: valueId, ValueVariant: 0, Value: "modern-yarn"}})
	if !folding.AnyAround(ctx, "modem-yam", 0) {
		t.Errorf("the folded form of the new value is not found")
	}
	folding.index(&SearchValueUpdate{Remove: true, SearchValue: SearchValue{ValueId: valueId}})
	if folding.AnyAround(ctx, "modem-yam", 1) || folding.AnyAround(ctx, "modern-yarn", 1) {
		t.Errorf("a removed value or its folded form is still found")
	}
	if len(folding.blocks) != 0 {
		t.Errorf("the index has %d blocks after the only value was removed", len(folding.blocks))
	}
}
