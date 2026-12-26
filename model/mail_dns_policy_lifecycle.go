// Serialize policy host changes with the existing custom-host and DNS writers.
package model

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func lockDnsCustomHostInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('dns_custom_host:' || $1::uuid::text, 0))`, networkId))
}

// A public add records the exact normal-mode exception. Only the worker can
// instantiate the strong mapping, with the same quota and scope checks.
func (self *mailDnsSnapshot) approvedPolicy(domain, mode string, add *sidecar.DnsCustomHostAddRequest, strict bool, rows []*DnsCustomHostRow) ([]string, bool) {
	mx, want := self.policyMx(domain, rows)
	if mode != want || len(mx) == 0 {
		return nil, false
	}
	if strict {
		return mx, mode == sidecar.DnsCustomHostModeStrong && add == nil
	}
	return mx, mode == sidecar.DnsCustomHostModeWeak && add != nil && add.Mode == mode && add.WeakDisclosureAccepted
}

// Only networks with verified custom domains need a quota read. Never do
// cross-store reads inside a transaction. Recheck authority after locking.
func syncMailPolicies(ctx context.Context, networkId server.Id, root string, now time.Time) error {
	if !server.SidecarMailPolicyLinked() {
		return nil
	}
	var domains []string
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT domain FROM network_domain
            WHERE network_id=$1 AND verify_time IS NOT NULL AND acme_token IS NOT NULL ORDER BY domain`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var domain string
				server.Raise(result.Scan(&domain))
				domains = append(domains, domain)
			}
		})
	})
	if len(domains) == 0 {
		return nil
	}
	facts := readDnsCustomHostFacts(ctx, networkId)
	facts.strictPolicy = true
	for _, domain := range domains {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := dnsCatchRefusal(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				current := getNetworkDomainWithQuery(ctx, tx, networkId, domain, true)
				if current == nil || current.VerifyTime == nil {
					return
				}
				server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('dns_records:' || $1::uuid::text, 0))`, networkId))
				lockDnsLabelInTx(ctx, tx, networkId)
				lockDnsZoneInTx(ctx, tx, root, networkId)
				snapshot := mailPolicyZone(ctx, tx, networkId, root, now)
				if snapshot == nil {
					return
				}
				lockDnsCustomHostInTx(ctx, tx, networkId)
				snapshot.syncPolicyInTx(ctx, tx, domain, facts, now)
			}, server.TxReadCommitted)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// A missing normal approval never becomes an implicit weak exception. A
// failed capacity check leaves provisioning pending without changing grants.
func (self *mailDnsSnapshot) syncPolicyInTx(ctx context.Context, tx server.PgTx, domain string, facts *dnsCustomHostFacts, now time.Time) {
	host := mailPolicyLabel + "." + domain
	owner := mailPolicyLabel + "." + self.apex
	rows := getNetworkDnsCustomHostsInTx(ctx, tx, self.networkId)
	mx, mode := self.policyMx(domain, rows)
	for _, row := range rows {
		if row.Host != host {
			continue
		}
		if row.Root != self.root || row.Owner != owner {
			return
		}
		binding := getMailPolicyBinding(ctx, tx, row)
		if binding == nil || binding.departed != nil {
			return
		}
		if !binding.verified || mode != row.CaaMode {
			// End the old approval. Never carry its certificate through a
			// change of pinning mode. A later pass can provision strong.
			server.Raise(self.changePolicyInTx(ctx, tx, now))
			DnsRemoveCustomHostInTx(ctx, tx, self.networkId, host)
		} else if !slices.Equal(mx, binding.mx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET mail_policy_mx=$2 WHERE host=$1`, host, mx))
			server.Raise(self.changePolicyInTx(ctx, tx, now))
		}
		return
	}
	if mode != sidecar.DnsCustomHostModeStrong {
		return
	}
	_, err := addDnsCustomHostInTx(ctx, tx, self.root, host, owner, mode, &DnsCustomHostRequest{NetworkId: self.networkId, Root: self.root}, facts)
	if err != nil {
		if _, refused := err.(*sidecar.DnsApiError); refused {
			return
		}
		panic(dnsWriteRefusal{err: err})
	}
}

// A domain departure takes its last authorization snapshot before deleting
// the verification and account. A queued CSR or a certificate for a different
// domain, host, network or generation earns no grace.
func retireMailPolicyInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, now time.Time) map[server.Id]bool {
	if !server.SidecarMailPolicyLinked() {
		return nil
	}
	current := getNetworkDomainWithQuery(ctx, tx, networkId, domain, true)
	if current == nil || current.VerifyTime == nil {
		return nil
	}
	host := mailPolicyLabel + "." + domain
	found := getDnsCustomHostRowsInTx(ctx, tx, `network_id=$1 AND host=$2`, networkId, host)
	if len(found) != 1 || !found[0].mailPolicy() {
		return nil
	}
	row := found[0]
	lockDnsLabelInTx(ctx, tx, networkId)
	lockDnsZoneInTx(ctx, tx, row.Root, networkId)
	lockDnsCustomHostInTx(ctx, tx, networkId)
	snapshot := mailPolicyZone(ctx, tx, networkId, row.Root, now)
	if snapshot == nil || row.Owner != mailPolicyLabel+"."+snapshot.apex {
		return nil
	}
	binding := getMailPolicyBinding(ctx, tx, row)
	if binding == nil || binding.departed != nil {
		return nil
	}
	policy := snapshot.policyFor(row, getNetworkDnsCustomHostsInTx(ctx, tx, networkId), binding, now)
	server.Raise(snapshot.changePolicyInTx(ctx, tx, now))
	account := getTlsCustomAccountInTx(ctx, tx, networkId, domain, true)
	if policy == nil || account == nil || account.accountUri == "" {
		return nil
	}
	keep := map[server.Id]bool{}
	for _, cert := range getTlsCustomCertsForUpdateInTx(ctx, tx, `network_id=$1 AND custom_host=$2 AND state='custom_issued'`, networkId, host) {
		if cert.accountUri != nil && *cert.accountUri == account.accountUri && validPolicyCert(cert, row, policy, now) {
			keep[cert.certId] = true
		}
	}
	if len(keep) > 0 {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_custom_host SET mail_policy_mx='{}', mail_policy_departure=$2 WHERE host=$1`, host, now.UTC().Truncate(time.Millisecond)))
	}
	return keep
}

// The account, pending work and every other certificate still retire in the
// original transaction. Network and device deletion never call this exception.
func removeDepartingDomainHostsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, keep map[server.Id]bool) {
	if len(keep) == 0 {
		DnsRemoveDomainCustomHostsInTx(ctx, tx, networkId, domain)
		return
	}
	removeTlsCustomRowsInTx(ctx, tx, &TlsCustomRemoval{NetworkId: networkId, Domain: domain}, keep)
	deleteDnsCustomHostsInTx(ctx, tx, `network_id=$1 AND (host=$2 OR host LIKE '%.'||$2) AND host<>$3`, networkId, domain, mailPolicyLabel+"."+domain)
}

// A new verification, including on another network, ends the previous
// answer immediately. Read paths also enforce expiry independently of jobs.
func clearDepartedPolicyInTx(ctx context.Context, tx server.PgTx, domain string) {
	if !server.SidecarMailPolicyLinked() {
		return
	}
	host := mailPolicyLabel + "." + domain
	for _, row := range getDnsCustomHostRowsInTx(ctx, tx, `host=$1 AND mail_policy_departure IS NOT NULL`, host) {
		if row.mailPolicy() {
			DnsRemoveCustomHostInTx(ctx, tx, row.NetworkId, row.Host)
		}
	}
}

// Removes the policy hosts whose day after the departure is over, each in a transaction of its own: one whose removal
// fails stands in no other's way, and the errors are answered together once every host of the page was tried.
func purgeMailPolicies(ctx context.Context, root string, now time.Time, limit int) error {
	if !server.SidecarMailPolicyLinked() {
		return nil
	}
	cutoff := now.Add(-DefaultMailDnsSettings().CustomPolicyAge)
	var rows []*DnsCustomHostRow
	server.Db(ctx, func(conn server.PgConn) {
		rows = certsCaaRowsInTx(ctx, conn, `root=$1 AND mail_policy_departure <= $2`, limit, root, cutoff)
	})
	errs := []error{}
	for _, row := range rows {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if !row.mailPolicy() {
			continue
		}
		server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				lockNetworkDomainInTx(ctx, tx, strings.TrimPrefix(row.Host, mailPolicyLabel+"."))
				binding := getMailPolicyBinding(ctx, tx, row)
				if binding != nil && binding.departed != nil && !binding.departed.After(cutoff) {
					DnsRemoveCustomHostInTx(ctx, tx, row.NetworkId, row.Host)
				}
			}, server.TxReadCommitted)
		}, func(raised error) {
			errs = append(errs, raised)
		})
	}
	return errors.Join(errs...)
}
