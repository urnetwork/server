//go:build !js

package sidecare2e

// alone_world_homes_test.go -- the address that each person of the journeys has at home. All of their programs run on one
// computer, and the server takes a day's sign-ups, sign-ins and card purchases by the caller's address: at one address the
// sixth person of a day is refused. Our ingress sets the caller's address on each request, and so does the journeys': the
// address of the home that the calling program was started in (URNETWORK_ALONE_HOME), or that a call of the tests' own came
// from.

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The variable that sdk/cgo/alone starts a program with: "<a>.<b>", each 1 to 254.
const aloneHomeEnv = "URNETWORK_ALONE_HOME="

// The header that our ingress sets, whatever the caller sent (server/session).
const aloneIngressAddressHeader = "X-UR-Forwarded-For"

// The TLS ingress's listener, whose connections come from their homes' addresses.
type aloneHomeListener struct {
	net.Listener
}

func (self *aloneHomeListener) Accept() (net.Conn, error) {
	conn, err := self.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &aloneHomeConn{Conn: conn}, nil
}

type aloneHomeConn struct {
	net.Conn
	once   sync.Once
	remote net.Addr
}

func (self *aloneHomeConn) RemoteAddr() net.Addr {
	self.once.Do(func() {
		self.remote = self.Conn.RemoteAddr()
		if peer, ok := self.remote.(*net.TCPAddr); ok {
			if own, ok := self.Conn.LocalAddr().(*net.TCPAddr); ok {
				if home, ok := aloneHomeOf("/proc", peer.AddrPort(), own.AddrPort()); ok {
					self.remote = net.TCPAddrFromAddrPort(netip.AddrPortFrom(home, uint16(peer.Port)))
				}
			}
		}
	})
	return self.remote
}

// Sets the caller's address on a request that came over listener, as our ingress does.
func setAloneHomeAddress(listener net.Listener, request *http.Request) {
	if _, ok := listener.(*aloneHomeListener); ok {
		request.Header.Set(aloneIngressAddressHeader, request.RemoteAddr)
	}
}

// The home of what called server from peer: a call of the tests' own comes from 127.<a>.<b>.1, and any other program has its home in
// its environment.
func aloneHomeOf(proc string, peer netip.AddrPort, server netip.AddrPort) (netip.Addr, bool) {
	address := peer.Addr().Unmap()
	if !address.Is4() || !address.IsLoopback() {
		return netip.Addr{}, false
	}
	if from := address.As4(); from[1] != 0 || from[2] != 0 {
		return aloneHomeAddress(fmt.Sprintf("%d.%d", from[1], from[2]))
	}
	inode, ok := aloneSocketInode(proc, netip.AddrPortFrom(address, peer.Port()), netip.AddrPortFrom(server.Addr().Unmap(), server.Port()))
	if !ok {
		return netip.Addr{}, false
	}
	sockets, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "fd", "*"))
	for _, socket := range sockets {
		if link, err := os.Readlink(socket); err != nil || link != "socket:["+inode+"]" {
			continue
		}
		environ, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(socket)), "environ"))
		if err != nil {
			continue
		}
		for _, variable := range strings.Split(string(environ), "\x00") {
			if home, ok := strings.CutPrefix(variable, aloneHomeEnv); ok {
				return aloneHomeAddress(home)
			}
		}
	}
	return netip.Addr{}, false
}

// A home's address, each in a /24 of its own.
func aloneHomeAddress(home string) (netip.Addr, bool) {
	address, err := netip.ParseAddr("10." + home + ".1")
	return address, err == nil
}

// The inode of the socket whose own end is at address and whose other end is at to. The system gives a port to several
// connections at once where they go to different servers, so the own end alone names another program now and then: its person
// then signed up at one home and entered the code at another, for which the server ends their password (decideAuthVerify).
func aloneSocketInode(proc string, address netip.AddrPort, to netip.AddrPort) (string, bool) {
	if !to.Addr().Is4() {
		return "", false
	}
	end := func(address netip.AddrPort) string {
		bytes := address.Addr().As4()
		slices.Reverse(bytes[:])
		return fmt.Sprintf("%s:%04X", strings.ToUpper(hex.EncodeToString(bytes[:])), address.Port())
	}
	for name, mapped := range map[string]string{"tcp": "", "tcp6": "0000000000000000FFFF0000"} {
		own, other := mapped+end(address), mapped+end(to)
		table, err := os.ReadFile(filepath.Join(proc, "net", name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(table), "\n") {
			// sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode
			if fields := strings.Fields(line); 9 < len(fields) && fields[1] == own && fields[2] == other && fields[9] != "0" {
				return fields[9], true
			}
		}
	}
	return "", false
}

func TestAloneHomeOfACaller(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	homes := &aloneHomeListener{Listener: listener}
	t.Cleanup(func() { homes.Close() })
	addressOf := func(dialer *net.Dialer) string {
		t.Helper()
		called, err := dialer.Dial("tcp4", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer called.Close()
		conn, err := homes.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		request := &http.Request{Header: http.Header{aloneIngressAddressHeader: {"192.0.2.1:9"}}, RemoteAddr: conn.RemoteAddr().String()}
		setAloneHomeAddress(homes, request)
		if set := request.Header.Values(aloneIngressAddressHeader); len(set) != 1 || set[0] != request.RemoteAddr {
			t.Fatalf("the ingress takes the address %q that a caller sends", set)
		}
		host, port, err := net.SplitHostPort(request.RemoteAddr)
		if err != nil || port != strconv.Itoa(called.LocalAddr().(*net.TCPAddr).Port) {
			t.Fatalf("%q is no address of the caller: %v", request.RemoteAddr, err)
		}
		return host
	}
	if address := addressOf(&net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 7, 9, 1)}}); address != "10.7.9.1" {
		t.Errorf("a call from 127.7.9.1 has the home %s", address)
	}
	// this process was started in no home
	if address := addressOf(&net.Dialer{}); address != "127.0.0.1" {
		t.Errorf("a program without a home comes from %s", address)
	}

	proc := t.TempDir()
	write := func(path string, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(proc, path)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("net/tcp", "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"+
		"   0: 0100007F:20FB 0100007F:C350 01 00000000:00000000 00:00000000 00000000  1000        0 41 1\n"+
		// the same port of another program, which goes to another server
		"   1: 0100007F:C350 0100007F:1538 01 00000000:00000000 00:00000000 00000000  1000        0 43 1\n"+
		"   2: 0100007F:C350 0100007F:20FB 01 00000000:00000000 00:00000000 00000000  1000        0 42 1\n")
	write("70/environ", "HOME=/tmp\x00URNETWORK_ALONE_HOME=3.4\x00")
	write("71/environ", "HOME=/tmp\x00URNETWORK_ALONE_HOME=5.6\x00")
	write("72/environ", "HOME=/tmp\x00URNETWORK_ALONE_HOME=7.8\x00")
	for pid, inode := range map[string]string{"70": "41", "71": "42", "72": "43"} {
		if err := os.MkdirAll(filepath.Join(proc, pid, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("socket:["+inode+"]", filepath.Join(proc, pid, "fd", "5")); err != nil {
			t.Fatal(err)
		}
	}
	server := netip.MustParseAddrPort("127.0.0.1:8443")
	if home, ok := aloneHomeOf(proc, netip.MustParseAddrPort("127.0.0.1:50000"), server); !ok || home.String() != "10.5.6.1" {
		t.Errorf("the program that called has the home %s", home)
	}
	if home, ok := aloneHomeOf(proc, netip.MustParseAddrPort("127.0.0.1:50001"), server); ok {
		t.Errorf("a socket that nobody has comes from %s", home)
	}
}
