package model

// Without the database: the network names that read as URnetwork's own, or as
// its staff or support (reservedNetworkName, network_name_lookalike.go).

import (
	"testing"
)

// URnetwork's names, with words and lookalike letters in every arrangement the
// rule folds, and its names or staff words beside staff words, are reserved.
// No rule reserved any of them, so a network could take "urnetwork-support" or
// "official-support" and show it on the public leaderboard.
func TestReservedNetworkNames(t *testing.T) {
	for _, networkName := range []string{
		// URnetwork's names, and lookalikes of them
		"urnetwork",
		"ur-network",
		"u-r-network",
		"urnetvvork",
		"umetwork",
		"urnetw0rk",
		"urn3twork",
		"urnetwork1",
		"urnetwork-fan",
		"bringyour",
		"br1ngyour",
		"6ringyour",
		"bringyour-home",
		"bringyournetwork",
		"ur-io",
		"urio",
		"the-ur",
		// after staff words and fillers
		"official-urnetwork",
		"the-real-urnetwork",
		"officialurnetwork",
		"support-bringyour",
		"official-ur-io",
		// URnetwork's names beside staff words
		"urnetwork-support",
		"urnetwork-help",
		"contact-urnetwork-support",
		"ur-support",
		"ur-team",
		"ur-help-desk",
		"support-ur",
		"ursupport",
		"supportur",
		"urofficial",
		"my-urnetwork-team",
		"ur-5upport",
		"ur-tearn",
		"bringyour-admin",
		// staff words alone
		"official-support",
		"officialsupport",
		"0fficial-5upport",
		"support-team",
		"security-staff",
		"admin",
		"adrnin",
		"the-support",
		"help-help",
		"security",
	} {
		if !reservedNetworkName(networkName) {
			t.Errorf("%q is not reserved", networkName)
		}
	}
}

// Names that only share letters with URnetwork's, that name it without a staff
// word, or that have a staff word beside words of their own stay allowed.
func TestUnreservedNetworkNames(t *testing.T) {
	for _, networkName := range []string{
		"your-network",
		"yournetwork",
		"four-network",
		"turnetwork",
		"urban-network",
		"urban-staff",
		"bring-your-own",
		"bring-your-own-vpn",
		"my-urnetwork",
		"my-urnetwork-node",
		"ur-mom",
		"ur-home-node",
		"the-team",
		"team-rocket",
		"help-me-please",
		"support-desk-7",
		"supporters",
		"admin-network",
		"security-cam-01",
		"staffordshire",
		"harbor-lantern",
		"radio-tower",
		"foster-someone-6",
		"ample-fabric-42",
	} {
		if reservedNetworkName(networkName) {
			t.Errorf("%q is reserved", networkName)
		}
	}
}
