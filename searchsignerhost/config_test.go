package searchsignerhost

// The block's config (config.go): signing off unless it turns it on, each engine opened, capped and closed by its own
// line, and a file that doesn't read signing nothing.

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/searchsigner"

	"github.com/urnetwork/server"
)

// Signing stays off unless searchsigner.yml sets signing_enabled true (D-CPHASE-9): absent, empty, the key absent, not
// a boolean or false, a key or an engine this build doesn't know, and a key with nothing behind it, each off.
func TestSearchSignerSigningIsOffUnlessItsConfigTurnsItOn(t *testing.T) {
	settings := searchsigner.DefaultSearchSignerSettings()
	settings.Enabled = true
	if HostConfigSettings(settings).Enabled {
		t.Fatal("signing on with no config file")
	}
	for _, text := range []string{
		"", "engines: {brave: {enabled: true}}\n", "signing_enabled: maybe\n", "signing_enabled: false\n", "signing_enabled: [true]\n",
		"signing_enabled: true\nother: true\n", "signing_enabled: true\nengines: {brvae: {enabled: true}}\n",
		"signing_enabled: true\nengines: {brave: {enabled: true, day_max_usd: 0}}\n",
		"signing_enabled: true\nengines: {brave: {enabled: true, day_max_usd: -1}}\n",
		"signing_enabled: true\nengines: {brave: {enabled: true, day_max_usd: 1000001}}\n",
		"signing_enabled: true\nfloat_low_usd: low\n",
		// both engines commented out, one's line emptied, and a cap without its amount: none may fall to the program's caps
		"signing_enabled: true\nengines:\n  # brave: {enabled: true, day_max_usd: 100}\n  # parallel: {enabled: true, day_max_usd: 100}\n",
		"signing_enabled: true\nengines: null\n", "signing_enabled: true\nengines: ~\nfloat_low_usd: 25\n",
		"signing_enabled: true\nengines:\n  brave:\n  parallel: {enabled: true, day_max_usd: 100}\n",
		"signing_enabled: true\nengines:\n  brave: {enabled: true, day_max_usd: }\n",
		"signing_enabled: true\nengines:\n  brave: &none\n  parallel: *none\n",
		"signing_enabled: true\n---\nsigning_enabled: false\n",
	} {
		pop := server.Config.PushSimpleResource(HostConfigFileName, []byte(text))
		on := HostConfigSettings(settings).Enabled
		pop()
		if on {
			t.Fatalf("signing on from %q", text)
		}
	}
	pop := server.Config.PushSimpleResource(HostConfigFileName, []byte("signing_enabled: true\n"))
	defer pop()
	if !HostConfigSettings(settings).Enabled {
		t.Fatal("signing off with signing_enabled true")
	}
}

// Each engine by its own line: open under its day's most, open under the program's where it names none, and closed where
// it is off or left out; no engines line leaves the program's. The caller's settings stay as they were.
func TestSearchSignerConfigEngines(t *testing.T) {
	settings := searchsigner.DefaultSearchSignerSettings()
	program := settings.DayMaxValue
	for _, c := range []struct {
		title string
		text  string
		want  map[string]uint64
		low   uint64
	}{
		{title: "none named", text: "signing_enabled: true\n", want: map[string]uint64{"brave": program, "parallel": program}, low: 25_000_000},
		{title: "both", text: "signing_enabled: true\nengines:\n  brave: {enabled: true, day_max_usd: 100}\n  parallel: {enabled: true}\nfloat_low_usd: 40\n",
			want: map[string]uint64{"brave": 100_000_000, "parallel": program}, low: 40_000_000},
		{title: "one off", text: "signing_enabled: true\nengines:\n  brave: {enabled: false, day_max_usd: 100}\n  parallel: {enabled: true, day_max_usd: 5}\n",
			want: map[string]uint64{"parallel": 5_000_000}, low: 25_000_000},
		{title: "one left out", text: "signing_enabled: true\nengines: {brave: {enabled: true, day_max_usd: 1}}\n", want: map[string]uint64{"brave": 1_000_000}, low: 25_000_000},
		{title: "all closed", text: "signing_enabled: true\nengines: {}\n", want: map[string]uint64{}, low: 25_000_000},
	} {
		read, err := parseHostConfig([]byte(c.text), settings)
		if err != nil {
			t.Errorf("%s: %v", c.title, err)
			continue
		}
		got := map[string]uint64{}
		for name, engine := range read.SearchEngines {
			got[name] = engine.DayMaxValue
		}
		if !read.Enabled || !maps.Equal(got, c.want) || read.FloatLowAmount != c.low {
			t.Errorf("%s: enabled %t, engines %v, low at %d", c.title, read.Enabled, got, read.FloatLowAmount)
		}
		if err := read.Validate(); err != nil {
			t.Errorf("%s: the signer refuses it: %v", c.title, err)
		}
	}
	if settings.Enabled || !slices.Equal(slices.Sorted(maps.Keys(settings.SearchEngines)), []string{"brave", "parallel"}) {
		t.Fatal("the caller's settings changed")
	}
	for text, says := range map[string]string{"engines: {brvae: {enabled: true}}\n": "brvae", "engines:\n": "engines has no value"} {
		if _, err := parseHostConfig([]byte(text), settings); err == nil || !strings.Contains(err.Error(), says) {
			t.Fatalf("%q: %v", text, err)
		}
	}
}
