package oauth

// Pure: the redirect uri rules (redirect_uri.go). The consent page sends the
// signed-in user's browser to the redirect uri, on approval and on cancel, so a
// scheme the browser handles itself ran script in the consent page's origin.

import (
	"fmt"
	"strings"
	"testing"
)

func TestRedirectUriRules(t *testing.T) {
	refusedForEveryClient := []string{
		// schemes the browser handles itself
		"javascript:alert(document.domain)//",
		"JavaScript:alert(1)//",
		"javascript://%0aalert(1)",
		"data:text/html,<script>alert(1)</script>",
		"vbscript:msgbox(1)",
		"file:///etc/passwd",
		"about:blank",
		"blob:https://ur.io/0b6e4a7c",
		// not absolute
		"invalid",
		"//evil.example/cb",
		"/callback",
		"",
		// out-of-band, removed by oauth 2.1
		"urn:ietf:wg:oauth:2.0:oob",
		// operating system actions, and URnetwork's own app
		"ms-msdt:/id",
		"intent://callback",
		"urnetwork://oauth/apple",
		// not a well formed scheme
		"cursor_agent://callback",
		"1agent://callback",
		// https without a host, or read differently by a browser
		"https:claude.ai/callback",
		"https:///claude.ai/callback",
		"https://claude.ai@evil.example/callback",
		"https://claude.ai\\@evil.example/callback",
		"https://claude.ai/callback#fragment",
		"https://claude.ai/callback#",
		// http off loopback, or to loopback through user info
		"http://evil.example/callback",
		"http://localhost.evil.example/callback",
		"http://evil.example@127.0.0.1/callback",
		"http://0.0.0.0:8080/callback",
	}
	for _, redirectUri := range refusedForEveryClient {
		for _, applicationType := range []string{ApplicationTypeWeb, ApplicationTypeNative} {
			if err := checkRedirectUri(redirectUri, applicationType); err == nil {
				t.Errorf("%s client: %q was allowed", applicationType, redirectUri)
			}
		}
	}

	allowedForEveryClient := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"HTTPS://chatgpt.com/connector_platform_oauth_redirect",
		"https://vscode.dev/redirect?x=1",
	}
	allowedForNative := []string{
		"http://127.0.0.1:33418/callback",
		"http://127.0.0.1/callback",
		"http://[::1]:8080/callback",
		"http://localhost:27890/callback",
		"com.example.app:/oauth2redirect/example-provider",
		"com.example.app://callback",
		"io.github.some-app.client:/callback",
		"workbuddy://workbuddy/mcp/custom-mcp%3Aurnetwork/oauth/callback",
		"cursor://anysphere.cursor-retrieval/oauth/callback",
		"cursor-agent://callback",
		"com..example:/callback",
		"com.example.:/callback",
		"com.example+app:/callback",
	}
	for _, redirectUri := range allowedForEveryClient {
		for _, applicationType := range []string{ApplicationTypeWeb, ApplicationTypeNative} {
			if err := checkRedirectUri(redirectUri, applicationType); err != nil {
				t.Errorf("%s client: %q was refused: %s", applicationType, redirectUri, err)
			}
		}
	}
	for _, redirectUri := range allowedForNative {
		if err := checkRedirectUri(redirectUri, ApplicationTypeNative); err != nil {
			t.Errorf("native client: %q was refused: %s", redirectUri, err)
		}
		// a web client never redirects off https
		if err := checkRedirectUri(redirectUri, ApplicationTypeWeb); err == nil {
			t.Errorf("web client: %q was allowed", redirectUri)
		}
	}
}

// A client registered before the rules keeps its redirect uris, so the rules
// apply on every use, not only at registration. The redirect uris of the
// clients registered with a javascript: redirect, and the other forms the rules
// refuse, no longer match.
func TestRegisteredRedirectUriMustStillBeAllowed(t *testing.T) {
	for _, redirectUri := range []string{
		"javascript:alert(1)",
		"javascript:alert(document.domain)//",
		"data:text/html,<script>alert(1)</script>",
		"invalid",
		"//evil.example/cb",
		"urn:ietf:wg:oauth:2.0:oob",
	} {
		native := &Client{
			ApplicationType: ApplicationTypeNative,
			RedirectUris:    []string{redirectUri, "https://client.example/callback"},
		}
		if native.ValidRedirectUri(redirectUri) {
			t.Errorf("a registered %q matched", redirectUri)
		}
		// the client's other redirect uri still works
		if !native.ValidRedirectUri("https://client.example/callback") {
			t.Errorf("the client's https redirect stopped matching")
		}
	}

	native := &Client{
		ApplicationType: ApplicationTypeNative,
		RedirectUris:    []string{"com.example.app:/callback", "http://127.0.0.1:1234/callback"},
	}
	if !native.ValidRedirectUri("com.example.app:/callback") {
		t.Errorf("a private-use redirect stopped matching")
	}
	if !native.ValidRedirectUri("http://127.0.0.1:55123/callback") {
		t.Errorf("a loopback redirect on another port stopped matching")
	}
}

// WorkBuddy's apps register workbuddy: and workbuddy-ai: redirects, which have
// no dot. A short list named them (owner 2026-12-20) until every well formed
// scheme the rules do not refuse was accepted. Both still work at registration
// and on every use, for a native client only, and are described as an app on
// the consent page; a form the rules refuse is still refused.
func TestRedirectUriAcceptsTheWorkBuddyAiScheme(t *testing.T) {
	for _, redirectUri := range []string{
		"workbuddy://workbuddy/mcp/custom-mcp%3Aurnetwork/oauth/callback",
		"workbuddy-ai://workbuddy/mcp/custom-mcp%3Aurnetwork/oauth/callback",
	} {
		scheme := redirectUri[:strings.Index(redirectUri, ":")]

		// registration, declared native and inferred
		if err := validateRedirectUris([]string{redirectUri}, ApplicationTypeNative); err != nil {
			t.Errorf("native registration refused %q: %s", redirectUri, err)
		}
		if applicationType := inferApplicationType([]string{redirectUri}); applicationType != ApplicationTypeNative {
			t.Errorf("inferred application type %q for %q, want native", applicationType, redirectUri)
		}
		if err := validateRedirectUris([]string{redirectUri}, ApplicationTypeWeb); err == nil {
			t.Errorf("web registration allowed %q", redirectUri)
		}

		// every use: the consent screen, the approval and the token exchange
		native := &Client{
			ClientType:      ClientTypeDynamic,
			ClientName:      "WorkBuddy",
			ApplicationType: ApplicationTypeNative,
			RedirectUris:    []string{redirectUri},
		}
		if !native.ValidRedirectUri(redirectUri) {
			t.Errorf("a registered %q did not match", redirectUri)
		}
		result := testDescribeClient(native, redirectUri)
		if result.RedirectHost != scheme || result.RedirectType != RedirectTypeApp || result.Verified {
			t.Errorf("described as %q %q verified %t, want an unverified app for %s", result.RedirectHost, result.RedirectType, result.Verified, scheme)
		}
	}

	for _, refused := range []string{
		"workbuddy_ai://workbuddy/mcp/custom-mcp%3Aurnetwork/oauth/callback",
		"workbuddy-ai://workbuddy/mcp/oauth/callback#fragment",
		"workbuddy-ai://user@workbuddy/mcp/oauth/callback",
		"workbuddy-ai://workbuddy/mcp\\oauth/callback",
	} {
		for _, applicationType := range []string{ApplicationTypeNative, ApplicationTypeWeb} {
			if err := checkRedirectUri(refused, applicationType); err == nil {
				t.Errorf("%s client: %q was allowed", applicationType, refused)
			}
		}
	}
}

// A native client's new private-use scheme with no dot, such as an mcp
// client's cursor-agent:, was refused at registration ("unsupported scheme")
// unless a list here named it, so every new client waited on a server change.
// Any well formed scheme the rules do not refuse is now accepted, in any case,
// at registration and on every use (the consent screen, the approval and the
// token exchange), for a native client only, and the consent page names it as
// an app.
func TestRedirectUriAcceptsANewClientSchemeByDefault(t *testing.T) {
	for _, redirectUri := range []string{
		"cursor-agent://callback",
		"cursor-agent:/oauth/callback",
		"cursor-agent:callback?client=1",
		"CURSOR-AGENT://callback",
		"Cursor-Agent://callback",
		"agent7://oauth/callback",
		"agent.beta+v2://callback",
		"x://callback",
	} {
		scheme := strings.ToLower(redirectUri[:strings.Index(redirectUri, ":")])

		// registration, declared native and inferred
		if err := validateRedirectUris([]string{redirectUri}, ApplicationTypeNative); err != nil {
			t.Errorf("native registration refused %q: %s", redirectUri, err)
		}
		if applicationType := inferApplicationType([]string{redirectUri}); applicationType != ApplicationTypeNative {
			t.Errorf("inferred application type %q for %q, want native", applicationType, redirectUri)
		}
		// a web client never redirects off https
		if err := validateRedirectUris([]string{redirectUri}, ApplicationTypeWeb); err == nil {
			t.Errorf("web registration allowed %q", redirectUri)
		}

		// the consent screen and the approval match the registered uri; the
		// token exchange checks it as a native client's
		native := &Client{
			ClientType:      ClientTypeDynamic,
			ClientName:      "Agent",
			ApplicationType: ApplicationTypeNative,
			RedirectUris:    []string{redirectUri},
		}
		if !native.ValidRedirectUri(redirectUri) {
			t.Errorf("a registered %q did not match", redirectUri)
		}
		if err := checkRedirectUri(redirectUri, ApplicationTypeNative); err != nil {
			t.Errorf("the token exchange refused %q: %s", redirectUri, err)
		}
		result := testDescribeClient(native, redirectUri)
		if result.RedirectHost != scheme || result.RedirectType != RedirectTypeApp || result.Verified {
			t.Errorf("described as %q %q verified %t, want an unverified app for %s", result.RedirectHost, result.RedirectType, result.Verified, scheme)
		}
	}
}

// The schemes the rules refuse (redirect_uri.go's header), listed here on
// their own so that dropping one from the rules fails this test: each is
// refused in any case, in every uri form, for every client, at registration
// and on every use.
func TestRedirectUriRefusesBrowserAndSystemSchemesInAnyCase(t *testing.T) {
	refused := []string{
		// handled by the browser itself
		"javascript", "data", "vbscript", "file", "about", "blob", "filesystem",
		"view-source", "content", "jar", "wyciwyg", "mhtml", "mk", "res", "its",
		"resource", "devtools", "chrome", "chrome-extension", "chrome-search",
		"chrome-untrusted", "chrome-devtools", "chrome-error", "edge",
		"moz-extension", "moz-icon", "safari-extension", "safari-web-extension",
		"opera", "brave", "vivaldi", "isolated-app", "web+mastodon", "ext+agent",
		// load another url
		"http", "ws", "wss", "ftp", "ftps", "sftp", "gopher", "webcal", "feed",
		"googlechrome", "googlechromes", "firefox", "opera-http", "opera-https",
		"touch-http", "touch-https", "x-web-search", "x-safari-https",
		"x-safari-http", "microsoft-edge", "microsoft-edge-holographic",
		// operating system actions
		"intent", "android-app", "market", "tel", "sms", "smsto", "mms", "mmsto",
		"mailto", "sip", "sips", "callto", "facetime", "facetime-audio",
		"itms", "itms-apps", "itms-services", "x-apple.systempreferences",
		"x-apple-helpbasic", "prefs", "app-prefs", "app-settings", "shortcuts",
		"geo", "maps", "ms-msdt", "ms-officecmd", "ms-appinstaller",
		"ms-settings", "ms-word", "ms-its", "search-ms", "search", "shell", "hcp",
		"help", "x-man-page", "smb", "cifs", "afp", "nfs", "ssh", "telnet",
		"rlogin", "tn3270", "ldap", "ldaps", "news", "nntp", "snews",
		// URnetwork's own apps
		"ur", "urnetwork",
		// a name, not a location
		"urn",
	}
	casings := func(scheme string) []string {
		alternating := []byte(scheme)
		for i := 0; i < len(alternating); i += 2 {
			alternating[i] = strings.ToUpper(string(alternating[i]))[0]
		}
		return []string{
			scheme,
			strings.ToUpper(scheme),
			strings.ToUpper(scheme[:1]) + scheme[1:],
			string(alternating),
		}
	}
	for _, scheme := range refused {
		for _, cased := range casings(scheme) {
			for _, form := range []string{"%s://client.example/callback", "%s:/callback", "%s:callback"} {
				redirectUri := fmt.Sprintf(form, cased)
				for _, applicationType := range []string{ApplicationTypeNative, ApplicationTypeWeb} {
					if err := validateRedirectUris([]string{redirectUri}, applicationType); err == nil {
						t.Errorf("%s registration allowed %q", applicationType, redirectUri)
					}
					// a client registered before the rule
					client := &Client{
						ClientType:      ClientTypeDynamic,
						ClientName:      "Agent",
						ApplicationType: applicationType,
						RedirectUris:    []string{redirectUri},
					}
					if client.ValidRedirectUri(redirectUri) {
						t.Errorf("%s client: a registered %q matched", applicationType, redirectUri)
					}
				}
			}
		}
	}
}

// A scheme that is not well formed (rfc 3986 section 3.1: a letter, then
// letters, digits, "+", "-" or ".") is refused, though no list names it:
// browsers and url parsers read such a uri differently, or as no scheme.
func TestRedirectUriRefusesMalformedSchemes(t *testing.T) {
	for _, redirectUri := range []string{
		"1agent://callback",
		"-agent://callback",
		".agent://callback",
		"+agent://callback",
		"cursor_agent://callback",
		"cursor agent://callback",
		"cursor\tagent://callback",
		"cursor\nagent://callback",
		" cursor-agent://callback",
		"\tcursor-agent://callback",
		"cursor-agent ://callback",
		"c\u00fcrsor://callback",
		"cursor%2Dagent://callback",
		"cursor-agent\x00://callback",
		"://callback",
		":callback",
	} {
		for _, applicationType := range []string{ApplicationTypeNative, ApplicationTypeWeb} {
			if err := checkRedirectUri(redirectUri, applicationType); err == nil {
				t.Errorf("%s client: %q was allowed", applicationType, redirectUri)
			}
		}
	}

	// the scheme rule itself, past what url.Parse already refuses
	for _, scheme := range []string{"", "1agent", "-agent", ".agent", "+agent", "cursor_agent", "cursor agent", "c\u00fcrsor", "cursor/agent", "cursor%2dagent"} {
		if privateUseScheme(scheme) {
			t.Errorf("scheme %q was allowed", scheme)
		}
	}
}
