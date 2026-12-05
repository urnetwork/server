//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// The hosted browser speaks to the real T3 issuer. The fixture gives the native TLS front a directly reachable
// issuer with a test root and adds the ID-token signing key absent from the base world.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// The fixture namespace maps the synthetic issuer host to 127.0.0.1. The native front reaches it on the issuer's own
// port when it redeems a code or fetches the JWKS.
func startUserWebIssuer(t testing.TB, world *World, issuer *url.URL, observers ...func(*http.Response) error) (string, *x509.CertPool) {
	t.Helper()
	return startUserWebIssuerWithPage(t, world, issuer, nil, observers...)
}

func startUserWebIssuerWithPage(t testing.TB, world *World, issuer *url.URL, page http.Handler, observers ...func(*http.Response) error) (string, *x509.CertPool) {
	t.Helper()
	addresses, err := net.DefaultResolver.LookupIPAddr(t.Context(), issuer.Hostname())
	if err != nil || len(addresses) != 1 || !addresses[0].IP.Equal(net.IPv4(127, 0, 0, 1)) {
		t.Fatalf("resolve the fixture issuer %s only to 127.0.0.1: %v", issuer.Hostname(), err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:443")
	if err != nil {
		t.Fatalf("bind the fixture issuer on loopback: %v", err)
	}
	t.Cleanup(func() { listener.Close() })
	proxy := &httputil.ReverseProxy{
		Rewrite:   func(request *httputil.ProxyRequest) { request.SetURL(issuer) },
		Transport: world.T3().Api().Transport(),
		ModifyResponse: func(response *http.Response) error {
			for _, observe := range observers {
				if err := observe(response); err != nil {
					return err
				}
			}
			return nil
		},
	}
	certificate, caPath := newS5PlatformCertificate(t, t.TempDir(), map[string]bool{issuer.Hostname(): true})
	ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if page != nil && (r.URL.Path == "/authorize" || strings.HasPrefix(r.URL.Path, "/_astro/")) {
			page.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	ingress.Listener.Close()
	ingress.Listener = listener
	ingress.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	ingress.StartTLS()
	t.Cleanup(ingress.Close)
	caPem, err := os.ReadFile(caPath)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(caPem) {
		t.Fatalf("load the fixture issuer trust root: %v", err)
	}
	return caPath, roots
}

// Add a throwaway ID signer alongside T3's service and access-token keys.
func installUserWebIdSigner(t testing.TB) func() {
	t.Helper()
	keys := []*oauth.SignerKey{}
	for _, set := range []oauth.SignerKeySet{oauth.SignerKeySetService, oauth.SignerKeySetMcp} {
		key, err := oauth.SigningKeyOf(set)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, key)
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	thumbprint, err := oauth.SignerKid(&privateKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	keys = append(keys, &oauth.SignerKey{
		Kid: oauth.SignerKeySetId.KidPrefix() + thumbprint, Alg: "ES256", Set: oauth.SignerKeySetId, PrivateKey: privateKey,
	})
	return oauth.Testing_SetSignerKeys(keys...)
}

// Prepare an ordinary signed-in account. The browser still needs the published origin's separate edge session.
func userWebAccountSession(ctx context.Context, t testing.TB, userId server.Id, networkId server.Id) string {
	t.Helper()
	token, signIn, err := model.MintNetworkSignIn(ctx, userId, networkId, "password", false)
	if err != nil || signIn == nil || token == "" {
		t.Fatalf("open the visitor's existing account session: %v", err)
	}
	return token
}

// A navigation sends the fetch headers of a browser opening a document.
func userWebNavigate(ctx context.Context, browser *http.Client, address string, fetchSite string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("invalid navigation address")
	}
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Dest", "document")
	request.Header.Set("Sec-Fetch-Site", fetchSite)
	request.Header.Set("Accept", "text/html")
	response, err := browser.Do(request)
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		return response, requestErr.Err
	}
	return response, err
}

// Drive the consent page's issuer requests with the actual PKCE parameters from the publisher's front. The issuer
// decides membership and issues the code. The native front redeems it when the browser follows the callback.
func userWebAuthorize(ctx context.Context, t testing.TB, browser *http.Client, issuer *url.URL, origin string, login *url.URL, token string, allowed bool) *url.URL {
	t.Helper()
	redirect, err := userWebNavigate(ctx, browser, login.String(), "cross-site")
	if err != nil {
		t.Fatalf("open the issuer's sign-in page: %v", err)
	}
	consentPage, err := redirect.Location()
	redirect.Body.Close()
	if err != nil || redirect.StatusCode != http.StatusFound || consentPage.Host != issuer.Host || consentPage.Scheme != issuer.Scheme ||
		consentPage.Path != "/authorize" || consentPage.RawQuery != login.RawQuery {
		t.Fatalf("the issuer did not forward the sign-in parameters: status %d", redirect.StatusCode)
	}
	query := consentPage.Query()
	body, err := json.Marshal(&oauth.ConsentRequest{
		ClientId: query.Get("client_id"), RedirectUri: query.Get("redirect_uri"), ResponseType: query.Get("response_type"),
		Scope: query.Get("scope"), State: query.Get("state"), Nonce: query.Get("nonce"),
		CodeChallenge: query.Get("code_challenge"), CodeChallengeMethod: query.Get("code_challenge_method"),
	})
	if err != nil {
		t.Fatal(err)
	}
	issuerPost := func(path string, result any) {
		t.Helper()
		address := issuer.ResolveReference(&url.URL{Path: path})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, address.String(), bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		response, err := browser.Do(request)
		if err != nil {
			t.Fatalf("issuer %s: %v", path, err)
		}
		defer response.Body.Close()
		want := http.StatusForbidden
		if allowed {
			want = http.StatusOK
		}
		if response.StatusCode != want {
			t.Fatalf("issuer %s answered %d, want %d", path, response.StatusCode, want)
		}
		if !allowed {
			var refused struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(response.Body).Decode(&refused); err != nil || refused.Error != "access_denied" {
				t.Fatalf("issuer %s did not refuse the signed-in outsider's access: %v", path, err)
			}
		}
		if result != nil {
			if err := json.NewDecoder(response.Body).Decode(result); err != nil {
				t.Fatalf("decode issuer %s: %v", path, err)
			}
		}
	}
	if !allowed {
		issuerPost("/oauth/consent", nil)
		issuerPost("/oauth/authorize", nil)
		return nil
	}
	var consent oauth.ConsentResult
	issuerPost("/oauth/consent", &consent)
	if consent.ClientUri != origin || consent.ConsentRequired || consent.NetworkName == "" {
		t.Fatal("the signed-in account's consent view did not identify the published app and network")
	}
	var result oauth.AuthorizeResult
	issuerPost("/oauth/authorize", &result)
	callback, err := url.Parse(result.RedirectUri)
	if err != nil || callback.Scheme+"://"+callback.Host != origin || callback.Path != oauth.EdgeCallbackPath ||
		callback.Query().Get("state") != query.Get("state") || callback.Query().Get("code") == "" ||
		callback.Query().Get("iss") != issuer.String() {
		t.Fatal("the issuer did not return a code for the app's own callback and state")
	}
	return callback
}
