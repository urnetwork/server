package sidecart3

// An app's own device in a T3 world, beside the devices the world starts itself.

import (
	"github.com/urnetwork/sidecar"
)

// A device of network whose sidecar an app runs, for the world's calls that take one. Its follower and its evs client
// are the ones the app has now, so a case makes another after the app starts again. The app closes its own sidecar:
// Close here ends nothing, and Restart is refused.
func NewT3AppDevice(network *T3Network, name string, settings *sidecar.SidecarSettings, app *sidecar.Sidecar) *T3Device {
	host := &T3Sidecar{Name: name, Settings: settings, running: app, closed: true}
	host.closeOnce.Do(func() {})
	return &T3Device{T3Sidecar: host, Network: network, MemberId: network.MemberId(), follower: app.ConfigFollower(), evs: app.EvsClient()}
}
