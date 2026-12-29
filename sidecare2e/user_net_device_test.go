//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NET-1 as Dana drives it (INTEGRATION.md section 11): her server, her laptop and her phone find each other by name at
// addresses of her network's own block, on hosted, on her NAS's store and as islands she pairs.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Dana's server: a web page and an SSH login on loopback, which only her devices reach.
type net1Server struct {
	page string
	// the download stops halfway until it is let go
	half     chan struct{}
	release  chan struct{}
	download []byte

	webPort int
	sshPort int
	keyPath string
}

// Starts the server's web page and its sshd, whose one login is the key Dana keeps on her laptop.
func startNet1Server(ctx context.Context, t testing.TB, page string) *net1Server {
	t.Helper()
	self := &net1Server{page: page, half: make(chan struct{}), release: make(chan struct{}), download: make([]byte, 2*1024*1024)}
	if _, err := rand.Read(self.download); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	self.webPort = listener.Addr().(*net.TCPAddr).Port
	routes := http.NewServeMux()
	routes.HandleFunc("GET /{$}", func(response http.ResponseWriter, request *http.Request) { io.WriteString(response, self.page) })
	routes.HandleFunc("GET /download", func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Length", strconv.Itoa(len(self.download)))
		response.Write(self.download[:len(self.download)/2])
		response.(http.Flusher).Flush()
		close(self.half)
		select {
		case <-self.release:
			response.Write(self.download[len(self.download)/2:])
		case <-request.Context().Done():
		}
	})
	web := &http.Server{Handler: routes, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- web.Serve(listener) }()
	t.Cleanup(func() {
		web.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the server's web page ended: %v", err)
		}
	})
	self.startSsh(ctx, t)
	return self
}

// The machine's own OpenSSH server, as the test's user.
func (self *net1Server) startSsh(ctx context.Context, t testing.TB) {
	t.Helper()
	dir := t.TempDir()
	key := func(name string) (string, ssh.PublicKey) {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := ssh.MarshalPrivateKey(private, "")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		sshPublic, err := ssh.NewPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		return path, sshPublic
	}
	hostKeyPath, hostKey := key("host")
	keyPath, loginKey := key("dana")
	self.keyPath, self.sshPort = keyPath, userNetFreePort(t)
	write := func(name string, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	authorized := write("authorized_keys", string(ssh.MarshalAuthorizedKey(loginKey)))
	write("known_hosts", "server "+string(ssh.MarshalAuthorizedKey(hostKey)))
	config := write("sshd_config", strings.Join([]string{
		"ListenAddress 127.0.0.1", "Port " + strconv.Itoa(self.sshPort), "HostKey " + hostKeyPath, "AuthorizedKeysFile " + authorized,
		"PidFile none", "UsePAM no", "StrictModes no", "PasswordAuthentication no", "KbdInteractiveAuthentication no", "",
	}, "\n"))
	program, err := exec.LookPath("sshd")
	if err != nil {
		program = "/usr/sbin/sshd"
	}
	log := &bytes.Buffer{}
	command := exec.CommandContext(context.WithoutCancel(ctx), program, "-D", "-e", "-f", config)
	command.Stdout, command.Stderr = log, log
	if err := command.Start(); err != nil {
		t.Fatalf("start the server's sshd: %v", err)
	}
	t.Cleanup(func() {
		command.Process.Signal(syscall.SIGTERM)
		command.Wait()
		if t.Failed() {
			t.Logf("the server's sshd: %s", log)
		}
	})
	if err := s5Wait(ctx, func() error {
		conn, err := dialUserNet(ctx, net.JoinHostPort("127.0.0.1", strconv.Itoa(self.sshPort)), time.Second)
		if err != nil {
			return err
		}
		conn.close()
		return nil
	}); err != nil {
		t.Fatalf("the server's sshd does not listen: %v", err)
	}
}

// `ssh server <command>` on the laptop, whose way to the server is address, and what the login printed.
func (self *net1Server) login(ctx context.Context, address string, words ...string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", err
	}
	arguments := append([]string{"-F", "none", "-i", self.keyPath, "-p", port, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "HostKeyAlias=server",
		"-o", "UserKnownHostsFile=" + filepath.Join(filepath.Dir(self.keyPath), "known_hosts"), host}, words...)
	output, err := exec.CommandContext(ctx, "ssh", arguments...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("ssh server: %w: %s", err, output)
	}
	return string(output), nil
}

// Waits until `ssh server echo <word>` on the laptop logs in and prints the word: a port just served answers once the
// server's own state holds it.
func (self *net1Server) awaitLogin(ctx context.Context, address string, word string) error {
	return s5Wait(ctx, func() error {
		printed, err := self.login(ctx, address, "echo", word)
		if err == nil && strings.TrimSpace(printed) != word {
			err = fmt.Errorf("the login printed %q", printed)
		}
		return err
	})
}

// The page at address, asked for as server's.
func (self *net1Server) open(ctx context.Context, address string, timeout time.Duration) error {
	openCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := self.get(openCtx, (&net.Dialer{}).DialContext, "http://"+address+"/")
	if err != nil {
		return err
	}
	if string(body) != self.page {
		return fmt.Errorf("the page has %d bytes that are not the server's", len(body))
	}
	return nil
}

// Fetches url from the server over dial.
func (self *net1Server) get(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error), url string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	request.Host = "server"
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err == nil && response.StatusCode != http.StatusOK {
		err = errors.New(response.Status)
	}
	return body, err
}

// Starts a download that stops halfway, runs meanwhile, lets the server go on and holds the bytes to the server's.
func (self *net1Server) downloadAcross(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error), url string,
	meanwhile func()) error {
	type result struct {
		body []byte
		err  error
	}
	got := make(chan *result, 1)
	go func() {
		body, err := self.get(ctx, dial, url)
		got <- &result{body: body, err: err}
	}()
	select {
	case <-self.half:
	case early := <-got:
		return fmt.Errorf("the download ended before its half: %d bytes, %w", len(early.body), early.err)
	case <-ctx.Done():
		return ctx.Err()
	}
	meanwhile()
	close(self.release)
	ended := <-got
	if ended.err != nil {
		return ended.err
	}
	if sha256.Sum256(ended.body) != sha256.Sum256(self.download) {
		return fmt.Errorf("the download's %d bytes are not the server's %d", len(ended.body), len(self.download))
	}
	return nil
}

// What `ur tun ip` and `ur bridge block` say of a device.
type net1Address struct {
	Block     netip.Prefix
	Draining  netip.Prefix
	Addresses []netip.Addr
}

var net1Line = regexp.MustCompile(`(?m)^\s*(block|draining|address|claimed)\s+([^\r\n]+?)\r?$`)

// What ur tun ip shows on a device.
func readNet1Address(ctx context.Context, native *userVariantNative) (*net1Address, error) {
	words, err := native.run(ctx, "tun", "ip")
	if err != nil {
		return nil, err
	}
	shown := &net1Address{}
	for _, fields := range net1Line.FindAllStringSubmatch(words, -1) {
		switch fields[1] {
		case "block":
			shown.Block, err = netip.ParsePrefix(fields[2])
		case "draining":
			shown.Draining, err = netip.ParsePrefix(fields[2])
		case "address":
			if strings.HasPrefix(fields[2], "none") {
				continue
			}
			for _, each := range strings.Split(fields[2], ", ") {
				address, parseErr := netip.ParseAddr(each)
				if parseErr != nil {
					return nil, fmt.Errorf("%q: %w", words, parseErr)
				}
				shown.Addresses = append(shown.Addresses, address)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%q: %w", words, err)
		}
	}
	return shown, nil
}

// Waits until ur tun ip shows what holds asks for.
func awaitNet1Address(ctx context.Context, t testing.TB, native *userVariantNative, what string, holds func(shown *net1Address) bool) *net1Address {
	t.Helper()
	var shown *net1Address
	if err := s5Wait(ctx, func() error {
		read, err := readNet1Address(ctx, native)
		if err != nil {
			return err
		}
		shown = read
		if !holds(read) {
			return fmt.Errorf("ur tun ip shows %+v", read)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: the %s: %v\n%s", what, native.Name, err, native.recentLogs())
	}
	return shown
}

// The address a Community device's id gives it in its network's block, counted from the first.
func net1Derived(t testing.TB, networkId, sidecarId sidecar.Id, block netip.Prefix, index int) netip.Addr {
	t.Helper()
	hostBits, err := sidecar.CommunityBridgeAddress(networkId, sidecarId, index)
	if err != nil {
		t.Fatal(err)
	}
	address := block.Addr().As4()
	binary.BigEndian.PutUint32(address[:], binary.BigEndian.Uint32(address[:])|hostBits)
	return netip.AddrFrom4(address)
}

// Whether address is one a device may hold: in its block's lower half, outside the services' /24.
func net1Holdable(block netip.Prefix, address netip.Addr) bool {
	octets := address.As4()
	return block.Contains(address) && octets[2] < 128 && octets[2] != 0 && octets[3] != 0 && octets[3] != 255
}

// The port of the server's address that leads to its SSH server: 22 is its daemon's own.
const net1LoginPort = 2222

// The address both devices ask for, by its last two octets.
const net1Chosen = 0x032a

// The server claims an address, and the laptop another. On hosted each may choose one: both ask for the same at once,
// and the log's first holds it. On Community a device takes the one its id gives, and no other is its to take.
func claimNet1(ctx context.Context, t testing.TB, world *userVariantWorld, networkId sidecar.Id, devices ...*userVariantNative) map[string]netip.Addr {
	t.Helper()
	block := awaitNet1Address(ctx, t, devices[0], "the network's block", func(shown *net1Address) bool { return shown.Block.IsValid() }).Block
	for _, native := range devices[1:] {
		awaitNet1Address(ctx, t, native, "the same block", func(shown *net1Address) bool { return shown.Block == block })
	}
	if block.Bits() != 16 || !netip.MustParsePrefix("100.64.0.0/10").Overlaps(block) {
		t.Fatalf("the block %s is no /16 of the carriers' range", block)
	}
	held := map[string]netip.Addr{}
	claim := func(native *userVariantNative, address netip.Addr) error {
		words, err := native.run(ctx, "tun", "ip", address.String())
		if err != nil {
			return fmt.Errorf("%w: %s", err, words)
		}
		if !strings.Contains(words, "claimed    "+address.String()+"\n") || !strings.Contains(words, "web pages that you open on this computer may see this address") {
			return fmt.Errorf("the claim says %q", words)
		}
		return nil
	}
	if world.Settings.Variant == userVariantHosted {
		chosen := net1AddressAt(block, net1Chosen)
		answers := make([]error, len(devices))
		done := make(chan struct{})
		for index, native := range devices {
			go func() {
				answers[index] = claim(native, chosen)
				done <- struct{}{}
			}()
		}
		for range devices {
			<-done
		}
		for index, native := range devices {
			if answers[index] == nil {
				if len(held) != 0 {
					t.Fatalf("two devices hold %s", chosen)
				}
				held[native.Name] = chosen
			} else if !strings.Contains(answers[index].Error(), sidecar.ErrBridgeAddressTaken.Error()) {
				t.Fatalf("the %s's claim of an address two asked for: %v", native.Name, answers[index])
			}
		}
		if len(held) != 1 {
			t.Fatalf("of two claims of one address %d hold: %v", len(held), answers)
		}
		for index, native := range devices {
			if held[native.Name].IsValid() {
				continue
			}
			next := net1AddressAt(block, uint16(0x0410+index))
			if err := claim(native, next); err != nil {
				t.Fatalf("the %s claims an address of its own: %v\n%s", native.Name, err, native.recentLogs())
			}
			held[native.Name] = next
		}
	} else {
		for _, native := range devices {
			derived := net1Derived(t, networkId, native.Binding.SidecarId, block, 0)
			if err := claim(native, net1AddressAt(block, net1Chosen)); err == nil || !strings.Contains(err.Error(), sidecar.ErrBridgeAddressNotDerived.Error()) {
				t.Fatalf("the %s took an address that is not its id's: %v", native.Name, err)
			}
			if err := claim(native, derived); err != nil {
				t.Fatalf("the %s claims its own address: %v\n%s", native.Name, err, native.recentLogs())
			}
			held[native.Name] = derived
		}
	}
	for _, native := range devices {
		awaitNet1Address(ctx, t, native, "one address each", func(shown *net1Address) bool {
			return slices.Equal(shown.Addresses, []netip.Addr{held[native.Name]}) && net1Holdable(block, held[native.Name])
		})
	}
	return held
}

// `ur bridge block cycle` with Dana's yes.
func cycleNet1(ctx context.Context, t testing.TB, native *userVariantNative) (string, error) {
	t.Helper()
	terminal := native.Terminal(ctx, t, "bridge", "block", "cycle")
	terminal.Await("Every address in the block in force changes.")
	terminal.Answer("yes")
	return terminal.End()
}

// NET-1, stack leg: one address a device, by its name, wherever it is.
func TestE2eUserNet1(t *testing.T) {
	run := newUserVariantRun(t, "NET-1", userVariantHosted, userVariantStore, userVariantIsland)
	closing := newCaseClose(t, "NET-1", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Phone, settings.Laptop = run.Variant != userVariantIsland, true
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("NET-1"))
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		server := world.AddNative(ctx, t, "server")
		if run.Variant == userVariantIsland {
			runNet1Islands(ctx, t, world, closing, run, server)
		} else {
			runNet1Shared(ctx, t, world, closing, run, server)
		}
	})
	run.Complete()
}

// Accounts for what each other device of the networks was still sending gone, with which no contract is made any more:
// each sequence gives up after its 30 seconds. A device holds up to three to another, for what it asks, what it answers
// and its session's own controls, and the one that opens the session's handshake needs it for a second 30 seconds, so
// four from each. The bound is each sender's, as START-4's is: a Team has more devices than four. The same goes for each
// window of gone's: its links to other devices run over clients of their own, which end with it, and the device at a
// link's other end may still have an answer for one. Call it while gone stands: api then still holds those clients.
func expectUserNetUnsent(ctx context.Context, t testing.TB, closing *caseClose, who string, gone *userVariantNative, networkIds ...server.Id) {
	t.Helper()
	const sequenceEnds = 4
	goneId := server.Id(gone.Binding.ClientId)
	windowIds, err := worldActiveWindowClientIds(ctx, goneId)
	if err != nil {
		t.Fatalf("which windows %s has: %v", who, err)
	}
	senders := []string{}
	for _, networkId := range networkIds {
		clientIds, err := worldNetworkActiveClientIds(ctx, networkId)
		if err != nil {
			t.Fatalf("who may still have something to send %s: %v", who, err)
		}
		for clientId := range clientIds {
			if clientId != goneId && !slices.Contains(windowIds, clientId) {
				senders = append(senders, clientId.String())
			}
		}
	}
	if len(senders) == 0 {
		t.Fatalf("no other device could have something to send %s", who)
	}
	slices.Sort(senders)
	for _, sender := range senders {
		for _, clientId := range append([]server.Id{goneId}, windowIds...) {
			to := who
			if clientId != goneId {
				to = "a window of " + who
			}
			if err := closing.Surprises().Expect("the device "+sender+" still had something to send "+to, sidecartest.CaseSurpriseError,
				`\[s\]`+sender+`->\[\]\.\.\.`+clientId.String()+` s\([0-9a-f-]+\) exit could not create contract\.$`, 0, sequenceEnds); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Hosted's and the store's: one network, whose devices share a log.
func runNet1Shared(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose, run *userVariantRun, server *userVariantNative) {
	t.Helper()
	laptop, networkId, settings := world.Laptop, sidecar.Id(world.Network.NetworkId), defaultUserNetSettings()
	page := world.World.T3().Net().Capture().CanaryText("net1 page")
	served := startNet1Server(ctx, t, page)
	reader := world.Phone.app.Core().ConfigFollower().Client()
	hearUserNetLog(ctx, t, closing, reader)
	for _, native := range []*userVariantNative{server, laptop} {
		world.NameDevice(ctx, t, native.Binding.SidecarId, native.Name)
		hearUserNetLog(ctx, t, closing, reader)
	}

	// 2. Each device's address, before anything is served.
	var fault *userVariantFaultRun
	if run.Chaos {
		disturbed := userVariantFault{Device: laptop.Name, Count: 1}
		if run.Seed%2 == 1 {
			disturbed.Status = 503
		}
		fault = world.Ingress.AddFault(disturbed)
	}
	held := claimNet1(ctx, t, world, networkId, server, laptop)
	claims := net1Claims(ctx, t, world, held, server, laptop)
	for _, native := range []*userVariantNative{server, laptop} {
		listing := awaitUserNetListing(ctx, t, native, []string{
			"  name       " + held["server"].String() + " server", "  name       " + held["laptop"].String() + " laptop",
			"  address    " + held[native.Name].String() + "\n",
		})
		showUserNet(closing, native.Name, "bridge", listing, "  address    "+held[native.Name].String())
	}
	session, endSession := openUserBot3LaptopMcp(ctx, t, laptop.s5NativeUr)
	defer endSession()
	list := listUserNetMcp(ctx, t, session)
	names := map[string]string{}
	for _, name := range list.Names {
		names[name.Name] = name.Address
	}
	if !slices.Equal(list.Addresses, []string{held["laptop"].String()}) || names["server"] != held["server"].String() || names["laptop"] != held["laptop"].String() {
		t.Fatalf("the laptop's agent sees another network than `ur bridge`: %+v", list)
	}

	// 1. The server's page and its login, which the laptop reaches by the server's name.
	// Port 22 of a device's address is its daemon's own, for ur ssh, so the machine's SSH server is served on another.
	if words, err := server.run(ctx, "bridge", "expose", fmt.Sprintf(":22=127.0.0.1:%d", served.sshPort)); err == nil ||
		strings.Contains(words, "exposed ") || !strings.Contains(err.Error()+words, "port 22 of this device's address is its daemon's own") {
		t.Fatalf("serve the daemon's own port: %v %q", err, words)
	}
	for port, local := range map[int]int{80: served.webPort, net1LoginPort: served.sshPort} {
		words, err := server.run(ctx, "bridge", "expose", fmt.Sprintf(":%d=127.0.0.1:%d", port, local))
		if err != nil || !strings.Contains(words, fmt.Sprintf("exposed    %s:%d, rule ", held["server"], port)) {
			t.Fatalf("serve port %d: %v %q\n%s", port, err, words, server.recentLogs())
		}
	}
	forward := func(port int) string {
		t.Helper()
		local := userNetFreePort(t)
		words := ""
		if err := s5Wait(ctx, func() error {
			shown, err := laptop.run(ctx, "bridge", "forward", fmt.Sprintf("server:%d:127.0.0.1:%d", port, local))
			words = shown
			return err
		}); err != nil {
			t.Fatalf("reach the server's port %d by its name: %v\n%s", port, err, laptop.recentLogs())
		}
		if forward := readUserNetForward(t, words); forward.Target != server.Binding.SidecarId.String() || forward.Exposure != "loopback only" {
			t.Fatalf("the way to the server is another: %q", words)
		}
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(local))
	}
	opens := func(address string, what string) {
		t.Helper()
		if err := s5Wait(ctx, func() error { return served.open(ctx, address, settings.DialTimeout) }); err != nil {
			t.Fatalf("%s: %v\n%s", what, err, server.recentLogs())
		}
	}
	web, login := forward(80), forward(net1LoginPort)
	opens(web, "the laptop opens the server's page")
	showUserNet(closing, laptop.Name, "the server's page", page, page)
	word := world.World.T3().Net().Capture().CanaryText("net1 login")
	if err := served.awaitLogin(ctx, login, word); err != nil {
		t.Fatalf("log in to the server: %v\n%s\n%s", err, laptop.recentLogs(), server.recentLogs())
	}
	showUserNet(closing, laptop.Name, "ssh server", word, word)

	// With no policy her devices reach each other's programs, which the network says of itself (owner decision 120), and
	// never a port the daemon there holds itself.
	back := func(port int) string {
		t.Helper()
		local := userNetFreePort(t)
		if words, err := server.run(ctx, "bridge", "forward", fmt.Sprintf("laptop:%d:127.0.0.1:%d", port, local)); err != nil {
			t.Fatalf("forward the laptop's port %d: %v %q\n%s", port, err, words, server.recentLogs())
		}
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(local))
	}
	opens(back(served.webPort), "the server opens a program of the laptop's")
	daemonPort := netip.MustParseAddrPort(web).Port()
	if err := served.open(ctx, back(int(daemonPort)), settings.DialTimeout); err == nil {
		t.Errorf("the laptop's daemon answers the server on port %d, which is its own", daemonPort)
	}

	// Also: the laptop leaves its network in the middle of a download and joins another.
	if err := served.downloadAcross(ctx, (&net.Dialer{}).DialContext, "http://"+web+"/download", func() {
		// every connection it has ends, and it opens new ones from its next network
		world.Ingress.SetOffline(laptop.Name, true)
		world.Ingress.SetOffline(laptop.Name, false)
	}); err != nil {
		t.Fatalf("a download across a change of network: %v\n%s", err, laptop.recentLogs())
	}

	// The server sleeps and wakes at the address it had.
	expectUserNetUnsent(ctx, t, closing, "the server while it slept", server, world.Network.NetworkId)
	server.Stop()
	if err := served.open(ctx, web, settings.DialTimeout); err == nil {
		t.Fatal("a server that sleeps answers")
	}
	server.Start(ctx, t)
	awaitNet1Address(ctx, t, server, "after its sleep", func(shown *net1Address) bool {
		return slices.Equal(shown.Addresses, []netip.Addr{held["server"]})
	})
	opens(web, "the page after the server's sleep")

	// The block changes: both answer while the old one drains. A Community network's block is its id's, for good.
	if words, err := cycleNet1(ctx, t, laptop); run.Variant != userVariantHosted {
		if err == nil || !strings.Contains(words, sidecar.ErrBridgeBlockCommunity.Error()) {
			t.Fatalf("a Community network's block was cycled: %v %q", err, words)
		}
	} else {
		if err != nil {
			t.Fatalf("cycle the block: %v %q\n%s", err, words, laptop.recentLogs())
		}
		before, _ := held["server"].Prefix(16)
		moved := awaitNet1Address(ctx, t, server, "the new block", func(shown *net1Address) bool {
			return shown.Draining == before && len(shown.Addresses) == 2
		})
		next := net1AddressAt(moved.Block, uint16(held["server"].As4()[2])<<8|uint16(held["server"].As4()[3]))
		if moved.Block == before || !slices.Contains(moved.Addresses, next) || !slices.Contains(moved.Addresses, held["server"]) {
			t.Fatalf("while the old block drains the server has %+v, not %s and %s", moved, held["server"], next)
		}
		awaitUserNetListing(ctx, t, laptop, []string{"  draining   " + before.String(), "  name       " + next.String() + " server"})
		web = forward(80)
		opens(web, "the page at the server's new address")
	}

	// A device joins, and leaves with its name and its address.
	tablet := world.AddNative(ctx, t, "tablet")
	hearUserNetLog(ctx, t, closing, reader)
	world.NameDevice(ctx, t, tablet.Binding.SidecarId, tablet.Name)
	hearUserNetLog(ctx, t, closing, reader)
	block := awaitNet1Address(ctx, t, tablet, "a device that joins", func(shown *net1Address) bool { return shown.Block.IsValid() && len(shown.Addresses) == 0 }).Block
	joined := net1AddressAt(block, 0x0533)
	if run.Variant != userVariantHosted {
		joined = net1Derived(t, networkId, tablet.Binding.SidecarId, block, 0)
	}
	if words, err := tablet.run(ctx, "tun", "ip", joined.String()); err != nil {
		t.Fatalf("the tablet claims an address: %v %q", err, words)
	}
	awaitUserNetListing(ctx, t, laptop, []string{"  name       " + joined.String() + " tablet"})
	hearUserNetLog(ctx, t, closing, reader)
	expectUserNetUnsent(ctx, t, closing, "the tablet that left", tablet, world.Network.NetworkId)
	leaving := tablet.Terminal(ctx, t, "logout")
	leaving.Await("delete its keys for the network?")
	leaving.Answer("y")
	leaving.Finish()
	awaitUserNetListing(ctx, t, laptop, []string{" server"}, joined.String()+" tablet")
	opens(web, "the page once the tablet left")

	if fault != nil {
		acted := fault.Stop()
		if acted == 0 {
			t.Fatal("no call of the laptop's met the fault")
		}
		run.AddFaults(acted)
	}
	closeNet1(ctx, t, world, closing, claims, server, laptop, tablet)
}

// Who the network's log says claimed an address, in its order. The log's first claim of an address holds it, so where two
// devices asked for one the holder's is first, and the other's stands behind it only if it was already on its way.
func net1Claims(ctx context.Context, t testing.TB, world *userVariantWorld, held map[string]netip.Addr, devices ...*userVariantNative) []string {
	t.Helper()
	client := world.Phone.app.Core().ConfigFollower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	claims := []string{}
	for _, each := range client.BridgeEntries(1, client.Pin().GetVersion()) {
		entry, signed := &bridge.AuthEntry{}, &bridge.Signed{}
		if err := proto.Unmarshal(each.EntryBytes, entry); err != nil {
			t.Fatalf("entry %d: %v", each.N, err)
		}
		if entry.GetKind() != bridge.AuthEntryKindStatement {
			continue
		}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			t.Fatalf("entry %d's statement: %v", each.N, err)
		}
		if bridge.SignedType(signed.GetType()) != bridge.SignedType_SIGNED_BRIDGE_ADDRESS {
			continue
		}
		index := slices.IndexFunc(devices, func(native *userVariantNative) bool {
			return bytes.Equal(native.Binding.SidecarId.Bytes(), signed.GetSignerId())
		})
		if index < 0 {
			t.Fatalf("entry %d claims an address for another device", each.N)
		}
		claims = append(claims, devices[index].Name)
	}
	first, second := devices[0].Name, devices[1].Name
	most := 1
	if world.Settings.Variant == userVariantHosted {
		most = 2
		if block, err := held[second].Prefix(16); err != nil {
			t.Fatal(err)
		} else if held[second] == net1AddressAt(block, net1Chosen) {
			first, second = second, first
		}
	}
	if others := len(claims) - 1; others < 1 || most < others || claims[0] != first || slices.Contains(claims[1:], first) {
		t.Fatalf("the log's claims are of %v: the %s's is first and the %s's one or at most %d after it", claims, first, second, most)
	}
	return claims
}

// Hands the close the network of NET-1, its devices and the addresses they claimed.
func closeNet1(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose, claimed []string, server, laptop, tablet *userVariantNative) {
	t.Helper()
	network := &caseNetwork{
		network: world.Network, client: world.Phone.app.Core().ConfigFollower().Client(),
		deviceNames: map[sidecar.Id]string{
			server.Binding.SidecarId: "server", laptop.Binding.SidecarId: "laptop", tablet.Binding.SidecarId: "tablet",
			world.Phone.app.Core().Identity().SidecarId: "phone",
		},
		reached: true,
	}
	claims := []string{}
	for _, name := range claimed {
		claims = append(claims, "bridge_address by "+name)
	}
	claims = append(claims, "bridge_map by server", "bridge_map by server")
	if world.Owner != nil {
		network.deviceNames[world.Owner.Sidecar().Identity().SidecarId] = "desktop"
		network.draws = map[string]int64{sidecar.QuotaMeterEvs: 1}
		network.statements = slices.Concat([]string{"sidecar_admit by desktop", "sidecar_admit by desktop", "sidecar_admit by desktop"}, claims,
			[]string{"sidecar_admit by desktop", "bridge_address by tablet", "sidecar_revoke by tablet"})
	} else {
		network.community = true
		network.deviceNames[world.Nas.Binding.SidecarId] = "nas"
		network.statements = slices.Concat([]string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "sidecar_admit by nas"}, claims,
			[]string{"sidecar_admit by nas", "bridge_address by tablet", "sidecar_revoke by tablet"})
	}
	closing.expect(network)
	closing.finish(ctx, t)
}

// Two islands of Dana's: each keeps its own log, and once she pairs them each routes the other's address.
func runNet1Islands(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose, run *userVariantRun, server *userVariantNative) {
	t.Helper()
	laptop, networkId := world.Laptop, sidecar.Id(world.Network.NetworkId)
	var fault *userVariantFaultRun
	if run.Chaos {
		disturbed := userVariantFault{Device: laptop.Name, Count: 1}
		if run.Seed%2 == 1 {
			disturbed.Status = 503
		}
		fault = world.Ingress.AddFault(disturbed)
	}
	// Both take the block their network's id gives, and an address by their own ids, with nobody to ask.
	held := claimNet1(ctx, t, world, networkId, server, laptop)
	if held["server"] == held["laptop"] {
		t.Fatalf("two islands hold %s", held["server"])
	}
	for _, native := range []*userVariantNative{server, laptop} {
		if words, err := cycleNet1(ctx, t, native); err == nil || !strings.Contains(words, sidecar.ErrBridgeBlockCommunity.Error()) {
			t.Fatalf("the %s's island cycled its block: %v %q", native.Name, err, words)
		}
	}

	// Dana pairs them, a terminal open on each: both show one number.
	for _, native := range []*userVariantNative{server, laptop} {
		opening := native.Terminal(ctx, t, "pair", "add")
		opening.Await("Open pairing on this device")
		opening.Answer("y")
		opening.Finish()
	}
	for native, peer := range map[*userVariantNative]*userVariantNative{server: laptop, laptop: server} {
		if err := s5Wait(ctx, func() error {
			words, err := native.run(ctx, "pair", "ls")
			if err == nil && !strings.Contains(words, peer.Binding.SidecarId.String()) {
				err = fmt.Errorf("ur pair ls does not list it: %q", words)
			}
			return err
		}); err != nil {
			t.Fatalf("the %s does not see the %s: %v\n%s", native.Name, peer.Name, err, native.recentLogs())
		}
	}
	const compare = "Does the other device show exactly this number?"
	pair := func(native, peer *userVariantNative) (*userVariantTerminal, string) {
		t.Helper()
		terminal := native.Terminal(ctx, t, "pair", "add", peer.Binding.SidecarId.String())
		terminal.Await("Pair this device with ")
		terminal.Answer("y")
		// ur sets the number's lines four spaces in
		return terminal, userVariantNumber(t, strings.ReplaceAll(terminal.Await(compare), "\n    ", "\n"))
	}
	offering, offered := pair(laptop, server)
	accepting, accepted := pair(server, laptop)
	if offered != accepted {
		t.Fatalf("the laptop shows %s and the server %s", offered, accepted)
	}
	offering.Answer("y")
	offering.Finish()
	accepting.Answer("y")
	accepting.Finish()

	// Each lists the other at the address it holds, and an agent there reads the same block.
	for native, peer := range map[*userVariantNative]*userVariantNative{server: laptop, laptop: server} {
		listing := awaitUserNetListing(ctx, t, native, []string{
			fmt.Sprintf("  paired     %s at %s\n", peer.Binding.SidecarId, held[peer.Name]), "  address    " + held[native.Name].String() + "\n",
		}, "meets ")
		showUserNet(closing, native.Name, "bridge", listing, "  paired     "+peer.Binding.SidecarId.String())
	}

	// The server sleeps and wakes with its address and its pairing.
	server.Stop()
	server.Start(ctx, t)
	awaitUserNetListing(ctx, t, server, []string{
		"  address    " + held["server"].String() + "\n", fmt.Sprintf("  paired     %s at %s\n", laptop.Binding.SidecarId, held["laptop"]),
	})

	// Dana ends the pairing: neither routes the other any longer.
	ending := laptop.Terminal(ctx, t, "pair", "rm", server.Binding.SidecarId.String())
	ending.Await("Unpair this device from ")
	ending.Answer("y")
	ending.Finish()
	for native, peer := range map[*userVariantNative]*userVariantNative{server: laptop, laptop: server} {
		awaitUserNetListing(ctx, t, native, []string{"  address    " + held[native.Name].String() + "\n"}, "paired     "+peer.Binding.SidecarId.String())
	}
	if fault != nil {
		acted := fault.Stop()
		if acted == 0 {
			t.Fatal("no call of the laptop's met the fault")
		}
		run.AddFaults(acted)
	}
	closing.keepsItsOwnStore(world.Network, []sidecar.Id{server.Binding.SidecarId, laptop.Binding.SidecarId})
	closing.leaveOut("each island's log is on its own computer alone, and the case reads it through that computer's `ur`",
		sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
	closing.leaveOut("an island files nothing with a service that counts", sidecartest.CaseCheckMoney)
	closing.settings.Privacy.NoCanaryReason = "Dana writes nothing here: two islands claim their addresses and are paired"
	closing.finish(ctx, t)
}
