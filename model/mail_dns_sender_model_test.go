// Exercise mail transport policy and TLS negotiation with controlled sender connections.
package model

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The MTA-STS fetch and STARTTLS exchange use the synthetic MX world.
// No MAIL command is sent, even on a certificate mismatch.
func TestMailDnsMxWorld(t *testing.T) {
	world, err := sidecartest.NewMxWorld(nil)
	if err != nil {
		t.Fatal(err)
	}
	host := "mx.mail.example"
	receiver, err := sidecartest.NewScriptedMx(host, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ip := netip.MustParseAddr("192.0.2.56")
	if err := world.AddZone("mail.example", nil); err != nil {
		t.Fatal(err)
	}
	if err := world.AddMx(host, ip, receiver, sidecartest.MxTlsaFor(receiver.Certificate())); err != nil {
		t.Fatal(err)
	}
	if err := world.SetMtaStsPolicy("mail.example", "20261217143000", sidecar.MtaStsPolicy(host, nil)); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(receiver.Certificate())
	sender := &mailDnsSender{
		transport: world.MtaStsTransport(), roots: roots,
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != host+":25" {
				t.Fatalf("unexpected address %s", address)
			}
			return world.DialMx(ctx, netip.MustParseAddr("192.0.2.1"), ip)
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if reason := sender.policy(ctx, "mail.example", []string{host}, 14*24*time.Hour); reason != "" {
		t.Fatal(reason)
	}
	if reason := sender.policy(ctx, "mail.example", []string{"other.mail.example"}, 14*24*time.Hour); reason != "policy_mx" {
		t.Fatalf("foreign MX %q", reason)
	}
	digest := sha256.Sum256(receiver.Certificate().RawSubjectPublicKeyInfo)
	if reason := sender.startTls(ctx, host, "3 1 1 "+hex.EncodeToString(digest[:])); reason != "" {
		t.Fatal(reason)
	}
	if reason := sender.startTls(ctx, host, "3 1 1 00"); reason != "mx_tlsa" {
		t.Fatalf("wrong TLSA %q", reason)
	}
	world.Wait()
	if len(receiver.Transactions()) != 0 {
		t.Fatal("sender probe sent a message")
	}
}
