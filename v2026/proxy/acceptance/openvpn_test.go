package acceptance

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/proxy/v2026"
)

// The OpenVPN client's own pieces: the wire format both ways, the strict
// profile and push, and the link trace. The handshake against the real server
// is openvpn_bridge_test.go's.

// openVPNTestServerSide is the server's side of a client's keys: the same
// keys, the directions swapped.
func openVPNTestServerSide(c *openVPNTLSCrypt) *openVPNTLSCrypt {
	return &openVPNTLSCrypt{send: c.receive, receive: c.send}
}

func openVPNTestKc() []byte {
	kc := make([]byte, openVPNTLSCryptV2ClientKeySize)
	for i := range kc {
		kc[i] = byte(i * 7)
	}
	return kc
}

func TestOpenVPNTLSCryptRoundTripAndTamper(t *testing.T) {
	client, err := newOpenVPNClientTLSCrypt(openVPNTestKc())
	if err != nil {
		t.Fatal(err)
	}
	server := openVPNTestServerSide(client)
	header := openVPNControlHeader{
		header:    openVPNHeader(openVPNOpControlV1, 2),
		sessionID: openVPNSessionID{1, 2, 3, 4, 5, 6, 7, 8},
		packetID:  9,
		netTime:   1765500000,
	}
	cleartext := appendOpenVPNControlMessage(nil, &openVPNControlMessage{
		acks:         []uint32{4, 5},
		ackSessionID: openVPNSessionID{8, 7, 6, 5, 4, 3, 2, 1},
		hasMessageID: true,
		messageID:    6,
		payload:      []byte("tls bytes"),
	})
	packet := client.wrap(header, cleartext)
	if bytes.Contains(packet, []byte("tls bytes")) {
		t.Fatal("tls-crypt left the cleartext in the packet")
	}
	gotHeader, got, err := server.unwrap(packet)
	if err != nil || gotHeader != header || !bytes.Equal(got, cleartext) {
		t.Fatalf("unwrap = %+v %x %v", gotHeader, got, err)
	}
	// the client cannot read its own direction back, and a changed byte
	// anywhere fails authentication
	if _, _, err := client.unwrap(packet); !errors.Is(err, errOpenVPNTLSCryptAuth) {
		t.Fatalf("own-direction unwrap = %v", err)
	}
	for _, index := range []int{0, 5, 12, 20, len(packet) - 1} {
		tampered := bytes.Clone(packet)
		tampered[index] ^= 0x01
		if _, _, err := server.unwrap(tampered); !errors.Is(err, errOpenVPNTLSCryptAuth) {
			t.Fatalf("tampered byte %d = %v", index, err)
		}
	}
	if _, _, err := server.unwrap(packet[:openVPNTLSCryptOverhead-1]); !errors.Is(err, errOpenVPNShortPacket) {
		t.Fatalf("short packet = %v", err)
	}
	if _, err := newOpenVPNClientTLSCrypt(make([]byte, 255)); err == nil {
		t.Fatal("a short Kc was taken")
	}
}

func TestOpenVPNControlMessageCodec(t *testing.T) {
	message := &openVPNControlMessage{acks: []uint32{1, 2, 3}, ackSessionID: openVPNSessionID{9}, hasMessageID: true, messageID: 4, payload: []byte{5, 6}}
	parsed, err := parseOpenVPNControlMessage(appendOpenVPNControlMessage(nil, message), true)
	if err != nil || fmt.Sprint(parsed.acks) != "[1 2 3]" || parsed.ackSessionID != message.ackSessionID || parsed.messageID != 4 || !bytes.Equal(parsed.payload, []byte{5, 6}) {
		t.Fatalf("parsed = %+v, %v", parsed, err)
	}
	ack := appendOpenVPNControlMessage(nil, &openVPNControlMessage{acks: []uint32{7}, ackSessionID: openVPNSessionID{9}})
	if parsed, err := parseOpenVPNControlMessage(ack, false); err != nil || parsed.hasMessageID || len(parsed.acks) != 1 {
		t.Fatalf("ack = %+v, %v", parsed, err)
	}
	if _, err := parseOpenVPNControlMessage(append(ack, 1), false); err == nil {
		t.Fatal("an ack with a payload was taken")
	}
	tooMany := []byte{openVPNMaxAcks + 1}
	tooMany = append(tooMany, make([]byte, 4*(openVPNMaxAcks+1)+8+4)...)
	if _, err := parseOpenVPNControlMessage(tooMany, true); err == nil {
		t.Fatal("nine acks were taken")
	}
	for n := range len(appendOpenVPNControlMessage(nil, message)) - 2 {
		if _, err := parseOpenVPNControlMessage(appendOpenVPNControlMessage(nil, message)[:n], true); err == nil {
			t.Fatalf("a message cut at %d parsed", n)
		}
	}
}

func TestOpenVPNReplayWindow(t *testing.T) {
	var w openVPNReplayWindow
	for _, id := range []uint64{5, 6, 4, 10, 7} {
		if !w.accept(id) {
			t.Fatalf("id %d refused", id)
		}
	}
	for _, id := range []uint64{5, 6, 4, 10, 7} {
		if w.accept(id) {
			t.Fatalf("replayed id %d taken", id)
		}
	}
	if !w.accept(10 + 300) {
		t.Fatal("a far newer id refused")
	}
	if w.accept(10) || w.accept(310-openVPNReplayWindowSize) {
		t.Fatal("an id outside the window taken")
	}
	if !w.accept(310 - openVPNReplayWindowSize + 1) {
		t.Fatal("the oldest id inside the window refused")
	}
	var x openVPNReplayWindow
	x.accept(1000)
	x.accept(1000 - 70)
	x.accept(1000 + 65)
	if x.accept(1000-70) || x.accept(1000) || !x.accept(1000-69) {
		t.Fatal("bits lost across a word")
	}
}

func TestOpenVPNDataChannelRoundTrip(t *testing.T) {
	material := make([]byte, openVPNKeyMaterialSize)
	for i := range material {
		material[i] = byte(i)
	}
	client, err := newOpenVPNDataKey(3, material, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// the server's side: the same material, the directions swapped
	server := &openVPNDataKey{keyID: 3, encrypt: client.decrypt, decrypt: client.encrypt}
	plaintext := []byte("an IPv4 packet of at least twenty bytes")
	packet, err := client.seal(0x123456, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if openVPNOpcode(packet[0]) != openVPNOpDataV2 || openVPNKeyID(packet[0]) != 3 || binary.BigEndian.Uint32(packet[0:4])&0xffffff != 0x123456 || binary.BigEndian.Uint32(packet[4:8]) != 1 {
		t.Fatalf("header = %x", packet[:8])
	}
	if len(packet) != openVPNDataOverhead+len(plaintext) || bytes.Contains(packet, plaintext) {
		t.Fatalf("sealed packet is %d bytes or holds its plaintext", len(packet))
	}
	opened, err := server.open(packet)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("open = %q, %v", opened, err)
	}
	if _, err := server.open(packet); !errors.Is(err, errOpenVPNReplay) {
		t.Fatalf("replayed data packet = %v", err)
	}
	tampered, _ := client.seal(0x123456, plaintext)
	tampered[2] ^= 0x01
	if _, err := server.open(tampered); !errors.Is(err, errOpenVPNDataAuth) {
		t.Fatalf("tampered header = %v", err)
	}
	if _, err := client.open(packet); !errors.Is(err, errOpenVPNDataAuth) {
		t.Fatalf("own-direction open = %v", err)
	}
	ping, _ := client.seal(1, openVPNPingMessage)
	if len(ping) != openVPNPingPacketSize || openVPNLinkKind(ping) != openVPNLinkPing {
		t.Fatalf("a ping is %d bytes, kind %d", len(ping), openVPNLinkKind(ping))
	}
	exhausted, _ := newOpenVPNDataKey(3, material, time.Now())
	exhausted.sendPacketID.Store(openVPNMaxDataPacketID)
	if _, err := exhausted.seal(1, plaintext); err == nil {
		t.Fatal("a key sealed past its packet ids")
	}
}

func TestOpenVPNKeyMethodMessages(t *testing.T) {
	client := openVPNClientKeyMethod(openVPNClientOptions(proxy.OpenVpnTransportUdp), openVPNClientPeerInfo())
	if binary.BigEndian.Uint32(client[0:4]) != 0 || client[4] != openVPNKeyMethod2 {
		t.Fatalf("client key method starts %x", client[:5])
	}
	rest := client[5+48+32+32:]
	for _, want := range []string{openVPNClientOptions(proxy.OpenVpnTransportUdp), "", "", openVPNClientPeerInfo()} {
		n := int(binary.BigEndian.Uint16(rest[0:2]))
		got := ""
		if 0 < n {
			got = string(rest[2 : 2+n-1])
		}
		if got != want {
			t.Fatalf("client key method string %q, want %q", got, want)
		}
		rest = rest[2+n:]
	}
	if len(rest) != 0 {
		t.Fatalf("client key method has %d trailing bytes", len(rest))
	}
	for _, want := range []string{"IV_PROTO=206\n", "IV_CIPHERS=AES-256-GCM\n", "IV_MTU=1500\n"} {
		if !strings.Contains(openVPNClientPeerInfo(), want) {
			t.Fatalf("peer info lacks %q", want)
		}
	}

	// the server's message as the bridge writes it, then a control string
	options := "V4,dev-type tun,link-mtu 1305,tun-mtu 1280,proto UDPv4,auth [null-digest],keysize 256,key-method 2,tls-server"
	server := binary.BigEndian.AppendUint32(nil, 0)
	server = append(server, openVPNKeyMethod2)
	server = append(server, make([]byte, 64)...)
	server = appendOpenVPNString(server, options)
	server = binary.BigEndian.AppendUint16(server, 0)
	server = binary.BigEndian.AppendUint16(server, 0)
	server = binary.BigEndian.AppendUint16(server, 0)
	message := len(server)
	server = append(server, openVPNControlString("PUSH_REPLY,ping 10")...)
	for n := range message {
		if _, _, complete, err := parseOpenVPNServerKeyMethod(server[:n]); complete || err != nil {
			t.Fatalf("a server key method cut at %d: complete=%t err=%v", n, complete, err)
		}
	}
	got, rest, complete, err := parseOpenVPNServerKeyMethod(server)
	if err != nil || !complete || got != options || string(rest) != "PUSH_REPLY,ping 10\x00" {
		t.Fatalf("server key method = %q %q %t %v", got, rest, complete, err)
	}
	if err := checkOpenVPNServerOptions(got); err != nil {
		t.Fatal(err)
	}
	reader := &openVPNControlReader{r: bytes.NewReader(server)}
	if got, err := reader.serverKeyMethod(); err != nil || got != options {
		t.Fatalf("reader key method = %q, %v", got, err)
	}
	if next, err := reader.next(); err != nil || next != "PUSH_REPLY,ping 10" {
		t.Fatalf("reader next = %q, %v", next, err)
	}

	nonzero := bytes.Clone(server)
	nonzero[3] = 1
	method1 := bytes.Clone(server)
	method1[4] = 1
	withUser := binary.BigEndian.AppendUint32(nil, 0)
	withUser = append(withUser, openVPNKeyMethod2)
	withUser = append(withUser, make([]byte, 64)...)
	withUser = appendOpenVPNString(withUser, options)
	withUser = appendOpenVPNString(withUser, "user")
	withUser = binary.BigEndian.AppendUint16(withUser, 0)
	withUser = binary.BigEndian.AppendUint16(withUser, 0)
	for name, bad := range map[string][]byte{"nonzero": nonzero, "method 1": method1, "username": withUser} {
		if _, _, _, err := parseOpenVPNServerKeyMethod(bad); err == nil {
			t.Fatalf("a server key method with %s parsed", name)
		}
	}
	for _, bad := range []string{
		strings.Replace(options, "dev-type tun", "dev-type tap", 1),
		strings.Replace(options, ",tls-server", ",tls-client", 1),
		options + ",comp-lzo",
		"V3," + strings.TrimPrefix(options, "V4,"),
	} {
		if checkOpenVPNServerOptions(bad) == nil {
			t.Fatalf("server options %q passed", bad)
		}
	}
}

// openVPNTestIssued issues a profile with a test CA, as the api would.
func openVPNTestIssued(t *testing.T, transport string) (*openVPNProfileResult, proxy.OpenVpnProfileId) {
	t.Helper()
	issued, profileID, _ := newOpenVPNTestPKI(t).issue(t, "by-us-test-edge-1.bringyour.com", 7134, transport)
	return issued, profileID
}

func TestOpenVPNProfileParsesTheIssuedFile(t *testing.T) {
	for _, transport := range []string{proxy.OpenVpnTransportUdp, proxy.OpenVpnTransportTcp} {
		issued, _ := openVPNTestIssued(t, transport)
		profile, err := parseIssuedOpenVPNProfile(issued, transport)
		if err != nil {
			t.Fatalf("%s: %v", transport, err)
		}
		if profile.transport != transport || profile.serverName != "by-us-test-edge-1.bringyour.com" || profile.port != 7134 || len(profile.kc) != openVPNTLSCryptV2ClientKeySize || len(profile.wkc) == 0 || profile.certificate.Leaf == nil {
			t.Fatalf("%s profile = %+v", transport, profile)
		}
		if profile.label() != openVPNTransportLabel(transport) {
			t.Fatalf("label = %s", profile.label())
		}
	}
}

// Every way a file can differ from the issued one refuses it, and the error
// names the option, never a key, a certificate or the profile.
func TestOpenVPNProfileParsingIsStrict(t *testing.T) {
	udp, profileID := openVPNTestIssued(t, proxy.OpenVpnTransportUdp)
	tcp, _ := openVPNTestIssued(t, proxy.OpenVpnTransportTcp)
	addOption := func(ovpn string, option string) string {
		return strings.Replace(ovpn, "verb 3\n", "verb 3\n"+option+"\n", 1)
	}
	without := func(ovpn string, line string) string {
		return strings.Replace(ovpn, line+"\n", "", 1)
	}
	withoutBlock := func(ovpn string, block string) string {
		start := strings.Index(ovpn, "<"+block+">")
		end := strings.Index(ovpn, "</"+block+">") + len("</"+block+">\n")
		return ovpn[:start] + ovpn[end:]
	}
	for _, test := range []struct {
		name string
		ovpn string
		want string
	}{
		{"compression", addOption(udp.Ovpn, "comp-lzo"), "comp-lzo"},
		{"compress", addOption(udp.Ovpn, "compress lz4-v2"), "compress"},
		{"another cipher", strings.Replace(udp.Ovpn, "data-ciphers AES-256-GCM", "data-ciphers AES-128-GCM", 1), "data-ciphers"},
		{"a cipher option", addOption(udp.Ovpn, "cipher AES-256-CBC"), "cipher"},
		{"tls 1.2", strings.Replace(udp.Ovpn, "tls-version-min 1.3", "tls-version-min 1.2", 1), "tls-version-min"},
		{"tap", strings.Replace(udp.Ovpn, "dev tun", "dev tap", 1), "dev"},
		{"fragment", addOption(udp.Ovpn, "fragment 1300"), "fragment"},
		{"user and password", addOption(udp.Ovpn, "auth-user-pass"), "auth-user-pass"},
		{"a pinned suite", addOption(udp.Ovpn, "tls-ciphersuites TLS_AES_256_GCM_SHA384"), "tls-ciphersuites"},
		{"named groups", addOption(udp.Ovpn, "tls-groups X25519"), "tls-groups"},
		{"another server name", strings.Replace(udp.Ovpn, "verify-x509-name urnetwork-openvpn name", "verify-x509-name other name", 1), "verify-x509-name"},
		{"no server name", without(udp.Ovpn, "verify-x509-name urnetwork-openvpn name"), "verify-x509-name"},
		{"a second remote", addOption(udp.Ovpn, "remote 192.0.2.1 7134"), "remote"},
		{"a second proto", addOption(udp.Ovpn, "proto tcp-client"), "proto"},
		{"tcp with exit notify", addOption(tcp.Ovpn, "explicit-exit-notify 1"), "explicit-exit-notify"},
		{"udp without exit notify", without(udp.Ovpn, "explicit-exit-notify 1"), "explicit-exit-notify"},
		{"no tls-crypt-v2", withoutBlock(udp.Ovpn, "tls-crypt-v2"), "tls-crypt-v2"},
		{"tls-crypt v1", strings.Replace(strings.Replace(udp.Ovpn, "<tls-crypt-v2>", "<tls-crypt>", 1), "</tls-crypt-v2>", "</tls-crypt>", 1), "tls-crypt"},
		{"no ca", withoutBlock(udp.Ovpn, "ca"), "ca"},
		{"a script", addOption(udp.Ovpn, "up /etc/openvpn/up.sh"), "up"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseOpenVPNProfile(test.ovpn)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s = %v; want an error naming %q", test.name, err, test.want)
			}
			for _, secret := range []string{"BEGIN", profileID.String(), "by-us-test-edge-1", "7134", "lz4-v2", "up.sh"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error %q contains %q", err, secret)
				}
			}
		})
	}

	// the api's separate fields must be the file's
	for _, test := range []struct {
		name   string
		mutate func(*openVPNProfileResult)
	}{
		{"transport", func(p *openVPNProfileResult) { p.Transport = proxy.OpenVpnTransportTcp }},
		{"port", func(p *openVPNProfileResult) { p.Port++ }},
		{"server_name", func(p *openVPNProfileResult) { p.ServerName = "other.example" }},
		{"client_key", func(p *openVPNProfileResult) { p.ClientKey = tcp.ClientKey }},
		{"tls_crypt_v2_key", func(p *openVPNProfileResult) { p.TLSCryptV2Key = "" }},
		{"data_cipher", func(p *openVPNProfileResult) { p.DataCipher = "AES-128-GCM" }},
	} {
		t.Run("field "+test.name, func(t *testing.T) {
			issued := *udp
			test.mutate(&issued)
			if _, err := parseIssuedOpenVPNProfile(&issued, proxy.OpenVpnTransportUdp); err == nil || !strings.Contains(err.Error(), test.name) {
				t.Fatalf("a profile with another %s = %v", test.name, err)
			}
		})
	}
}

// openVPNTestPush is the push the bridge sends a client like this one
// (proxy repo openvpn_session.go, ovpnPushReply), with its options in order.
var openVPNTestPush = []string{
	"redirect-gateway def1",
	"route-gateway 10.77.3.1",
	"topology subnet",
	"ping 10",
	"ping-restart 60",
	"dhcp-option DNS 1.1.1.1",
	"dns server 0 address 1.1.1.1",
	"ifconfig 10.77.3.2 255.255.255.252",
	"peer-id 7",
	"cipher AES-256-GCM",
	"protocol-flags cc-exit tls-ekm",
	"tun-mtu 1280",
}

func openVPNTestPushReply(options []string) string {
	return "PUSH_REPLY," + strings.Join(options, ",")
}

func TestOpenVPNPushParsesTheBridgesPush(t *testing.T) {
	push, err := parseOpenVPNPush(openVPNTestPushReply(openVPNTestPush))
	if err != nil {
		t.Fatal(err)
	}
	if push.address != netip.MustParseAddr("10.77.3.2") || push.prefixBits != 30 || push.gateway != netip.MustParseAddr("10.77.3.1") ||
		fmt.Sprint(push.dns) != "[1.1.1.1]" || push.peerID != 7 || push.pingInterval != 10*time.Second || push.pingRestart != time.Minute ||
		push.mtu != 1280 || !push.ccExit {
		t.Fatalf("push = %+v", push)
	}
	// without the dns option, the dhcp option alone names the resolver
	var withoutDNSOption []string
	for _, option := range openVPNTestPush {
		if !strings.HasPrefix(option, "dns ") {
			withoutDNSOption = append(withoutDNSOption, option)
		}
	}
	if push, err := parseOpenVPNPush(openVPNTestPushReply(withoutDNSOption)); err != nil || fmt.Sprint(push.dns) != "[1.1.1.1]" {
		t.Fatalf("push without the dns option = %+v, %v", push, err)
	}
}

func TestOpenVPNPushParsingIsStrict(t *testing.T) {
	replace := func(old string, new string) []string {
		var options []string
		for _, option := range openVPNTestPush {
			if option == old {
				if new == "" {
					continue
				}
				option = new
			}
			options = append(options, option)
		}
		return options
	}
	for _, test := range []struct {
		name    string
		options []string
		want    string
	}{
		{"compression", append(append([]string(nil), openVPNTestPush...), "comp-lzo no"), "comp-lzo"},
		{"compress", append(append([]string(nil), openVPNTestPush...), "compress lz4-v2"), "compress"},
		{"another cipher", replace("cipher AES-256-GCM", "cipher AES-128-GCM"), "cipher"},
		{"no peer id", replace("peer-id 7", ""), "peer-id"},
		{"no tls-ekm", replace("protocol-flags cc-exit tls-ekm", "protocol-flags cc-exit"), "tls-ekm"},
		{"no cc-exit", replace("protocol-flags cc-exit tls-ekm", "key-derivation tls-ekm"), "cc-exit"},
		{"an unknown flag", replace("protocol-flags cc-exit tls-ekm", "protocol-flags cc-exit tls-ekm dyn-tls-crypt"), "protocol-flags"},
		{"windows dns block", append(append([]string(nil), openVPNTestPush...), "block-outside-dns"), "block-outside-dns"},
		{"ipv6", append(append([]string(nil), openVPNTestPush...), "ifconfig-ipv6 fd00::2/64 fd00::1"), "ifconfig-ipv6"},
		{"continuation", append(append([]string(nil), openVPNTestPush...), "push-continuation 2"), "push-continuation"},
		{"two ifconfigs", append(append([]string(nil), openVPNTestPush...), "ifconfig 10.9.9.2 255.255.255.252"), "ifconfig"},
		{"no resolver", replace("dhcp-option DNS 1.1.1.1", ""), "DNS"},
		{"resolvers differ", replace("dns server 0 address 1.1.1.1", "dns server 0 address 9.9.9.9"), "differ"},
		{"an ipv6 resolver", replace("dhcp-option DNS 1.1.1.1", "dhcp-option DNS 2606:4700:4700::1111"), "dhcp-option"},
		{"a gateway outside", replace("route-gateway 10.77.3.1", "route-gateway 10.77.4.1"), "route-gateway"},
		{"a host mask", replace("ifconfig 10.77.3.2 255.255.255.252", "ifconfig 10.77.3.2 255.255.255.255"), "ifconfig"},
		{"no mtu", replace("tun-mtu 1280", ""), "tun-mtu"},
		{"no redirect", replace("redirect-gateway def1", ""), "redirect-gateway"},
		{"a net30 topology", replace("topology subnet", "topology net30"), "topology"},
		{"an empty option", append(append([]string(nil), openVPNTestPush...), ""), "empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseOpenVPNPush(openVPNTestPushReply(test.options)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s = %v; want an error naming %q", test.name, err, test.want)
			}
		})
	}
	if _, err := parseOpenVPNPush("AUTH_FAILED,no"); err == nil {
		t.Fatal("a string that is not a push parsed")
	}
}

func TestOpenVPNServerEndingMessages(t *testing.T) {
	for message, want := range map[string]string{
		"AUTH_FAILED,this profile was revoked":                    "AUTH_FAILED,this profile was revoked",
		"HALT,another connection of this proxy replaced this one": "HALT,another connection of this proxy replaced this one",
		"RESTART":            "RESTART",
		"RESTART,shutdown":   "RESTART,shutdown",
		"AUTH_FAILED\x01,x":  "",
		"PUSH_REPLY,ping 10": "",
		"HALTED":             "",
		"":                   "",
	} {
		if got := openVPNServerEnded(message); got != want {
			t.Fatalf("openVPNServerEnded(%q) = %q, want %q", message, got, want)
		}
	}
	if got := openVPNServerEnded("AUTH_FAILED," + strings.Repeat("x", 500)); 210 < len(got) {
		t.Fatalf("an ending message was not bounded: %d bytes", len(got))
	}
	if got := openVPNMessageName("PUSH_REQUEST,anything\x00"); got != "PUSH_REQUEST" {
		t.Fatalf("message name = %q", got)
	}
}

// The link trace keeps envelope kinds, sizes and times only, tells a
// keepalive from data by size, as WireGuard's tells its keepalive, and keeps
// a bounded ring.
func TestOpenVPNLinkTraceKeepsEnvelopesOnlyAndStaysBounded(t *testing.T) {
	link := &openVPNLink{transport: proxy.OpenVpnTransportUdp}
	before := link.snapshot()
	data := append([]byte{openVPNHeader(openVPNOpDataV2, 0)}, make([]byte, 199)...)
	ping := append([]byte{openVPNHeader(openVPNOpDataV2, 0)}, make([]byte, openVPNPingPacketSize-1)...)
	control := append([]byte{openVPNHeader(openVPNOpControlV1, 0)}, make([]byte, 99)...)
	ack := append([]byte{openVPNHeader(openVPNOpAckV1, 0)}, make([]byte, 61)...)
	for i := 0; i < openVPNLinkEventCount+3; i++ {
		link.recordSend(ping, nil)
	}
	link.recordSend(data, nil)
	link.recordSend(data, errors.New("refused"))
	link.recordReceive(control)
	link.recordReceive(ack)
	link.recordReceiveError(errors.New("read: connection refused"))
	link.reject()
	link.countResend()
	detail := openVPNLinkStatsDelta(before, link.snapshot(), time.Now())
	for _, want := range []string{
		fmt.Sprintf("out{attempt=%d/", openVPNLinkEventCount+5),
		fmt.Sprintf("sent=%d/", openVPNLinkEventCount+4),
		"errors=1 resends=1",
		fmt.Sprintf("types=0/0/1/%d/0(control/ack/data/ping/unknown)", openVPNLinkEventCount+3),
		"in{packets=2 bytes=162 errors=1 rejected=1 types=1/1/0/0/0(control/ack/data/ping/unknown)",
		":out:ping/40B",
		":out:data/200B",
		":in:control/100B",
		":in:ack/62B]",
	} {
		if !strings.Contains(detail, want) {
			t.Fatalf("link trace %q lacks %q", detail, want)
		}
	}
	if events := strings.Count(detail, ":out:") + strings.Count(detail, ":in:"); events != openVPNLinkEventCount {
		t.Fatalf("the ring kept %d events, want %d: %s", events, openVPNLinkEventCount, detail)
	}
	for _, forbidden := range []string{"endpoint", "peer", "key", "payload", "127.0.0.1"} {
		if strings.Contains(strings.ToLower(detail), forbidden) {
			t.Fatalf("link trace exposes %q: %s", forbidden, detail)
		}
	}
	if link.receiveErrorSuffix() != " (the link's last receive error: read: connection refused)" {
		t.Fatalf("receive error suffix = %q", link.receiveErrorSuffix())
	}
}

// A request failure through the OpenVPN netstack carries the inner packet
// trace and the link's, named for the tunnel, as WireGuard's carries its
// outer UDP trace.
func TestOpenVPNTransportFailureReportsTheLink(t *testing.T) {
	link := &openVPNLink{transport: proxy.OpenVpnTransportUdp}
	session := &openVPNSession{profile: &openVPNProfile{transport: proxy.OpenVpnTransportUdp}, link: link, ended: make(chan struct{})}
	stack := &wireGuardStack{tunnel: openVPNTransportLabel(proxy.OpenVpnTransportUdp)}
	transport := &wireGuardDiagnosticTransport{
		stack: stack,
		link:  session,
		roundTripper: acceptanceRoundTripper(func(*http.Request) (*http.Response, error) {
			link.recordSend(append([]byte{openVPNHeader(openVPNOpDataV2, 0)}, make([]byte, 99)...), nil)
			link.recordReceive(append([]byte{openVPNHeader(openVPNOpDataV2, 0)}, make([]byte, openVPNPingPacketSize-1)...))
			return nil, errors.New("request timed out")
		}),
	}
	request, err := http.NewRequest(http.MethodGet, "https://connectivitycheck.gstatic.com/generate_204", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.RoundTrip(request)
	if err == nil {
		t.Fatal("request unexpectedly passed")
	}
	for _, want := range []string{
		"request timed out",
		"OpenVPN UDP inner packet trace",
		"OpenVPN UDP outer link trace out{attempt=1/100B sent=1/100B",
		"types=0/0/1/0/0(control/ack/data/ping/unknown)",
		"in{packets=1 bytes=40",
		"types=0/0/0/1/0(control/ack/data/ping/unknown)",
		"recent=[+0s:out:data/100B,+",
		":in:ping/40B]",
		"session=establishing",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("link error %q lacks %q", err, want)
		}
	}
	session.end(errors.New("the server ended the session: HALT,another connection of this proxy replaced this one"))
	if state := session.state(); state != "ended(the server ended the session: HALT,another connection of this proxy replaced this one)" {
		t.Fatalf("state = %s", state)
	}
}
