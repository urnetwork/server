//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// S5's HTTP public audience after the native bridge's first use. A separate consented device approves through the
// member vault. A visitor verifies the issued leaf through tlsedge and reaches the native publish's private origin.
func TestE2eNativeCliPublicTlsWarmBridge(t *testing.T) {
	testE2eNativeCliPublicTls(t, true)
}

func testE2eNativeCliPublicTls(t *testing.T, initializeBridge bool) {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the native ur binary built with this fixture")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	// The native daemon's CT watcher and the platform's datagram carriers can dial without the HTTPS proxy.
	requireLoopbackOnly(t, "S5")

	e2eTestEnv().Run(t, func(t testing.TB) {
		table, err := sidecar.SidecarHostListV1()
		if err != nil {
			t.Fatal(err)
		}
		clientSettings := sidecar.DefaultSidecarSettings()
		if err := table.ApplyServiceUrls(clientSettings); err != nil {
			t.Fatal(err)
		}
		domain, err := url.Parse(clientSettings.ApiUrl)
		if err != nil || !strings.HasPrefix(domain.Host, "api.") {
			t.Fatalf("invalid api origin in the native host table: %q", clientSettings.ApiUrl)
		}
		worldSettings := DefaultWorldSettings()
		worldSettings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		worldSettings.Hosts.TlsEdgeRoot = clientSettings.UserRoot
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.T3.Domain = strings.TrimPrefix(domain.Host, "api.")
		worldSettings.T3.Sidecar.ApiOrigin = clientSettings.ApiUrl
		worldSettings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		worldSettings.T3.Sidecar.ServiceOriginFormat = "https://%s." + worldSettings.T3.Domain
		// Keep the blocks needed for a verified network's DNS-01 certificates, approval vault and TLS socket.
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets, WorldBlockTlsedge}
		// Base 1 includes the devices' implemented features. The world's generated config admits MXedge too.
		features := strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ")
		worldSettings.SidecarYamlLines = []string{
			"  auth_features:",
			"    api: [" + features + "]",
			"    evs: [" + features + "]",
			"    gkm: [" + features + "]",
			"    mxedge: [" + features + "]",
		}
		settings := defaultDnsCertsSettings()
		settings.NetworkCount = 1
		stack := newDnsCertsStackForWorld(t, settings, worldSettings)
		world := stack.World
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()

		network, err := world.AddNetwork(ctx, "native-tls", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldAgeNetwork(ctx, network.NetworkId, settings.NetworkAge); err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, false, settings.Tls); err != nil {
			t.Fatal(err)
		}
		// The approval vault reads the network's log from the platform, which keeps the log of a network on a compute plan
		// and never sees a Community network's (§48.11). The plan includes Pro.
		if tier := model.NetworkTierOf(ctx, network.NetworkId); tier != model.NetworkTierPro {
			t.Fatalf("wanted the Pro of the world's compute plan, got %s", tier)
		}
		owner := network.Owner()
		const host = "web"
		policy := `{"requests":[{
			"src":["autogroup:member"],
			"dst":["dns:web","sock:tls/443/web"],
			"allow":["publish","listen"],
			"maxExpiry":"168h",
			"approver":["autogroup:self"],
			"evidence":["device"]
		}]}`
		if _, err := world.SaveAclPolicy(ctx, network, owner, policy); err != nil {
			t.Fatal(err)
		}
		dns, err := owner.Sidecar().Dns()
		if err != nil {
			t.Fatal(err)
		}
		zone, err := dns.Zone(ctx)
		if err != nil || zone == nil || zone.Apex() == "" {
			t.Fatalf("the verified network's DNS zone: %v", err)
		}
		serverName := worldTlsServerName(host, zone.Apex())

		cli := startS5NativeUr(t, ctx, binary, world, clientSettings)
		defer cli.close()
		if err := cli.waitReady(ctx); err != nil {
			t.Fatalf("native ur daemon: %v", err)
		}
		binding := enrollS5NativeUr(t, ctx, cli, world, network)
		if binding.SidecarId == owner.Sidecar().Identity().SidecarId {
			t.Fatal("the publisher and the approver must be separate consented devices")
		}
		approver, vaultId, verifiedPin := s5VaultApprover(t, ctx, world, network, binding)
		if err := s5Wait(ctx, func() error { return cli.status(ctx, verifiedPin) }); err != nil {
			t.Fatalf("waiting for the native configured device at position %d: %v", verifiedPin, err)
		}
		if initializeBridge {
			// The ordinary bridge listing builds this network's backend and installs its outward-action approval gate.
			bridge, err := cli.run(ctx, "bridge")
			if err != nil || !strings.Contains(bridge, "ur bridge: network "+network.NetworkId.String()+" (") {
				t.Fatalf("listing the ready native bridge: %s (%v)", bridge, err)
			}
		}

		// This isolated cert API's standing is loaded lazily from Postgres, independently of the ACL follower.
		var standing sidecar.AbuseStanding
		if err := s5Wait(ctx, func() error {
			var loaded bool
			standing, loaded = stack.apiCertsAbuse.Standing(connect.Id(network.NetworkId))
			if !loaded {
				return errors.New("the certificate API has not loaded the network's standing")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !standing.Known() || standing == sidecar.AbuseStandingSuspended {
			t.Fatalf("certificate API sees network standing %q", standing)
		}

		originBody := "S5 private origin " + server.NewId().String()
		const originPath = "/private-origin"
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != originPath {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, originBody)
		}))
		defer origin.Close()
		publishArgs := []string{"bridge", "public-tls", host + ":" + strings.TrimPrefix(origin.URL, "http://"), "--audience=public", "--expires=24h"}
		started := time.Now()
		publishCtx, cancelPublish := context.WithCancel(ctx)
		waitCtx, cancelWait := context.WithCancelCause(ctx)
		publishDone := make(chan struct{})
		var publication string
		var publishErr error
		go func() {
			defer close(publishDone)
			publication, publishErr = cli.run(publishCtx, publishArgs...)
			if publishErr != nil {
				cancelWait(fmt.Errorf("native public-tls: %w", publishErr))
			}
		}()
		defer func() {
			cancelPublish()
			<-publishDone
			cancelWait(nil)
		}()
		var approvalId sidecar.Id
		var requestSha256 string
		if err := s5Wait(waitCtx, func() error {
			items, err := approver.Pending(waitCtx)
			if err != nil {
				return err
			}
			for _, item := range items {
				if item.LogId == vaultId && item.Render != nil && item.Render.Kind == sidecar.SidecarActionPublish &&
					item.Channel == protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE && slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove) &&
					slices.ContainsFunc(item.Render.Fields, func(field *sidecar.ApprovalRenderField) bool {
						return field.Name == "host" && field.Value == host
					}) {
					approvalId, requestSha256 = item.ApprovalId, item.RequestSha256
					return nil
				}
			}
			return errors.New("the native publish approval has not reached the owner's vault")
		}); err != nil {
			t.Fatal(err)
		}
		registeredSockets := model.NewSocketStore(nil, nil)
		socketName := []byte("tls/443/" + host)
		listenerNetworkId := connect.Id(binding.NetworkId)
		listeners, err := registeredSockets.ListListeners(waitCtx, listenerNetworkId, socketName)
		if err != nil || len(listeners) != 0 {
			t.Fatalf("before approval, %s has %d listener leases, want zero: %v", socketName, len(listeners), err)
		}
		t.Logf("before approval, %s has no listener leases", socketName)
		if err := approver.Decide(waitCtx, approvalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: requestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatal(errors.Join(err, context.Cause(waitCtx)))
		}
		order := awaitS5CertOrder(t, waitCtx, binding)
		if order.State != sidecar.TlsCertStateIssued {
			if _, err := dnsCertsKick(ctx, "tls_cert_orders"); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case <-publishDone:
			if publishErr != nil {
				t.Fatalf("native public-tls: %v", publishErr)
			}
		case <-ctx.Done():
			t.Fatalf("native public-tls timed out: %v (%s)", ctx.Err(), stack.DescribeCerts())
		}
		if !strings.Contains(publication, "approval pending: run ur approve "+approvalId.String()) ||
			!strings.Contains(publication, "published  https://"+serverName+"\n") ||
			!strings.Contains(publication, "audience   public\n") ||
			!strings.Contains(publication, sidecar.TlsPublishPassthrough) {
			t.Fatalf("native public-tls did not report the expected approval and publication: %s", publication)
		}
		var expires time.Time
		for _, line := range strings.Split(publication, "\n") {
			if text, ok := strings.CutPrefix(line, "expires    "); ok {
				expires, err = time.Parse(time.RFC3339, text)
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if expires.Before(started.Add(24*time.Hour-time.Second)) || expires.After(time.Now().Add(24*time.Hour)) || expires.After(started.Add(7*24*time.Hour)) {
			t.Fatalf("Community publish expiry %s is outside its requested and allowed lifetimes", expires)
		}
		issued, err := model.NewCertsStore(nil).GetCert(ctx, order.CertId)
		if err != nil || issued == nil || issued.State != sidecar.TlsCertStateIssued {
			t.Fatalf("the daemon's issued certificate row: %v", err)
		}
		leaf, err := dnsCertsVerifyChain(issued.Chain, stack.Pebble.Roots, []string{strings.TrimSuffix(zone.Apex(), "."), serverName}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		csr, err := x509.ParseCertificateRequest(issued.Csr)
		if err != nil || csr.CheckSignature() != nil || !bytes.Equal(csr.RawSubjectPublicKeyInfo, leaf.RawSubjectPublicKeyInfo) {
			t.Fatal("the issued leaf does not carry the native publisher's CSR key")
		}
		identifiers, err := sidecar.TlsIdentifierSetHash(csr.DNSNames)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sidecar.VerifyTlsKeyAttestation(issued.Attestation, binding.IdentityPublicKey, binding.NetworkId, binding.SidecarId,
			sha256.Sum256(leaf.RawSubjectPublicKeyInfo), identifiers); err != nil {
			t.Fatalf("the issued key is missing the native device's attestation: %v", err)
		}
		if err := s5Wait(ctx, func() error {
			listeners, err := registeredSockets.ListListeners(ctx, listenerNetworkId, socketName)
			if err != nil {
				return err
			}
			if len(listeners) != 1 {
				return fmt.Errorf("after approval, %s has %d listener leases, want one", socketName, len(listeners))
			}
			listener := listeners[0]
			if listener.Candidate.ListenerClientId != connect.Id(binding.ClientId) ||
				listener.SidecarId == nil || *listener.SidecarId != connect.Id(binding.SidecarId) {
				return errors.New("the approved listener does not match the native publisher's signed binding")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := s5Wait(ctx, func() error {
			return visitS5Origin(ctx, world, settings.Tls, stack.Pebble.Roots, serverName, leaf.Raw, originPath, originBody)
		}); err != nil {
			t.Fatal(err)
		}
		if output, err := cli.run(ctx, "bridge", "public-tls", "--stop", host); err != nil || !strings.Contains(output, "unpublished  "+host+"; its grant is revoked") {
			t.Fatalf("native public-tls stop: %s (%v)", output, err)
		}
		// The native stop closes the front and its socket before replying. Even a cached edge route cannot reach it.
		stopVisitCtx, cancelStopVisit := context.WithTimeout(ctx, settings.Tls.Timeout)
		defer cancelStopVisit()
		visitor, err := newS5TlsVisitor(stopVisitCtx, world, settings.Tls, stack.Pebble.Roots, serverName)
		if err != nil {
			t.Fatalf("reaching the TLS edge after stop: %v", err)
		}
		defer visitor.Close()
		err = visitor.HandshakeContext(stopVisitCtx)
		var remote *net.OpError
		if !errors.As(err, &remote) || remote.Op != "remote error" ||
			(remote.Err.Error() != "tls: internal error" && remote.Err.Error() != "tls: unrecognized name") {
			t.Fatalf("a fresh visitor must receive the edge's refusal alert after stop: %v", err)
		}
	})
}

type s5NativeUr struct {
	binary string
	dir    string
	// the platform's private way in, its CA file and ur's own options, "" and none where env has them
	proxy   string
	caPath  string
	options []string
	env     []string
	// the release of its ur as the binary names it, which its daemon takes no hello without; "" for this tree's
	version string
	// where the daemon's output is kept, "" for nowhere
	log string
	// the addresses the daemon's local services listen on, none for 127.0.0.1
	listen []string
	// the first port of those services, 0 for ur's own
	firstPort int
	// the daemon may not ask the kernel for its clock's state (startUserVariantClockGuarded)
	clockGuarded bool
	// the daemon logs each collection of its memory (userVariantSettings.CollectorTraced)
	collectorTraced bool
	// the line that ur may add under any command at a terminal, as the one about a network that needs a newer version
	// (owner decision 1264), which a case sets once it holds; "" for none
	stays   string
	process *os.Process
	done    chan struct{}
	stop    context.CancelFunc
	err     error
}

func (self *s5NativeUr) close() {
	self.stop()
	<-self.done
}

func (self *s5NativeUr) waitReady(ctx context.Context) error {
	readyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s5Wait(readyCtx, func() error { return self.status(readyCtx, 0) })
}

func (self *s5NativeUr) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, self.binary, args...)
	cmd.Env = self.env
	cmd.Dir = self.dir
	cmd.WaitDelay = 10 * time.Second
	return caseTyped(cmd)
}

func (self *s5NativeUr) run(ctx context.Context, args ...string) (string, error) {
	command := self.command(ctx, args...)
	output, err := command.CombinedOutput()
	casePrinted(command, string(output))
	if err != nil {
		return string(output), fmt.Errorf("%s: %w", strings.TrimSpace(string(output)), err)
	}
	return string(output), nil
}

func (self *s5NativeUr) status(ctx context.Context, pin uint64) error {
	select {
	case <-self.done:
		return fmt.Errorf("native ur daemon exited: %v", self.err)
	default:
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	client, err := sidecar.DialDaemon(callCtx, filepath.Join(self.dir, "ur", "s5.sock"), &sidecar.DaemonHello{
		UrLocal: 1, Version: cmp.Or(self.version, sidecar.Version), Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: self.dir,
	})
	if err != nil {
		return err
	}
	defer client.Close()
	reply := &struct {
		Networks []struct {
			Config    string `json:"config"`
			ConfigPin uint64 `json:"config_pin"`
			Reason    string `json:"config_reason"`
		} `json:"networks"`
	}{}
	if err := client.Call(callCtx, "status", struct{}{}, false, reply); err != nil {
		return err
	}
	if pin == 0 {
		return nil
	}
	if len(reply.Networks) != 1 || reply.Networks[0].Config != string(sidecar.SidecarConfigFollowerStanding) || reply.Networks[0].ConfigPin < pin {
		return fmt.Errorf("the native follower has not reached position %d: %+v", pin, reply.Networks)
	}
	return nil
}

func startS5NativeUr(t testing.TB, ctx context.Context, binary string, world *World, settings *sidecar.SidecarSettings, environment ...string) *s5NativeUr {
	t.Helper()
	return startS5NativeUrWithIngress(t, ctx, binary, world, settings, nil, environment...)
}

// A direct reader can dial the same private TLS ingress as the CLI's CONNECT proxy.
func startS5NativeUrWithIngress(t testing.TB, ctx context.Context, binary string, world *World, settings *sidecar.SidecarSettings, listener net.Listener, environment ...string) *s5NativeUr {
	t.Helper()
	return startS5NativeUrDaemon(t, ctx, binary, world, settings, listener, []string{"--ephemeral"}, environment...)
}

// The native daemon with ur daemon's options.
func startS5NativeUrDaemon(t testing.TB, ctx context.Context, binary string, world *World, settings *sidecar.SidecarSettings, listener net.Listener, options []string, environment ...string) *s5NativeUr {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-s5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	proxy, caPath := startS5PlatformProxyWithIngress(t, world, settings, dir, listener)
	return runS5NativeUrDaemon(t, ctx, binary, dir, proxy, caPath, append([]string{"--listen=127.0.0.1"}, options...), environment...)
}

// Another computer of the world beside first's: a daemon with a directory and a loopback address of its own, behind the
// same ingress. Its local services take the same ports as first's.
func startS5NativeUrBeside(t testing.TB, ctx context.Context, first *s5NativeUr, environment ...string) *s5NativeUr {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-s5-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return runS5NativeUrDaemon(t, ctx, first.binary, dir, first.proxy, first.caPath, []string{"--listen=127.0.0.2"}, environment...)
}

func runS5NativeUrDaemon(t testing.TB, ctx context.Context, binary string, dir string, proxy string, caPath string, options []string, environment ...string) *s5NativeUr {
	t.Helper()
	cli := &s5NativeUr{binary: binary, dir: dir, proxy: proxy, caPath: caPath, options: options, env: []string{
		"PATH=" + os.Getenv("PATH"), "TMPDIR=" + dir, "UR_INSTANCE=s5",
		"XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir,
		"HTTPS_PROXY=" + proxy, connect.ExtraRootCAFileEnv + "=" + caPath,
	}}
	cli.env = append(cli.env, environment...)
	// before the directory goes
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the end of ur daemon's log:\n%s", s5LogEnd(cli.logPath()))
		}
	})
	cli.start(t, ctx)
	return cli
}

func (self *s5NativeUr) logPath() string {
	return filepath.Join(self.dir, "daemon.log")
}

// Starts the daemon in the computer's directory, again where close ended the one before.
func (self *s5NativeUr) start(t testing.TB, ctx context.Context) {
	t.Helper()
	daemonCtx, stop := context.WithCancel(ctx)
	daemon := self.command(daemonCtx, append([]string{"daemon"}, self.options...)...)
	daemon.Cancel = func() error { return daemon.Process.Signal(os.Interrupt) }
	log, err := os.OpenFile(self.logPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	defer log.Close()
	daemon.Stdout, daemon.Stderr = log, log
	if err := daemon.Start(); err != nil {
		stop()
		t.Fatal(err)
	}
	done := make(chan struct{})
	self.stop, self.process, self.done, self.err = stop, daemon.Process, done, nil
	go func() {
		self.err = daemon.Wait()
		close(done)
	}()
}

// The last 64 KiB of the file at path.
func s5LogEnd(path string) string {
	const maxByteCount = 64 << 10
	text, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	return string(text[max(0, len(text)-maxByteCount):])
}

func enrollS5NativeUr(t testing.TB, ctx context.Context, cli *s5NativeUr, world *World, network *WorldNetwork) *sidecar.SidecarIdentityBinding {
	t.Helper()
	name, _, ok := model.GetNetworkAdminUserAuth(ctx, network.NetworkId)
	if !ok {
		t.Fatal("the T3 network has no owner")
	}
	credential := "Bearer " + session.NewByJwt(network.NetworkId, network.OwnerUserId, name, false, false).Testing_Sign()
	return enrollS5NativeUrAs(t, ctx, cli, world, network, credential)
}

func enrollS5NativeUrAs(t testing.TB, ctx context.Context, cli *s5NativeUr, world *World, network *WorldNetwork, credential string) *sidecar.SidecarIdentityBinding {
	t.Helper()
	return connectS5NativeUr(t, ctx, cli, world, network, credential, "--ephemeral")
}

// Enrolls the native daemon with a one-use key that credential mints, and ur connect's options.
func connectS5NativeUr(t testing.TB, ctx context.Context, cli *s5NativeUr, world *World, network *WorldNetwork, credential string, options ...string) *sidecar.SidecarIdentityBinding {
	t.Helper()
	api := world.T3().Api()
	status, body, err := api.Call(ctx, http.MethodPost, "/network/auth-keys", credential, &model.CreateAuthKeyArgs{DurationSeconds: 300, MaxUses: 1})
	key := &model.CreateAuthKeyResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, key) != nil || key.AuthKey == "" {
		t.Fatalf("mint the native device's one-use enrollment key: status %d (%v)", status, err)
	}
	keyFile := filepath.Join(cli.dir, "enrollment")
	if err := os.WriteFile(keyFile, []byte(key.AuthKey), 0o600); err != nil {
		t.Fatal(err)
	}
	bound := make(chan *sidecar.SidecarIdentityBinding, 1)
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		response, err := serve()
		if err == nil && response.StatusCode == http.StatusOK && request.Method == http.MethodPost && request.URL.Path == "/sidecar/bind" {
			args := &controller.SidecarBindArgs{}
			if json.NewDecoder(request.Body).Decode(args) == nil {
				binding, err := sidecar.VerifySidecarIdentityBinding(args.Binding)
				if err == nil && binding.NetworkId == sidecar.Id(network.NetworkId) {
					select {
					case bound <- binding:
					default:
					}
				}
			}
		}
		return response, err
	})
	defer api.SetApiHook(nil)
	if _, err := cli.run(ctx, append([]string{"connect", "--token-file=" + keyFile}, options...)...); err != nil {
		t.Fatal(err)
	}
	select {
	case binding := <-bound:
		return binding
	case <-ctx.Done():
		t.Fatalf("no accepted native device binding: %v", ctx.Err())
		return nil
	}
}

func s5VaultApprover(t testing.TB, ctx context.Context, world *World, network *WorldNetwork, binding *sidecar.SidecarIdentityBinding) (*sidecar.ApprovalApprover, sidecar.Id, uint64) {
	t.Helper()
	owner := network.Owner()
	running := owner.Sidecar()
	member := network.MemberId()
	admission, err := running.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: binding.SidecarId, MemberId: member, IdentityPublicKey: binding.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := running.DecideApproval(ctx, admission, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatal(err)
	}
	evs, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &member, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	record, err := running.Record()
	if err != nil {
		t.Fatal(err)
	}
	follower := owner.Follower().Client()
	if err := record.BindMemberReplica(follower, evs); err != nil {
		t.Fatal(err)
	}
	if _, err := running.AddComponent(sidecar.NewRecordComponent(record)); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	approver, err := running.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	return approver, vault.RepoId(), follower.Pin().GetVersion()
}

func awaitS5CertOrder(t testing.TB, ctx context.Context, binding *sidecar.SidecarIdentityBinding) *sidecar.TlsCertRecord {
	t.Helper()
	certs := model.NewCertsStore(nil)
	var row *sidecar.TlsCertRecord
	if err := s5Wait(ctx, func() error {
		rows, err := certs.ListNetworkCerts(ctx, binding.NetworkId)
		if err != nil {
			return err
		}
		for _, candidate := range rows {
			if candidate.SidecarId == binding.SidecarId && candidate.ClientId == binding.ClientId {
				row = candidate
				return nil
			}
		}
		return errors.New("the approved publisher has not sent its certificate order")
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

func newS5TlsVisitor(ctx context.Context, world *World, settings *WorldTlsSettings, roots *x509.CertPool, name string) (*tls.Conn, error) {
	conn, err := world.DialLb(ctx, settings.VisitorAddress, netip.AddrPortFrom(world.settings.LbAddress, worldTlsPort))
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return nil, err
	}
	return tls.Client(conn, &tls.Config{ServerName: name, RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}), nil
}

func visitS5Origin(ctx context.Context, world *World, settings *WorldTlsSettings, roots *x509.CertPool, name string, leaf []byte, path string, body string) error {
	visitCtx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	visitor, err := newS5TlsVisitor(visitCtx, world, settings, roots, name)
	if err != nil {
		return err
	}
	defer visitor.Close()
	if err := visitor.HandshakeContext(visitCtx); err != nil {
		return err
	}
	if !bytes.Equal(visitor.ConnectionState().PeerCertificates[0].Raw, leaf) {
		return errors.New("the visitor received a certificate other than the native publisher's issued leaf")
	}
	request, err := http.NewRequestWithContext(visitCtx, http.MethodGet, "https://"+name+path, nil)
	if err != nil {
		return err
	}
	request.Close = true
	if err := request.Write(visitor); err != nil {
		return err
	}
	response, err := http.ReadResponse(bufio.NewReader(visitor), request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, int64(len(body)+1)))
	if err != nil || response.StatusCode != http.StatusOK || string(answer) != body {
		return fmt.Errorf("the verified HTTPS visit did not reach the private origin: status %d (%v)", response.StatusCode, err)
	}
	return nil
}

// The only HTTPS_PROXY destinations the native process can reach are the world on loopback. TLS starts inside the
// CONNECT tunnel and the native client verifies the private root through Connect's supported CA file setting.
func startS5PlatformProxy(t testing.TB, world *World, settings *sidecar.SidecarSettings, dir string) (string, string) {
	t.Helper()
	return startS5PlatformProxyWithIngress(t, world, settings, dir, nil)
}

// listener is the ingress on the port that the host table names, for a case whose own clients dial it too. With none the
// ingress takes any port, and only what goes through the proxy reaches it, whatever port the table names.
func startS5PlatformProxyWithIngress(t testing.TB, world *World, settings *sidecar.SidecarSettings, dir string, listener net.Listener) (string, string) {
	t.Helper()
	hosts := map[string]bool{}
	origins := map[string]bool{}
	authorities := map[string]bool{}
	ingressPort := ""
	if listener != nil {
		address, ok := listener.Addr().(*net.TCPAddr)
		if !ok || !address.IP.IsLoopback() {
			t.Fatal("the private TLS ingress must listen on TCP loopback")
		}
		ingressPort = strconv.Itoa(address.Port)
	}
	services := []string{settings.ApiUrl, settings.AuthUrl, settings.PlatformUrl, settings.EvsUrl, settings.GkmUrl, settings.DnsUrl, settings.SocketsUrl}
	// compute's broker, where the fixture serves it
	if settings.Infer != nil && settings.Infer.ComputeServiceUrl != "" {
		services = append(services, settings.Infer.ComputeServiceUrl)
	}
	compute := ""
	if world.Block(worldBlockComputeLedger) != nil {
		compute = strings.TrimSuffix(strings.TrimPrefix(settings.Infer.ComputeServiceUrl, "https://"), ":443")
	}
	for _, origin := range services {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "wss") {
			t.Fatalf("invalid native service TLS origin %q", origin)
		}
		port := parsed.Port()
		if port == "" {
			port = "443"
		}
		if listener != nil && port != ingressPort {
			t.Fatalf("native service origin %q names a different port than the private ingress", origin)
		}
		hosts[parsed.Hostname()] = true
		origins[strings.TrimSuffix(parsed.Host, ":443")] = true
		authorities[net.JoinHostPort(parsed.Hostname(), port)] = true
	}
	platform, err := url.Parse(settings.PlatformUrl)
	if err != nil {
		t.Fatal(err)
	}
	exchange, err := url.Parse(world.T3().Exchange().PlatformUrl())
	if err != nil {
		t.Fatal(err)
	}
	exchange.Scheme = "http"
	websocket := httputil.NewSingleHostReverseProxy(exchange)
	websocket.Transport = &http.Transport{}
	api := world.T3().Api().Transport()
	ingress := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.TrimSuffix(r.Host, ":443")
		if !origins[host] {
			http.NotFound(w, r)
			return
		}
		setAloneHomeAddress(listener, r)
		w = aloneLogsRefusals(listener, w, r)
		if host == strings.TrimSuffix(platform.Host, ":443") {
			websocket.ServeHTTP(w, r)
			return
		}
		if aloneShellAsked.loses(r) {
			// the person's connection ends before the answer
			panic(http.ErrAbortHandler)
		}
		aloneComputeAsked.saw(r, compute != "" && host == compute)
		if compute != "" && host == compute {
			// over loopback, since a tunnel changes its connection's protocol and api's transport is in memory
			(&worldLb{block: world.Block(worldBlockComputeLedger)}).ServeHTTP(w, r)
			return
		}
		r, err := withSupportsPort(listener, r)
		if err != nil {
			// the caller went away while it asked
			http.Error(w, "local platform error", http.StatusBadGateway)
			return
		}
		request, err := caseIngressRequest(w, r)
		if err != nil {
			t.Errorf("answer while the request is read: %v", err)
			http.Error(w, "local platform error", http.StatusInternalServerError)
			return
		}
		request.URL.Scheme, request.URL.Host = "https", host
		response, err := api.RoundTrip(request)
		if err != nil {
			http.Error(w, "local platform error", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for name, values := range response.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(response.StatusCode)
		io.Copy(w, response.Body)
	}))
	if listener != nil {
		if err := ingress.Listener.Close(); err != nil {
			t.Fatal(err)
		}
		ingress.Listener = listener
	}
	certificate, caPath := newS5PlatformCertificate(t, dir, hosts)
	ingress.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	ingress.StartTLS()
	t.Cleanup(ingress.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || !authorities[r.Host] {
			http.Error(w, "not a local T3 destination", http.StatusForbidden)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", ingress.Listener.Addr().String())
		if err != nil {
			http.Error(w, "no local T3 ingress", http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		client, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer client.Close()
		if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			io.Copy(upstream, rw)
			upstream.Close()
		}()
		io.Copy(client, upstream)
		client.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL, caPath
}

// As long as a real one: in some journeys days pass for the apps that check it.
const platformCertificateTime = 90 * 24 * time.Hour

// On P-384, as the service's own chain: a sidecar refuses a service whose chain holds a P-256 key (service_tls.go).
func newS5PlatformCertificate(t testing.TB, dir string, hosts map[string]bool) (tls.Certificate, string) {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// each has a name: OpenSSL, which a browser's driver asks, takes a certificate whose issuer and subject are both empty for its own issuer
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "the test platform's authority"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(platformCertificateTime),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "the test platform"}, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for host := range hosts {
		leaf.DNSNames = append(leaf.DNSNames, host)
	}
	slices.Sort(leaf.DNSNames)
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, &leafKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(dir, "platform-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDER, rootDER}, PrivateKey: leafKey}, caPath
}
