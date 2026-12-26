package oauth

// Which redirect uris this server sends a user agent to.
//
// The consent page navigates the signed-in user's browser to the redirect uri:
// with the code on approval, and with the error on cancel. A redirect uri is
// accepted only in a form that hands the response to a client, and every other
// form is refused:
//   - https with a host, for any client;
//   - http to a loopback host, for a native client (rfc 8252 section 7.3);
//   - for a native client, any private-use scheme (rfc 8252 section 7.1) that
//     is well formed (rfc 3986 section 3.1: a letter, then letters, digits,
//     "+", "-" or "."), with or without a dot, such as
//     com.example.app:/callback or cursor-agent://callback, unless it is
//     refused below. A new client's scheme works with no change here (owner
//     2026-12-20: accept by default).
//
// Refused schemes, compared without case (refusedSchemes and
// refusedSchemePrefixes):
//   - schemes a browser handles itself, which would run in, or read from, the
//     consent page's origin, or open the browser's or an extension's own pages:
//     javascript, data, vbscript, file, about, blob, filesystem, view-source,
//     content, jar, wyciwyg, mhtml, mk, res, its, resource, devtools, chrome,
//     chrome-*, edge, moz-*, safari-*, opera, brave, vivaldi, isolated-app,
//     and the web+* and ext+* schemes a web page or an extension registers.
//   - schemes that load another url, in this browser or another app, so the
//     code would leave by a way the https and loopback rules do not check:
//     http off loopback (its own rule above), ws, wss, ftp, ftps, sftp, gopher,
//     webcal, feed, googlechrome, googlechromes, firefox, opera-http,
//     opera-https, touch-http, touch-https, x-web-search, x-safari-* and
//     microsoft-edge*.
//   - operating system action schemes, which hand the uri to a part of the
//     system (a dialer, messages, mail, maps, settings, a store or installer,
//     help, a file share, a shell or terminal) instead of to the client, and
//     several of which have run code from a link (ms-msdt, ms-officecmd,
//     ms-appinstaller, search-ms, hcp, help, x-man-page): intent, android-app,
//     market, tel, sms, smsto, mms, mmsto, mailto, sip, sips, callto,
//     facetime*, itms*, x-apple*, prefs, app-prefs, app-settings, shortcuts,
//     geo, maps, ms-*, search-ms, search, shell, hcp, help, x-man-page, smb,
//     cifs, afp, nfs, ssh, telnet, rlogin, tn3270, ldap, ldaps, news, nntp and
//     snews.
//   - URnetwork's own app schemes, ur and urnetwork. They open URnetwork's
//     app, never a third-party client, and ur.io opens them in its own flows,
//     so a browser told to always let ur.io open them would open one from the
//     consent page unasked.
//   - urn, which names rather than locates: urn:ietf:wg:oauth:2.0:oob asked
//     for the out-of-band flow oauth 2.1 removed.
//
// A private-use scheme is not owned: another app on the device may register
// the same one. pkce (S256, grant.go) is what keeps a code delivered to the
// wrong app from being exchanged.
//
// The uri must be absolute, with no fragment (rfc 6749 section 3.1.2), no user
// info and no backslash, which browsers and url parsers read differently.
//
// The rules run at registration, on every authorization step (the consent
// screen and the approval), and at the token exchange, so a client registered
// before them cannot use a redirect uri they refuse. ur.io's consent page
// applies the same rules before it follows a redirect (mmm
// ur.io/react/src/auth/oauthRedirect.js); a change here is made there too.

import (
	"fmt"
	"net/url"
	"strings"
)

// Schemes no client may redirect to, lowercase (see the file header).
var refusedSchemes = map[string]bool{
	// handled by the browser itself
	"javascript":   true,
	"data":         true,
	"vbscript":     true,
	"file":         true,
	"about":        true,
	"blob":         true,
	"filesystem":   true,
	"view-source":  true,
	"content":      true,
	"jar":          true,
	"wyciwyg":      true,
	"mhtml":        true,
	"mk":           true,
	"res":          true,
	"its":          true,
	"resource":     true,
	"devtools":     true,
	"chrome":       true,
	"edge":         true,
	"opera":        true,
	"brave":        true,
	"vivaldi":      true,
	"isolated-app": true,
	// load another url
	"ws":            true,
	"wss":           true,
	"ftp":           true,
	"ftps":          true,
	"sftp":          true,
	"gopher":        true,
	"webcal":        true,
	"feed":          true,
	"googlechrome":  true,
	"googlechromes": true,
	"firefox":       true,
	"opera-http":    true,
	"opera-https":   true,
	"touch-http":    true,
	"touch-https":   true,
	"x-web-search":  true,
	// operating system actions
	"intent":       true,
	"android-app":  true,
	"market":       true,
	"tel":          true,
	"sms":          true,
	"smsto":        true,
	"mms":          true,
	"mmsto":        true,
	"mailto":       true,
	"sip":          true,
	"sips":         true,
	"callto":       true,
	"prefs":        true,
	"app-prefs":    true,
	"app-settings": true,
	"shortcuts":    true,
	"geo":          true,
	"maps":         true,
	"search-ms":    true,
	"search":       true,
	"shell":        true,
	"hcp":          true,
	"help":         true,
	"x-man-page":   true,
	"smb":          true,
	"cifs":         true,
	"afp":          true,
	"nfs":          true,
	"ssh":          true,
	"telnet":       true,
	"rlogin":       true,
	"tn3270":       true,
	"ldap":         true,
	"ldaps":        true,
	"news":         true,
	"nntp":         true,
	"snews":        true,
	// URnetwork's own apps
	"ur":        true,
	"urnetwork": true,
	// a name, not a location
	"urn": true,
}

// Scheme prefixes no client may redirect to, lowercase: the families of the
// refused schemes (see the file header).
var refusedSchemePrefixes = []string{
	// handled by the browser itself, or by a web page or an extension it names
	"chrome-",
	"moz-",
	"safari-",
	"web+",
	"ext+",
	// load another url
	"x-safari-",
	"microsoft-edge",
	// operating system actions
	"facetime",
	"itms",
	"x-apple",
	"ms-",
}

// Reports why a redirect uri may not be used by a client of the application
// type, or nil when it may.
func checkRedirectUri(redirectUri string, applicationType string) error {
	// the code stores the redirect uri it was minted for
	if !storableText(redirectUri, maxRedirectUriLength) {
		return fmt.Errorf("%w: too long, or holds a character that cannot be stored", ErrInvalidRedirect)
	}
	if strings.ContainsAny(redirectUri, "#\\") {
		return fmt.Errorf("%w: a fragment or a backslash is not allowed", ErrInvalidRedirect)
	}
	redirectUrl, err := url.Parse(redirectUri)
	if err != nil {
		return fmt.Errorf("%w: not a uri", ErrInvalidRedirect)
	}
	// url.Parse lowercases the scheme
	if redirectUrl.Scheme == "" {
		return fmt.Errorf("%w: not an absolute uri", ErrInvalidRedirect)
	}
	if redirectUrl.User != nil {
		return fmt.Errorf("%w: user info is not allowed", ErrInvalidRedirect)
	}

	switch redirectUrl.Scheme {
	case "https":
		if redirectUrl.Opaque != "" || redirectUrl.Hostname() == "" {
			return fmt.Errorf("%w: https needs a host", ErrInvalidRedirect)
		}
		return nil
	case "http":
		if applicationType != ApplicationTypeNative || redirectUrl.Opaque != "" || !isLoopbackHost(redirectUrl.Hostname()) {
			return fmt.Errorf("%w: http is only allowed for native loopback", ErrInvalidRedirect)
		}
		return nil
	default:
		if applicationType != ApplicationTypeNative || !privateUseScheme(redirectUrl.Scheme) {
			return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidRedirect, redirectUrl.Scheme)
		}
		return nil
	}
}

// A private-use scheme a native client may redirect to: well formed (rfc 3986
// section 3.1) and not refused (see the file header). Compared without case.
func privateUseScheme(scheme string) bool {
	scheme = strings.ToLower(scheme)
	if scheme == "" || !('a' <= scheme[0] && scheme[0] <= 'z') {
		return false
	}
	for _, c := range scheme {
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.') {
			return false
		}
	}
	if refusedSchemes[scheme] {
		return false
	}
	for _, prefix := range refusedSchemePrefixes {
		if strings.HasPrefix(scheme, prefix) {
			return false
		}
	}
	return true
}
