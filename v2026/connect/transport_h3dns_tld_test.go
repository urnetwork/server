package connect

import (
	"bytes"
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// The h3dns listener decodes both whodis tlds by default, the legacy ur.xyz.
// first (connect.DefaultDnsListenerTlds), and a handler whose settings name
// none takes the same.
func TestH3DnsListenerTldsDefault(t *testing.T) {
	want := connect.DefaultDnsListenerTlds()
	equal := func(got [][]byte) bool {
		return slices.EqualFunc(got, want, bytes.Equal)
	}
	if got := DefaultConnectHandlerSettings().DnsTlds; !equal(got) {
		t.Fatalf("default listener tlds = %q, want %q", got, want)
	}
	if string(want[0]) != connect.LegacyDnsTld || string(want[1]) != connect.WhodisDnsTld {
		t.Fatalf("listener tlds = %q, want the legacy tld first", want)
	}
	settings := DefaultConnectHandlerSettings()
	settings.DnsTlds = nil
	if got := h3DnsTranslationSettings(settings).DnsTlds; !equal(got) {
		t.Fatalf("listener tlds with none named = %q, want %q", got, want)
	}
}

// The h3dns listener's own translation serves an old client, which encodes
// and decodes ur.xyz. alone, and a new client, which encodes with ww.dev., in
// both client dns modes: each query arrives whole and each reply, larger than
// the query so most of it pairs with no query, arrives whole.
func TestH3DnsListenerServesOldAndNewClients(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	translatedServer, err := connect.NewPacketTranslation(
		ctx,
		connect.PacketTranslationModeDecode53,
		serverConn,
		h3DnsTranslationSettings(DefaultConnectHandlerSettings()),
	)
	if err != nil {
		serverConn.Close()
		t.Fatal(err)
	}
	defer translatedServer.Close()

	clients := []struct {
		name         string
		tld          string
		responseTlds [][]byte
	}{
		// a build before the change decodes replies under its own tld alone
		{name: "old client", tld: connect.LegacyDnsTld, responseTlds: nil},
		{name: "new client", tld: connect.WhodisDnsTld, responseTlds: connect.DefaultDnsResponseTlds()},
	}
	serverBuffer := make([]byte, 4096)
	clientBuffer := make([]byte, 4096)
	for _, client := range clients {
		for _, clientMode := range []connect.PacketTranslationMode{
			connect.PacketTranslationModeDns,
			connect.PacketTranslationModeDnsPump,
		} {
			func() {
				clientConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
				if err != nil {
					t.Fatal(err)
				}
				clientSettings := connect.DefaultPacketTranslationSettings()
				clientSettings.DnsTlds = [][]byte{[]byte(client.tld)}
				clientSettings.DnsResponseTlds = client.responseTlds
				translatedClient, err := connect.NewPacketTranslation(ctx, clientMode, clientConn, clientSettings)
				if err != nil {
					clientConn.Close()
					t.Fatal(err)
				}
				defer translatedClient.Close()

				deadline := time.Now().Add(5 * time.Second)
				if err := translatedClient.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if err := translatedServer.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				request := bytes.Repeat([]byte{byte(len(clientMode))}, 200)
				if n, err := translatedClient.WriteTo(request, serverConn.LocalAddr()); err != nil || n != len(request) {
					t.Fatalf("%s %s: write the query: n=%d err=%v", client.name, clientMode, n, err)
				}
				n, clientAddr, err := translatedServer.ReadFrom(serverBuffer)
				if err != nil {
					t.Fatalf("%s %s: read the query: %v", client.name, clientMode, err)
				}
				if !bytes.Equal(serverBuffer[:n], request) {
					t.Fatalf("%s %s: the query changed", client.name, clientMode)
				}

				reply := bytes.Repeat([]byte{0x5e}, 1300)
				if n, err := translatedServer.WriteTo(reply, clientAddr); err != nil || n != len(reply) {
					t.Fatalf("%s %s: write the reply: n=%d err=%v", client.name, clientMode, n, err)
				}
				n, _, err = translatedClient.ReadFrom(clientBuffer)
				if err != nil {
					t.Fatalf("%s %s: read the reply: %v", client.name, clientMode, err)
				}
				if !bytes.Equal(clientBuffer[:n], reply) {
					t.Fatalf("%s %s: the reply changed", client.name, clientMode)
				}
			}()
		}
	}
}
