// compute_gamma.yml as the services read it: how this env pays each compute provider (computeservice's gamma_config.go).
package controller

import (
	"errors"

	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
)

// The env's compute_gamma.yml, parsed; nil and no error where the env has none. settings nil: the defaults.
func ReadComputeTreasuryConfig(settings *computeservice.GammaTreasurySettings) (*computeservice.GammaTreasuryConfig, error) {
	resource, err := server.Config.SimpleResource(computeservice.GammaTreasuryConfigFileName)
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, nil
		}
		return nil, err
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return computeservice.ParseGammaTreasuryConfig(data, settings)
}
