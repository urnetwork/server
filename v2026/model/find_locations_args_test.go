package model

import (
	"encoding/json"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// Released clients still send the two retired distance fields with a location
// search. The body decodes as before and the fields are ignored.
func TestFindLocationsArgsIgnoreRetiredDistanceFields(t *testing.T) {
	var findLocations FindLocationsArgs
	err := json.Unmarshal([]byte(`{
		"query": "berlin",
		"max_distance_fraction": 0.5,
		"enable_max_distance_fraction": true,
		"rank_mode": "speed",
		"require_modern_provider": true
	}`), &findLocations)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, findLocations, FindLocationsArgs{
		Query:                 "berlin",
		RankMode:              "speed",
		RequireModernProvider: true,
	})
}
