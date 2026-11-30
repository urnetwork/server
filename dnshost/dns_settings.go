package dnshost

// dns.yml as every dns block reads it (§12.6): server/cli/dns's two roles, connect's dnsedge (owner decision 808)
// and the host's signer (owner decision 809) each load the one file from config, so all of them read one schema
// and the same sending addresses beside it.

import (
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// The file under config/<env>.
const HostDnsFileName = "dns.yml"

// dns.yml from config, with smtpedge.yml's sending addresses beside it (DNS-M9-02): _spf.<root> lists them and
// the reverse zones answer their PTRs. An env with no smtpedge.yml, or one that does not load, has none, so _spf
// sends from nowhere and no PTR answers, as smtpedge, refusing the same file, sends nothing. A dns.yml that is
// absent, unreadable or refused (dnsservice.LoadDnsSettings) answers its error, and nothing serves from it.
func LoadHostDnsSettings() (*dnsservice.DnsSettings, error) {
	resource, err := server.Config.SimpleResource(HostDnsFileName)
	if err != nil {
		return nil, err
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	settings, err := dnsservice.LoadDnsSettings(data)
	if err != nil {
		return nil, err
	}
	smtpResource, err := server.Config.SimpleResource(HostSmtpEdgeFileName)
	if err != nil {
		return settings, nil
	}
	smtpData, err := smtpResource.BytesE()
	if err != nil {
		glog.Errorf("[dns]%s unreadable, so no sending address: %v\n", HostSmtpEdgeFileName, err)
		return settings, nil
	}
	addresses, err := LoadSendingAddresses(smtpData)
	if err == nil {
		err = settings.SetSendingAddresses(addresses)
	}
	if err != nil {
		glog.Errorf("[dns]%s refused, so no sending address: %v\n", HostSmtpEdgeFileName, err)
	}
	return settings, nil
}
