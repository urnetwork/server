package socketshost

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/socketsservice"
)

// connect.yml's browser_origins as the block takes it: each exact https origin once. A missing file, a missing key, one
// that is no list and a file that can't be read name no page, so nothing opens by a mistake.
func TestBrowserOriginsFromConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WARP_CONFIG_HOME", home)
	t.Setenv("WARP_ENV", "test")
	if origins := BrowserOriginsFromConfig(); len(origins) != 0 {
		t.Fatalf("with no connect.yml: %q", origins)
	}
	const page = "https://sidecar.ur.example"
	for _, c := range []struct {
		config string
		want   []string
	}{
		{config: ""},
		{config: "typed_resident_records: true\n"},
		{config: "browser_origins: []\n"},
		{config: "browser_origins: [" + page + "]\n", want: []string{page}},
		{config: "browser_origins:\n  - " + page + "\n  - " + page + "\n  - '*'\n  - https://*.ur.example\n  - " + page + "/v1/\n  - http://sidecar.ur.example\n", want: []string{page}},
		{config: "browser_origins: [" + page + "\n"},
		{config: "browser_origins: " + page + "\n"},
	} {
		if err := os.WriteFile(filepath.Join(home, browserOriginsResourceName), []byte(c.config), 0600); err != nil {
			t.Fatal(err)
		}
		origins := BrowserOriginsFromConfig()
		if !slices.Equal(origins, c.want) {
			t.Errorf("%q: %q", c.config, origins)
		}
		settings := socketsservice.DefaultSocketsSettings()
		settings.BrowserOrigins = origins
		if err := settings.Validate(); err != nil {
			t.Errorf("%q: the engine refuses what the block read: %v", c.config, err)
		}
	}
}
