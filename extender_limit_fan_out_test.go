package server

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The config resource sets the fan-out, read through the config resolver as a
// process reads it. A missing key keeps the default without an error, and the
// other keys of the resource don't matter. Before, no config could change what
// an extender's address was allowed.
func TestExtenderLimitFanOutIsTheConfigsOrTheDefault(t *testing.T) {
	for _, c := range []struct {
		body    string
		want    int
		wantErr bool
	}{
		{body: "limit_fan_out: 7\n", want: 7},
		{body: "activation:\n  address:\n    ipv4:\n      rate_limit: 6\nlimit_fan_out: 35\n", want: 35},
		{body: "limit_fan_out: 1\n", want: 1},
		{body: "limit_fan_out: 100\n", want: 100},
		{body: "activation:\n  address:\n    ipv4:\n      rate_limit: 6\n", want: 20},
		{body: "", want: 20},
		{body: "limit_fan_out:\n", want: 20},
		{body: "limit_fan_out: 0\n", want: 20, wantErr: true},
		{body: "limit_fan_out: -3\n", want: 20, wantErr: true},
		{body: "limit_fan_out: 101\n", want: 20, wantErr: true},
		{body: "limit_fan_out: many\n", want: 20, wantErr: true},
		{body: "limit_fan_out: 2.5\n", want: 20, wantErr: true},
	} {
		pop := Config.PushSimpleResource(extenderLimitFanOutConfigResourceName, []byte(c.body))
		fanOut, err := extenderLimitFanOutFromConfig(Config.SimpleResource(extenderLimitFanOutConfigResourceName))
		read := readExtenderLimitFanOut()
		pop()
		if fanOut != c.want || read != c.want || (err != nil) != c.wantErr {
			t.Errorf("%q: fan-out %d, read %d, error %v; want %d, error %t", c.body, fanOut, read, err, c.want, c.wantErr)
		}
	}
}

// A config without the resource is an operator who set nothing: the default,
// and no error to look at. One that can't be read is an error.
func TestExtenderLimitFanOutWithoutAResource(t *testing.T) {
	if fanOut, err := extenderLimitFanOutFromConfig(nil, ErrResourceNotFound); fanOut != 20 || err != nil {
		t.Errorf("no resource: fan-out %d, error %v; want 20 and none", fanOut, err)
	}
	if fanOut, err := extenderLimitFanOutFromConfig(nil, ErrResourceUnavailable); fanOut != 20 || err == nil {
		t.Errorf("an unreadable resource: fan-out %d, error %v; want 20 and an error", fanOut, err)
	}
}

// The process's fan-out is exported as it is used.
func TestExtenderLimitFanOutIsExported(t *testing.T) {
	fanOut := ExtenderLimitFanOut()
	if fanOut < 1 {
		t.Fatalf("fan-out %d, want at least 1", fanOut)
	}
	if got := testutil.ToFloat64(extenderLimitFanOutGauge); got != float64(fanOut) {
		t.Errorf("exported %v, want %d", got, fanOut)
	}
}
