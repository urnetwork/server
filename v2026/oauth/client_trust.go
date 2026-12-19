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
// "mcp.bringyour.com"). Names are compared by their skeleton, so case,
// spacing, punctuation, accents, invisible characters, compatibility forms and
// letters drawn alike do not make a different name.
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
			if latin, ok := lookalikes[c]; ok {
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

	for 0 < len(words) && fillerWords[skeleton(words[0].text)] {
		words = words[1:]
	}
	if len(words) == 0 {
		return false
	}
	// "BringYour" is one word, since "bring your own ..." is a common name
	if strings.HasPrefix(skeleton(words[0].text), skeleton("bringyour")) {
		return true
	}
	// the first words run together, so "UR network" and "U.R." are caught
	joined := ""
	for i := 0; i < len(words) && i < 3; i += 1 {
		joined += words[i].text
		joinedSkeleton := skeleton(joined)
		if strings.HasPrefix(joinedSkeleton, skeleton("urnetwork")) {
			return true
		}
		if joinedSkeleton == skeleton("ur") || joinedSkeleton == skeleton("urio") {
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
		label := skeleton(words[i].text)
		if strings.HasPrefix(label, skeleton("urnetwork")) || strings.HasPrefix(label, skeleton("bringyour")) || label == skeleton("ur") {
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
		words[skeleton(word)] = true
	}
	return words
}()

// Collapses the characters and pairs drawn alike: 0 and o; 1, i and l; the
// digits used as letters; rn and m; vv and w.
func skeleton(word string) string {
	folded := strings.Map(func(c rune) rune {
		switch c {
		case '0':
			return 'o'
		case '1', 'i':
			return 'l'
		case '3':
			return 'e'
		case '4':
			return 'a'
		case '5':
			return 's'
		case '6', '8':
			return 'b'
		case '7':
			return 't'
		case '9':
			return 'g'
		}
		return c
	}, word)
	return skeletonPairs.Replace(folded)
}

var skeletonPairs = strings.NewReplacer("rn", "m", "vv", "w")

// Letters of other scripts drawn like a latin letter, by the letter: a curated
// subset of unicode's confusables (uts 39) covering the cyrillic, greek,
// armenian, cherokee and lisu forms, small capitals and barred letters. Each
// letter's other case passes for the same latin letter unless it is listed
// itself (greek eta is drawn as H, its small form as n).
var lookalikeLetters = map[rune]string{
	'a': "\u0430\u0410\u03b1\u0391\u0251\u1d00\u13aa\ua4ee",
	'b': "\u0432\u0412\u044c\u042c\u03b2\u0392\u0299\u0180\u13f4\ua4d0",
	'c': "\u0441\u0421\u1d04\u13df\ua4da",
	'd': "\u0501\u13a0\u1d05\ua4d3\u0111",
	'e': "\u0435\u0415\u0454\u03b5\u0395\u1d07\u13ac\ua4f0",
	'f': "\ua730\ua4dd",
	'g': "\u0261\u0262\u0581\u050c\u13c0\ua4d6",
	'h': "\u04bb\u04ba\u043d\u041d\u0397\u029c\u0570\u13bb\ua4e7\u0127",
	'i': "\u0456\u0406\u03b9\u0399\u0131\u026a\u0269\u0268\ua4f2",
	'j': "\u0458\u0408\u03f3\u037f\u0237\u1d0a\u13ab\ua4d9",
	'k': "\u043a\u041a\u03ba\u039a\u1d0b\u13e6\ua4d7",
	'l': "\u04cf\u04c0\u029f\u053c\u13de\ua4e1\u0142",
	'm': "\u043c\u041c\u039c\u1d0d\u13b7\ua4df",
	'n': "\u043f\u03b7\u039d\u0274\u0578\u057c\u014b\u019e\u0272\ua4e0",
	'o': "\u043e\u041e\u03bf\u039f\u0585\u0555\u1d0f\u00f8\u0275\ua4f3",
	'p': "\u0440\u0420\u03c1\u03a1\u1d18\u13e2\ua4d1",
	'q': "\u051b\u051a\u0566",
	'r': "\u0433\u0280\u027e\u027c\u027d\u024d\u044f\u042f\u13a1\ua4e3",
	's': "\u0455\u0405\ua731\u13da\ua4e2",
	't': "\u0442\u0422\u03c4\u03a4\u1d1b\u0167\u13a2\ua4d4",
	'u': "\u057d\u054d\u03c5\u03bc\u1d1c\u028a\u028b\u0289\u0446\u045f\ua4f4",
	'v': "\u03bd\u1d20\u13d9\ua4e6",
	'w': "\u051d\u051c\u0448\u03c9\u1d21\u0561\u026f\u13b3\ua4ea",
	'x': "\u0445\u0425\u03c7\u03a7\ua4eb",
	'y': "\u0443\u0423\u04af\u04ae\u03b3\u03a5\u028f\u13a9\ua4ec",
	'z': "\u0396\u1d22\u13c3\ua4dc",
}

// Each lookalike by the latin letter it passes for.
var lookalikes = func() map[rune]rune {
	lookalikes := map[rune]rune{}
	for latin, letters := range lookalikeLetters {
		for _, c := range letters {
			lookalikes[c] = latin
		}
	}
	for latin, letters := range lookalikeLetters {
		for _, c := range letters {
			for _, other := range []rune{unicode.ToLower(c), unicode.ToUpper(c)} {
				if _, ok := lookalikes[other]; !ok && other != c {
					lookalikes[other] = latin
				}
			}
		}
	}
	return lookalikes
}()
