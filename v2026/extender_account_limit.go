package server

import (
	"sync"

	"github.com/urnetwork/glog/v2026"
)

// How many accounts a day may be created from one extender's address.
//
// An extender carries many people's sign-ups from one address, so a known
// extender's address may create more accounts a day than another address. The
// number is not the fan-out of the other limits (extender_limit_fan_out.go): a
// connection ends and an account stays, so each can change without the other.
// The model derives the limits that the extenders of one address range share, and
// those of one owner, from it (model.DefaultNetworkCreateSourceLimitSettings).
//
// The operator sets it beside the fan-out, in the config resource
// `extender.yml`:
//
//	account_daily_limit: 20
//
// As for the fan-out, the resource and the key are optional: without either the
// number is DefaultExtenderAccountDailyLimit. One that is at most an ordinary
// address's leaves extenders at the ordinary limit. A value that is no whole
// number from 1 to MaxExtenderAccountDailyLimit, or a resource that can't be read
// or parsed, keeps the default and is logged as an error. A process reads it
// once, at its first use, and logs it, so a change applies when the process
// restarts on a config version that has it.

// The number when the config doesn't set it.
const DefaultExtenderAccountDailyLimit = 20

// The most the config may set: a larger number is taken for a mistake.
const MaxExtenderAccountDailyLimit = 500

// The key of the config resource this file reads (extenderLimitFanOutConfigYaml).
type extenderAccountDailyLimitConfigYaml struct {
	AccountDailyLimit *float64 `yaml:"account_daily_limit"`
}

var envExtenderAccountDailyLimit = sync.OnceValue(readExtenderAccountDailyLimit)

// ExtenderAccountDailyLimit is the number this process runs with: at least one,
// and the same at every call.
func ExtenderAccountDailyLimit() int {
	return envExtenderAccountDailyLimit()
}

// The number the config sets now, or the default, logged.
func readExtenderAccountDailyLimit() int {
	limit, err := extenderAccountDailyLimitFromConfig(Config.SimpleResource(extenderLimitFanOutConfigResourceName))
	if err != nil {
		glog.Errorf("[extender]the accounts a day of an extender's address are the default %d: %s\n", limit, err)
		return limit
	}
	glog.Infof("[extender]the accounts a day of an extender's address are %d\n", limit)
	return limit
}

// The number of one lookup of the config resource (extenderConfigNumber).
func extenderAccountDailyLimitFromConfig(resource *SimpleResource, err error) (int, error) {
	return extenderConfigNumber(
		resource,
		err,
		"account_daily_limit",
		func(config *extenderAccountDailyLimitConfigYaml) *float64 { return config.AccountDailyLimit },
		DefaultExtenderAccountDailyLimit,
		MaxExtenderAccountDailyLimit,
	)
}
