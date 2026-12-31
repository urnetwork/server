//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ur.io/products in a headless Chromium, for TIER-18 and TIER-20: the site as
// `vite build` leaves it, whose live read of the plans and prices reaches the
// world's own API. Nothing else on the network answers.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	// Names a tar of the site's build: index.html and what it loads.
	tierSiteBundleEnv = "UR_SITE_BUNDLE"
	tierSiteHost      = "ur.io"
	tierSiteApiHost   = "api.bringyour.com"
	tierSiteFeed      = "/compute/tiers"
	// The browser's whole life, inside the runner's ten minutes for a P1 or P2 case.
	tierSiteTimeout = 8 * time.Minute
)

//go:embed testdata/tier/products.js
var tierProductsScript string

// The site and the API behind one listener, as the browser reaches them.
type tierSite struct {
	t       testing.TB
	files   map[string][]byte
	api     http.Handler
	browser *siteBrowser

	stateLock sync.Mutex
	// Whether reads of the plans are dropped, and how many were.
	down    bool
	dropped int
	reads   int
	missing []string
	// api's newest answer to a read of the plans.
	feed string
}

// The tar of the site's build. A machine without one reports the case as not
// run.
func requireTierSite(t testing.TB) string {
	t.Helper()
	bundle := os.Getenv(tierSiteBundleEnv)
	if bundle == "" {
		t.Skipf("ur.io's build is missing: %s names no tar of mmm/ur.io/react's `vite build`", tierSiteBundleEnv)
	}
	return bundle
}

// Serves the site's build beside the API at apiOrigin.
func openTierSite(t testing.TB, apiOrigin string, transport http.RoundTripper) *tierSite {
	t.Helper()
	bundle := requireTierSite(t)
	target, err := url.Parse(apiOrigin)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
	self := &tierSite{t: t, files: readTierSite(t, bundle), api: proxy}
	proxy.ModifyResponse = self.keepFeed
	t.Cleanup(func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if t.Failed() {
			t.Logf("the page's newest read of the plans: %s", self.feed)
		}
	})
	server := httptest.NewTLSServer(self)
	t.Cleanup(server.Close)
	self.browser = startSiteBrowser(t, server, tierSiteTimeout, tierSiteHost+":443", tierSiteApiHost+":443")
	return self
}

// The files of the site's build, by their path.
func readTierSite(t testing.TB, bundle string) map[string][]byte {
	t.Helper()
	file, err := os.Open(bundle)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	files := map[string][]byte{}
	for archive := tar.NewReader(file); ; {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("the site's build: %v", err)
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(archive)
		if err != nil {
			t.Fatalf("the site's build: %v", err)
		}
		files[path.Clean("/"+header.Name)] = data
	}
	if len(files["/index.html"]) == 0 {
		t.Fatalf("%s holds %d files and no index.html", bundle, len(files))
	}
	return files
}

// Serves ur.io from the build, and api's feed of the plans, whose answer the case can drop.
func (self *tierSite) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if request.Host == tierSiteApiHost {
		if request.URL.Path == tierSiteFeed && self.drop() {
			// The connection ends with no answer.
			panic(http.ErrAbortHandler)
		}
		// The load balancer's answer to another origin's page.
		response.Header().Set("Access-Control-Allow-Origin", "https://"+tierSiteHost)
		if request.Method == http.MethodOptions {
			response.Header().Set("Access-Control-Allow-Headers", request.Header.Get("Access-Control-Request-Headers"))
			response.Header().Set("Access-Control-Allow-Methods", "GET, POST")
			response.WriteHeader(http.StatusNoContent)
			return
		}
		self.api.ServeHTTP(response, request)
		return
	}
	name := path.Clean(request.URL.Path)
	data, found := self.files[name]
	if !found {
		if path.Ext(name) != "" {
			self.stateLock.Lock()
			self.missing = append(self.missing, name)
			self.stateLock.Unlock()
			http.NotFound(response, request)
			return
		}
		// The site's own router names the page.
		name, data = "/index.html", self.files["/index.html"]
	}
	if kind := mime.TypeByExtension(path.Ext(name)); kind != "" {
		response.Header().Set("Content-Type", kind)
	}
	_, _ = response.Write(data)
}

// Keeps api's newest answer to the page's read of the plans, which a failed case shows.
func (self *tierSite) keepFeed(response *http.Response) error {
	if response.Request.URL.Path != tierSiteFeed {
		return nil
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return err
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.feed = fmt.Sprintf("HTTP %d %q %s", response.StatusCode, response.Header.Get("Content-Encoding"), data)
	return nil
}

// Whether the site is down and drops this read, which is counted either way.
func (self *tierSite) drop() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !self.down {
		self.reads += 1
		return false
	}
	self.dropped += 1
	return true
}

// Drops every read of the plans while down. One dropped read is no fault to a
// page: the browser asks again by itself where the connection was in use before.
func (self *tierSite) setDown(down bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.down = down
}

// How many reads of the plans were answered, and how many were dropped.
func (self *tierSite) feedReads() (answered int, dropped int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.reads, self.dropped
}

// Empties the browser's cache, as the time between two visits does: the API
// lets a browser keep the price list for five minutes, and the browser's clock
// does not move with the world's.
func (self *tierSite) forget() {
	t := self.t
	t.Helper()
	var target struct{ TargetId string }
	self.browser.call(t, "", "Target.createTarget", map[string]string{"url": "about:blank"}, &target)
	var session struct{ SessionId string }
	self.browser.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetId, "flatten": true}, &session)
	self.browser.call(t, session.SessionId, "Network.clearBrowserCache", nil, nil)
	self.browser.call(t, "", "Target.closeTarget", map[string]string{"targetId": target.TargetId}, nil)
}

// One tab on the products page.
type tierPage struct {
	site      *tierSite
	targetId  string
	sessionId string
}

// Opens the products page in a window of the given size and waits until its
// stack is laid out in its own fonts and its read of the plans has ended: the
// page holds each price's place until the API answers.
func (self *tierSite) open(width int, height int, reducedMotion bool) *tierPage {
	t := self.t
	t.Helper()
	var target struct{ TargetId string }
	self.browser.call(t, "", "Target.createTarget", map[string]string{"url": "about:blank"}, &target)
	var session struct{ SessionId string }
	self.browser.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetId, "flatten": true}, &session)
	page := &tierPage{site: self, targetId: target.TargetId, sessionId: session.SessionId}
	page.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": height, "deviceScaleFactor": 1, "mobile": false}, nil)
	// Chrome lays a page out without its scrollbar to draw it, so a page that had one is measured at another width than
	// it is drawn at. A phone has none, nor does a desktop until it scrolls.
	page.call("Emulation.setScrollbarsHidden", map[string]any{"hidden": true}, nil)
	motion := "no-preference"
	if reducedMotion {
		motion = "reduce"
	}
	page.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": motion}}}, nil)
	page.call("Page.enable", nil, nil)
	// The container has no network but its own loopback, so Chromium calls itself offline there, and a page that is offline
	// reads no prices. The visitor is online.
	page.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{"source": `window.tierPageErrors = [];
		Object.defineProperty(Navigator.prototype, "onLine", { get: () => true, configurable: true });
		addEventListener("error", (event) => tierPageErrors.push(String(event.message)));
		addEventListener("unhandledrejection", (event) => tierPageErrors.push(String(event.reason)));`}, nil)
	var nav struct{ ErrorText string }
	page.call("Page.navigate", map[string]string{"url": "https://" + tierSiteHost + "/products"}, &nav)
	if nav.ErrorText != "" {
		t.Fatalf("ur.io/products: %s", nav.ErrorText)
	}
	page.evaluate(`(async () => {
		while (document.readyState !== "complete" || !document.querySelector("[data-stage]")) await new Promise((resolve) => setTimeout(resolve, 20));
		await document.fonts.ready;
	})()`, nil)
	page.evaluate(tierProductsScript, nil)
	page.evaluate(`tierPage.until(() => document.querySelector("[data-stage]").style.minHeight && document.querySelector("[data-leader], [data-mring]")).then(() => tierPage.until(tierPage.settled)).then(() => tierPage.frames(10))`, nil)
	return page
}

// Calls the browser in the page's own session.
func (self *tierPage) call(method string, params any, result any) {
	self.site.t.Helper()
	self.site.browser.call(self.site.t, self.sessionId, method, params, result)
}

// Evaluates one expression on the page and decodes what it answers or resolves
// to.
func (self *tierPage) evaluate(expression string, result any) {
	t := self.site.t
	t.Helper()
	var reply struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	self.call("Runtime.evaluate", map[string]any{"expression": expression, "awaitPromise": true, "returnByValue": result != nil}, &reply)
	label, _, _ := strings.Cut(expression, "\n")
	if len(reply.ExceptionDetails) != 0 {
		t.Fatalf("%s: %s", label, reply.ExceptionDetails)
	}
	if result != nil {
		if err := json.Unmarshal(reply.Result.Value, result); err != nil {
			t.Fatalf("%s answered %s: %v", label, reply.Result.Value, err)
		}
	}
}

// Draws the part of the page the selector names, as a PNG.
func (self *tierPage) draw(selector string) []byte {
	t := self.site.t
	t.Helper()
	encoded, err := json.Marshal(selector)
	if err != nil {
		t.Fatal(err)
	}
	var clip struct{ X, Y, Width, Height float64 }
	self.evaluate(`(() => { const r = document.querySelector(`+string(encoded)+`).getBoundingClientRect(); return { x: r.left + scrollX, y: r.top + scrollY, width: r.width, height: r.height }; })()`, &clip)
	var picture struct{ Data string }
	self.call("Page.captureScreenshot", map[string]any{"format": "png", "captureBeyondViewport": true,
		"clip": map[string]any{"x": clip.X, "y": clip.Y, "width": clip.Width, "height": clip.Height, "scale": 1}}, &picture)
	data, err := base64.StdEncoding.DecodeString(picture.Data)
	if err != nil || !bytes.HasPrefix(data, []byte("\x89PNG")) {
		t.Fatalf("the page drew %d bytes, %v", len(data), err)
	}
	return data
}

// Closes the tab. A page that raised an error, or asked the site for a file it
// does not have, fails the case.
func (self *tierPage) close() {
	t := self.site.t
	t.Helper()
	var raised []string
	self.evaluate(`tierPageErrors`, &raised)
	self.site.stateLock.Lock()
	missing := self.site.missing
	self.site.stateLock.Unlock()
	if len(raised) != 0 || len(missing) != 0 {
		t.Fatalf("ur.io/products raised %q and missed %q", raised, missing)
	}
	self.site.browser.call(t, "", "Target.closeTarget", map[string]string{"targetId": self.targetId}, nil)
}

// One row of a table of the page.
type tierPageRow struct {
	Name string
	// The small words under the name, empty without any.
	Note  string
	Cells []string
}

// The page's plans, comparison and claims (testdata/tier/products.js).
type tierPagePlans struct {
	Heading string
	Cards   []struct {
		Name   string
		Words  string
		Lines  []string
		Button string
	}
	Columns     []struct{ Name, Price string }
	Rows        []tierPageRow
	Encryption  string
	Audit       string
	AuditPath   string
	AuditInside bool
	// Why the page has no live prices; empty while it has them.
	Notice string
	Words  string
}

// One model as the page lists it.
type tierPageModel struct {
	Name  string
	Words string
	Cells []string
}

// "What credits buy" and the comparison with frontier models.
type tierPagePrices struct {
	Open    bool
	Columns []string
	Local   *struct {
		Name    string
		Row     string
		Cells   []string
		First   bool
		Context string
		Remote  string
	}
	Models   []tierPageModel
	Shapes   []tierPageModel
	Storage  string
	Search   string
	Words    string
	Frontier *struct {
		Words string
		Lead  string
		Rows  []struct {
			Name    string
			Words   string
			GoodFor string
			Score   string
			Cells   []struct{ Lab, Words string }
		}
	}
}

// The cells of a plan's row, nil without one.
func (self *tierPagePlans) row(t testing.TB, name string) []string {
	t.Helper()
	for _, row := range self.Rows {
		if row.Name == name {
			return row.Cells
		}
	}
	t.Fatalf("the comparison has no row %q", name)
	return nil
}
