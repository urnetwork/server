// Advisory metadata shares a parser with connect's header and frame transports.
package session

import (
	"context"
	"net/http"

	"github.com/urnetwork/connect/v2026"
)

const ClientInfoHeader = connect.ClientInfoHeader
const ClientInfoMaxBytes = connect.ClientInfoMaxBytes

// The distributions an app's build reports in ClientInfo.Distribution
// (connect.ClientDistribution*, which the apps' sdk exports too). The parser
// keeps a value only with the device type it pairs with; "" is unknown.
const (
	ClientDistributionAppStore         = connect.ClientDistributionAppStore
	ClientDistributionMacDirect        = connect.ClientDistributionMacDirect
	ClientDistributionPlay             = connect.ClientDistributionPlay
	ClientDistributionAndroidDirect    = connect.ClientDistributionAndroidDirect
	ClientDistributionSolanaDapp       = connect.ClientDistributionSolanaDapp
	ClientDistributionEthosDapp        = connect.ClientDistributionEthosDapp
	ClientDistributionWindows          = connect.ClientDistributionWindows
	ClientDistributionLinux            = connect.ClientDistributionLinux
	ClientDistributionLinuxAppimage    = connect.ClientDistributionLinuxAppimage
	ClientDistributionLinuxFlatpak     = connect.ClientDistributionLinuxFlatpak
	ClientDistributionWeb              = connect.ClientDistributionWeb
	ClientDistributionExtensionChrome  = connect.ClientDistributionExtensionChrome
	ClientDistributionExtensionFirefox = connect.ClientDistributionExtensionFirefox
)

type ClientInfo = connect.ClientInfo
type SessionLastUsed struct {
	UnixTime int64 `json:"unix_time"`
	// empty: a use keeps no place (owner, 2026-12-10), and a use a release
	// before kept with its place is rewritten without it after the deploy
	// (session_use_places.go). The keys stay, as empty strings, for the apps
	// that read them
	City        string `json:"city"`
	Region      string `json:"region"`
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	DeviceType  string `json:"device_type"`
	AppVersion  string `json:"app_version"`
	// how the using client's build reached its device
	// (ClientInfo.Distribution, ClientDistribution*): the browser extension
	// (extension_chrome, extension_firefox) shares the site's device type,
	// web. "" is unknown, as in every use recorded before it was kept.
	Distribution string `json:"distribution"`
}

func UnknownClientInfo() ClientInfo { return connect.UnknownClientInfo() }

// The client info of the request whose session ctx belongs to, for work that
// runs under the session's context. Unknown under any other context.
func RequestClientInfoFromContext(ctx context.Context) ClientInfo {
	if clientSession, ok := ctx.Value(clientObservationContextKey{}).(*ClientSession); ok && clientSession != nil {
		return clientSession.ClientInfo
	}
	return UnknownClientInfo()
}

func ParseClientInfo(encoded, legacy string) ClientInfo {
	return connect.ParseClientInfo(encoded, legacy)
}
func ClientInfoFromHeader(header http.Header) ClientInfo { return connect.ClientInfoFromHeader(header) }
