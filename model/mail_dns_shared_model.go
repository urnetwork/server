// Keep the monitors' word on the mail names every network shares, so a network with mail on reads an operators' fault
// as the operators' (§15.9.1's D-MAILDNS-4 and the prompt's ours). A report stands until the monitor takes it back or
// SharedFaultTimeout passes with no other, so a monitor that stopped leaves no network a fault it never sees end.
package model

import (
	"context"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// The key of one monitor's report of a root's shared names. One slot holds both monitors', which one command reads.
const mailDnsSharedKeyPrefix = "{mail_dns}shared_fault:"

// The key of source's report of root, which networks name by its label root.
func mailDnsSharedKey(root string, source string) string {
	return mailDnsSharedKeyPrefix + dnsLabelRoot(root) + ":" + source
}

// Keeps or takes back source's report that root's shared mail names fail.
func PutMailDnsShared(ctx context.Context, root string, source string, fault bool) error {
	timeout := DefaultMailDnsSettings().SharedFaultTimeout
	var err error
	server.Redis(ctx, func(client server.RedisClient) {
		if fault {
			err = client.Set(ctx, mailDnsSharedKey(root, source), "1", timeout).Err()
		} else {
			err = client.Del(ctx, mailDnsSharedKey(root, source)).Err()
		}
	})
	return err
}

// Whether either monitor reports that root's shared mail names fail. The networks' own results stand without it, so a
// store that does not answer reads as no fault.
func mailDnsSharedFault(ctx context.Context, root string) bool {
	fault := false
	server.HandleError(func() {
		var count int64
		var err error
		server.Redis(ctx, func(client server.RedisClient) {
			count, err = client.Exists(ctx, mailDnsSharedKey(root, dnsservice.DnsCanarySourceSite), mailDnsSharedKey(root, dnsservice.DnsCanarySourceOutside)).Result()
		})
		server.Raise(err)
		fault = 0 < count
	}, func(err error) {
		glog.Warningf("[maildns]the shared mail names' report could not be read: %v\n", err)
	})
	return fault
}

// Show a shared fault on each domain the network still holds. What a person can fix, or who can, stays in front of it.
func (self *MailRecords) showSharedFault() {
	for _, domain := range self.Domains {
		if domain.Departed == 0 && (domain.Prompt == "hidden" || domain.Prompt == "checking") {
			domain.Prompt = "ours"
		}
	}
}
