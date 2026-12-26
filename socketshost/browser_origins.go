// The pages the sockets block answers (owner decision 1440): ur.io's key origin, whose page receives its network's mail
// while it is open, sends mail and reaches its network's store. An environment names it once, in connect.yml's
// browser_origins, by which connect admits the same page's sessions (connect/session_admission_origin.go), so a page that
// may open a session finds the sockets behind it and no other page does. The engine answers it on three routes alone
// (sidecar's socketsservice, socketsRoutes).

package socketshost

import (
	"errors"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/pageorigin"

	"github.com/urnetwork/server"
)

const browserOriginsResourceName = "connect.yml"

// connect.yml's list, read once at the block's start. A missing file or key names no page; so does a file that can't be
// read, which is said so. An entry that is no exact https origin is dropped and said so, with no value, and costs the
// others nothing.
func BrowserOriginsFromConfig() []string {
	entries, err := func() ([]string, error) {
		resource, err := server.Config.SimpleResource(browserOriginsResourceName)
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
		var config struct {
			BrowserOrigins []string `yaml:"browser_origins"`
		}
		if err := yaml.Unmarshal(value, &config); err != nil {
			return nil, err
		}
		return config.BrowserOrigins, nil
	}()
	if err != nil {
		glog.Errorf("[%s]%s is unreadable (%s); no page is answered\n", hostService, browserOriginsResourceName, err)
		return nil
	}
	origins := []string{}
	for _, entry := range entries {
		if err := pageorigin.Check(entry); err != nil {
			glog.Errorf("[%s]%s lists a browser origin that is %s; it is not answered\n", hostService, browserOriginsResourceName, err)
			continue
		}
		if !slices.Contains(origins, entry) {
			origins = append(origins, entry)
		}
	}
	return origins
}
