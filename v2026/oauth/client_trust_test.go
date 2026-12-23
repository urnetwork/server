package oauth

// Without the database: the names a dynamic or cimd client may not take, and
// what the consent page is told of a client (client_trust.go).

import (
	"strings"
	"testing"
	"unicode"
)

// A client that registers itself could call itself URnetwork, and ur.io's
// consent page showed "URnetwork wants to connect". Every spelling that reads
// as URnetwork's own is reserved.
func TestReservedClientNames(t *testing.T) {
	for _, name := range []string{
		"URnetwork",
		"urnetwork",
		"URNETWORK",
		"UR network",
		"Ur-Network",
		"U.R. Network",
		"UR",
		"U R",
		"ur.io",
		"UR.IO",
		"BringYour",
		"bringyour.com",
		"URnetwork MCP",
		"URnetwork Connector",
		"Official URnetwork",
		"Sign in to URnetwork",
		"The URnetwork App",
		"My UR",
		"UR VPN",
		// lookalike letters: cyrillic e, cyrillic ghe for r, greek upsilon
		// for u, armenian oh for o, cherokee letter e for R
		"URnеtwork",
		"Uгnetwork",
		"υRnetwork",
		"URnetwօrk",
		"UᎡnetwork",
		// small capitals, fullwidth, mathematical bold, circled
		"ᴜʀɴᴇᴛᴡᴏʀᴋ",
		"ＵＲｎｅｔｗｏｒｋ",
		"\U0001d414\U0001d411network",
		"ⓊR",
		// accents and invisible characters
		"ÜRnetwork",
		"ÚRnetwork",
		"UR​network",
		"UR­network",
		"‮URnetwork",
		"URㅤnetwork",
		// digits and letter pairs drawn alike
		"URnetw0rk",
		"URn3twork",
		"Umetwork",
		"URnetvvork",
		"Br1ngYour",
		"6ringYour",
		"BRlNGYOUR",
		"ВringYour",
	} {
		if !reservedClientName(name) {
			t.Errorf("%q (%+q) is not reserved", name, name)
		}
	}
}

// A name that is one of URnetwork's hosts reads as URnetwork's own as much as
// the name does. The rule read "www" in "www.urnetwork.com" as the client's
// own first word and URnetwork as a mention after it, so a client registered
// dynamically or by a client id metadata document under that name. A url's
// scheme, "www", and any host whose name below its top level is UR,
// URnetwork or BringYour are refused, in every spelling the rule folds.
func TestReservedClientNamesInDomainForm(t *testing.T) {
	for _, name := range []string{
		// the 2026-12-15 name
		"www.urnetwork.com",
		"WWW.URNETWORK.COM",
		"www urnetwork",
		"https://www.urnetwork.com",
		"https://ur.io",
		"http://ur.io/",
		"https://ur.io/oauth",
		"http://bringyour.com",
		"https://www.bringyour.com",
		"api.ur.io",
		"mcp.bringyour.com",
		"mcp.ur.io.client.example",
		"auth.urnetwork.com",
		"MCP.BringYour.com",
		// lookalike letters, fullwidth dots and the ideographic full stop
		"mcp.bringyоur.com",
		"api．ur．io",
		"api。ur。io",
		"www.urnetvvork.com",
	} {
		if !reservedClientName(name) {
			t.Errorf("%q (%+q) is not reserved", name, name)
		}
	}
}

// A name that runs BringYour into the next word starting with n reads as
// BringYour's own as much as "BringYour Network" does. The rule compared a
// prefix of the name's skeleton, which folds the r of BringYour and that n into
// an m, so "BringYourNetwork" and a host label such as "bringyournet" did not
// start with BringYour's skeleton and were not reserved.
func TestReservedClientNamesWithBringYourRunIntoTheNextWord(t *testing.T) {
	for _, name := range []string{
		"BringYourNetwork",
		"bringyournetwork",
		"BringYourNode",
		"Bringyournow",
		"Br1ngYourNetwork",
		"api.bringyournet.com",
		"mcp.bringyournode.example",
	} {
		if !reservedClientName(name) {
			t.Errorf("%q is not reserved", name)
		}
	}
}

// Names that only mention URnetwork after their own, as clients name the
// server they connect to, and names that merely share letters, stay allowed:
// a legitimate third party is labeled on the consent page, not refused.
func TestUnreservedClientNames(t *testing.T) {
	for _, name := range []string{
		"",
		"Claude",
		"Claude Code (urnetwork)",
		"Claude Code (URnetwork)",
		"Claude Code (ur)",
		"Cursor",
		"Visual Studio Code",
		"MCP Client (urnetwork)",
		"Gemini CLI MCP Client",
		"Codex",
		"ChatGPT",
		"WorkBuddy",
		"Zapier",
		"Test Client",
		"Testing Client",
		"Your Network",
		"Bring Your Own Model",
		"Bring your own key",
		"Urban Planner",
		"Uranus",
		"Onur",
		"Ursa",
		"The App",
		"Official App",
		"Network Monitor",
		"クロード",
		// a client that names the server by its host, after its own name
		"Claude Code (mcp.bringyour.com)",
		"Claude Code (ur.io)",
		// hosts that only share letters
		"client.example",
		"www.client.example",
		"https://urban.example",
		"mcp.ursa.example",
		"turnetwork.example",
	} {
		if reservedClientName(name) {
			t.Errorf("%q is reserved", name)
		}
	}
}

// Preregistered clients are URnetwork's own and keep their names; every other
// kind of client is held to the reserved names.
func TestCheckClientNameSparesOnlyPreregisteredClients(t *testing.T) {
	for _, clientType := range []string{ClientTypeDynamic, ClientTypeCimd} {
		if err := checkClientName(&Client{ClientType: clientType, ClientName: "URnetwork"}); err != ErrReservedClientName {
			t.Errorf("a %s client named URnetwork: %v", clientType, err)
		}
		if err := checkClientName(&Client{ClientType: clientType, ClientName: "Claude"}); err != nil {
			t.Errorf("a %s client named Claude: %v", clientType, err)
		}
	}
	if err := checkClientName(&Client{ClientType: ClientTypePreregistered, ClientName: "URnetwork"}); err != nil {
		t.Errorf("a preregistered client named URnetwork: %v", err)
	}
	if err := checkClientName(&Client{ClientType: ClientTypePreregistered, ClientName: "ur (URnetwork command line)"}); err != nil {
		t.Errorf("a preregistered client named ur: %v", err)
	}
}

func testDescribeClient(client *Client, redirectUri string) *ConsentResult {
	result := &ConsentResult{}
	result.describeClient(client, redirectUri)
	return result
}

// The consent page showed a client's name, client_uri and logo as the client
// sent them, and not where an approval sends the code, so a client calling
// itself URnetwork with ur.io's link looked like URnetwork's own. Now the
// page is told the client's type, that it is not verified, and the redirect's
// host, and gets its link and logo only on that host's site.
func TestConsentDescribesAThirdPartyClient(t *testing.T) {
	client := &Client{
		ClientId:        "urn_client_synthetic",
		ClientType:      ClientTypeDynamic,
		ClientName:      "Acme Agent",
		ClientUri:       "https://ur.io",
		LogoUri:         "https://ur.io/favicon.png",
		ApplicationType: ApplicationTypeWeb,
		RedirectUris:    []string{"https://acme.example/oauth/callback"},
	}
	result := testDescribeClient(client, "https://acme.example/oauth/callback")
	if result.ClientName != "Acme Agent" || result.ClientType != ClientTypeDynamic || result.Verified {
		t.Fatalf("client = %+v", result)
	}
	if result.RedirectHost != "acme.example" || result.RedirectType != RedirectTypeWeb {
		t.Fatalf("redirect = %q %q", result.RedirectHost, result.RedirectType)
	}
	if result.ClientUri != "" || result.LogoUri != "" {
		t.Fatalf("another site's link and logo were passed: %q %q", result.ClientUri, result.LogoUri)
	}

	// on the redirect's own site, they are the client's to show
	client.ClientUri = "https://www.acme.example/"
	client.LogoUri = "https://cdn.acme.example/logo.png"
	result = testDescribeClient(client, "https://app.acme.example/oauth/callback")
	if result.ClientUri != client.ClientUri || result.LogoUri != client.LogoUri {
		t.Fatalf("the client's own link and logo were dropped: %q %q", result.ClientUri, result.LogoUri)
	}
	if result.RedirectHost != "app.acme.example" {
		t.Fatalf("redirect host = %q", result.RedirectHost)
	}

	// only over https
	client.LogoUri = "http://acme.example/logo.png"
	if result = testDescribeClient(client, "https://acme.example/oauth/callback"); result.LogoUri != "" {
		t.Fatalf("an http logo was passed: %q", result.LogoUri)
	}

	// a host that starts like ur.io is named in full, and a lookalike
	// international name in its ascii form
	if result = testDescribeClient(client, "https://UR.IO.acme.example/cb"); result.RedirectHost != "ur.io.acme.example" {
		t.Fatalf("redirect host = %q", result.RedirectHost)
	}
	result = testDescribeClient(client, "https://uг.io/cb")
	if !strings.HasPrefix(result.RedirectHost, "xn--") || strings.ContainsFunc(result.RedirectHost, func(c rune) bool { return unicode.MaxASCII < c }) {
		t.Fatalf("a lookalike host is shown as %q", result.RedirectHost)
	}

	// a cimd client is a third party too
	client.ClientType = ClientTypeCimd
	if result = testDescribeClient(client, "https://acme.example/cb"); result.ClientType != ClientTypeCimd || result.Verified {
		t.Fatalf("cimd client = %+v", result)
	}
}

// A native client's code goes to an app on this device: its loopback host, or
// the private-use scheme the system hands to the app. Neither is a site, so
// the client's link and logo are not shown.
func TestConsentDescribesANativeClient(t *testing.T) {
	client := &Client{
		ClientType:      ClientTypeDynamic,
		ClientName:      "Claude Code (urnetwork)",
		ClientUri:       "https://ur.io",
		LogoUri:         "https://ur.io/favicon.png",
		ApplicationType: ApplicationTypeNative,
	}
	for redirectUri, want := range map[string][2]string{
		"http://127.0.0.1:53682/callback":                                 {"127.0.0.1", RedirectTypeLoopback},
		"http://localhost:33418/callback":                                 {"localhost", RedirectTypeLoopback},
		"http://[::1]:33418/callback":                                     {"::1", RedirectTypeLoopback},
		"com.example.app:/oauth/callback":                                 {"com.example.app", RedirectTypeApp},
		"workbuddy://workbuddy/mcp/custom-mcp%3Aurnetwork/oauth/callback": {"workbuddy", RedirectTypeApp},
	} {
		result := testDescribeClient(client, redirectUri)
		if result.RedirectHost != want[0] || result.RedirectType != want[1] {
			t.Errorf("%s: redirect = %q %q, want %q %q", redirectUri, result.RedirectHost, result.RedirectType, want[0], want[1])
		}
		if result.Verified || result.ClientUri != "" || result.LogoUri != "" {
			t.Errorf("%s: %+v", redirectUri, result)
		}
	}
}

// URnetwork's own clients keep their look: verified, with their link and logo.
func TestConsentDescribesAPreregisteredClient(t *testing.T) {
	client := &Client{
		ClientType:      ClientTypePreregistered,
		ClientName:      "URnetwork",
		ClientUri:       "https://ur.io",
		LogoUri:         "https://ur.io/favicon.png",
		ApplicationType: ApplicationTypeNative,
	}
	result := testDescribeClient(client, "http://127.0.0.1:41234/callback")
	if !result.Verified || result.ClientType != ClientTypePreregistered {
		t.Fatalf("client = %+v", result)
	}
	if result.ClientName != "URnetwork" || result.ClientUri != client.ClientUri || result.LogoUri != client.LogoUri {
		t.Fatalf("client = %+v", result)
	}
	if result.RedirectHost != "127.0.0.1" || result.RedirectType != RedirectTypeLoopback {
		t.Fatalf("redirect = %q %q", result.RedirectHost, result.RedirectType)
	}
}
