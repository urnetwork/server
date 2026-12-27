//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// TEAM-7's domain at every lb interface, each with the map loader warp runs beside its nginx.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
)

// An active custom host is ready only once every lb interface routes it (DESIGN.md section 13.4). Each interface's map
// loader in turn takes the new map from the dns API and reports what its nginx loaded; the dns edge then probes the
// host at that interface through the world's lb, and the console names each interface that still has no such probe.
func checkUserTeamDomainEveryEdge(t testing.TB, ctx context.Context, stack *dnsCertsStack, team *WorldTeam, host string) {
	t.Helper()
	names := []string{}
	for _, lbInterface := range stack.World.lbInterfaces() {
		names = append(names, lbInterface.Name)
	}
	slices.Sort(names)
	if len(names) < 2 {
		t.Fatalf("one lb interface cannot show that every one is waited for: %v", names)
	}
	shown := func() (*sidecar.DnsCustomHost, error) {
		console := userTeamDomainCall[sidecar.NetworkDns](t, ctx, stack.World, http.MethodGet, "/network/dns", team.Owner.Root, nil)
		index := slices.IndexFunc(console.CustomHosts, func(mapping sidecar.DnsCustomHost) bool { return mapping.Host == host })
		if index < 0 || console.CustomHosts[index].State != sidecar.DnsCustomHostStateActive {
			return nil, fmt.Errorf("the console does not show %s active: %+v", host, console.CustomHosts)
		}
		return &console.CustomHosts[index], nil
	}
	for index, name := range names {
		mapping, err := shown()
		if err != nil || mapping.Ready || !slices.Equal(mapping.PendingInterfaces, names[index:]) {
			t.Fatalf("with %d of %d lb interfaces routing %s, the console shows %+v, %v", index, len(names), host, mapping, err)
		}
		if err := loadUserTeamDomainMap(ctx, stack, name, host); err != nil {
			t.Fatalf("load the custom-host map at %s: %v", name, err)
		}
		if err := dnsCertsRetry(ctx, stack.settings.Dns.RetryInterval, func() error {
			mapping, err := shown()
			if err == nil && slices.Contains(mapping.PendingInterfaces, name) {
				err = fmt.Errorf("%s is still pending: %+v", name, mapping)
			}
			return err
		}); err != nil {
			t.Fatalf("wait for the dns edge's probe of %s at %s: %v", host, name, err)
		}
	}
	if mapping, err := shown(); err != nil || !mapping.Ready || len(mapping.PendingInterfaces) != 0 {
		t.Fatalf("with every lb interface routing %s, the console shows %+v, %v", host, mapping, err)
	}
	t.Logf("%s became ready only once the dns edge's probes passed at each of %v", host, names)
}

// One turn of the map loader warp runs beside an lb interface's nginx: it reads the newest custom-host map and reports
// it loaded, with host among the names that version added.
func loadUserTeamDomainMap(ctx context.Context, stack *dnsCertsStack, name string, host string) error {
	api := stack.World.T3().Api()
	client := &http.Client{Transport: api.Transport()}
	call := func(method string, path string, body []byte, want int) ([]byte, error) {
		request, err := http.NewRequestWithContext(ctx, method, api.ServiceOrigin("dns")+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", "Bearer "+stack.lbmapBearer)
		response, err := client.Do(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		answer, err := io.ReadAll(response.Body)
		if err == nil && response.StatusCode != want {
			err = fmt.Errorf("%s %s answered %d: %s", method, path, response.StatusCode, answer)
		}
		return answer, err
	}
	answer, err := call(http.MethodGet, dnsservice.DnsCustomHostMapPath+"?interface="+url.QueryEscape(name), nil, http.StatusOK)
	if err != nil {
		return err
	}
	hostMap := &dnsservice.DnsCustomHostMap{}
	if err := json.Unmarshal(answer, hostMap); err != nil {
		return err
	}
	if hostMap.Version == 0 || !slices.Contains(hostMap.Hosts, host) || hostMap.Digest != dnsservice.DnsCustomHostMapDigest(hostMap.Hosts) {
		return fmt.Errorf("the newest map does not route %s: %+v", host, hostMap)
	}
	report, err := json.Marshal(&dnsservice.DnsCustomHostMapReport{
		Format: dnsservice.DnsFormat, Interface: name, Version: hostMap.Version, Digest: hostMap.Digest,
		Master: &dnsservice.DnsMapMaster{Pid: 1, StartTimeMillis: 1}, Added: []string{host},
	})
	if err != nil {
		return err
	}
	_, err = call(http.MethodPost, dnsservice.DnsCustomHostMapAppliedPath, report, http.StatusNoContent)
	return err
}
