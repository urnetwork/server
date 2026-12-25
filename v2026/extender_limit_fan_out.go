package server

import (
	"errors"
	"fmt"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"
)

// How many people one extender's address stands for, to the limits that count
// by a caller's address.
//
// An extender carries many people's traffic from one address, so a limit sized
// for one home or office refused all of them together. A known extender's
// address (model.KnownExtenderAddress) is allowed the fan-out times such a
// limit. Anyone may run an extender, so its limits are higher and never absent.
// One value serves every place that knows extenders:
//   - connect's admission (ConnectionRateLimitSettings.ExtenderLimitFanOut);
//   - the public front (nginx.LimitSettings.ExtenderLimitFanOut);
//   - the sign-in and code limits of an address (model.UserAuthAttempt,
//     model.AuthVerify);
//   - how many accounts an address creates (model.checkNetworkCreateRateLimit),
//     where the extenders of one address range, and those of one owner, have a
//     limit together too.
//
// The limits of one account and of one client are the same behind an extender
// as anywhere, and so are the limits on purchases.
//
// The operator sets it in the config resource `extender.yml`, which the config
// repository keeps as config/<env>/extender.yml, beside the activation budgets
// (controller/extender_activate_config.go):
//
//	limit_fan_out: 20
//
// The resource and the key are optional: without either the fan-out is
// DefaultExtenderLimitFanOut. One is no fan-out, the ordinary limits for
// everyone. A value that is no whole number from 1 to MaxExtenderLimitFanOut, or
// a resource that can't be read or parsed, keeps the default and is logged as an
// error.
//
// A process reads it once, at its first use, logs it and exports it
// (urnetwork_extender_limit_fan_out). A container mounts one config version, so
// a change applies when the process restarts on a config version that has it.

// The fan-out when the config doesn't set it (owner, 2026-12-22: "around 20x
// right now"). At connect's admission it allows the known extenders of one
// network 4,000 new connections a minute, and 4,000 at once to one handler. On
// 2026-12-22 the busiest carried about 250 at once and 190 new in a minute.
const DefaultExtenderLimitFanOut = 20

// The most the config may set: a larger number is taken for a mistake, since
// it would leave a flood through one extender unbounded in practice.
const MaxExtenderLimitFanOut = 100

const extenderLimitFanOutConfigResourceName = "extender.yml"

var extenderLimitFanOutGauge = prometheus.NewGauge(
	prometheus.GaugeOpts{
		Namespace: "urnetwork",
		Subsystem: "extender",
		Name:      "limit_fan_out",
		Help:      "How many times the limits of one address a known extender's address is allowed (extender.yml limit_fan_out), as this process read it; 0 until it is first used",
	},
)

func init() {
	prometheus.MustRegister(extenderLimitFanOutGauge)
}

// The key of the config resource this file reads. Nil when it is absent. The
// resource's other keys are not this file's. A float, since an int would drop a
// fraction without an error.
type extenderLimitFanOutConfigYaml struct {
	LimitFanOut *float64 `yaml:"limit_fan_out"`
}

var envExtenderLimitFanOut = sync.OnceValue(func() int {
	fanOut := readExtenderLimitFanOut()
	extenderLimitFanOutGauge.Set(float64(fanOut))
	return fanOut
})

// ExtenderLimitFanOut is the fan-out this process runs with: at least one, and
// the same at every call.
func ExtenderLimitFanOut() int {
	return envExtenderLimitFanOut()
}

// The fan-out the config sets now, or the default, logged.
func readExtenderLimitFanOut() int {
	fanOut, err := extenderLimitFanOutFromConfig(Config.SimpleResource(extenderLimitFanOutConfigResourceName))
	if err != nil {
		glog.Errorf("[extender]the limit fan-out is the default %d: %s\n", fanOut, err)
		return fanOut
	}
	glog.Infof("[extender]the limit fan-out is %d\n", fanOut)
	return fanOut
}

// The fan-out of one lookup of the config resource: the resource, or the error
// that it could not be found or read. An error is a value that was not used,
// with the default.
func extenderLimitFanOutFromConfig(resource *SimpleResource, err error) (int, error) {
	if errors.Is(err, ErrResourceNotFound) && !errors.Is(err, ErrResourceUnavailable) {
		return DefaultExtenderLimitFanOut, nil
	}
	if err != nil {
		return DefaultExtenderLimitFanOut, fmt.Errorf("%s could not be read: %w", extenderLimitFanOutConfigResourceName, err)
	}
	var config extenderLimitFanOutConfigYaml
	if err := resource.UnmarshalYamlE(&config); err != nil {
		return DefaultExtenderLimitFanOut, fmt.Errorf("%s could not be parsed: %w", extenderLimitFanOutConfigResourceName, err)
	}
	if config.LimitFanOut == nil {
		return DefaultExtenderLimitFanOut, nil
	}
	fanOut := int(*config.LimitFanOut)
	if float64(fanOut) != *config.LimitFanOut || fanOut < 1 || MaxExtenderLimitFanOut < fanOut {
		return DefaultExtenderLimitFanOut, fmt.Errorf("limit_fan_out %v is not a whole number from 1 to %d", *config.LimitFanOut, MaxExtenderLimitFanOut)
	}
	return fanOut, nil
}
