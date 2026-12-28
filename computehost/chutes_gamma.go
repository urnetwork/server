// Chutes' account on a block (CO-97, owner decisions 1268 and 1283): where compute_gamma.yml pays Chutes in gamma and
// says usage: stream, the engine admits and settles its calls by computeservice's ChutesGammaAuthority. That authority's
// gate waits for Chutes' recorded gate, which an operator records once one real call has shown the counts, the payment
// and the sealed route, so a file alone sells nothing.
package computehost

import (
	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// The installation for config's Chutes; nil, with the reason in the log, where the file doesn't open it. The block and
// its other providers run either way.
func newBlockChutesTee(config *computeservice.GammaTreasuryConfig, env operator.Env, settings *computeservice.ComputeEngineSettings,
	clock sidecar.Clock) *computeservice.ComputeTeeInstallation {
	if config == nil {
		// hostTreasury said why
		return nil
	}
	installation, err := computeservice.NewChutesGammaInstallation(&computeservice.ChutesGammaAuthorityArgs{
		Env: env, Config: config, Providers: settings.Providers, Clock: clock,
	})
	if err != nil {
		glog.Warningf("[compute]no private model of Chutes' is sold: %v\n", err)
		return nil
	}
	return installation
}
