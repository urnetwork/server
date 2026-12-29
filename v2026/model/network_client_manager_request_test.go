package model

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
)

// The requests the account manager's Generate Auth Client form sends, with
// every field filled in, name only fields auth-client reads. auth-client
// ignores a name it does not know, so a renamed field would lose its value
// with no error on either side. The manager's own test holds its form to the
// same requests (tests/fixtures/auth-client-requests.json there, a copy of
// testdata/manager_auth_client_requests.json).
func TestManagerAuthClientRequestNames(t *testing.T) {
	requestsJson, err := os.ReadFile("testdata/manager_auth_client_requests.json")
	connect.AssertEqual(t, err, nil)
	decoder := json.NewDecoder(bytes.NewReader(requestsJson))
	decoder.DisallowUnknownFields()
	var requests []*AuthNetworkClientArgs
	if err := decoder.Decode(&requests); err != nil {
		t.Fatalf("auth-client does not read a field the manager sends: %v", err)
	}
	connect.AssertEqual(t, len(requests), 2)

	for i, want := range []*sdk.PerformanceProfile{
		{WindowType: sdk.WindowTypeQuality},
		{
			WindowType: sdk.WindowTypeSpeed,
			WindowSize: &sdk.WindowSizeSettings{
				WindowSizeMin:            2,
				WindowSizeMax:            4,
				WindowSizeHardMax:        6,
				WindowSizeReconnectScale: 0.5,
				KeepHealthiestCount:      1,
				Ulimit:                   8,
			},
		},
	} {
		performanceProfile := requests[i].ProxyConfig.InitialDeviceState.PerformanceProfile
		if !reflect.DeepEqual(performanceProfile, want) {
			t.Fatalf("request %d: read the performance profile as %+v, want %+v", i, performanceProfile, want)
		}
		connect.AssertEqual(t, validatePerformanceProfile(performanceProfile), nil)
	}
}
