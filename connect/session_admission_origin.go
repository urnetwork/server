package connect

// C4's Origin allowlist (sidecar DESIGN §4.6's C4 row and §18.8's carrier row; owner decision 794; HARN-M13-02): the
// platform's admission of a browser's WebSocket by the page's Origin, which a browser sends with every upgrade and no
// page can forge. A request with no Origin is no browser's, since a browser always sends one: every native client is
// one, and it is admitted as it always was. A browser's is admitted only when its Origin is exactly one the allowlist
// names, which connect.yml's browser_origins sets per environment: ur.io's key origin, https://sidecar.ur.io, whose
// page Worker reaches the platform over C4 from M13a with its own token, in band (connect's
// transport_carrier_ws_auth.go). Every other Origin is refused before any frame, with a 403 and no upgrade: ur.io's own
// page, which holds no sidecar token (§18.8's pages row), any other site, an opaque origin's "null", and a request that
// sends more than one. The extensions' chrome-extension:// ids and moz-extension: origins come with the extension's
// Worker, Later. The list holds only exact https origins: a wildcard, a path, http: or a loopback host is dropped from
// it, and an empty list, the default, admits no browser at all, so C4 is dark until an environment names its key
// origin.
//
// gorilla's own check, which admitted an Origin naming the request's own host, is replaced by this one in the H1
// handler's upgrader, and the check runs again before anything else the handler does, so a refused Origin costs no rate
// limit, no store and no frame. The Origin is never logged or kept (I-13): a refusal is counted by its result alone.

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/server"
)

// The browser origins a connect handler admits. Safe for concurrent use once made.
type SessionAdmissionOriginSettings struct {
	// Each an exact origin as a browser serializes it in Origin: https, a lowercase host and no default port, path,
	// query or fragment, such as https://sidecar.ur.io. Empty admits no browser.
	BrowserOrigins []string
}

// No browser origin: C4 stays dark until an environment names its key origin (connect.yml's browser_origins).
func DefaultSessionAdmissionOriginSettings() *SessionAdmissionOriginSettings {
	return &SessionAdmissionOriginSettings{
		BrowserOrigins: []string{},
	}
}

// The request header a browser names its page's origin in.
const sessionAdmissionOriginHeader = "Origin"

// Whether r may open a session: one with no Origin is no browser's and is admitted, as every native client always was;
// one with exactly one Origin naming a listed origin byte for byte is admitted; anything else is refused.
func (self *SessionAdmissionOriginSettings) admits(r *http.Request) bool {
	origins, sent := r.Header[sessionAdmissionOriginHeader]
	if !sent {
		return true
	}
	if len(origins) != 1 || origins[0] == "" {
		return false
	}
	return slices.Contains(self.BrowserOrigins, origins[0])
}

// Why an entry of browser_origins was dropped.
var errSessionAdmissionOrigin = errors.New("not an exact https origin a browser sends")

// Checks that origin is one browser_origins may hold: https, a lowercase host that is no loopback or wildcard, no user,
// no default port and nothing after the host.
func checkSessionAdmissionOrigin(origin string) error {
	parsed, err := url.Parse(origin)
	if err != nil {
		return errSessionAdmissionOrigin
	}
	host := parsed.Hostname()
	if parsed.Scheme != "https" || host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.Opaque != "" || strings.Contains(host, "*") || host != strings.ToLower(host) ||
		parsed.Port() == "443" || origin != parsed.Scheme+"://"+parsed.Host {
		return errSessionAdmissionOrigin
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errSessionAdmissionOrigin
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return errSessionAdmissionOrigin
	}
	return nil
}

// The origins of entries that pass checkSessionAdmissionOrigin, each once, in order; the rest are dropped and said so,
// with no value, since one bad entry must admit nothing and cost the others nothing.
func sessionAdmissionBrowserOrigins(entries []string) []string {
	origins := []string{}
	for _, entry := range entries {
		if err := checkSessionAdmissionOrigin(entry); err != nil {
			glog.Errorf("[connect]%s lists a browser origin that is %s; it is not admitted\n", connectConfigResourceName, err)
			continue
		}
		if !slices.Contains(origins, entry) {
			origins = append(origins, entry)
		}
	}
	return origins
}

// connect.yml's key for the allowlist.
type sessionAdmissionOriginConfig struct {
	BrowserOrigins []string `yaml:"browser_origins"`
}

// The defaults with connect.yml's browser_origins over them, read once at the start of a run, as the record formats
// are: a config release reaches connect with its next roll. A missing file or key admits no browser; so does a file
// that cannot be read, which is said so.
func sessionAdmissionOriginSettingsFromConfig() *SessionAdmissionOriginSettings {
	settings := DefaultSessionAdmissionOriginSettings()
	config, err := func() (*sessionAdmissionOriginConfig, error) {
		resource, err := server.Config.SimpleResource(connectConfigResourceName)
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		value, err := resource.BytesE()
		if err != nil {
			return nil, err
		}
		var config sessionAdmissionOriginConfig
		if err := yaml.Unmarshal(value, &config); err != nil {
			return nil, err
		}
		return &config, nil
	}()
	if err != nil {
		glog.Errorf("[connect]%s is unreadable (%s); no browser origin is admitted\n", connectConfigResourceName, err)
		return settings
	}
	if config != nil {
		settings.BrowserOrigins = sessionAdmissionBrowserOrigins(config.BrowserOrigins)
	}
	return settings
}
