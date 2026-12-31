package localclient

import (
	"testing"
)

// Pure: a key history read may say it reads registration v2, and no other
// request carries a query.
func TestAuthorityKeyHistoryRegistrationV2Query(t *testing.T) {
	authority := &Authority{apiUrl: "https://api.local"}
	for _, test := range []struct {
		url            string
		path           string
		registrationV2 bool
		ok             bool
	}{
		{url: "https://api.local/key/0189f7c6-0000-4000-8000-000000000001/history", path: "/key/0189f7c6-0000-4000-8000-000000000001/history", ok: true},
		{url: "https://api.local/key/0189f7c6-0000-4000-8000-000000000001/history?registration=v2", path: "/key/0189f7c6-0000-4000-8000-000000000001/history", registrationV2: true, ok: true},
		{url: "https://api.local/key/0189f7c6-0000-4000-8000-000000000001?registration=v2"},
		{url: "https://api.local/key/0189f7c6-0000-4000-8000-000000000001/history?registration=v3"},
		{url: "https://api.local/key/0189f7c6-0000-4000-8000-000000000001/history?registration=v2&other=1"},
		{url: "https://api.local/network/clients?registration=v2"},
		{url: "https://api.local/key/0189f7c6-0000-4000-8000-000000000001/history#v2"},
		{url: "https://elsewhere/key/0189f7c6-0000-4000-8000-000000000001/history"},
	} {
		path, registrationV2, err := authority.requestPathQuery(test.url)
		if (err == nil) != test.ok || path != test.path || registrationV2 != test.registrationV2 {
			t.Fatalf("%s: path %q registration v2 %t error %v", test.url, path, registrationV2, err)
		}
		if plain, err := authority.requestPath(test.url); (err == nil) != test.ok || plain != test.path {
			t.Fatalf("%s: requestPath %q %v", test.url, plain, err)
		}
	}
}
