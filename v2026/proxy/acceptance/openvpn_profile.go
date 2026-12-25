package acceptance

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/proxy/v2026"
)

// openVPNProfileResult is an OpenVpnProfile as the api returns it, every
// field, in the one answer that makes it (POST /network/auth-client with
// enable_openvpn, POST /network/proxy/openvpn-profile).
type openVPNProfileResult struct {
	ProfileID      string `json:"profile_id"`
	ServerName     string `json:"server_name"`
	Port           int    `json:"port"`
	Transport      string `json:"transport"`
	Ovpn           string `json:"ovpn"`
	CACert         string `json:"ca_cert"`
	ClientCert     string `json:"client_cert"`
	ClientKey      string `json:"client_key"`
	TLSCryptV2Key  string `json:"tls_crypt_v2_key"`
	VerifyX509Name string `json:"verify_x509_name"`
	DataCipher     string `json:"data_cipher"`
	TLSVersionMin  string `json:"tls_version_min"`
}

// openVPNProfile is a profile's .ovpn file as the proxy issues it (proxy repo
// openvpn_profile.go, openVpnProfileText), parsed strictly: an option the
// issued file does not have, a second copy of one, or a missing one refuses
// the profile. Errors name the option, never a value or a key.
type openVPNProfile struct {
	// proxy.OpenVpnTransportUdp or proxy.OpenVpnTransportTcp
	transport   string
	serverName  string
	port        int
	caPool      *x509.CertPool
	certificate tls.Certificate
	// tls-crypt-v2: the client key Kc, and WKc, the key wrapped for the server
	kc  []byte
	wkc []byte
}

// label names the tunnel in progress and diagnostics.
func (p *openVPNProfile) label() string {
	return openVPNTransportLabel(p.transport)
}

func openVPNTransportLabel(transport string) string {
	return "OpenVPN " + strings.ToUpper(transport)
}

// The options of the issued file, and the arguments each must have exactly;
// nil arguments are checked apart.
var openVPNProfileOptions = map[string][]string{
	"client":               {},
	"dev":                  {"tun"},
	"proto":                nil,
	"remote":               nil,
	"nobind":               {},
	"resolv-retry":         {"infinite"},
	"remote-cert-tls":      {"server"},
	"verify-x509-name":     {proxy.OpenVpnServerName, "name"},
	"tls-version-min":      {"1.3"},
	"data-ciphers":         {proxy.OpenVpnDataCipher},
	"explicit-exit-notify": {"1"},
	"verb":                 nil,
}

// Options the issuer can write but this client refuses, with why.
var openVPNProfileRefusals = map[string]string{
	// Go's TLS 1.3 client cannot offer one suite alone, and a server that
	// pins it refuses the suite Go negotiates; production pins none
	"tls-ciphersuites": "the profile pins a TLS 1.3 suite (tls-ciphersuites), which Go's TLS client cannot restrict itself to",
	"tls-groups":       "the profile names key exchange groups (tls-groups), which the issued profile never does",
}

var openVPNProfileBlocks = []string{"ca", "cert", "key", "tls-crypt-v2"}

// parseOpenVPNProfile reads an issued .ovpn file.
func parseOpenVPNProfile(text string) (*openVPNProfile, error) {
	options := map[string][]string{}
	blocks := map[string]string{}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "<") {
			name, ok := strings.CutSuffix(strings.TrimPrefix(line, "<"), ">")
			if !ok || !openVPNProfileBlock(name) {
				return nil, fmt.Errorf("the profile has an inline block outside the locked profile: <%s>", openVPNOptionName(name))
			}
			if _, seen := blocks[name]; seen {
				return nil, fmt.Errorf("the profile has a second <%s> block", name)
			}
			var content []string
			closed := false
			for i++; i < len(lines); i++ {
				inner := strings.TrimSpace(lines[i])
				if inner == "</"+name+">" {
					closed = true
					break
				}
				content = append(content, inner)
			}
			if !closed {
				return nil, fmt.Errorf("the profile's <%s> block does not end", name)
			}
			blocks[name] = strings.Join(content, "\n") + "\n"
			continue
		}
		fields := strings.Fields(line)
		name := fields[0]
		if reason, refused := openVPNProfileRefusals[name]; refused {
			return nil, errors.New(reason)
		}
		want, known := openVPNProfileOptions[name]
		if !known {
			return nil, fmt.Errorf("the profile has an option outside the locked profile: %s", openVPNOptionName(name))
		}
		if _, seen := options[name]; seen {
			return nil, fmt.Errorf("the profile has a second %s option", name)
		}
		args := fields[1:]
		if want != nil && strings.Join(args, " ") != strings.Join(want, " ") {
			return nil, fmt.Errorf("the profile's %s option differs from the locked profile", name)
		}
		options[name] = args
	}

	profile := &openVPNProfile{}
	switch proto := strings.Join(options["proto"], " "); proto {
	case "udp":
		profile.transport = proxy.OpenVpnTransportUdp
	case "tcp-client":
		profile.transport = proxy.OpenVpnTransportTcp
	default:
		return nil, errors.New("the profile's proto option is neither udp nor tcp-client")
	}
	for name := range openVPNProfileOptions {
		if _, ok := options[name]; ok {
			continue
		}
		// a TCP profile has no explicit-exit-notify; verb is optional
		if name == "verb" || (name == "explicit-exit-notify" && profile.transport == proxy.OpenVpnTransportTcp) {
			continue
		}
		return nil, fmt.Errorf("the profile lacks the %s option", name)
	}
	if _, ok := options["explicit-exit-notify"]; ok && profile.transport == proxy.OpenVpnTransportTcp {
		return nil, errors.New("the TCP profile has explicit-exit-notify, which only a UDP profile has")
	}
	if verb, ok := options["verb"]; ok {
		if level, err := strconv.Atoi(strings.Join(verb, " ")); err != nil || level < 0 || 11 < level {
			return nil, errors.New("the profile's verb option is not a level")
		}
	}
	remote := options["remote"]
	if len(remote) != 2 {
		return nil, errors.New("the profile's remote option is not a host and a port")
	}
	port, err := strconv.Atoi(remote[1])
	if err != nil || port < 1 || 65535 < port {
		return nil, errors.New("the profile's remote port is invalid")
	}
	profile.serverName = remote[0]
	profile.port = port

	for _, name := range openVPNProfileBlocks {
		if _, ok := blocks[name]; !ok {
			return nil, fmt.Errorf("the profile lacks its <%s> block", name)
		}
	}
	profile.caPool, err = parseOpenVPNCA(blocks["ca"])
	if err != nil {
		return nil, err
	}
	profile.certificate, err = parseOpenVPNClientCertificate(blocks["cert"], blocks["key"])
	if err != nil {
		return nil, err
	}
	kc, wkc, err := proxy.ParseOpenVpnTlsCryptV2ClientKeyPem([]byte(blocks["tls-crypt-v2"]))
	if err != nil {
		return nil, errors.New("the profile's tls-crypt-v2 key does not parse")
	}
	if len(kc) != openVPNTLSCryptV2ClientKeySize {
		return nil, errors.New("the profile's tls-crypt-v2 client key has the wrong size")
	}
	profile.kc = bytes.Clone(kc)
	profile.wkc = bytes.Clone(wkc)
	return profile, nil
}

func openVPNProfileBlock(name string) bool {
	for _, block := range openVPNProfileBlocks {
		if name == block {
			return true
		}
	}
	return false
}

// openVPNOptionName bounds an unknown option's name for an error: letters,
// digits and dashes, 32 at most.
func openVPNOptionName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if b.Len() == 32 {
			break
		}
		if r == '-' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('?')
		}
	}
	return b.String()
}

// parseOpenVPNCA reads the profile's one CA certificate.
func parseOpenVPNCA(text string) (*x509.CertPool, error) {
	block, rest := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("the profile's <ca> is not one PEM certificate")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !certificate.IsCA {
		return nil, errors.New("the profile's <ca> is not a CA certificate")
	}
	pool := x509.NewCertPool()
	pool.AddCert(certificate)
	return pool, nil
}

// parseOpenVPNClientCertificate reads the profile's client certificate and
// key: ECDSA P-256, for client authentication, as the issuer makes them.
func parseOpenVPNClientCertificate(certificateText string, keyText string) (tls.Certificate, error) {
	certificate, err := tls.X509KeyPair([]byte(certificateText), []byte(keyText))
	if err != nil {
		return tls.Certificate{}, errors.New("the profile's <cert> and <key> are not a certificate and its key")
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		return tls.Certificate{}, errors.New("the profile's <cert> does not parse")
	}
	if publicKey, ok := leaf.PublicKey.(*ecdsa.PublicKey); !ok || publicKey.Curve != elliptic.P256() {
		return tls.Certificate{}, errors.New("the profile's client certificate is not ECDSA P-256")
	}
	clientAuth := false
	for _, usage := range leaf.ExtKeyUsage {
		clientAuth = clientAuth || usage == x509.ExtKeyUsageClientAuth
	}
	if !clientAuth {
		return tls.Certificate{}, errors.New("the profile's client certificate is not for client authentication")
	}
	certificate.Leaf = leaf
	return certificate, nil
}

// parseIssuedOpenVPNProfile reads the profile the api issued on the transport
// and holds its separate fields, which router UIs take one by one, to the
// .ovpn file it also returned.
func parseIssuedOpenVPNProfile(issued *openVPNProfileResult, transport string) (*openVPNProfile, error) {
	label := openVPNTransportLabel(transport)
	if issued == nil || issued.Ovpn == "" {
		return nil, fmt.Errorf("the api returned no %s profile file", label)
	}
	profile, err := parseOpenVPNProfile(issued.Ovpn)
	if err != nil {
		return nil, fmt.Errorf("%s profile: %w", label, err)
	}
	mismatch := func(field string) error {
		return fmt.Errorf("%s profile: its %s field differs from its .ovpn file", label, field)
	}
	switch {
	case issued.Transport != transport || profile.transport != transport:
		return nil, mismatch("transport")
	case issued.ServerName != profile.serverName:
		return nil, mismatch("server_name")
	case issued.Port != profile.port:
		return nil, mismatch("port")
	case issued.VerifyX509Name != proxy.OpenVpnServerName:
		return nil, fmt.Errorf("%s profile: verify_x509_name is not %s", label, proxy.OpenVpnServerName)
	case issued.DataCipher != proxy.OpenVpnDataCipher:
		return nil, fmt.Errorf("%s profile: data_cipher is not %s", label, proxy.OpenVpnDataCipher)
	case issued.TLSVersionMin != "1.3":
		return nil, fmt.Errorf("%s profile: tls_version_min is not 1.3", label)
	}
	for _, field := range []struct{ name, value, block string }{
		{"ca_cert", issued.CACert, "ca"},
		{"client_cert", issued.ClientCert, "cert"},
		{"client_key", issued.ClientKey, "key"},
		{"tls_crypt_v2_key", issued.TLSCryptV2Key, "tls-crypt-v2"},
	} {
		inline := "<" + field.block + ">\n" + strings.TrimSpace(field.value) + "\n</" + field.block + ">"
		if field.value == "" || !strings.Contains(strings.ReplaceAll(issued.Ovpn, "\r\n", "\n"), inline) {
			return nil, mismatch(field.name)
		}
	}
	return profile, nil
}

// openVPNPush is what the server pushed, held strictly to the push the bridge
// sends to this client (proxy repo openvpn_session.go, ovpnPushReply): any
// other option, compression or a cipher above all, refuses the session.
type openVPNPush struct {
	address      netip.Addr
	gateway      netip.Addr
	prefixBits   int
	dns          []netip.Addr
	peerID       uint32
	pingInterval time.Duration
	pingRestart  time.Duration
	mtu          int
	ccExit       bool
}

// parseOpenVPNPush reads a PUSH_REPLY.
func parseOpenVPNPush(message string) (*openVPNPush, error) {
	body, ok := strings.CutPrefix(message, "PUSH_REPLY,")
	if !ok {
		return nil, errors.New("the server's push is not a PUSH_REPLY")
	}
	push := &openVPNPush{}
	seen := map[string]bool{}
	var dhcpDNS, dnsServers []netip.Addr
	tlsEKM := false
	for _, option := range strings.Split(body, ",") {
		fields := strings.Fields(option)
		if len(fields) == 0 {
			return nil, errors.New("the server pushed an empty option")
		}
		name, args := fields[0], fields[1:]
		if name != "dhcp-option" {
			if seen[name] {
				return nil, fmt.Errorf("the server pushed a second %s option", name)
			}
			seen[name] = true
		}
		var err error
		switch name {
		case "redirect-gateway":
			err = openVPNPushArgs(args, "def1")
		case "topology":
			err = openVPNPushArgs(args, "subnet")
		case "route-gateway":
			push.gateway, err = openVPNPushIPv4(args)
		case "ping":
			push.pingInterval, err = openVPNPushSeconds(args)
		case "ping-restart":
			push.pingRestart, err = openVPNPushSeconds(args)
		case "dhcp-option":
			if len(args) != 2 || args[0] != "DNS" {
				err = errors.New("not a DNS server")
			} else {
				var address netip.Addr
				address, err = openVPNPushIPv4(args[1:])
				dhcpDNS = append(dhcpDNS, address)
			}
		case "dns":
			if len(args) < 4 || args[0] != "server" || args[1] != "0" || args[2] != "address" {
				err = errors.New("not one DNS server entry")
				break
			}
			for _, arg := range args[3:] {
				address, parseErr := openVPNPushIPv4([]string{arg})
				if parseErr != nil {
					err = parseErr
					break
				}
				dnsServers = append(dnsServers, address)
			}
		case "ifconfig":
			if len(args) != 2 {
				err = errors.New("not an address and a mask")
				break
			}
			if push.address, err = openVPNPushIPv4(args[:1]); err == nil {
				push.prefixBits, err = openVPNPushMask(args[1])
			}
		case "peer-id":
			var peerID uint64
			if len(args) != 1 {
				err = errors.New("not one id")
			} else if peerID, err = strconv.ParseUint(args[0], 10, 32); err == nil && 0xfffffe < peerID {
				err = errors.New("out of range")
			}
			push.peerID = uint32(peerID)
		case "cipher":
			err = openVPNPushArgs(args, proxy.OpenVpnDataCipher)
		case "protocol-flags":
			for _, flag := range args {
				switch flag {
				case "cc-exit":
					push.ccExit = true
				case "tls-ekm":
					tlsEKM = true
				default:
					err = fmt.Errorf("unknown flag %s", openVPNOptionName(flag))
				}
			}
		case "key-derivation":
			err = openVPNPushArgs(args, "tls-ekm")
			tlsEKM = err == nil
		case "tun-mtu":
			if len(args) != 1 {
				err = errors.New("not one size")
			} else if push.mtu, err = strconv.Atoi(args[0]); err == nil && (push.mtu < 576 || 1500 < push.mtu) {
				err = errors.New("out of range")
			}
		default:
			return nil, fmt.Errorf("the server pushed an option outside the locked profile: %s", openVPNOptionName(name))
		}
		if err != nil {
			return nil, fmt.Errorf("the server's pushed %s option differs from the locked profile: %w", name, err)
		}
	}
	for _, name := range []string{"redirect-gateway", "topology", "route-gateway", "ping", "ping-restart", "ifconfig", "peer-id", "cipher", "tun-mtu"} {
		if !seen[name] {
			return nil, fmt.Errorf("the server's push lacks the %s option", name)
		}
	}
	if !tlsEKM {
		return nil, errors.New("the server's push does not derive the data keys with tls-ekm")
	}
	if !push.ccExit {
		return nil, errors.New("the server's push does not take the client's exit on the control channel (cc-exit)")
	}
	if len(dhcpDNS) == 0 {
		return nil, errors.New("the server's push has no DNS server")
	}
	if 0 < len(dnsServers) && dnsServers[0] != dhcpDNS[0] {
		return nil, errors.New("the server's dns and dhcp-option DNS servers differ")
	}
	push.dns = dhcpDNS
	subnet := netip.PrefixFrom(push.address, push.prefixBits).Masked()
	if !subnet.Contains(push.gateway) || push.gateway == push.address {
		return nil, errors.New("the server's route-gateway is not another address of the tunnel's subnet")
	}
	if push.pingRestart <= push.pingInterval {
		return nil, errors.New("the server's ping-restart is not longer than its ping")
	}
	return push, nil
}

func openVPNPushArgs(args []string, want ...string) error {
	if strings.Join(args, " ") != strings.Join(want, " ") {
		return errors.New("unexpected arguments")
	}
	return nil
}

func openVPNPushIPv4(args []string) (netip.Addr, error) {
	if len(args) != 1 {
		return netip.Addr{}, errors.New("not one address")
	}
	address, err := netip.ParseAddr(args[0])
	if err != nil || !address.Is4() || address.IsUnspecified() || address.IsMulticast() {
		return netip.Addr{}, errors.New("not an IPv4 address")
	}
	return address, nil
}

func openVPNPushSeconds(args []string) (time.Duration, error) {
	if len(args) != 1 {
		return 0, errors.New("not one number of seconds")
	}
	seconds, err := strconv.Atoi(args[0])
	if err != nil || seconds <= 0 || 3600 < seconds {
		return 0, errors.New("not a number of seconds")
	}
	return time.Duration(seconds) * time.Second, nil
}

// openVPNPushMask reads a dotted IPv4 mask as its prefix length.
func openVPNPushMask(text string) (int, error) {
	mask, err := netip.ParseAddr(text)
	if err != nil || !mask.Is4() {
		return 0, errors.New("not an IPv4 mask")
	}
	octets := mask.As4()
	ones, bits := net.IPMask(octets[:]).Size()
	if bits != 32 || ones < 8 || 30 < ones {
		return 0, errors.New("not a subnet mask of /8 to /30")
	}
	return ones, nil
}
