package model

// Where a sign-up came from (network_acquisition, server
// network_acquisition_schema.go): the `acquisition` a network create carries
// (connect api/bringyour.yml NetworkAcquisition), kept once for the network it
// created. ur.io sends what the visitor's tab saw on its first page; the
// Android Play build sends the utm_* values of its install referrer.
//
// First-party and coarse, whatever the client sent: only the allowlisted
// fields are read, each normalized here, and a field that does not normalize
// is dropped.
//   - channel: "web" or "play".
//   - utm_source, utm_medium, utm_campaign, utm_content, utm_term: lowercase,
//     whitespace as "_", 1 to 64 characters of [a-z0-9._-], and nothing that
//     reads as an id or a token (a UUID, or a run of 16 or more letters and
//     digits with a digit among them).
//   - referrer_host: a bare public host, lowercase, without a leading "www.":
//     no scheme, port or path, no IP address, no private or unknown top-level
//     domain, not ur.io's own, at most 128 characters.
//   - landing_path: the path without its query or fragment, lowercase, at most
//     4 segments of [a-z0-9._~-] and 128 characters; the path ends before the
//     first segment outside that set, and a segment that reads as an id
//     becomes "-".
// Unknown keys are dropped, so a click id (gclid, fbclid, msclkid), a cookie,
// a visitor or device id, an address or a user agent is never stored. A
// malformed acquisition never refuses the sign-up: it decodes as empty. ur.io
// applies the same rules before it sends (react/src/lib/acquisition.js), and
// the sdk to the Play install referrer (sdk acquisition.go).
//
// One row per network, written once, after the network's create committed
// (controller/network_acquisition.go); the account deletion's cleanup removes
// it (network_deletion_cleanup.go). Functions are safe for concurrent use.

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/urnetwork/server/v2026"
)

// The channels an acquisition names.
const (
	NetworkAcquisitionChannelWeb  = "web"
	NetworkAcquisitionChannelPlay = "play"
)

// The format's bounds (connect api/bringyour.yml NetworkAcquisition); the
// lengths are network_acquisition's column widths.
const (
	networkAcquisitionHostMaxLength   = 128
	networkAcquisitionPathMaxLength   = 128
	networkAcquisitionPathMaxSegments = 4
	// a run of letters and digits this long, with a digit in it, reads as an
	// id or a token rather than a word
	networkAcquisitionIdRunLength = 16
)

var (
	networkAcquisitionValuePattern       = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)
	networkAcquisitionHostPattern        = regexp.MustCompile(`^[a-z0-9.-]+$`)
	networkAcquisitionHostLabelPattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	networkAcquisitionPathSegmentPattern = regexp.MustCompile(`^[a-z0-9._~-]+$`)
	networkAcquisitionUuidPattern        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Top-level domains that name no public site: a referrer there is someone's
// own network.
var networkAcquisitionPrivateTlds = map[string]bool{
	"local":       true,
	"localhost":   true,
	"localdomain": true,
	"internal":    true,
	"intranet":    true,
	"lan":         true,
	"home":        true,
	"corp":        true,
	"private":     true,
	"arpa":        true,
	"onion":       true,
}

// ur.io's own hosts: a referrer there is another page of the site.
var networkAcquisitionOwnHosts = []string{"ur.io"}

// The `acquisition` object of a network create, as the client sent it.
// Decoding never fails: a value that is not an object is empty, and a field
// that is not a string is dropped, so a malformed acquisition cannot refuse
// the sign-up it rides on.
type NetworkAcquisitionArgs struct {
	Channel      string `json:"channel,omitempty"`
	UtmSource    string `json:"utm_source,omitempty"`
	UtmMedium    string `json:"utm_medium,omitempty"`
	UtmCampaign  string `json:"utm_campaign,omitempty"`
	UtmContent   string `json:"utm_content,omitempty"`
	UtmTerm      string `json:"utm_term,omitempty"`
	ReferrerHost string `json:"referrer_host,omitempty"`
	LandingPath  string `json:"landing_path,omitempty"`
}

// Reads the allowlisted string fields of an object and nothing else; never
// fails.
func (self *NetworkAcquisitionArgs) UnmarshalJSON(data []byte) error {
	*self = NetworkAcquisitionArgs{}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil
	}
	text := func(key string) string {
		var value string
		if raw, ok := fields[key]; ok && json.Unmarshal(raw, &value) == nil {
			return value
		}
		return ""
	}
	*self = NetworkAcquisitionArgs{
		Channel:      text("channel"),
		UtmSource:    text("utm_source"),
		UtmMedium:    text("utm_medium"),
		UtmCampaign:  text("utm_campaign"),
		UtmContent:   text("utm_content"),
		UtmTerm:      text("utm_term"),
		ReferrerHost: text("referrer_host"),
		LandingPath:  text("landing_path"),
	}
	return nil
}

// A network's acquisition as stored: the allowlisted fields, normalized, ""
// for each one the client did not send or that did not normalize.
type NetworkAcquisition struct {
	NetworkId    server.Id
	Channel      string
	UtmSource    string
	UtmMedium    string
	UtmCampaign  string
	UtmContent   string
	UtmTerm      string
	ReferrerHost string
	LandingPath  string
	CreateTime   time.Time
}

// The fields a client sent, normalized; nil when none is left, or for none.
func NormalizeNetworkAcquisition(args *NetworkAcquisitionArgs) *NetworkAcquisition {
	if args == nil {
		return nil
	}
	acquisition := &NetworkAcquisition{
		Channel:      normalizeNetworkAcquisitionChannel(args.Channel),
		UtmSource:    normalizeNetworkAcquisitionValue(args.UtmSource),
		UtmMedium:    normalizeNetworkAcquisitionValue(args.UtmMedium),
		UtmCampaign:  normalizeNetworkAcquisitionValue(args.UtmCampaign),
		UtmContent:   normalizeNetworkAcquisitionValue(args.UtmContent),
		UtmTerm:      normalizeNetworkAcquisitionValue(args.UtmTerm),
		ReferrerHost: normalizeNetworkAcquisitionReferrerHost(args.ReferrerHost),
		LandingPath:  normalizeNetworkAcquisitionLandingPath(args.LandingPath),
	}
	if acquisition.Channel == "" &&
		acquisition.UtmSource == "" &&
		acquisition.UtmMedium == "" &&
		acquisition.UtmCampaign == "" &&
		acquisition.UtmContent == "" &&
		acquisition.UtmTerm == "" &&
		acquisition.ReferrerHost == "" &&
		acquisition.LandingPath == "" {
		return nil
	}
	return acquisition
}

// A channel the format names, lowercase; "" for any other.
func normalizeNetworkAcquisitionChannel(channel string) string {
	switch normalized := strings.ToLower(strings.TrimSpace(channel)); normalized {
	case NetworkAcquisitionChannelWeb, NetworkAcquisitionChannelPlay:
		return normalized
	default:
		return ""
	}
}

// Whether a value or a path segment reads as an id or a token: a UUID, or a
// run of 16 or more letters and digits with a digit among them.
func networkAcquisitionLooksLikeId(text string) bool {
	if networkAcquisitionUuidPattern.MatchString(text) {
		return true
	}
	runs := strings.FieldsFunc(text, func(r rune) bool {
		return r == '.' || r == '_' || r == '~' || r == '-'
	})
	for _, run := range runs {
		if networkAcquisitionIdRunLength <= len(run) && strings.ContainsAny(run, "0123456789") {
			return true
		}
	}
	return false
}

// A utm_* value: lowercase, whitespace as "_", 1 to 64 characters of
// [a-z0-9._-] that do not read as an id; "" otherwise.
func normalizeNetworkAcquisitionValue(value string) string {
	text := strings.Join(strings.FieldsFunc(strings.ToLower(value), unicode.IsSpace), "_")
	if !networkAcquisitionValuePattern.MatchString(text) || networkAcquisitionLooksLikeId(text) {
		return ""
	}
	return text
}

// A referrer host: a bare public host, lowercase, without a leading "www.";
// "" for anything else.
func normalizeNetworkAcquisitionReferrerHost(host string) string {
	text := strings.ToLower(strings.TrimSpace(host))
	text = strings.TrimSuffix(text, ".")
	text = strings.TrimPrefix(text, "www.")
	if text == "" || networkAcquisitionHostMaxLength < len(text) || !networkAcquisitionHostPattern.MatchString(text) {
		return ""
	}
	labels := strings.Split(text, ".")
	if len(labels) < 2 {
		return ""
	}
	for _, label := range labels {
		if !networkAcquisitionHostLabelPattern.MatchString(label) {
			return ""
		}
	}
	// a top-level domain of digits is an IPv4 address
	tld := labels[len(labels)-1]
	if !strings.ContainsFunc(tld, func(r rune) bool { return 'a' <= r && r <= 'z' }) || networkAcquisitionPrivateTlds[tld] {
		return ""
	}
	for _, own := range networkAcquisitionOwnHosts {
		if text == own || strings.HasSuffix(text, "."+own) {
			return ""
		}
	}
	return text
}

// A landing path: lowercase, without its query or fragment, at most 4
// segments of [a-z0-9._~-] and 128 characters, ending before the first
// segment outside that set, a segment that reads as an id as "-"; "" for a
// value that is not a path.
func normalizeNetworkAcquisitionLandingPath(pathname string) string {
	path := pathname
	if i := strings.IndexAny(path, "?#"); 0 <= i {
		path = path[:i]
	}
	path = strings.ToLower(path)
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	segments := []string{}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" {
			continue
		}
		if networkAcquisitionPathMaxSegments <= len(segments) {
			break
		}
		if segment == "." || segment == ".." || !networkAcquisitionPathSegmentPattern.MatchString(segment) {
			break
		}
		kept := segment
		if networkAcquisitionLooksLikeId(segment) {
			kept = "-"
		}
		if networkAcquisitionPathMaxLength < len("/"+strings.Join(append(slices.Clone(segments), kept), "/")) {
			break
		}
		segments = append(segments, kept)
	}
	return "/" + strings.Join(segments, "/")
}

// Keeps the network's acquisition, once: a network that has one keeps it, so
// a replayed create changes nothing. Returns whether this call wrote it.
func SetNetworkAcquisition(
	ctx context.Context,
	networkId server.Id,
	acquisition *NetworkAcquisition,
	createTime time.Time,
) (written bool) {
	if acquisition == nil {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_acquisition (
					network_id,
					channel,
					utm_source,
					utm_medium,
					utm_campaign,
					utm_content,
					utm_term,
					referrer_host,
					landing_path,
					create_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
				ON CONFLICT (network_id) DO NOTHING
			`,
			networkId,
			acquisition.Channel,
			acquisition.UtmSource,
			acquisition.UtmMedium,
			acquisition.UtmCampaign,
			acquisition.UtmContent,
			acquisition.UtmTerm,
			acquisition.ReferrerHost,
			acquisition.LandingPath,
			createTime,
		))
		written = tag.RowsAffected() == 1
	})
	return
}

// The network's acquisition, or nil when its sign-up reported none.
func GetNetworkAcquisition(ctx context.Context, networkId server.Id) (acquisition *NetworkAcquisition) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					network_id,
					channel,
					utm_source,
					utm_medium,
					utm_campaign,
					utm_content,
					utm_term,
					referrer_host,
					landing_path,
					create_time
				FROM network_acquisition
				WHERE network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				acquisition = &NetworkAcquisition{}
				server.Raise(result.Scan(
					&acquisition.NetworkId,
					&acquisition.Channel,
					&acquisition.UtmSource,
					&acquisition.UtmMedium,
					&acquisition.UtmCampaign,
					&acquisition.UtmContent,
					&acquisition.UtmTerm,
					&acquisition.ReferrerHost,
					&acquisition.LandingPath,
					&acquisition.CreateTime,
				))
			}
		})
	})
	return
}
