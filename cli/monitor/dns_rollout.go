package main

// The dns rollout's evidence for connect, whose blocks run dnsedge (§12.6, §19.11; owner decisions 808 and 810;
// QD-1458's twelfth answer): Q-OPS-5's stop rule read through every NS address and bound to the connect blocks the
// operator lists, each by its private /status, which carries dnsedge's rollout proof beside connect's own status
// (server/dnshost's RolloutStatusHeaders). An interface splits its sources across the connect blocks behind it, so a
// public answer may come from any of them: each fresh signature the monitor receives must be confirmed by some
// listed block, from the signatures it made itself, and every listed block must read ready as connect, at least one
// of them at the release being rolled out. The network may never lead the monitor to the block that restarted last, and
// connect reads ready before its zone has loaded, so each listed block at the release also says itself which serial it
// serves.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/dnshost"
	servermonitor "github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/router"
)

// The service whose blocks answer the zone and whose rollout the stop rule holds (owner decision 808).
const dnsRolloutService = "connect"

// The warp status a listed block must read to count: ready.
const dnsRolloutReadyStatus = "ok"

// One run of the check over the listed blocks. The version and status of a confirming block come from the same
// private response as its signed RRset proof.
type dnsRolloutCheck struct {
	private    *http.Client
	statusUrls []string
	version    string
	settings   *servermonitor.DnsCanarySettings
	// the listed blocks that read the release, by their status address
	atVersion []string
}

// Every configured authority must agree over both transports, and each exchange's fresh signed denial must be
// confirmed by some listed block. Every listed block must read ready as connect, at least one at expected. After
// the journal/Unbound canary, checkTxt binds the validated TXT on each path to a listed block too.
func checkDnsEdgeServing(ctx context.Context, settings *servermonitor.DnsCanarySettings, statusUrls []string, expected string, checkTxt bool) error {
	if settings == nil || settings.ConfigError != "" || settings.Dns == nil || settings.Timeout <= 0 || settings.Fresh <= 0 ||
		settings.RolloutStatusMaxBytes <= 0 || len(settings.Dns.Roots) == 0 || len(settings.Dns.Ns) < 2 {
		return errors.New("DNS rollout needs the configured roots and the public addresses of both NS")
	}
	if len(statusUrls) == 0 {
		return errors.New("DNS rollout needs the private status URL of each connect block it reads")
	}
	check := &dnsRolloutCheck{
		private: &http.Client{
			Timeout:       settings.Timeout,
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		statusUrls: statusUrls, version: expected, settings: settings,
	}
	if err := check.blocksReady(ctx); err != nil {
		return err
	}
	for _, root := range settings.Dns.Roots {
		var firstSerial *uint32
		for _, ns := range settings.Dns.Ns {
			addresses := settings.NsAddresses[ns]
			if len(addresses) == 0 {
				return fmt.Errorf("%s has no public DNS address", ns)
			}
			seen := map[netip.AddrPort]bool{}
			for _, address := range addresses {
				if seen[address] {
					continue
				}
				seen[address] = true
				for _, transport := range []string{"tcp", "udp"} {
					client := &dns.Client{Net: transport, Timeout: settings.Timeout}
					serial, err := check.read(ctx, client, address, root, checkTxt)
					if err != nil {
						return fmt.Errorf("%s %s %s: %w", ns, root, transport, err)
					}
					if firstSerial == nil {
						firstSerial = &serial
					} else if serial != *firstSerial {
						return fmt.Errorf("%s %s %s: SOA serials differ", ns, root, transport)
					}
				}
			}
		}
		if err := check.blocksServe(ctx, root, *firstSerial); err != nil {
			return err
		}
	}
	return nil
}

// Every listed block at the release serves root at the public serial, or at a newer one that the others follow to.
func (self *dnsRolloutCheck) blocksServe(ctx context.Context, root string, serial uint32) error {
	for _, statusUrl := range self.atVersion {
		status, answered, err := self.status(ctx, statusUrl, dnshost.RolloutSerialProbe+" "+root)
		if err != nil {
			return err
		}
		served, err := strconv.ParseUint(answered, 10, 64)
		if err != nil {
			return fmt.Errorf("%s block %s at the release does not serve %s yet", dnsRolloutService, status.Block, root)
		}
		if served < uint64(serial) {
			return fmt.Errorf("%s block %s at the release serves %s at %d, behind the public %d", dnsRolloutService, status.Block, root, served, serial)
		}
	}
	return nil
}

// Every listed block reads ready as connect, and at least one reads the release: a block that does not answer,
// answers for another service, or is not ready, holds the step, and so does a step with no listed block on the
// release yet.
func (self *dnsRolloutCheck) blocksReady(ctx context.Context) error {
	for _, statusUrl := range self.statusUrls {
		status, _, err := self.status(ctx, statusUrl, "")
		if err != nil {
			return err
		}
		if status.Version != nil && *status.Version == self.version {
			self.atVersion = append(self.atVersion, statusUrl)
		}
	}
	if len(self.atVersion) == 0 {
		return fmt.Errorf("no listed %s block is ready at %s", dnsRolloutService, self.version)
	}
	return nil
}

// One listed block's private status, asked for the rollout proof of probe when probe is set: the proof header it
// answers, and its warp status, which must read ready as connect.
func (self *dnsRolloutCheck) status(ctx context.Context, statusUrl string, probe string) (*router.WarpStatusResult, string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, statusUrl, nil)
	if err != nil {
		return nil, "", err
	}
	request.Header.Set("Cache-Control", "no-cache, no-store")
	if probe != "" {
		request.Header.Set(dnsservice.DnsRolloutProofHeader, probe)
	}
	response, err := self.private.Do(request)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("a listed block's status answers %d", response.StatusCode)
	}
	var status router.WarpStatusResult
	if err := json.NewDecoder(io.LimitReader(response.Body, self.settings.RolloutStatusMaxBytes)).Decode(&status); err != nil {
		return nil, "", err
	}
	if status.Service != dnsRolloutService || status.Status != dnsRolloutReadyStatus || status.Version == nil {
		return nil, "", fmt.Errorf("a listed block is not a ready %s block", dnsRolloutService)
	}
	return &status, response.Header.Get(dnsservice.DnsRolloutProofHeader), nil
}

// Require an answer from the specified transport. UDP truncation may never fall back to TCP here.
func dnsRolloutExchange(ctx context.Context, client *dns.Client, address netip.AddrPort, name string, rrType uint16, signed bool) (*dns.Msg, error) {
	query := new(dns.Msg)
	query.SetQuestion(name, rrType)
	query.RecursionDesired = false
	if signed {
		query.SetEdns0(dns.DefaultMsgSize, true)
	}
	reply, _, err := client.ExchangeContext(ctx, query, address.String())
	if err != nil {
		return nil, err
	}
	if !reply.Response || !reply.Authoritative || reply.Truncated || reply.Rcode != dns.RcodeSuccess ||
		len(reply.Question) != 1 || reply.Question[0] != query.Question[0] {
		return nil, errors.New("no complete authoritative answer to the question")
	}
	return reply, nil
}

// A new question for each endpoint prevents one route or a previous release check from supplying another route's
// proof. The challenge's signed denial also carries the SOA.
func (self *dnsRolloutCheck) read(ctx context.Context, client *dns.Client, address netip.AddrPort, root string, checkTxt bool) (uint32, error) {
	var nonce dnsservice.DnsRolloutNonce
	rand.Read(nonce[:])
	owner := nonce.Owner(root)
	reply, err := dnsRolloutExchange(ctx, client, address, owner, dns.TypeA, true)
	if err != nil {
		return 0, err
	}
	if len(reply.Answer) != 0 {
		return 0, errors.New("the rollout challenge was not denied")
	}
	records := reply.Ns
	var soa *dns.SOA
	for _, record := range records {
		if rr, ok := record.(*dns.SOA); ok {
			if soa != nil || rr.Hdr.Name != root || rr.Hdr.Class != dns.ClassINET {
				return 0, errors.New("unexpected SOA")
			}
			soa = rr
		}
	}
	if soa == nil {
		return 0, errors.New("no authoritative SOA")
	}
	if _, err := self.confirm(ctx, root, hex.EncodeToString(nonce[:]), owner, dns.TypeNSEC, records, soa.Serial); err != nil {
		return 0, err
	}
	if checkTxt {
		canary := dnsservice.DnsCanaryOwner(root)
		reply, err := dnsRolloutExchange(ctx, client, address, canary, dns.TypeTXT, true)
		if err != nil {
			return 0, err
		}
		if len(reply.Answer) != 2 {
			return 0, errors.New("the canary response must contain its TXT and signature")
		}
		record, err := self.confirm(ctx, root, dnsservice.DnsCanaryLabel, canary, dns.TypeTXT, reply.Answer, soa.Serial)
		if err != nil {
			return 0, err
		}
		written, err := dnsservice.ParseDnsCanaryValue(strings.Join(record.(*dns.TXT).Txt, ""))
		if err != nil || time.Since(time.UnixMilli(written)) >= self.settings.Fresh {
			return 0, errors.New("the confirmed TXT canary is not fresh")
		}
	}
	return soa.Serial, nil
}

// The private request never asks a block to sign. Only the block that served precisely the RRset received from the
// public socket can confirm it, from its own cached, verified signature, so each listed block is asked until one
// does; it must read ready as connect.
func (self *dnsRolloutCheck) confirm(ctx context.Context, root, challenge, owner string, rrType uint16, records []dns.RR, serial uint32) (dns.RR, error) {
	var data dns.RR
	var signature *dns.RRSIG
	for _, record := range records {
		header := record.Header()
		if header.Name != owner || header.Class != dns.ClassINET {
			continue
		}
		if header.Rrtype == rrType {
			if data != nil {
				return nil, errors.New("multiple records for the rollout question")
			}
			data = record
		}
		if rr, ok := record.(*dns.RRSIG); ok && rr.TypeCovered == rrType && rr.SignerName == root {
			if signature != nil {
				return nil, errors.New("multiple signatures for the rollout question")
			}
			signature = rr
		}
	}
	proof := dnsservice.DnsRolloutRecordProof(data, signature)
	if proof == "" {
		return nil, errors.New("no signed RRset for the rollout question")
	}
	want := strconv.FormatUint(uint64(serial), 10) + " " + proof
	for _, statusUrl := range self.statusUrls {
		_, answered, err := self.status(ctx, statusUrl, challenge+" "+root)
		if err != nil {
			return nil, err
		}
		if answered == want {
			return data, nil
		}
	}
	return nil, errors.New("no listed block confirmed this public DNS response")
}
