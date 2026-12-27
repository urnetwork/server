package main

// check-burn's contract with warp_rollout_gate: exit 0 only for clear; burning, unknown, settings that do
// not load and a check that fails are each an error, so the step stops.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/sidecar/dnsservice"

	servermonitor "github.com/urnetwork/server/monitor"
)

// A check answering state with lines, or err.
func fixedCheckBurn(state string, err error, lines ...string) checkBurnFunction {
	return func(ctx context.Context, settings servermonitor.SignalSettings, service string) (*servermonitor.SloBurnCheck, error) {
		if err != nil {
			return nil, err
		}
		return &servermonitor.SloBurnCheck{Service: service, State: state, Lines: lines}, nil
	}
}

// Settings that load.
func loadedCheckBurnSettings() (servermonitor.SignalSettings, error) {
	return servermonitor.SignalSettings{Environment: "synthetic"}, nil
}

// Clear exits 0 with each objective's line; burning and unknown are errors.
func TestCheckBurnExitsZeroOnlyWhenClear(t *testing.T) {
	stdout := &bytes.Buffer{}
	if err := runCheckBurnCommand(t.Context(), []string{"--service=evs"}, stdout, loadedCheckBurnSettings, fixedCheckBurn(servermonitor.SloBurnClear, nil, "availability: clear")); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if want := "evs availability: clear\nevs: clear\n"; stdout.String() != want {
		t.Errorf("output %q, want %q", stdout, want)
	}
	for _, state := range []string{servermonitor.SloBurnBurning, servermonitor.SloBurnUnknown} {
		stdout := &bytes.Buffer{}
		err := runCheckBurnCommand(t.Context(), []string{"--service=evs"}, stdout, loadedCheckBurnSettings, fixedCheckBurn(state, nil))
		if err == nil || !strings.Contains(err.Error(), state) || !strings.Contains(stdout.String(), "evs: "+state) {
			t.Errorf("%s: %v, %q", state, err, stdout)
		}
	}
}

// Settings that do not load, a failed check and a wrong command line are each an error.
func TestCheckBurnFailsClosed(t *testing.T) {
	broken := func() (servermonitor.SignalSettings, error) {
		return servermonitor.SignalSettings{}, errors.New("no monitor.yml")
	}
	if err := runCheckBurnCommand(t.Context(), []string{"--service=evs"}, &bytes.Buffer{}, broken, fixedCheckBurn(servermonitor.SloBurnClear, nil)); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("settings that do not load: %v", err)
	}
	if err := runCheckBurnCommand(t.Context(), []string{"--service=evs"}, &bytes.Buffer{}, loadedCheckBurnSettings, fixedCheckBurn("", errors.New("no env"))); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("a failed check: %v", err)
	}
	for _, args := range [][]string{{}, {"--service="}, {"--service=evs", "extra"}, {"--nope"}} {
		if err := runCheckBurnCommand(t.Context(), args, &bytes.Buffer{}, loadedCheckBurnSettings, fixedCheckBurn(servermonitor.SloBurnClear, nil)); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// The rollout's command line: only connect takes the rollout's flags, both of them, and a status URL each time it is
// given; the retired dnsedge-1's form is refused.
func TestCheckBurnTakesTheRolloutFlagsForConnectAlone(t *testing.T) {
	for _, args := range [][]string{
		{"--service=connect", "--expected-version=new"},
		{"--service=connect", "--status-url=http://192.0.2.1/status"},
		{"--service=dnsedge-1", "--expected-version=new", "--status-url=http://192.0.2.1/status"},
		{"--service=dns", "--expected-version=new", "--status-url=http://192.0.2.1/status"},
		{"--service=connect", "--expected-version=new", "--status-url="},
	} {
		err := runCheckBurnCommand(t.Context(), args, &bytes.Buffer{}, loadedCheckBurnSettings, fixedCheckBurn(servermonitor.SloBurnClear, nil))
		if err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%q: %v", args, err)
		}
	}
	// connect alone reads the canary as its whole check, through the check the command is given
	stdout := &bytes.Buffer{}
	if err := runCheckBurnCommand(t.Context(), []string{"--service=connect"}, stdout, loadedCheckBurnSettings, fixedCheckBurn(servermonitor.SloBurnClear, nil, "dns canary: clear")); err != nil {
		t.Fatal(err)
	}
	if want := "connect dns canary: clear\nconnect: clear\n"; stdout.String() != want {
		t.Errorf("output %q, want %q", stdout, want)
	}
}

// The stop rule for connect's waves (owner decisions 808, 810; QD-1458's twelfth answer): every NS answers over TCP
// and UDP at one serial, each exchange's fresh signed denial, and after the canary its signed TXT, confirmed by some
// listed block from its own signatures; every listed block reads ready as connect, at least one at the release, before
// the canary and after it, and each one at the release serves the zone at the public serial. Here ns1's answers come from block 0 and ns2's from block 1, each confirming only what it
// served.
func TestCheckBurnHoldsConnectOnEveryNsThroughTheListedBlocks(t *testing.T) {
	const root = "zone.example."
	ready := func(block string, version string) string {
		return `{"service":"connect","block":"` + block + `","version":"` + version + `","status":"ok"}`
	}
	type rolloutCase struct {
		label string
		// each block's status before and after the canary
		start, end [2]string
		// the blocks the command lists, by index
		listed []int
		// transports on which an exchange's answer comes from no listed block, before and after the canary
		unknownAtStart, unknownAtEnd string
		peerUdpBehind                bool
		otherCanaryUdp               bool
		changedSignature             bool
		staleCanary                  bool
		// what a block answers for the serial it serves, in place of the public one
		serials    map[int]string
		wantChecks int
		clear      bool
	}
	midRollout := [2]string{ready("g1", "new"), ready("beta", "old")}
	var active atomic.Pointer[rolloutCase]
	var checks atomic.Int32
	var receipts [2]sync.Map
	var seenChallenges sync.Map
	authority := func(ns string, block int) dns.Handler {
		return dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
			tc := active.Load()
			transport := w.LocalAddr().Network()
			serial := uint32(7)
			if ns == "ns2" && tc.peerUdpBehind && transport == "udp" {
				serial--
			}
			reply := new(dns.Msg)
			reply.SetReply(q)
			reply.Authoritative = true
			reply.Compress = true
			soa := &dns.SOA{Hdr: dns.RR_Header{Name: root, Rrtype: dns.TypeSOA, Class: dns.ClassINET}, Ns: "ns1." + root, Mbox: "hostmaster." + root, Serial: serial}
			owner := q.Question[0].Name
			nonce, _, _ := strings.Cut(owner, ".")
			hash := sha256.Sum256([]byte(ns + owner))
			sig := &dns.RRSIG{Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeRRSIG, Class: dns.ClassINET}, SignerName: root, Signature: base64.StdEncoding.EncodeToString(hash[:])}
			var data dns.RR
			unknown := tc.unknownAtStart
			if checks.Load() != 0 {
				unknown = tc.unknownAtEnd
			}
			if q.Question[0].Qtype == dns.TypeTXT {
				sig.TypeCovered = dns.TypeTXT
				written := time.Now()
				if tc.staleCanary {
					written = written.Add(-24 * time.Hour)
				}
				data = &dns.TXT{Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeTXT, Class: dns.ClassINET}, Txt: []string{strconv.FormatInt(written.UnixMilli(), 10) + " synthetic"}}
				reply.Answer = []dns.RR{data, sig}
				if tc.otherCanaryUdp {
					unknown = "udp"
				}
			} else {
				if _, reused := seenChallenges.LoadOrStore(nonce, true); reused {
					t.Error("rollout reused a public challenge")
				}
				sig.TypeCovered = dns.TypeNSEC
				data = &dns.NSEC{Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeNSEC, Class: dns.ClassINET}, NextDomain: "\\000." + owner, TypeBitMap: []uint16{dns.TypeRRSIG, dns.TypeNSEC, dns.TypeNXNAME}}
				reply.Ns = []dns.RR{soa, data, sig}
			}
			if !strings.Contains(unknown, transport) {
				receipts[block].Store(nonce+" "+root, strconv.FormatUint(uint64(serial), 10)+" "+dnsservice.DnsRolloutRecordProof(data, sig))
			}
			if tc.changedSignature && sig.TypeCovered == dns.TypeTXT && transport == "udp" {
				sig.OrigTtl++
			}
			if err := w.WriteMsg(reply); err != nil {
				t.Error(err)
			}
		})
	}
	// Each address can route the two transports independently while private HTTP is ready.
	start := func(ns string, block int, family, address string) netip.AddrPort {
		tcp, err := net.Listen("tcp"+family, address)
		if err != nil {
			t.Fatal(err)
		}
		udp, err := net.ListenPacket("udp"+family, tcp.Addr().String())
		if err != nil {
			tcp.Close()
			t.Fatal(err)
		}
		handler := authority(ns, block)
		for _, srv := range []*dns.Server{{Listener: tcp, Handler: handler}, {PacketConn: udp, Handler: handler}} {
			ready := make(chan struct{})
			srv.NotifyStartedFunc = func() { close(ready) }
			done := make(chan error, 1)
			go func() { done <- srv.ActivateAndServe() }()
			select {
			case <-ready:
			case err := <-done:
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := srv.Shutdown(); err != nil {
					t.Error(err)
				}
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
		}
		return tcp.Addr().(*net.TCPAddr).AddrPort()
	}
	settings := servermonitor.DefaultDnsCanarySettings()
	settings.Dns = dnsservice.DefaultDnsSettings()
	settings.Dns.Roots = []string{root}
	settings.NsAddresses = map[string][]netip.AddrPort{
		"ns1": {start("ns1", 0, "4", "127.0.0.1:0"), start("ns1", 0, "6", "[::1]:0")},
		"ns2": {start("ns2", 1, "4", "127.0.0.1:0")},
	}
	load := func() (servermonitor.SignalSettings, error) {
		return servermonitor.SignalSettings{Environment: "synthetic", DnsCanary: settings}, nil
	}
	privates := [2]*httptest.Server{}
	for block := range privates {
		privates[block] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/status" {
				http.NotFound(w, r)
				return
			}
			if probe := r.Header.Get(dnsservice.DnsRolloutProofHeader); probe == "serial "+root {
				serial, ok := active.Load().serials[block]
				if !ok {
					serial = "7"
				}
				w.Header().Set(dnsservice.DnsRolloutProofHeader, serial)
			} else if probe != "" {
				if value, ok := receipts[block].LoadAndDelete(probe); ok {
					w.Header().Set(dnsservice.DnsRolloutProofHeader, value.(string))
				}
			}
			tc := active.Load()
			if checks.Load() == 0 {
				fmt.Fprint(w, tc.start[block])
			} else {
				fmt.Fprint(w, tc.end[block])
			}
		}))
		defer privates[block].Close()
	}
	for _, tc := range []rolloutCase{
		{label: "mid-rollout, one listed block at the release", start: midRollout, end: midRollout, wantChecks: 1, clear: true},
		{label: "every listed block at the release", start: [2]string{ready("g1", "new"), ready("beta", "new")}, end: [2]string{ready("g1", "new"), ready("beta", "new")}, wantChecks: 1, clear: true},
		{label: "no listed block at the release", start: [2]string{ready("g1", "old"), ready("beta", "old")}, end: midRollout},
		{label: "a listed block starting", start: [2]string{ready("g1", "new"), strings.Replace(ready("beta", "old"), "ok", "error not ready", 1)}, end: midRollout},
		{label: "a listed block of another service", start: [2]string{ready("g1", "new"), strings.Replace(ready("beta", "old"), "connect", "dnsedge-1", 1)}, end: midRollout},
		{label: "an answer from a block not listed", start: midRollout, end: midRollout, listed: []int{0}},
		{label: "the restarted block's zone has not loaded", start: midRollout, end: midRollout, serials: map[int]string{0: ""}},
		{label: "the restarted block serves an old zone", start: midRollout, end: midRollout, serials: map[int]string{0: "6"}},
		{label: "the restarted block is ahead, and one of the release before knows no such question", start: midRollout, end: midRollout, serials: map[int]string{0: "8", 1: ""}, wantChecks: 1, clear: true},
		{label: "old public DNS", start: midRollout, end: midRollout, unknownAtStart: "tcp udp"},
		{label: "old public UDP", start: midRollout, end: midRollout, unknownAtStart: "udp"},
		{label: "old public TCP", start: midRollout, end: midRollout, unknownAtStart: "tcp"},
		{label: "UDP moved during canary", start: midRollout, end: midRollout, unknownAtEnd: "udp", wantChecks: 1},
		{label: "the UDP TXT came from another signer", start: midRollout, end: midRollout, otherCanaryUdp: true, wantChecks: 1},
		{label: "a stale TXT", start: midRollout, end: midRollout, staleCanary: true, wantChecks: 1},
		{label: "public UDP TXT has different signature parameters", start: midRollout, end: midRollout, changedSignature: true, wantChecks: 1},
		{label: "peer UDP serial differs", start: midRollout, end: midRollout, peerUdpBehind: true},
		{label: "rolled back", start: midRollout, end: [2]string{ready("g1", "old"), ready("beta", "old")}, wantChecks: 1},
		{label: "drained", start: midRollout, end: [2]string{strings.Replace(ready("g1", "new"), "ok", "draining", 1), ready("beta", "old")}, wantChecks: 1},
	} {
		checks.Store(0)
		active.Store(&tc)
		listed := tc.listed
		if listed == nil {
			listed = []int{0, 1}
		}
		args := []string{"--service=connect", "--expected-version=new"}
		for _, block := range listed {
			args = append(args, "--status-url="+privates[block].URL+"/status")
		}
		check := func(ctx context.Context, settings servermonitor.SignalSettings, service string) (*servermonitor.SloBurnCheck, error) {
			checks.Add(1)
			if service != "connect" {
				t.Errorf("the canary ran for %s", service)
			}
			return fixedCheckBurn(servermonitor.SloBurnClear, nil)(ctx, settings, service)
		}
		var output bytes.Buffer
		err := runCheckBurnCommand(t.Context(), args, &output, load, check)
		if (err == nil) != tc.clear || int(checks.Load()) != tc.wantChecks || strings.Contains(output.String(), "connect serving new tcp+udp dns-canary clear\n") != tc.clear {
			t.Errorf("%s: result %v, canary ran %d times: %q", tc.label, err, checks.Load(), output.String())
		}
		for block := range receipts {
			receipts[block].Range(func(key, value any) bool {
				receipts[block].Delete(key)
				return true
			})
		}
	}
}
