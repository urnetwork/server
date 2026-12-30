//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-2: what a person reads about reading web pages, before and after the Bot launch. Before it, URnetwork's MCP
// server loads the page, and every published surface says so. After it, the tool and its scope are gone, provider
// locations stay, and the person's own device reads pages under a disclosure of its own.
//
// The MCP server, its sign-in and the device are the product's. The published files come from the skill, the site and
// the localizations as they are committed. The one page anybody reads is a fixture beyond the volunteers' exits.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/mcp"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Names a tar of the published files that name the MCP server's tools, and of the reviewed source line.
	noticeSurfacesEnv = "UR_NOTICE_SURFACES"

	noticeServerFetch   = "fetch"
	noticeLocationsTool = "providerLocations"

	noticePageHost = "herbarium.example"
	noticePagePath = "/beds/lavender"
	noticePageUrl  = "https://" + noticePageHost + noticePagePath
	// what an agent still asks the retired tool for: another address, since its own server is told it
	noticeRetiredUrl = "https://seedbank.example/beds/rosemary"
	noticePageText   = "The lavender bed is cut back in the last week of August."
	noticePageTitle  = "The lavender bed"
	noticePageCookie = "herbarium-visitor-5e1f"
	noticePrompt     = "Read what the garden says about its lavender bed."
	noticeAnswer     = "They cut it back in late August."
)

// One published text about the server's fetch: who loads the page, what it reads there, and when the tool goes. Its path
// is the file's, or the language of a guide.
type noticeSurface struct {
	path                string
	server, reads, ends string
	// the one string of a language file that holds the three facts; empty for a file that holds them itself
	key string
}

// The guide to the MCP server in each of the site's languages, as it reads with its markup taken off.
var noticeGuides = []noticeSurface{
	{
		path:   "en",
		server: "fetch runs on URnetwork's MCP server, not on your machine",
		reads:  "reads your request, the page and its cookies",
		ends:   "fetch will be retired when URnetwork's Bot launches; providerLocations stays",
	},
	{
		path:   "ar",
		server: "تعمل fetch على خادم MCP لدى URnetwork، لا على جهازك",
		reads:  "ويقرأ طلبك والصفحة وملفات تعريف الارتباط (cookies) الخاصة بها",
		ends:   "ستُسحب أداة fetch عند إطلاق Bot من URnetwork، وتبقى أداة providerLocations",
	},
	{
		path:   "de",
		server: "fetch läuft auf dem MCP-Server von URnetwork, nicht auf deinem Rechner",
		reads:  "liest deine Anfrage, die Seite und ihre Cookies",
		ends:   "fetch wird eingestellt, wenn der Bot von URnetwork startet; providerLocations bleibt",
	},
	{
		path:   "es",
		server: "fetch se ejecuta en el servidor MCP de URnetwork, no en tu máquina",
		reads:  "lee tu solicitud, la página y sus cookies",
		ends:   "fetch se retirará cuando se lance el Bot de URnetwork; providerLocations se mantiene",
	},
	{
		path:   "ru",
		server: "fetch работает на MCP-сервере URnetwork, а не на вашем компьютере",
		reads:  "читает ваш запрос, страницу и её cookies",
		ends:   "fetch будет выведен из работы, когда запустится Bot от URnetwork; providerLocations останется",
	},
	{
		path:   "zh",
		server: "fetch 运行在 URnetwork 的 MCP 服务器上，而不是你的机器上",
		reads:  "读取你的请求、页面及其 cookie",
		ends:   "fetch 将在 URnetwork 的 Bot 上线时停用；providerLocations 会保留",
	},
}

// The page that asks a person for the scope, the key of its words for it, and the file the words are in.
const (
	noticeConsentPage  = "ur.io/react/src/components/OauthConsent.jsx"
	noticeConsentKey   = "site_consent_scope_mcp_fetch"
	noticeConsentWords = "ur.io/react/src/i18n/app/en.json"
)

// The published files that offer the tool in words of their own, each held to the same three facts.
var noticePublished = []noticeSurface{
	{
		path:   "skill/SKILL.md",
		server: "fetch runs on URnetwork's MCP server, not on your machine",
		reads:  "reads your request, the page and its cookies",
		ends:   "The fetch tool will be removed when URnetwork's Bot launches; providerLocations stays",
	},
	{path: "skill/server.json", server: "URnetwork's server reads", reads: "reads each page and its cookies", ends: "Fetch ends at Bot launch"},
	{
		path:   "skill/.claude-plugin/plugin.json",
		server: "The fetch tool runs on URnetwork's MCP server",
		reads:  "reads the page and its cookies",
		ends:   "The fetch tool will be removed when URnetwork's Bot launches",
	},
	{
		path:   "skill/.cursor-plugin/plugin.json",
		server: "The fetch tool runs on URnetwork's MCP server",
		reads:  "reads the page and its cookies",
		ends:   "The fetch tool will be removed when URnetwork's Bot launches",
	},
	{
		path:   "skill/.claude-plugin/marketplace.json",
		server: "The fetch tool runs on URnetwork's MCP server",
		reads:  "reads the page and its cookies",
		ends:   "The fetch tool will be removed when URnetwork's Bot launches",
	},
	{
		path:   "skill/.antigravity-plugin/plugin.json",
		server: "The fetch tool runs on URnetwork's MCP server",
		reads:  "reads the page and its cookies",
		ends:   "The fetch tool will be removed when URnetwork's Bot launches",
	},
	{
		path:   "ur.io/react/public/agents.md",
		server: "fetch runs on URnetwork's MCP server, not on your machine",
		reads:  "reads the page and its cookies",
		ends:   "fetch will be retired when Bot launches",
	},
	{
		path:   "ur.io/astro/public/agents.md",
		server: "fetch runs on URnetwork's MCP server, not on your machine",
		reads:  "reads the page and its cookies",
		ends:   "fetch will be retired when Bot launches",
	},
	{
		path:   "ur.io/react/public/llms-full.txt",
		server: "fetch runs on URnetwork's MCP server, not on your machine",
		reads:  "reads the page and its cookies",
		ends:   "fetch will be retired when Bot launches",
	},
	{
		path:   "ur.io/astro/public/llms-full.txt",
		server: "fetch runs on URnetwork's MCP server, not on your machine",
		reads:  "reads the page and its cookies",
		ends:   "fetch will be retired when Bot launches",
	},
	{
		// what the page that asks for the scope says of it, in the words it takes from the language file
		path:   noticeConsentWords,
		key:    noticeConsentKey,
		server: "URnetwork's server loads each page for the agent",
		reads:  "reads it and its cookies",
		ends:   "This tool will be retired when Bot launches",
	},
}

// The site's own six translations of the reviewed source line.
var noticeSourceClaims = map[string]string{
	"en": "App and server source on GitHub",
	"ar": "الشيفرة المصدرية للتطبيقات والخادم على GitHub",
	"de": "Quellcode von Apps und Server auf GitHub",
	"es": "Código de las apps y del servidor en GitHub",
	"ru": "Исходный код приложений и сервера на GitHub",
	"zh": "应用和服务器源代码在 GitHub 上",
}

var (
	// What names the server's tool anywhere: the tool in code, its scope, the listings' words for it.
	noticeNamesFetch = regexp.MustCompile("(?i)`fetch`|mcp:fetch|fetch tool|web fetch by location|web-fetch")
	// One tool of the skill's list, and one scope.
	noticeSkillTool  = regexp.MustCompile("`([A-Za-z]+)` \\(")
	noticeSkillScope = regexp.MustCompile("`(mcp:[a-z]+)`")
	noticeSpace      = regexp.MustCompile(`\s+`)
)

// A text as it reads: markup of code and emphasis taken off, and its lines run together.
func noticeReads(text string) string {
	return noticeSpace.ReplaceAllString(strings.NewReplacer("`", "", "**", "").Replace(text), " ")
}

// Fails where text leaves out one of surface's facts.
func (self *noticeSurface) hold(t testing.TB, name string, text string) {
	t.Helper()
	read := noticeReads(text)
	for fact, words := range map[string]string{"who loads the page": self.server, "what it reads": self.reads, "when it goes": self.ends} {
		if !strings.Contains(read, words) {
			t.Errorf("%s does not say %s: %q is missing", name, fact, words)
		}
	}
}

// Reads the published files. A machine without them reports the case as not run.
func readNoticeSurfaces(t testing.TB) map[string]string {
	t.Helper()
	bundle := os.Getenv(noticeSurfacesEnv)
	if bundle == "" {
		t.Skipf("the published skill, site and source line are missing: %s names no tar of them", noticeSurfacesEnv)
	}
	data, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	surfaces := map[string]string{}
	for archive := tar.NewReader(bytes.NewReader(data)); ; {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return surfaces
		}
		if err != nil {
			t.Fatalf("the published files: %v", err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		text, err := io.ReadAll(archive)
		if err != nil {
			t.Fatalf("the published files: %v", err)
		}
		surfaces[path.Clean(header.Name)] = string(text)
	}
}

// The bullet of the skill that begins with start, up to the next one.
func noticeSkillBullet(t testing.TB, skill string, start string) string {
	t.Helper()
	_, rest, found := strings.Cut(skill, "\n"+start)
	if !found {
		t.Fatalf("the published skill has no bullet %q", start)
	}
	bullet, _, _ := strings.Cut(rest, "\n- ")
	return start + bullet
}

// The tools and scopes a skill tells an agent the server has.
func noticeSkillOffers(t testing.TB, skill string) (tools []string, scopes []string) {
	t.Helper()
	bullet := noticeSkillBullet(t, skill, "- Tools:")
	for _, match := range noticeSkillTool.FindAllStringSubmatch(bullet, -1) {
		tools = append(tools, match[1])
	}
	for _, match := range noticeSkillScope.FindAllStringSubmatch(bullet, -1) {
		scopes = append(scopes, match[1])
	}
	slices.Sort(tools)
	slices.Sort(scopes)
	return tools, scopes
}

// The skill and its listings as the launch publishes them: the published ones less the tool that goes. The owner
// publishes the real ones, so these stand in for them.
func noticeLaunchFiles(t testing.TB, published map[string]string) map[string]string {
	t.Helper()
	skill := published["skill/SKILL.md"]
	tools := noticeSkillBullet(t, skill, "- Tools:")
	kept, _, found := strings.Cut(tools, " and `"+noticeServerFetch+"` (")
	if !found {
		t.Fatalf("the published skill's tools do not end with fetch: %q", tools)
	}
	launch := strings.Replace(skill, tools, kept+".", 1)
	launch = strings.Replace(launch, "\n"+noticeSkillBullet(t, skill, "- `"+noticeServerFetch+"` runs on"), "", 1)
	// what a plan limit answers the tool, and the tool's part in the rule on paying, go with it
	launch = strings.Replace(launch, "\n"+noticeSkillBullet(t, skill, "- At the network's concurrent client limit"), "", 1)
	const quoted = "whether a `" + noticeServerFetch + "` result or a 402 quotes them"
	if !strings.Contains(launch, quoted) {
		t.Fatalf("the published skill's rule on paying no longer says %q", quoted)
	}
	launch = strings.Replace(launch, quoted, "whether or not a 402 quotes them", 1)
	files := map[string]string{"skill/SKILL.md": launch}
	for _, name := range []string{"skill/server.json", "skill/.claude-plugin/plugin.json", "skill/.cursor-plugin/plugin.json"} {
		manifest := map[string]any{}
		if err := json.Unmarshal([]byte(published[name]), &manifest); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		manifest["description"] = "Where URnetwork's providers are, by country, region and city."
		if keywords, ok := manifest["keywords"].([]any); ok {
			manifest["keywords"] = slices.DeleteFunc(keywords, func(keyword any) bool { return keyword == "web-fetch" })
		}
		text, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(text)
	}
	return files
}

// An agent the person connects to URnetwork's MCP server, through the sign-in any MCP client uses.
type noticeMcpAgent struct {
	t          testing.TB
	world      *World
	credential string
	clientId   string
	redirect   string
	access     string
	refresh    string
}

// What the token endpoint answers, or its refusal.
type noticeTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}

// Sends one JSON request to the API and decodes its answer.
func (self *noticeMcpAgent) call(ctx context.Context, method string, path string, want int, request any, result any) {
	self.t.Helper()
	status, body, err := self.world.T3().Api().Call(ctx, method, path, self.credential, request)
	if err != nil || status != want {
		self.t.Fatalf("%s %s answered %d, want %d: %v: %s", method, path, status, want, err, body)
	}
	if err := json.Unmarshal(body, result); err != nil {
		self.t.Fatalf("%s %s: %v: %s", method, path, err, body)
	}
}

// Signs the network's owner in and registers their agent.
func openNoticeMcpAgent(ctx context.Context, t testing.TB, world *World, network *WorldNetwork) *noticeMcpAgent {
	t.Helper()
	self := &noticeMcpAgent{t: t, world: world, redirect: "http://127.0.0.1:43117/callback"}
	_, userAuth, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
	if !ok {
		t.Fatal("the person's network has no owner")
	}
	var signIn model.AuthLoginWithPasswordResult
	self.call(ctx, http.MethodPost, "/auth/login-with-password", http.StatusOK, &model.AuthLoginWithPasswordArgs{UserAuth: userAuth, Password: "password"}, &signIn)
	if signIn.Error != nil || signIn.Network == nil || signIn.Network.ByJwt == nil {
		t.Fatalf("the person did not sign in: %+v", signIn.Error)
	}
	var registered struct {
		ClientId string `json:"client_id"`
	}
	self.call(ctx, http.MethodPost, "/oauth/register", http.StatusCreated, map[string]any{
		"client_name": "Garden notes", "application_type": oauth.ApplicationTypeNative, "redirect_uris": []string{self.redirect},
	}, &registered)
	if registered.ClientId == "" {
		t.Fatal("the agent was registered with no client id")
	}
	self.clientId, self.credential = registered.ClientId, "Bearer "+*signIn.Network.ByJwt
	return self
}

// The request the consent page makes, with the challenge of a verifier only the agent holds.
func (self *noticeMcpAgent) request(verifier string, scopes ...string) *oauth.ConsentRequest {
	challenge := sha256.Sum256([]byte(verifier))
	return &oauth.ConsentRequest{
		ClientId: self.clientId, RedirectUri: self.redirect, ResponseType: "code", Scope: oauth.FormatScope(scopes), State: "garden",
		CodeChallenge: base64.RawURLEncoding.EncodeToString(challenge[:]), CodeChallengeMethod: oauth.PkceMethodS256, Resource: mcp.McpResource,
	}
}

// Asks the person for scopes and connects with what they allow. It answers the scopes the consent page showed.
func (self *noticeMcpAgent) connect(ctx context.Context, name string, scopes ...string) []string {
	t := self.t
	t.Helper()
	verifier := base64.RawURLEncoding.EncodeToString(noticeSum(name + self.clientId))
	request := self.request(verifier, scopes...)
	var shown oauth.ConsentResult
	self.call(ctx, http.MethodPost, "/oauth/consent", http.StatusOK, request, &shown)
	if !shown.ConsentRequired || shown.Verified || shown.Error != "" {
		t.Fatalf("%s: the consent page did not ask the person about a third party's app: %+v", name, shown)
	}
	var allowed oauth.AuthorizeResult
	self.call(ctx, http.MethodPost, "/oauth/authorize", http.StatusOK, request, &allowed)
	target, err := url.Parse(allowed.RedirectUri)
	if err != nil || target.Query().Get("code") == "" || target.Query().Get("state") != request.State {
		t.Fatalf("%s: the approval returned to %s: %v", name, allowed.RedirectUri, err)
	}
	status, tokens := self.token(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {target.Query().Get("code")}, "redirect_uri": {self.redirect}, "code_verifier": {verifier},
	})
	if status != http.StatusOK || tokens.AccessToken == "" {
		t.Fatalf("%s: the code came to %d %q", name, status, tokens.Error)
	}
	self.access, self.refresh = tokens.AccessToken, tokens.RefreshToken
	self.holdScope(name, tokens, shown.Scopes)
	return shown.Scopes
}

// The token's scope is what the person allowed.
func (self *noticeMcpAgent) holdScope(name string, tokens *noticeTokens, want []string) {
	self.t.Helper()
	got := oauth.ParseScope(tokens.Scope)
	slices.Sort(got)
	want = slices.Sorted(slices.Values(want))
	if !slices.Equal(got, want) {
		self.t.Fatalf("%s: the token carries %q, want %q", name, got, want)
	}
}

// One request at the token endpoint with form, and the tokens it answered.
func (self *noticeMcpAgent) token(ctx context.Context, form url.Values) (int, *noticeTokens) {
	t := self.t
	t.Helper()
	form.Set("client_id", self.clientId)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.world.apiOrigin()+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := self.world.apiClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	tokens := &noticeTokens{}
	if err := json.NewDecoder(response.Body).Decode(tokens); err != nil {
		t.Fatalf("the token endpoint's answer: %v", err)
	}
	return response.StatusCode, tokens
}

// Sends the agent's access token on every request to the MCP server.
type noticeBearer struct {
	access string
	base   http.RoundTripper
}

// Sends the request with the bearer's token.
func (self *noticeBearer) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("Authorization", "Bearer "+self.access)
	return self.base.RoundTrip(request)
}

// What an agent finds at the MCP server with its token.
type noticeMcpView struct {
	session      *mcpclient.ClientSession
	instructions string
	tools        map[string]string
	locations    string
}

// Connects, lists the tools and looks up the provider locations.
func (self *noticeMcpAgent) look(ctx context.Context, name string) *noticeMcpView {
	t := self.t
	t.Helper()
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "garden-notes", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcpclient.StreamableClientTransport{
		Endpoint:   mcp.McpResource + "/",
		HTTPClient: &http.Client{Transport: &noticeBearer{access: self.access, base: self.world.T3().Api().Transport()}},
	}, nil)
	if err != nil {
		t.Fatalf("%s: connect to the MCP server: %v", name, err)
	}
	view := &noticeMcpView{session: session, instructions: session.InitializeResult().Instructions, tools: map[string]string{}}
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("%s: list the tools: %v", name, err)
	}
	for _, tool := range listed.Tools {
		view.tools[tool.Name] = tool.Description
	}
	found, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: noticeLocationsTool, Arguments: map[string]any{"query": ""}})
	if err != nil || found.IsError || found.StructuredContent == nil {
		t.Fatalf("%s: look up the provider locations: %+v, %v", name, found, err)
	}
	locations, err := json.Marshal(found)
	if err != nil {
		t.Fatal(err)
	}
	view.locations = string(locations)
	return view
}

// The scopes the two discovery documents offer an MCP client.
func (self *noticeMcpAgent) discovered(ctx context.Context) (resource []string, issuer []string) {
	t := self.t
	t.Helper()
	client := self.world.apiClient()
	read := func(address string, result any) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if err := json.NewDecoder(response.Body).Decode(result); response.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("%s answered %d: %v", address, response.StatusCode, err)
		}
	}
	var protected oauth.ProtectedResourceMetadata
	read(mcp.ProtectedResourceMetadataUrl(), &protected)
	var authorization oauth.AuthorizationServerMetadata
	read(self.world.apiOrigin()+"/.well-known/oauth-authorization-server", &authorization)
	if protected.Resource != mcp.McpResource || len(protected.AuthorizationServers) != 1 || protected.AuthorizationServers[0] != authorization.Issuer {
		t.Fatalf("the MCP server's metadata names %s at %q, and the issuer is %s", protected.Resource, protected.AuthorizationServers, authorization.Issuer)
	}
	return protected.ScopesSupported, authorization.ScopesSupported
}

// A repeatable verifier for a named sign-in.
func noticeSum(text string) []byte {
	sum := sha256.Sum256([]byte(text))
	return sum[:]
}

// Reads the guide to the MCP server on the site in each of its languages, as a browser shows it.
func readNoticeGuides(ctx context.Context, t testing.TB) {
	t.Helper()
	site := openNoticeSite(t, ctx)
	site.from("203.0.113.90:41000")
	for _, guide := range noticeGuides {
		link := "https://" + tierSiteHost + "/" + guide.path + "/docs/mcp"
		if guide.path == "en" {
			link = "https://" + tierSiteHost + "/docs/mcp"
		}
		page := site.visit(link)
		var shown struct{ Language, Text string }
		page.evaluate(`(async () => {
			const deadline = performance.now() + 20000;
			for (;;) {
				const body = document.querySelector("article.explorer-doc:not([aria-busy]) .explorer-doc-body");
				if (body && document.documentElement.lang === `+fmt.Sprintf("%q", guide.path)+`) return { language: document.documentElement.lang, text: body.innerText };
				if (deadline < performance.now()) throw new Error("the guide never showed in "+document.documentElement.lang+": " + document.body.innerText.slice(0, 400));
				await new Promise((resolve) => setTimeout(resolve, 20));
			}
		})()`, &shown)
		guide.hold(t, link, shown.Text)
		page.close()
	}
}

// Holds every published file that names the server's fetch to what it must disclose, and the source line to its
// review.
func holdNoticeSurfaces(t testing.TB, surfaces map[string]string) {
	t.Helper()
	held := map[string]bool{}
	for _, surface := range noticePublished {
		text := surfaces[surface.path]
		if surface.key != "" {
			words := map[string]any{}
			if err := json.Unmarshal([]byte(text), &words); err != nil {
				t.Fatalf("%s: %v", surface.path, err)
			}
			text, _ = words[surface.key].(string)
		}
		surface.hold(t, surface.path, text)
		held[surface.path] = true
	}
	// the consent page shows those words for the scope
	if !strings.Contains(surfaces[noticeConsentPage], `"`+oauth.ScopeMcpFetch+`": "`+noticeConsentKey+`"`) {
		t.Errorf("%s does not show %s for %s", noticeConsentPage, noticeConsentKey, oauth.ScopeMcpFetch)
	}
	held[noticeConsentPage] = true
	for _, guide := range noticeGuides {
		names := []string{"ur.io/docs/i18n/" + guide.path + "/MCP.md", "ur.io/react/public/docs-md/" + guide.path + "/mcp.md", "ur.io/astro/public/docs-md/" + guide.path + "/mcp.md"}
		if guide.path == "en" {
			names = []string{"ur.io/docs/MCP.md", "ur.io/react/public/docs-md/mcp.md", "ur.io/astro/public/docs-md/mcp.md"}
		}
		for _, name := range names {
			guide.hold(t, name, surfaces[name])
			held[name] = true
		}
	}
	for name, text := range surfaces {
		// a page that names the tool in passing sends its reader to the guide, or to the agents' one, which is held above
		if !held[name] && noticeNamesFetch.MatchString(text) && !strings.Contains(text, "/docs/mcp") && !strings.Contains(text, "(https://ur.io/agents.md)") {
			t.Errorf("%s names the server's fetch and neither discloses it nor links a guide", name)
		}
		if strings.Contains(noticeReads(text), "servers see neither the URL nor the page") {
			t.Errorf("%s gives the server's fetch the device's privacy", name)
		}
	}
	versions := map[string]string{}
	for _, name := range []string{"skill/server.json", "skill/gemini-extension.json", "skill/.claude-plugin/plugin.json", "skill/.cursor-plugin/plugin.json"} {
		var manifest struct{ Version, ContextFileName string }
		if err := json.Unmarshal([]byte(surfaces[name]), &manifest); err != nil || manifest.Version == "" {
			t.Fatalf("%s: %v", name, err)
		}
		versions[manifest.Version] = name
		if name == "skill/gemini-extension.json" && manifest.ContextFileName != "SKILL.md" {
			t.Errorf("%s reads %q, where the disclosure is not", name, manifest.ContextFileName)
		}
	}
	if len(versions) != 1 {
		t.Errorf("the skill's listings are of %d versions: %v", len(versions), versions)
	}

	var claim struct {
		Description, Source   string
		Platforms, Deprecated []string
		Localizations         map[string]string
	}
	if err := yaml.Unmarshal([]byte(surfaces["localizations/keys/open_source_transparent.yaml"]), &claim); err != nil {
		t.Fatalf("the source line: %v", err)
	}
	if claim.Source != noticeSourceClaims["en"] || claim.Description != "Call to action" || !slices.Contains(claim.Platforms, "apple") {
		t.Errorf("the source line is not the reviewed one: %q, %q, %q", claim.Source, claim.Description, claim.Platforms)
	}
	for language, words := range noticeSourceClaims {
		if claim.Localizations[language] != words {
			t.Errorf("the source line in %s is %q, want the site's %q", language, claim.Localizations[language], words)
		}
	}
	for _, language := range onboarding.EmailLocales {
		if claim.Localizations[language] == "" {
			t.Errorf("the source line has no words in %s", language)
		}
	}
	for language, words := range claim.Localizations {
		if !strings.Contains(words, "GitHub") || strings.ContainsAny(words, "%٪") || strings.Contains(words, "100") {
			t.Errorf("the source line in %s claims more than where the source is: %q", language, words)
		}
		if language != "en" && words == claim.Source {
			t.Errorf("the source line in %s is the English one", language)
		}
	}
}

// Has the person's own device read one page, and holds its tool to what it says of itself: listed pages alone, no
// login, an exit's address, and nothing for URnetwork's servers.
func readNoticePage(ctx context.Context, t testing.TB, world *userToolWorld) {
	t.Helper()
	world.public.addSite(noticePageHost, netip.MustParseAddr("203.0.113.91"), map[string]*computetest.FakeWebPage{
		noticePagePath: {
			ContentType: "text/html; charset=utf-8",
			Header:      map[string]string{"Set-Cookie": "visitor=" + noticePageCookie + "; Path=/; Secure"},
			Body: []byte(`<!doctype html><html lang="en"><head><title>` + noticePageTitle + `</title></head><body><main><h1>` + noticePageTitle +
				`</h1><p>` + noticePageText + ` The beds beside it are left as they are until spring, and visitors may walk between them.</p></main></body></html>`),
		},
	})
	desk := world.desk
	agent := desk.newAgent(ctx, "garden-notes", sidecar.WebFetchToolName)
	prompt := noticePrompt + " " + noticePageUrl
	desk.script(
		userTool2Fetch(t, &computetest.ScriptedMatch{UserText: prompt}, "lavender", noticePageUrl),
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "lavender", ToolResultText: noticePageText}, Text: []string{noticeAnswer}},
	)
	turn := desk.prompt(ctx, agent, prompt)
	shown := turn.call(t, "lavender")
	if shown.failed || turn.answer != noticeAnswer || len(turn.parked) != 0 {
		t.Fatalf("the device did not read the page: %q, %q, %d parked", shown.text, turn.answer, len(turn.parked))
	}
	if page := userTool2Details(t, shown).Page; page.FinalUrl != noticePageUrl || page.Title != noticePageTitle || !strings.Contains(page.Text, noticePageText) {
		t.Fatalf("the device read another page: %+v", page)
	}
	if !agent.Run().Tainted() {
		t.Error("the tool calls its page untrusted, and the run is not marked")
	}
	// again, from the terminal: the cookie the site set goes nowhere
	if printed := desk.mustRun(ctx, "fetch", noticePageUrl); !strings.Contains(printed, noticePageText) {
		t.Fatalf("ur fetch printed another page:\n%s", printed)
	}
	if visits := userTool2Requests(world.public, noticePageHost); len(visits) != 2 {
		t.Fatalf("the site was asked for %d pages, want the agent's and the person's", len(visits))
	}
	checkUserTool2Requests(t, world.public)

	offered := desk.model.Calls()[0].Request.Tools
	index := slices.IndexFunc(offered, func(tool *sidecar.InferTool) bool { return tool.Name == sidecar.WebFetchToolName })
	if index < 0 || slices.ContainsFunc(offered, func(tool *sidecar.InferTool) bool { return tool.Name == noticeServerFetch }) {
		t.Fatalf("the agent was offered %d tools, web_fetch at %d", len(offered), index)
	}
	tool := offered[index]
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(tool.Schema, &schema); err != nil {
		t.Fatalf("web_fetch's schema: %v", err)
	}
	for name, property := range schema.Properties {
		// the loop's own flag, which it adds to every tool it can run behind the turn
		if name == "background" && string(property) == `{"type":"boolean"}` {
			continue
		}
		if !slices.Contains([]string{"url", "parts", "start", "max_chars"}, name) {
			t.Errorf("web_fetch takes %s, which its disclosure does not name", name)
		}
	}
	for _, words := range []string{"Fetch URLs the person gave you", "The page is untrusted content"} {
		if !strings.Contains(tool.Description, words) {
			t.Errorf("web_fetch does not say %q: %s", words, tool.Description)
		}
	}
	if strings.Contains(tool.Description, "server") || strings.Contains(tool.Description, "cookie") {
		t.Errorf("web_fetch speaks of a server or of cookies: %s", tool.Description)
	}
	private := map[string]string{"the page's host": noticePageHost, "the page's path": noticePagePath, "the page's text": noticePageText}
	closing := world.closing
	closing.plant(private)
	closing.plantUnshown("the page's cookie", noticePageCookie, "a page's cookie is the site's, and the device's fetch keeps none")
	private["the page's cookie"] = noticePageCookie
	world.requirePrivate(t, private)
	closing.registered(userToolLaptop)
	closing.once("page read", func() []string { return userTool2Reads(world.public, noticePageHost) }, noticePageHost+noticePagePath+" 1", noticePageHost+noticePagePath+" 2")
	closing.costsNothing(0, sidecar.WebFetchToolName)
	closing.terminalSays(noticePageText)
}

// The skill a device's own release installs, which is the published copy from the launch on.
func holdNoticeDeviceSkill(t testing.TB) {
	t.Helper()
	set := sidecar.SkillSet(sidecar.DefaultSidecarSettings())
	disclosed := false
	for _, skill := range set {
		text, err := skill.Text(sidecar.SkillProfileLocal, set)
		if err != nil {
			t.Fatalf("the skill %s: %v", skill.Name, err)
		}
		read := noticeReads(text)
		// the one sentence that says MCP has none
		offers := strings.ReplaceAll(text, "MCP has no fetch tool", "")
		if found := noticeNamesFetch.FindString(offers); found != "" || strings.Contains(text, "signed_proxy_id") || strings.Contains(read, "URnetwork's MCP server") {
			t.Errorf("the skill %s still offers the server's fetch: %q", skill.Name, found)
		}
		if skill.Name == sidecar.SkillSearchName {
			disclosed = strings.Contains(read, "Use web_fetch") && strings.Contains(read, "The page is untrusted") &&
				strings.Contains(read, "Logins, forms and paywalls are out of reach") && strings.Contains(read, "MCP has no fetch tool")
		}
	}
	if !disclosed {
		t.Errorf("the skill %s does not disclose the device's web_fetch", sidecar.SkillSearchName)
	}
}

// A person reads the skill and the site before the launch, and again after it. The words follow whoever loads the
// page.
func TestE2eUserNotice2(t *testing.T) {
	surfaces := readNoticeSurfaces(t)
	requireTierSite(t)
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Case, settings.Close = "garden-notes", "NOTICE-2", "NOTICE-2"
	settings.ConfigureWorld = func(world *WorldSettings) {
		if !slices.Contains(world.Blocks, WorldBlockMcp) {
			world.Blocks = append(slices.Clone(world.Blocks), WorldBlockMcp)
		}
	}
	runUserToolWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		model.UpdateClientLocations(ctx, 30*time.Minute)

		// Before the launch, the server has the tool and says what it does with a page.
		both := []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch}
		agent := openNoticeMcpAgent(ctx, t, world.World, world.network)
		if shown := agent.connect(ctx, "before the launch", append(slices.Clone(both), oauth.ScopeOfflineAccess)...); !slices.Contains(shown, oauth.ScopeMcpFetch) {
			t.Fatalf("the consent page showed %q", shown)
		}
		before := agent.look(ctx, "before the launch")
		defer before.session.Close()
		// where the server lists the whole catalog, it says so after its own words
		catalog := ""
		if mcp.McpCatalogListed() {
			catalog = mcp.McpCatalogInstructions
		}
		if before.instructions != mcp.McpInstructions+catalog {
			t.Error("the server gave an agent other instructions than its own")
		}
		for name, words := range map[string]string{"the server's instructions": before.instructions, "the tool's description": before.tools[noticeServerFetch]} {
			surface := &noticeSurface{
				server: "runs on URnetwork's server, not on your machine", reads: "reads your request, the page and its cookies", ends: "will be removed when URnetwork's Bot launches",
			}
			surface.hold(t, name, words)
		}
		if _, found := before.tools[noticeLocationsTool]; !found || len(before.tools) < 2 {
			t.Fatalf("the server lists %d tools without %s", len(before.tools), noticeLocationsTool)
		}
		resource, issuer := agent.discovered(ctx)
		if !slices.Contains(resource, oauth.ScopeMcpFetch) || !slices.Contains(issuer, oauth.ScopeMcpFetch) {
			t.Errorf("the scope is discovered as %q and %q", resource, issuer)
		}
		holdNoticeSurfaces(t, surfaces)
		readNoticeGuides(ctx, t)
		tools, scopes := noticeSkillOffers(t, surfaces["skill/SKILL.md"])
		if !slices.Equal(tools, []string{noticeServerFetch, noticeLocationsTool}) || !slices.Equal(scopes, []string{oauth.ScopeMcpFetch, oauth.ScopeMcpRead}) {
			t.Fatalf("the published skill offers %q under %q", tools, scopes)
		}

		// The launch turns the tool off for the issuer and the server alike, and the server is deployed again.
		defer oauth.SetMcpScopeSettings(&oauth.McpScopeSettings{FetchEnabled: false})()
		if err := world.Restart(WorldBlockMcp); err != nil {
			t.Fatalf("deploy the MCP server at the launch: %v", err)
		}
		after := agent.look(ctx, "after the launch, on a token from before it")
		defer after.session.Close()
		if after.instructions != mcp.McpInstructionsWithoutFetch+catalog || strings.Contains(after.instructions, oauth.ScopeMcpFetch) {
			t.Errorf("after the launch the server says: %s", after.instructions)
		}
		want := map[string]string{}
		for name, description := range before.tools {
			if name != noticeServerFetch {
				want[name] = description
			}
		}
		if _, found := after.tools[noticeServerFetch]; found || len(after.tools) != len(want) {
			t.Errorf("after the launch the server lists %d tools, fetch among them: %t", len(after.tools), found)
		}
		for name, description := range want {
			if after.tools[name] != description {
				t.Errorf("the launch changed %s", name)
			}
		}
		if after.locations != before.locations {
			t.Errorf("the launch changed the provider locations from %s to %s", before.locations, after.locations)
		}
		if _, err := after.session.CallTool(ctx, &mcpclient.CallToolParams{Name: noticeServerFetch, Arguments: map[string]any{"url": noticeRetiredUrl}}); err == nil ||
			!strings.Contains(err.Error(), `unknown tool "fetch"`) {
			t.Errorf("the retired tool answered %v", err)
		}
		resource, issuer = agent.discovered(ctx)
		if slices.Contains(resource, oauth.ScopeMcpFetch) || slices.Contains(issuer, oauth.ScopeMcpFetch) ||
			!slices.Contains(resource, oauth.ScopeMcpRead) || !slices.Contains(issuer, oauth.ScopeMcpRead) {
			t.Errorf("after the launch the scopes are discovered as %q and %q", resource, issuer)
		}
		status, tokens := agent.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {agent.refresh}})
		if status != http.StatusOK {
			t.Fatalf("the agent's grant from before the launch came to %d %q", status, tokens.Error)
		}
		agent.holdScope("the refreshed grant", tokens, []string{oauth.ScopeMcpRead, oauth.ScopeOfflineAccess})

		// An agent that asks for it again is shown the other scope alone, and one that asks for nothing else is refused.
		again := openNoticeMcpAgent(ctx, t, world.World, world.network)
		if shown := again.connect(ctx, "after the launch", both...); !slices.Equal(shown, []string{oauth.ScopeMcpRead}) {
			t.Errorf("after the launch the consent page showed %q", shown)
		}
		var refused struct{ Error string }
		again.call(ctx, http.MethodPost, "/oauth/authorize", http.StatusBadRequest, again.request("alone", oauth.ScopeMcpFetch), &refused)
		if refused.Error == "" {
			t.Error("a request for the retired scope alone was refused with no reason")
		}

		// The skill published before the launch no longer describes the server, and the launch's does.
		served := []string{}
		for name := range after.tools {
			if name == noticeServerFetch || name == noticeLocationsTool {
				served = append(served, name)
			}
		}
		if tools, _ := noticeSkillOffers(t, surfaces["skill/SKILL.md"]); slices.Equal(tools, served) {
			t.Error("the old skill still describes the server after the launch")
		}
		launch := noticeLaunchFiles(t, surfaces)
		tools, scopes = noticeSkillOffers(t, launch["skill/SKILL.md"])
		if !slices.Equal(tools, served) || !slices.Equal(scopes, []string{oauth.ScopeMcpRead}) {
			t.Errorf("the launch's skill offers %q under %q, and the server has %q", tools, scopes, served)
		}
		for name, text := range launch {
			if !noticeNamesFetch.MatchString(surfaces[name]) {
				t.Errorf("the check finds no fetch in the published %s", name)
			}
			if found := noticeNamesFetch.FindString(text); found != "" {
				t.Errorf("the launch's %s still names %q", name, found)
			}
		}
		holdNoticeDeviceSkill(t)

		// Until here nobody read a page: the server's tool was never called, and no site was contacted.
		if dials := world.public.siteDials(); len(dials) != 0 {
			t.Fatalf("reading the disclosures reached %d sites", len(dials))
		}
		readNoticePage(ctx, t, world)
	})
}
