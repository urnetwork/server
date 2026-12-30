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
//   - the limits of an address on sign-ins, on attempts to sign up and on codes
//     (model.UserAuthAttempt, model.AuthVerify).
//
// How many accounts an address creates in a day has its own number
// (extender_account_limit.go).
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
// DefaultExtenderLimitFanOut. One is no fan-out, the ordinary ones of these
// limits for everyone. A value that is no whole number from 1 to
// MaxExtenderLimitFanOut, or a resource that can't be read or parsed, keeps the
// default and is logged as an error.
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

// The fan-out of one lookup of the config resource (extenderConfigNumber).
func extenderLimitFanOutFromConfig(resource *SimpleResource, err error) (int, error) {
	return extenderConfigNumber(
		resource,
		err,
		"limit_fan_out",
		func(config *extenderLimitFanOutConfigYaml) *float64 { return config.LimitFanOut },
		DefaultExtenderLimitFanOut,
		MaxExtenderLimitFanOut,
	)
}

// The number one key of the config resource sets, in one lookup of it: the
// resource, or the error that it could not be found or read. T is the key alone,
// so that a mistake in another key of the resource doesn't matter here. An error
// is a value that was not used, with the default.
func extenderConfigNumber[T any](
	resource *SimpleResource,
	err error,
	key string,
	configNumber func(config *T) *float64,
	defaultNumber int,
	maxNumber int,
) (int, error) {
	if errors.Is(err, ErrResourceNotFound) && !errors.Is(err, ErrResourceUnavailable) {
		return defaultNumber, nil
	}
	if err != nil {
		return defaultNumber, fmt.Errorf("%s could not be read: %w", extenderLimitFanOutConfigResourceName, err)
	}
	var config T
	if err := resource.UnmarshalYamlE(&config); err != nil {
		return defaultNumber, fmt.Errorf("%s could not be parsed: %w", extenderLimitFanOutConfigResourceName, err)
	}
	value := configNumber(&config)
	if value == nil {
		return defaultNumber, nil
	}
	number := int(*value)
	if float64(number) != *value || number < 1 || maxNumber < number {
		return defaultNumber, fmt.Errorf("%s %v is not a whole number from 1 to %d", key, *value, maxNumber)
	}
	return number, nil
}
