package server

import (
	"testing"
)

// The config resource sets how many accounts a day an extender's address may
// create, apart from the fan-out of the other limits: neither key changes the
// other's number, also where the other is a mistake. Before, the fan-out set
// both.
func TestExtenderAccountDailyLimitIsItsOwnKeysOrTheDefault(t *testing.T) {
	for _, c := range []struct {
		body          string
		want          int
		wantErr       bool
		wantFanOut    int
		wantFanOutErr bool
	}{
		{body: "account_daily_limit: 35\n", want: 35, wantFanOut: 20},
		{body: "account_daily_limit: 1\n", want: 1, wantFanOut: 20},
		{body: "account_daily_limit: 500\n", want: 500, wantFanOut: 20},
		{body: "limit_fan_out: 7\n", want: 20, wantFanOut: 7},
		{body: "limit_fan_out: 100\naccount_daily_limit: 9\n", want: 9, wantFanOut: 100},
		{body: "limit_fan_out: many\naccount_daily_limit: 9\n", want: 9, wantFanOut: 20, wantFanOutErr: true},
		{body: "limit_fan_out: 0\naccount_daily_limit: 9\n", want: 9, wantFanOut: 20, wantFanOutErr: true},
		{body: "limit_fan_out: 7\naccount_daily_limit: many\n", want: 20, wantErr: true, wantFanOut: 7},
		{body: "activation:\n  address:\n    ipv4:\n      rate_limit: 6\n", want: 20, wantFanOut: 20},
		{body: "", want: 20, wantFanOut: 20},
		{body: "account_daily_limit:\n", want: 20, wantFanOut: 20},
		{body: "account_daily_limit: 0\n", want: 20, wantErr: true, wantFanOut: 20},
		{body: "account_daily_limit: -3\n", want: 20, wantErr: true, wantFanOut: 20},
		{body: "account_daily_limit: 501\n", want: 20, wantErr: true, wantFanOut: 20},
		{body: "account_daily_limit: 2.5\n", want: 20, wantErr: true, wantFanOut: 20},
		{body: "limit_fan_out: [7\naccount_daily_limit: 9\n", want: 20, wantErr: true, wantFanOut: 20, wantFanOutErr: true},
	} {
		pop := Config.PushSimpleResource(extenderLimitFanOutConfigResourceName, []byte(c.body))
		limit, err := extenderAccountDailyLimitFromConfig(Config.SimpleResource(extenderLimitFanOutConfigResourceName))
		read := readExtenderAccountDailyLimit()
		fanOut, fanOutErr := extenderLimitFanOutFromConfig(Config.SimpleResource(extenderLimitFanOutConfigResourceName))
		pop()
		if limit != c.want || read != c.want || (err != nil) != c.wantErr {
			t.Errorf("%q: %d accounts a day, read %d, error %v; want %d, error %t", c.body, limit, read, err, c.want, c.wantErr)
		}
		if fanOut != c.wantFanOut || (fanOutErr != nil) != c.wantFanOutErr {
			t.Errorf("%q: fan-out %d, error %v; want %d, error %t", c.body, fanOut, fanOutErr, c.wantFanOut, c.wantFanOutErr)
		}
	}
}

// A config without the resource is the default and no error. One that can't be
// read is an error.
func TestExtenderAccountDailyLimitWithoutAResource(t *testing.T) {
	if limit, err := extenderAccountDailyLimitFromConfig(nil, ErrResourceNotFound); limit != 20 || err != nil {
		t.Errorf("no resource: %d accounts a day, error %v; want 20 and none", limit, err)
	}
	if limit, err := extenderAccountDailyLimitFromConfig(nil, ErrResourceUnavailable); limit != 20 || err == nil {
		t.Errorf("an unreadable resource: %d accounts a day, error %v; want 20 and an error", limit, err)
	}
}
