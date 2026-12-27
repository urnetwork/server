package model

// Names that no network takes because of what they say of people (sidecar DESIGN-NAMES.md, Q-NAME-18). The list is short
// and has only words with no other everyday meaning, so that no honest name is refused; anything else is reported, and a
// person decides (network_name_staff_model.go). Other profanity stays allowed and marked, as contains_profanity is.
//
// A word counts by itself between dashes, alone or in the plural, also with digits drawn as its letters; the ones of
// networkNameSlursAnywhere also count run together with others.

import (
	"slices"
	"strings"

	"github.com/urnetwork/server/lookalike"
)

var networkNameSlurs = networkNameSkeletons(
	"chink", "faggot", "gook", "kike", "nigga", "paki", "raghead", "spic", "towelhead", "tranny", "wetback",
)

var networkNameSlursAnywhere = networkNameSkeletons(
	"faggot", "gaskammer", "heilhitler", "nigger", "siegheil", "whitepower",
)

func networkNameSkeletons(words ...string) []string {
	skeletons := make([]string, len(words))
	for i, word := range words {
		skeletons[i] = lookalike.Skeleton(word)
	}
	return skeletons
}

func slurNetworkName(networkName string) bool {
	for _, word := range strings.Split(networkName, "-") {
		skeleton := lookalike.Skeleton(word)
		if slices.Contains(networkNameSlurs, skeleton) || slices.Contains(networkNameSlurs, strings.TrimSuffix(skeleton, "s")) {
			return true
		}
	}
	whole := lookalike.Skeleton(strings.ReplaceAll(networkName, "-", ""))
	return slices.ContainsFunc(networkNameSlursAnywhere, func(slur string) bool {
		return strings.Contains(whole, slur)
	})
}
