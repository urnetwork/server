//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_own_page_test.go -- what a page at an address on a person's own domain needs of the world beside our server
// (alone_world_test.go): the certificate authority that their computer asks, at the authority's own name, which looks for the
// host in the domain's DNS and comes to our edge for it; the DNS host of the domain, as our server's check of its CAA records
// reads it; and the load balancers, which say which hosts they lead to our edge. The domain's records are what the person set
// (/domain/serve). It adds no host to a network and orders no certificate.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/certsservice"
	"github.com/urnetwork/sidecar/dnsservice"
)

// Let's Encrypt, as the computers ask it (sidecar's tlsacme.Settings). The test's own authority answers there.
const (
	aloneAuthorityHost      = "acme-v02.api.letsencrypt.org"
	aloneAuthorityDirectory = "/directory"
	aloneAuthorityTerms     = "https://letsencrypt.org/documents/LE-SA-v1.6-August-18-2025.pdf"
)

// Where the name server of a person's domain is. Nothing is sent there: aloneNames answers for it.
const aloneNameServer = "192.0.2.53"

// The DNS outside our own zone: the persons' domains with the records that they set.
type aloneNames struct {
	world *World
}

// What is said of name, nil for a name in nobody's domain.
func (self *aloneNames) ask(ctx context.Context, name string, qtype uint16) *dns.Msg {
	packed, usable := self.world.dnssec.Forward(ctx, dnsmessage.Type(qtype), strings.TrimSuffix(name, "."))
	answer := &dns.Msg{}
	if !usable || answer.Unpack(packed) != nil {
		return nil
	}
	return answer
}

// The same to the certificate authority, which reaches our edge from this host alone: the edge's address is its own port here,
// and any other leads it nowhere.
func (self *aloneNames) askAsAuthority(ctx context.Context, name string, qtype uint16) *dns.Msg {
	answer := self.ask(ctx, name, qtype)
	if answer == nil {
		return nil
	}
	ours, _ := self.world.LbEdgeAddresses()
	reached := []dns.RR{}
	for _, record := range answer.Answer {
		switch record := record.(type) {
		case *dns.AAAA:
		case *dns.A:
			address, _ := netip.AddrFromSlice(record.A.To4())
			if slices.Contains(ours, address) {
				reached = append(reached, &dns.A{Hdr: record.Hdr, A: net.IPv4(127, 0, 0, 1)})
			}
		default:
			reached = append(reached, record)
		}
	}
	answer.Answer = reached
	return answer
}

// See server.CertsCaaExchange. A domain's one name server says what the resolvers say.
func (self *aloneNames) exchange(ctx context.Context, message *dns.Msg, _ string) (*dns.Msg, error) {
	if len(message.Question) != 1 {
		return nil, errors.New("no question")
	}
	question := message.Question[0]
	name := dns.CanonicalName(question.Name)
	isDomain := func(name string) bool {
		answer := self.ask(ctx, name, dns.TypeSOA)
		return answer != nil && len(answer.Answer) != 0
	}
	header := dns.RR_Header{Name: name, Rrtype: question.Qtype, Class: dns.ClassINET, Ttl: 60}
	host, isServer := strings.CutPrefix(name, "ns.")
	reply := (&dns.Msg{}).SetReply(message)
	switch {
	case question.Qtype == dns.TypeNS && isDomain(name):
		reply.Answer = []dns.RR{&dns.NS{Hdr: header, Ns: "ns." + name}}
	case question.Qtype == dns.TypeA && isServer && isDomain(host):
		reply.Answer = []dns.RR{&dns.A{Hdr: header, A: net.ParseIP(aloneNameServer)}}
	default:
		answer := self.ask(ctx, name, question.Qtype)
		if answer == nil {
			return nil, fmt.Errorf("nobody answers for %s", name)
		}
		reply.Rcode, reply.Answer, reply.Ns = answer.Rcode, answer.Answer, answer.Ns
	}
	return reply, nil
}

// Readies settings for own addresses before the edge starts with them.
func aloneOwnPageSettings(t testing.TB, world *World, settings *dnsCertsSettings) {
	t.Helper()
	names := &aloneNames{world: world}
	settings.OutsideDns = names.askAsAuthority
	resolver := server.DefaultCertsCaaResolverSettings()
	resolver.Resolvers = []string{net.JoinHostPort(aloneNameServer, "53")}
	var err error
	if settings.CaaResolver, err = server.NewCertsCaaResolver(resolver, names.exchange); err != nil {
		t.Fatal(err)
	}
	// ten minutes of looking at the CAA records are over in ten seconds here; what is looked at is the same
	settings.Caa = certsservice.DefaultCertsCaaSettings()
	settings.Caa.ProbeInterval, settings.Caa.ProbeWindow = time.Second, 10*time.Second

	// where the authority comes to our edge, through the balancer as any visitor
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	settings.PebbleTlsAlpnPort = listener.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go aloneAuthorityVisit(world, settings.Tls, conn)
		}
	}()
}

func aloneAuthorityVisit(world *World, settings *WorldTlsSettings, conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(world.T3().Context(), settings.VisitTimeout)
	defer cancel()
	edge, err := world.DialLb(ctx, settings.VisitorAddress, netip.AddrPortFrom(world.settings.LbAddress, worldTlsPort))
	if err != nil {
		return
	}
	defer edge.Close()
	defer context.AfterFunc(ctx, func() {
		conn.Close()
		edge.Close()
	})()
	go func() {
		io.Copy(edge, conn)
		cancel()
	}()
	io.Copy(conn, edge)
}

// The authority at its own name: the tests' own, whose addresses are those it is asked at.
func (self *aloneEdge) authority(t testing.TB) http.Handler {
	t.Helper()
	pebble := self.stack.Pebble
	directory, err := url.Parse(pebble.DirectoryUrl)
	if err != nil {
		t.Fatal(err)
	}
	return &httputil.ReverseProxy{
		Transport: pebble.HttpClient.Transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = directory.Scheme, directory.Host, r.In.Host
			if r.In.URL.Path == aloneAuthorityDirectory {
				r.Out.URL.Path = directory.Path
				// read below
				r.Out.Header.Set("Accept-Encoding", "identity")
			}
		},
		ModifyResponse: func(response *http.Response) error {
			if response.Request.URL.Path != directory.Path || response.StatusCode != http.StatusOK {
				return nil
			}
			said := map[string]any{}
			if err := errors.Join(json.NewDecoder(response.Body).Decode(&said), response.Body.Close()); err != nil {
				return err
			}
			meta, ok := said["meta"].(map[string]any)
			if !ok {
				return errors.New("the authority's directory says nothing of its terms")
			}
			meta["termsOfService"] = aloneAuthorityTerms
			body, err := json.Marshal(said)
			if err != nil {
				return err
			}
			response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			response.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		},
	}
}

// One round of the balancers' own program: each says which version of the persons' hosts it leads to our edge. The world's
// balancers lead every name there, so they have each version as soon as there is one. Whether a host does get through is the
// edge's own look at it. Answers the version that they have now.
func (self *aloneEdge) loadHosts(ctx context.Context, held *dnsservice.DnsCustomHostMap) (*dnsservice.DnsCustomHostMap, error) {
	next, err := model.GetDnsCustomHostMap(ctx, self.stack.Keys.root)
	if err != nil || next == nil || next.Version == 0 {
		return held, err
	}
	settings := dnsservice.DefaultDnsSettings()
	without := func(hosts []string, others []string) []string {
		return slices.DeleteFunc(slices.Clone(hosts), func(host string) bool { return slices.Contains(others, host) })
	}
	for _, balancer := range self.stack.World.lbInterfaces() {
		if held.Version == next.Version {
			err = model.RecordDnsCustomHostMapPoll(ctx, &dnsservice.DnsMapPoll{Interface: balancer.Name, Loaded: next.Version, Time: server.NowUtc()})
		} else {
			err = model.RecordDnsCustomHostMapReport(ctx, &dnsservice.DnsCustomHostMapReport{
				Format: dnsservice.DnsFormat, Interface: balancer.Name, Version: next.Version, Digest: next.Digest, Master: &dnsservice.DnsMapMaster{Pid: 1},
				Added: without(next.Hosts, held.Hosts), Dropped: without(held.Hosts, next.Hosts),
			}, server.NowUtc(), settings.Probe.RouteHostCount, settings.Map.ReportHostMaxCount)
		}
		if err != nil {
			return held, err
		}
	}
	return next, nil
}
