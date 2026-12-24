// Which compute_gamma.yml gives a block Chutes' account. That such a file alone sells nothing, since the gate is the
// recorded one, is computet3's TestComputeTeeChutesStreamHost.
package computehost

import (
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// An env nothing of which is asked before the first call.
type hostTestEnv struct {
	operator.Env
}

func TestBlockChutesTee(t *testing.T) {
	for label, c := range map[string]struct {
		text  string
		opens bool
	}{
		"gamma, told in the stream":    {text: hostTestTreasuryText(), opens: true},
		"gamma, not told how it bills": {text: strings.Replace(hostTestTreasuryText(), "    usage: stream\n", "", 1)},
		"paid by hand":                 {text: "providers:\n  chutes:\n    method: manual\n    floor_usd: 5\n"},
		"no file":                      {},
	} {
		var config *computeservice.GammaTreasuryConfig
		if c.text != "" {
			var err error
			if config, err = computeservice.ParseGammaTreasuryConfig([]byte(c.text), nil); err != nil {
				t.Fatalf("%s: %v", label, err)
			}
		}
		settings := hostTreasurySettings(hostComputeSettings(nil), config)
		installation := newBlockChutesTee(config, hostTestEnv{}, settings, sidecar.RealClock{})
		if (installation != nil) != c.opens {
			t.Fatalf("%s: an installation %t", label, installation != nil)
		}
		if installation == nil {
			continue
		}
		account := installation.Account
		if installation.Authority == nil || account.AccountId != (computeservice.GammaAccountId{7}).Ss58() ||
			account.UnitId != computeservice.ComputeChutesGammaUnit || account.NetworkOpenUnits != config.Provider(computeservice.ComputeProviderIdChutes).NetworkOpenMaxNanoUsd {
			t.Errorf("%s: %+v", label, account)
		}
	}
}
