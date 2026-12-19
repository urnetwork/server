// Bind a policy name to its verified receiver and to a single issued leaf.
package model

import (
	"bytes"
	"context"
	"strings"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/certsservice"

	"github.com/urnetwork/server"
)

// A worker never uses a departed mapping to obtain a successor. The
// registration and order paths additionally require the current receiver.
func livePolicyHost(ctx context.Context, query server.PgCanQuery, networkId server.Id, domain, host string, now time.Time) bool {
	if domain == "" || mailPolicyDomain(host) != domain {
		return false
	}
	rows := getDnsCustomHostRowsInTx(ctx, query, `network_id=$1 AND host=$2`, networkId, host)
	if len(rows) != 1 {
		return false
	}
	policy := currentMailPolicy(ctx, query, rows[0], now)
	return policy != nil && policy.Departed == 0
}

func (self *TlsCustomCaller) receiverKey(id server.Id) []byte {
	if self == nil || self.MailReceiver == nil || id == (server.Id{}) {
		return nil
	}
	return self.MailReceiver(id)
}

// Existing orderers keep their own grant. For a policy order, recheck the
// submitting device's admission, listen grant and exact attested request
// before a claim, lease extension, progress or registration can use it.
func (self *TlsCustomStore) permitsPolicyOrder(ctx context.Context, query server.PgCanQuery, caller *TlsCustomCaller, cert *tlsCustomCertRow, now time.Time) bool {
	if !strings.HasPrefix(cert.customHost, mailPolicyLabel+".") {
		return true
	}
	key := caller.receiverKey(cert.sidecarId)
	if len(key) == 0 || caller.NetworkId != cert.networkId || !livePolicyHost(ctx, query, cert.networkId, cert.customDomain, cert.customHost, now) {
		return false
	}
	checked, err := certsservice.CertsCheckCustomOrder(cert.csr, cert.attestation, cert.customHost, self.roots, key, sidecar.Id(cert.networkId), sidecar.Id(cert.sidecarId))
	return err == nil && bytes.Equal(checked.SpkiSha256[:], cert.spkiSha256)
}

// A device's issued row is valid only in this mapping's generation. The
// registered one-name chain, SPKI and exact lifetime must still agree.
func validPolicyCert(cert *tlsCustomCertRow, row *DnsCustomHostRow, policy *sidecar.DnsMailPolicy, now time.Time) bool {
	if policy == nil || cert == nil || cert.networkId != row.NetworkId || cert.sidecarId == (server.Id{}) ||
		cert.customHost != row.Host || cert.customDomain != mailPolicyDomain(row.Host) ||
		cert.state != sidecar.TlsCertStateCustomIssued || cert.stateTime.Before(row.CreateTime) || cert.stateTime.After(now) ||
		(policy.Departed != 0 && cert.stateTime.UnixMilli() > policy.Departed) ||
		cert.notBefore == nil || cert.notAfter == nil || now.Before(*cert.notBefore) || !now.Before(*cert.notAfter) {
		return false
	}
	store := &TlsCustomStore{settings: certsservice.DefaultCertsCustomSettings()}
	leaf, ok := store.checkChain(cert, cert.chain, now)
	return ok && leaf.NotBefore.Equal(*cert.notBefore) && leaf.NotAfter.Equal(*cert.notAfter)
}

func hasIssuedPolicyCert(ctx context.Context, query server.PgCanQuery, row *DnsCustomHostRow, policy *sidecar.DnsMailPolicy, now time.Time) bool {
	for _, cert := range getTlsCustomCertsInTx(ctx, query, `network_id=$1 AND custom_host=$2 AND state='custom_issued'`, row.NetworkId, row.Host) {
		if validPolicyCert(cert, row, policy, now) {
			return true
		}
	}
	return false
}

// Return only the exact cert id and device previously read for this fact.
// Keep the time bound on cached listener facts even if a purge runs late.
func policyListenerUntil(ctx context.Context, query server.PgCanQuery, networkId, sidecarId, certId server.Id, host string, now time.Time) (time.Time, bool) {
	rows := getDnsCustomHostRowsInTx(ctx, query, `network_id=$1 AND host=$2`, networkId, host)
	if len(rows) != 1 {
		return time.Time{}, false
	}
	policy := currentMailPolicy(ctx, query, rows[0], now)
	if policy == nil {
		return time.Time{}, false
	}
	certs := getTlsCustomCertsInTx(ctx, query, `network_id=$1 AND sidecar_id=$2 AND cert_id=$3`, networkId, sidecarId, certId)
	if len(certs) != 1 || !validPolicyCert(certs[0], rows[0], policy, now) {
		return time.Time{}, false
	}
	until := *certs[0].notAfter
	if policy.Departed != 0 {
		cutoff := time.UnixMilli(policy.Departed).UTC().Add(DefaultMailDnsSettings().CustomPolicyAge)
		if cutoff.Before(until) {
			until = cutoff
		}
	}
	return until, true
}
