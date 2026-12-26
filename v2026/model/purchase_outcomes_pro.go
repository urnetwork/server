package model

// The purchase replacement reads pro.yml for the tiers the kept countries
// resolve to (ReplaceKeptPurchaseCountries).

import (
	"fmt"
	"testing"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// Whether pro.yml can be read: nil, or why not.
var purchasePriceTiersReadable = func() error {
	_, err := server.Config.SimpleResource("pro.yml")
	return err
}

// Whether the replacement goes on with the one standard tier when pro.yml
// cannot be read, instead of failing: only in a test binary, whose
// environment may have no config.
var purchasePriceTiersSoft = testing.Testing()

// Fails the replacement before it writes anything when pro.yml cannot be
// read, so the run can be run again with the config, instead of keeping every
// purchase's tier as the one standard tier that Pro reads an absent pro.yml
// with (owner decision 27, 2026-12-11). Pro panics on a pro.yml that is not
// its YAML; it is read here, before any row, too.
func requirePurchasePriceTiers() {
	if err := purchasePriceTiersReadable(); err != nil {
		if !purchasePriceTiersSoft {
			panic(fmt.Errorf("pro.yml cannot be read for the price tiers, so no kept purchase country is replaced: %w", err))
		}
		glog.Errorf("[mail]pro.yml cannot be read for the price tiers; a test goes on with the standard tier: %s\n", err)
	}
	Pro()
}
