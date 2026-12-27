package oauth

// What the consent page may say about a client, and the names a client may not
// register under.
//
// A dynamic or cimd client describes itself: its name, client_uri and logo_uri
// are whatever it sent. The consent page is on ur.io, so a client that called
// itself "URnetwork" and linked ur.io read as URnetwork asking for access to
// itself. Two rules close that:
//   - Only a client URnetwork registered itself (preregistered) is verified.
//     The page labels every other client a third-party app, names where an
//     approval sends the user, and gets the client's client_uri and logo_uri
//     only when they are on that site.
//   - A dynamic or cimd client may not take a name that reads as URnetwork's
//     own: UR, URnetwork, BringYour or ur.io, in any case, spacing, accents or
//     lookalike letters. Registration refuses it, and a client stored under one
//     before this rule cannot start an authorization.

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"

	"github.com/urnetwork/server/v2026/lookalike"
)

// A dynamic or cimd client's name that reads as URnetwork's own.
var ErrReservedClientName = fmt.Errorf("%w: the client_name is reserved", ErrInvalidClientMeta)

// Where an approval sends the user, for the consent page.
const (
	// an https redirect: the page names its host
	RedirectTypeWeb = "web"
	// a native app listening on this device's loopback address
	RedirectTypeLoopback = "loopback"
	// a native app's private-use uri scheme: the page names the scheme
	RedirectTypeApp = "app"
)

// A client URnetwork registered itself. A dynamic or cimd client registered
// itself, so it is a third party whatever it is called.
func (self *Client) Verified() bool {
	return self.ClientType == ClientTypePreregistered
}

// Refuses a client that would pass for URnetwork's own. Preregistered clients
// are URnetwork's and keep their names.
func checkClientName(client *Client) error {
	if !client.Verified() && reservedClientName(client.ClientName) {
		return ErrReservedClientName
	}
	return nil
}

// Fills in who is asking and where approving sends the user. A third-party
// client's client_uri and logo_uri are shown only on the site the code goes
// to, so a client cannot borrow ur.io's link or another site's logo.
func (self *ConsentResult) describeClient(client *Client, redirectUri string) {
	self.ClientName = client.ClientName
	self.ClientType = client.ClientType
	self.Verified = client.Verified()
	// the host of an https redirect, in its ascii form so a lookalike
	// international name does not read as another; the loopback host of a
	// native app on this device; or a native app's private-use scheme
	if redirectUrl, err := url.Parse(redirectUri); err == nil {
		switch redirectUrl.Scheme {
		case "https":
			self.RedirectHost, self.RedirectType = asciiHost(redirectUrl.Hostname()), RedirectTypeWeb
		case "http":
			self.RedirectHost, self.RedirectType = asciiHost(redirectUrl.Hostname()), RedirectTypeLoopback
		default:
			self.RedirectHost, self.RedirectType = strings.ToLower(redirectUrl.Scheme), RedirectTypeApp
		}
	}

	if self.Verified {
		self.ClientUri = client.ClientUri
		self.LogoUri = client.LogoUri
		return
	}
	if self.RedirectType != RedirectTypeWeb {
		return
	}
	site := registrableDomain(self.RedirectHost)
	if site == "" {
		return
	}
	if httpsSite(client.ClientUri) == site {
		self.ClientUri = client.ClientUri
	}
	if httpsSite(client.LogoUri) == site {
		self.LogoUri = client.LogoUri
	}
}

// A host as ascii: an international name in its punycode form, lowercase.
func asciiHost(host string) string {
	if ascii, err := idna.Punycode.ToASCII(strings.ToLower(host)); err == nil {
		return ascii
	}
	// not convertible: escaped, so no character is drawn as another
	return url.PathEscape(strings.ToLower(host))
}

// The registrable domain (public suffix plus one label) of a host, or "" for an
// address, a single label or a bare suffix.
func registrableDomain(host string) string {
	if host == "" || !strings.Contains(host, ".") {
		return ""
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return site
}

// The registrable domain of an https uri, "" otherwise.
func httpsSite(uri string) string {
	if uri == "" {
		return ""
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return ""
	}
	return registrableDomain(asciiHost(parsed.Hostname()))
}

// Reports whether a client name reads as URnetwork's own: it starts, after any
// words like "the" or "official", with UR, URnetwork, BringYour or ur.io, or
// with a host under one of those names ("www.urnetwork.com", "https://ur.io",
// "mcp.bringyour.com"). Names are compared by their skeleton
// (lookalike.Skeleton), so case, spacing, punctuation, accents, invisible
// characters, compatibility forms and letters drawn alike do not make a
// different name.
//
// A name that only mentions URnetwork after its own is allowed: clients name
// the server they connect to, as "Claude Code (urnetwork)".
func reservedClientName(name string) bool {
	// lowercase words, each letter drawn like a latin letter replaced by that
	// letter. Compatibility forms (fullwidth, circled, mathematical letters)
	// fold to their plain letters and accents are dropped. Invisible
	// characters are dropped without splitting a word; any other character
	// that is not a letter or digit splits words. A word joined to the one
	// before by a single dot is a label of the same host.
	type nameWord struct {
		text   string
		dotted bool
	}
	words := []nameWord{}
	var word strings.Builder
	// the characters between the last word and the next
	separator := ""
	dotted := false
	writeLetter := func(c rune) {
		if word.Len() == 0 {
			dotted = 0 < len(words) && separator == "."
			separator = ""
		}
		word.WriteRune(c)
	}
	endWord := func() {
		if 0 < word.Len() {
			words = append(words, nameWord{text: word.String(), dotted: dotted})
			word.Reset()
		}
	}
	for _, c := range norm.NFKD.String(name) {
		switch {
		case unicode.Is(unicode.M, c), unicode.Is(unicode.Cf, c), unicode.Is(unicode.Other_Default_Ignorable_Code_Point, c):
		case c == '@':
			writeLetter('a')
		case c == '$':
			writeLetter('s')
		case unicode.IsLetter(c) || unicode.IsDigit(c):
			if latin, ok := lookalike.Latin(c); ok {
				c = latin
			}
			writeLetter(unicode.ToLower(c))
		default:
			endWord()
			// the ideographic full stop separates the labels of a host too
			if c == '\u3002' {
				c = '.'
			}
			separator += string(c)
		}
	}
	endWord()

	for 0 < len(words) && fillerWords[lookalike.Skeleton(words[0].text)] {
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	// "BringYour" is one word, since "bring your own ..." is a common name.
	// The prefix is read whole even when its r and the next letter fold into
	// an m ("BringYourNetwork"), which a prefix of the skeletons missed
	if lookalike.HasPrefix(words[0].text, "bringyour") {
		return true
	}
	// the first words run together, so "UR network" and "U.R." are caught
	joined := ""
	for i := 0; i < len(words) && i < 3; i += 1 {
		joined += words[i].text
		if lookalike.HasPrefix(joined, "urnetwork") {
			return true
		}
		joinedSkeleton := lookalike.Skeleton(joined)
		if joinedSkeleton == lookalike.Skeleton("ur") || joinedSkeleton == lookalike.Skeleton("urio") {
			return true
		}
	}
	// a name that starts with a host whose name, below its top level, is
	// UR, URnetwork or BringYour: "mcp.bringyour.com", "api.ur.io"
	hostLabels := 1
	for hostLabels < len(words) && words[hostLabels].dotted {
		hostLabels += 1
	}
	for i := 0; i+1 < hostLabels; i += 1 {
		label := words[i].text
		if lookalike.HasPrefix(label, "urnetwork") || lookalike.HasPrefix(label, "bringyour") || lookalike.Skeleton(label) == lookalike.Skeleton("ur") {
			return true
		}
	}
	return false
}

// Words that add nothing to who a client is, as skeletons.
var fillerWords = func() map[string]bool {
	words := map[string]bool{}
	for _, word := range []string{
		"a", "an", "the", "my", "your", "our",
		"official", "verified", "secure",
		"sign", "signin", "log", "login", "in", "into", "on", "to", "with", "for", "via", "by", "of", "and",
		"app", "application", "account", "auth", "oauth",
		// the start of a url or a host
		"http", "https", "www",
	} {
		words[lookalike.Skeleton(word)] = true
	}
	return words
}()
