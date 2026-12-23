package computehost

// The enclaves this deployment sells, from its own configuration (sidecar DESIGN-COMPUTE.md §11.6, §11.7, §14.2;
// QD-1698, QD-2122): compute_enclaves.yml in config/<env>/, which names Cathedral's API, URnetwork's dedicated host and
// chip there, and the published room builds.
//
//	absent or blank   no installation, so the broker's enclave routes answer unavailable and nothing is dialed
//	unreadable        an error, which the block logs; it serves everything else and installs no enclave
//	whole             the network's own authority (computeservice.ComputeEnclaveAuthority) over its verified
//	                  configuration, its tier and the seller's catalog; the charge terms each launch's row keeps; and the
//	                  check of each launch against the newest verified policy's pins
//
// A whole file sells nothing alone. The release enables Cathedral in no environment
// (ComputeProviderSettings.ProviderEnvironments), its provider row stays without a passed gate until an operator records
// one, its account's key is the vault's, and a policy with no pin of this host, chip and room build refuses every
// launch.

import (
	"context"
	"errors"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// What the installation is built from. Each nil takes the block's own.
type EnclaveInstallationArgs struct {
	// The newest verified policy, the one HostDeps.Policy gives. Required: with none no launch could pass.
	Policy func() *sidecar.ComputePolicy
	// compute_enclaves.yml's bytes, nil where there is none.
	Config func() ([]byte, error)
	// The process's Env, whose Postgres keeps the enclaves' rows. nil: operator's global one.
	Env operator.Env
	// A network's tier. nil: model.NetworkTierOf's, read through the process's cache.
	Tier computeservice.ComputeEnclaveTierSource
	// nil: real time.
	Clock sidecar.Clock
	// The broker's limits, timeouts and loops. nil: its defaults.
	Settings *computeservice.EnclaveOrchestratorSettings
	// What the networks' own MCP enclaves ask of their accounts. nil keeps none.
	Mcp *computeservice.ComputeMcpEnclaveInstallation
}

// The installation compute_enclaves.yml describes, nil where the deployment sells no enclave.
func NewEnclaveInstallation(args *EnclaveInstallationArgs) (*computeservice.ComputeEnclaveInstallation, error) {
	if args == nil || args.Policy == nil {
		return nil, errors.New("enclave installation: the verified policy is required")
	}
	read := args.Config
	if read == nil {
		read = enclaveConfigFile
	}
	data, err := read()
	if err != nil {
		return nil, err
	}
	cathedral, err := computeservice.ParseComputeEnclaveConfig(data, nil)
	if err != nil || cathedral == nil {
		return nil, err
	}
	env := args.Env
	if env == nil {
		env = operator.GlobalEnv()
	}
	tier := args.Tier
	if tier == nil {
		tier = enclaveNetworkTier
	}
	charges, err := computeservice.NewEnclaveChargeRows(env)
	if err != nil {
		return nil, err
	}
	authority, err := computeservice.NewComputeEnclaveAuthority(tier, nil)
	if err != nil {
		return nil, err
	}
	check, err := computeservice.NewCathedralDeploymentCheck(args.Policy, args.Clock)
	if err != nil {
		return nil, err
	}
	return &computeservice.ComputeEnclaveInstallation{
		Authority: authority, Attribution: charges.Attribution, Cathedral: cathedral, AuthorizeDeployment: check,
		Settings: args.Settings, Mcp: args.Mcp,
	}, nil
}

// compute_enclaves.yml from this environment's configuration, nil where it has none. One that is there and does not
// read is an error, never an absent one.
func enclaveConfigFile() ([]byte, error) {
	resource, err := server.Config.SimpleResource(computeservice.ComputeEnclaveConfigFileName)
	if err != nil {
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, nil
		}
		return nil, err
	}
	return resource.BytesE()
}

// The network's tier now. A Community network launches nothing at this broker, whatever its limits.
func enclaveNetworkTier(ctx context.Context, networkId sidecar.Id) (string, error) {
	tier := ""
	if r := server.HandleError(func() {
		tier = string(model.NetworkTierOf(ctx, server.Id(networkId)))
	}); r != nil {
		return "", errors.New("the network's tier did not read")
	}
	return tier, ctx.Err()
}
