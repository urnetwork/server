package model

// Where a sign-up came from (network_acquisition_model.go): the allowlist and
// its normalization, read as the clients' rules (react/src/lib/acquisition.js
// and sdk acquisition.go apply the same vectors), the decoding that never
// refuses a sign-up, and the one row per network. Every value is synthetic.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Every allowlisted field is kept, normalized.
func TestNormalizeNetworkAcquisitionKeepsTheAllowlist(t *testing.T) {
	acquisition := NormalizeNetworkAcquisition(&NetworkAcquisitionArgs{
		Channel:      " Web ",
		UtmSource:    "Newsletter",
		UtmMedium:    "email",
		UtmCampaign:  "Spring Sale",
		UtmContent:   "hero-button",
		UtmTerm:      "private  vpn",
		ReferrerHost: "WWW.Forum.Example.",
		LandingPath:  "/Blog/Some-Post?utm_source=newsletter#top",
	})
	want := NetworkAcquisition{
		Channel:      "web",
		UtmSource:    "newsletter",
		UtmMedium:    "email",
		UtmCampaign:  "spring_sale",
		UtmContent:   "hero-button",
		UtmTerm:      "private_vpn",
		ReferrerHost: "forum.example",
		LandingPath:  "/blog/some-post",
	}
	if acquisition == nil || *acquisition != want {
		t.Fatalf("acquisition %+v, want %+v", acquisition, want)
	}
	if play := NormalizeNetworkAcquisition(&NetworkAcquisitionArgs{Channel: "PLAY", UtmSource: "google-play", UtmMedium: "organic"}); play == nil || play.Channel != NetworkAcquisitionChannelPlay || play.UtmSource != "google-play" || play.UtmMedium != "organic" {
		t.Fatalf("play acquisition %+v", play)
	}
}

// A utm_* value that is not a short token of [a-z0-9._-], or reads as an id,
// is dropped; words and dates are kept.
func TestNormalizeNetworkAcquisitionValueDropsIdsAndOddValues(t *testing.T) {
	for _, value := range []string{"visitor@example.com", "<script>", strings.Repeat("c", 65), "a1b2c3d4e5f6a7b8c9d0", "01JDZ8Q2V9T6X4R3M7N5P0K1HC", "0f8fad5b-d9cb-469f-a165-70867728950e", "été", "", "   ", "a/b", "x?y=z"} {
		if normalized := normalizeNetworkAcquisitionValue(value); normalized != "" {
			t.Errorf("value %q kept as %q", value, normalized)
		}
	}
	for _, value := range []string{"spring_sale", "launch-v2", "partner.example", "blackfriday2026", "summer_2026_promo", strings.Repeat("c", 64)} {
		if normalized := normalizeNetworkAcquisitionValue(value); normalized != value {
			t.Errorf("value %q normalized to %q", value, normalized)
		}
	}
}

// Only a bare public host is a referrer.
func TestNormalizeNetworkAcquisitionReferrerHost(t *testing.T) {
	for _, host := range []string{"192.0.2.10", "[2001:db8::10]", "2001:db8::10", "printer.local", "wiki.corp", "localhost", "files.internal", "nas.lan", "ur.io", "app.ur.io", "forum.example/thread", "forum.example:8443", "user@forum.example", "https://www.forum.example/thread/42?ref=abc", strings.Repeat("a", 130) + ".example", "-bad.example", ""} {
		if normalized := normalizeNetworkAcquisitionReferrerHost(host); normalized != "" {
			t.Errorf("referrer %q kept as %q", host, normalized)
		}
	}
	for host, want := range map[string]string{
		"WWW.News.Example.":  "news.example",
		"old.reddit.example": "old.reddit.example",
		"search.example":     "search.example",
		"xn--80ak6aa92e.com": "xn--80ak6aa92e.com",
	} {
		if normalized := normalizeNetworkAcquisitionReferrerHost(host); normalized != want {
			t.Errorf("referrer %q normalized to %q, want %q", host, normalized, want)
		}
	}
}

// A landing path loses its query and fragment, ends before an odd segment,
// keeps at most 4 segments and 128 characters, and hides an id segment.
func TestNormalizeNetworkAcquisitionLandingPath(t *testing.T) {
	for path, want := range map[string]string{
		"/pricing?gclid=synthetic-gclid#plans": "/pricing",
		"/f/0123456789abcdef0123/x":            "/f/-/x",
		"/zh/blog/%E4%B8%AD%E6%96%87":          "/zh/blog",
		"/a/b/c/d/e/f":                         "/a/b/c/d",
		"/../app":                              "/",
		"/":                                    "/",
		"//de//products/":                      "/de/products",
		"pricing":                              "",
		"":                                     "",
	} {
		if normalized := normalizeNetworkAcquisitionLandingPath(path); normalized != want {
			t.Errorf("path %q normalized to %q, want %q", path, normalized, want)
		}
	}
	long := "/" + strings.Repeat("a", 60) + "/" + strings.Repeat("b", 60) + "/" + strings.Repeat("c", 60)
	if normalized := normalizeNetworkAcquisitionLandingPath(long); networkAcquisitionPathMaxLength < len(normalized) || normalized != "/"+strings.Repeat("a", 60)+"/"+strings.Repeat("b", 60) {
		t.Errorf("long path normalized to %q", normalized)
	}
}

// Nothing allowlisted is no acquisition at all.
func TestNormalizeNetworkAcquisitionWithNothingAllowlisted(t *testing.T) {
	for _, args := range []*NetworkAcquisitionArgs{nil, {}, {Channel: "carrier-pigeon", UtmSource: "@@@"}} {
		if acquisition := NormalizeNetworkAcquisition(args); acquisition != nil {
			t.Errorf("args %+v normalized to %+v", args, acquisition)
		}
	}
}

// The field never refuses the request it rides on: a value that is not an
// object is empty, a field that is not a string is dropped, unknown keys are
// never read.
func TestNetworkAcquisitionArgsDecodeNeverFails(t *testing.T) {
	for _, body := range []string{`"web"`, `7`, `[]`, `true`, `{"channel": ["web"], "utm_source": {"a": 1}}`, `{"utm_source": 5}`} {
		var networkCreate NetworkCreateArgs
		if err := json.Unmarshal([]byte(`{"terms": true, "acquisition": `+body+`}`), &networkCreate); err != nil {
			t.Fatalf("acquisition %s refused the request: %v", body, err)
		}
		if !networkCreate.Terms || NormalizeNetworkAcquisition(networkCreate.Acquisition) != nil {
			t.Errorf("acquisition %s decoded to %+v", body, networkCreate.Acquisition)
		}
	}
	var networkCreate NetworkCreateArgs
	if err := json.Unmarshal([]byte(`{"terms": true, "acquisition": {"channel": "web", "utm_source": "reddit", "gclid": "synthetic-gclid", "utm_medium": null}}`), &networkCreate); err != nil {
		t.Fatal(err)
	}
	if want := (NetworkAcquisitionArgs{Channel: "web", UtmSource: "reddit"}); networkCreate.Acquisition == nil || *networkCreate.Acquisition != want {
		t.Fatalf("acquisition decoded to %+v, want %+v", networkCreate.Acquisition, want)
	}
	var absent NetworkCreateArgs
	if err := json.Unmarshal([]byte(`{"terms": true, "acquisition": null}`), &absent); err != nil || absent.Acquisition != nil {
		t.Fatalf("a null acquisition decoded to %+v, %v", absent.Acquisition, err)
	}
}

// A network keeps the first acquisition written for it: a replayed create
// changes nothing.
func TestSetNetworkAcquisitionKeepsTheFirst(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		createTime := server.NowUtc().Truncate(time.Microsecond)
		first := &NetworkAcquisition{Channel: NetworkAcquisitionChannelWeb, UtmSource: "reddit", LandingPath: "/"}
		if !SetNetworkAcquisition(ctx, networkId, first, createTime) {
			t.Fatal("the first acquisition was not written")
		}
		if SetNetworkAcquisition(ctx, networkId, &NetworkAcquisition{Channel: NetworkAcquisitionChannelWeb, UtmSource: "newsletter"}, createTime.Add(time.Minute)) {
			t.Fatal("a second acquisition replaced the first")
		}
		stored := GetNetworkAcquisition(ctx, networkId)
		if stored == nil || !stored.CreateTime.Equal(createTime) {
			t.Fatalf("stored %+v, want the first, created at %s", stored, createTime)
		}
		want := NetworkAcquisition{NetworkId: networkId, Channel: "web", UtmSource: "reddit", LandingPath: "/", CreateTime: stored.CreateTime}
		if *stored != want {
			t.Fatalf("stored %+v, want %+v", stored, want)
		}
		if GetNetworkAcquisition(ctx, server.NewId()) != nil {
			t.Fatal("a network without a sign-up acquisition has one")
		}
	})
}
