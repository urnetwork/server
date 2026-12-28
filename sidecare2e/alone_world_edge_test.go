//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_edge_test.go -- public names in the server of the journeys (alone_world_test.go): our DNS and edge with an
// authority of the tests' own behind the certificates, and a stranger's browser, which knows a name's address and nothing else.
// The certificate, who gets in and when the name stops answering are the app's and our server's own doing.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/dnsservice"
)

type aloneEdge struct {
	stack *dnsCertsStack
	// ends the work on the certificates' orders: before the test returns, since its database goes then
	stop func()

	stateLock sync.Mutex
	// the cookies of each browser, by the name that a journey gives it
	browsers map[string]http.CookieJar
}

// startAloneEdge starts DNS itself, with the keys that it gives it.
func withoutDnsBlocks(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == WorldBlockDns || name == WorldBlockDnsedge })
}

func startAloneEdge(t testing.TB, world *World) *aloneEdge {
	t.Helper()
	settings := defaultDnsCertsSettings()
	settings.NetworkCount = 0
	settings.PebbleNonceRejectPercent = 0
	aloneOwnPageSettings(t, world, settings)
	// what our issuer signs a visitor's sign-in with, beside what it signs an allowed terminal's with
	t.Cleanup(installUserImportIssuer(t))
	// a network shares with another one by its own standing, which api and connect read at their start
	hardDeny := model.NewAbuseHardDenySnapshot(world.T3().Context(), nil)
	restoreShares := model.InstallNetworkShareStanding(world.T3().Context(), hardDeny)
	t.Cleanup(func() {
		restoreShares()
		hardDeny.Close()
	})
	self := &aloneEdge{stack: startDnsCertsOnWorld(t, settings, world), browsers: map[string]http.CookieJar{}}
	// the certificates' orders and the hosts of persons' own domains are worked on as they come, and not at the server's next round
	ctx, cancel := context.WithCancel(world.T3().Context())
	orders := sync.WaitGroup{}
	orders.Go(func() {
		hosts := &dnsservice.DnsCustomHostMap{}
		for ctx.Err() == nil {
			var err error
			if failure := server.HandleError(func() { hosts, err = self.loadHosts(ctx, hosts) }); failure != nil {
				err = fmt.Errorf("%v", failure)
			}
			for _, chain := range []string{"tls_cert_orders", "tls_caa_checks"} {
				_, kickErr := dnsCertsKick(ctx, chain)
				err = errors.Join(err, kickErr)
			}
			if err != nil && ctx.Err() == nil {
				// the next round goes on, as our server's does
				t.Errorf("the certificates' orders and the persons' own hosts: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	})
	self.stop = func() {
		cancel()
		orders.Wait()
	}
	return self
}

func (self *aloneEdge) browser(name string) http.CookieJar {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	jar := self.browsers[name]
	if jar == nil {
		// never an error without a list of public suffixes
		jar, _ = cookiejar.New(nil)
		self.browsers[name] = jar
	}
	return jar
}

// A client over our edge, as any visitor's: the browser of that name, or for "" somebody's server, which keeps no cookie.
func (self *aloneEdge) visitor(browser string) *http.Client {
	settings, jar := self.stack.settings.Tls, http.CookieJar(nil)
	if browser != "" {
		jar = self.browser(browser)
	}
	return &http.Client{
		Jar: jar,
		Transport: &http.Transport{DisableKeepAlives: true, DialTLSContext: func(ctx context.Context, _ string, address string) (net.Conn, error) {
			name, _, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			conn, err := newS5TlsVisitor(ctx, self.stack.World, settings, self.stack.Pebble.Roots, name)
			if err != nil {
				return nil, err
			}
			if err := conn.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (self *aloneEdge) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// somebody opens url in the browser of that name: the status, where it sends them, and the page
	of("/web/visit", func(ctx context.Context, value func(name string) string) (string, error) {
		page, err := url.Parse(value("url"))
		if err != nil || page.Scheme != "https" || page.Hostname() == "" {
			return "", errors.New("a visit is to an https address")
		}
		settings := self.stack.settings.Tls
		ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
		defer cancel()
		visitor := self.visitor(value("browser"))
		seen := struct {
			Status   int    `json:"status"`
			Location string `json:"location"`
			Body     string `json:"body"`
			// why nothing answered, "" where something did
			Refused string `json:"refused"`
		}{}
		if response, err := userWebNavigate(ctx, visitor, page.String(), cmp.Or(value("from"), "none")); err != nil {
			seen.Refused = err.Error()
		} else {
			defer response.Body.Close()
			body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
			if err != nil {
				return "", err
			}
			seen.Status, seen.Location, seen.Body = response.StatusCode, response.Header.Get("Location"), strings.ToValidUTF8(string(body), "")
		}
		answer, err := json.Marshal(seen)
		return string(answer), err
	})
}
