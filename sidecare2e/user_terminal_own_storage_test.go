//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// A free network, whose log is on its one computer alone (owner decision 816), from beginning to end with only `ur`: an
// address, a mail from an outside server, and a public name that answers a stranger's browser with a certificate of its
// own. Our servers hold nothing of the network's rules, so each of our services that asks for them, api, dns, sockets,
// mxedge and the certificates' worker, has to go on without. No real mail server, address, DNS or authority takes part.

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
)

func TestE2eTerminalMailWithTheInternetAndANameOnCommunity(t *testing.T) {
	binary, password := requireUserTerminal(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
		defer cancel()
		var edge *aloneEdge
		terminal := newUserTerminal(t, ctx, binary, password, &userTerminalSettings{
			internet: true, proofVerifier: e2eProofVerifier(t),
			world: func(settings *WorldSettings) { settings.Blocks = withoutDnsBlocks(settings.Blocks) },
			started: func(world *World) {
				edge = startAloneEdge(t, world)
				userVariantCleanup(t, edge.stop)
			},
		})
		if local, _, err := model.NetworkLogLocal(ctx, terminal.network.NetworkId); err != nil || !local {
			t.Fatalf("the network's log should be on its own computer: %t, %v", local, err)
		}

		terminal.step(t, ctx, "publish a name", func(t testing.TB, ctx context.Context) {
			const page = "the only computer's page"
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, page) }))
			defer origin.Close()
			unlock := []userTerminalAnswer{{prompt: userTerminalUnlock, answer: terminal.password}}
			published, shown := terminal.enter(t, ctx, unlock, "bridge", "public-tls", "web:"+strings.TrimPrefix(origin.URL, "http://"), "--audience=public", "--expires=24h")
			found := regexp.MustCompile(`(?m)^published  (https://web\.\S+)$`).FindStringSubmatch(published)
			if found == nil {
				t.Fatalf("ur bridge public-tls printed %q after %q", published, shown)
			}
			if err := s5Wait(ctx, func() error { return edge.reads(ctx, found[1], page) }); err != nil {
				t.Fatal(err)
			}
		})

		address := ""
		if !terminal.step(t, ctx, "make an address", func(t testing.TB, ctx context.Context) {
			address = terminal.addMailAddress(t, ctx, "dana")
		}) {
			return
		}
		if err := worldAgeMailEnable(ctx, terminal.network.NetworkId, 2*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		terminal.step(t, ctx, "receive a mail from outside", func(t testing.TB, ctx context.Context) {
			terminal.awaitReceiving(t, ctx)
			_, domain, _ := strings.Cut(address, "@")
			mailDns, err := terminal.world.AwaitMailDns(ctx, domain, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			shop := terminal.world.dnssec.sender
			settings := *DefaultWorldMailSettings()
			settings.SenderAddress = shop.Source(worldSenderAligned)
			settings.SenderHelo = shop.settings.MtaHost
			const subject, body = "Your booking", "Table for two at eight. The menu is attached."
			from := shop.Address("bookings")
			if err := terminal.world.AwaitMailDelivery(ctx, &WorldMailDelivery{
				Dns: mailDns, From: from, To: []string{address}, Message: userTerminalLetter(from, address, subject, body),
			}, &settings); err != nil {
				t.Fatalf("the shop's server could not deliver: %v", err)
			}
			if read := terminal.mail(t, ctx, "read", terminal.awaitMessage(t, ctx, subject)); !strings.Contains(read, from) || !strings.Contains(read, body) {
				t.Fatalf("ur mail read shows %q", read)
			}
		})
	})
}

// Opens address as a stranger's browser does, with the tests' authority as its only trusted one: an error unless the
// certificate is valid for the name and the page is page.
func (self *aloneEdge) reads(ctx context.Context, address string, page string) error {
	settings := self.stack.settings.Tls
	ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	visitor := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialTLSContext: func(ctx context.Context, _ string, address string) (net.Conn, error) {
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
	}}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := visitor.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || string(body) != page {
		return fmt.Errorf("%s answered %d with another page", address, response.StatusCode)
	}
	return nil
}
