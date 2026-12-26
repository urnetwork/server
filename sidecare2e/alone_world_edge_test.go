//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_edge_test.go -- public names in the server of the journeys (alone_world_test.go): our DNS and edge with an
// authority of the tests' own behind the certificates, and a stranger's browser, which knows a name's address and nothing else.
// The certificate, who gets in and when the name stops answering are the app's and our server's own doing.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

type aloneEdge struct {
	stack *dnsCertsStack
}

// startAloneEdge starts them itself, with the keys that it gives them.
func withoutDnsBlocks(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == WorldBlockDns || name == WorldBlockDnsedge })
}

func startAloneEdge(t testing.TB, world *World) *aloneEdge {
	t.Helper()
	settings := defaultDnsCertsSettings()
	settings.NetworkCount = 0
	settings.PebbleNonceRejectPercent = 0
	return &aloneEdge{stack: startDnsCertsOnWorld(t, settings, world)}
}

func (self *aloneEdge) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// a stranger opens url: answers the status, where it sends them, and the page
	of("/web/visit", func(ctx context.Context, value func(name string) string) (string, error) {
		page, err := url.Parse(value("url"))
		if err != nil || page.Scheme != "https" || page.Hostname() == "" {
			return "", errors.New("a visit is to an https address")
		}
		settings := self.stack.settings.Tls
		ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
		defer cancel()
		visitor := &http.Client{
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
		seen := struct {
			Status   int    `json:"status"`
			Location string `json:"location"`
			Body     string `json:"body"`
			// why nothing answered, "" where something did
			Refused string `json:"refused"`
		}{}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, page.String(), nil)
		if err != nil {
			return "", err
		}
		if response, err := visitor.Do(request); err != nil {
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
