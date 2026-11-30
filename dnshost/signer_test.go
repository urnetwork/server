package dnshost

import (
	"context"
	"crypto/ecdsa"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecarhost"
)

// The signer is ready only once its key is loaded and its socket bound: with its ZSK file it serves the key on
// dns.yml's socket, which a connect block's client reads; with no ZSK file, a refused one, no socket named, or a
// path it cannot take, it is not ready and says why.
func TestSignerHostReadyOnlyWithItsKeyAndSocket(t *testing.T) {
	keys := newHostTestKeys(t, sidecartest.DefaultClockStart())
	zskFile := keys.zskRecord.PrivateKeyString(keys.zsk)
	settings := hostTestSettings(t, keys)
	settings.Signer.Socket = hostTestSocket(t)
	settings.Signer.TimeoutMilliseconds = 60 * 1000
	host := sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost()
	host.Redis = nil
	engine, err := NewSignerHost(t.Context(), host, &HostSettings{
		Dns:             settings,
		SecretDirectory: hostTestSecrets(t, map[string]string{HostZskFileName: zskFile}),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !engine.Ready() {
		t.Fatal("not ready with its key and socket")
	}
	if info, err := os.Lstat(settings.Signer.Socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("no socket at signer.socket: %v %v", info, err)
	}
	client, err := dnsservice.NewDnsSignerClient(t.Context(), sidecartest.NewFakeHost(t.Context(), nil, nil, nil, nil).ServiceHost(), settings, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for {
		changed := client.Changed()
		if public, ok := client.Public().(*ecdsa.PublicKey); ok {
			if !public.Equal(&keys.zsk.PublicKey) {
				t.Fatal("the signer serves another key")
			}
			break
		}
		select {
		case <-changed:
		case <-t.Context().Done():
			t.Fatal("the client never read the signer's key")
		}
	}
	engine.Close()
	if engine.Ready() {
		t.Error("ready after Close")
	}

	cases := []struct {
		name     string
		files    map[string]string
		socket   string
		wantText string
	}{
		{name: "no zsk", files: map[string]string{}, socket: hostTestSocket(t), wantText: "zsk"},
		{name: "a refused zsk", files: map[string]string{HostZskFileName: "Private-key-format: v1.3\nAlgorithm: 13 (ECDSAP256SHA256)\nPrivateKey: bm90IGEga2V5\n"}, socket: hostTestSocket(t), wantText: "zsk"},
		{name: "no socket named", files: map[string]string{HostZskFileName: zskFile}, socket: "", wantText: "signer.socket"},
		{name: "a path that is no socket", files: map[string]string{HostZskFileName: zskFile}, socket: hostTestSecrets(t, nil), wantText: "socket"},
	}
	for _, c := range cases {
		caseSettings := hostTestSettings(t, keys)
		caseSettings.Signer.Socket = c.socket
		engine, err := NewSignerHost(t.Context(), host, &HostSettings{Dns: caseSettings, SecretDirectory: hostTestSecrets(t, c.files)}, nil)
		if err == nil || !strings.Contains(err.Error(), c.wantText) || engine.Ready() {
			t.Errorf("%s: err %v, ready %v", c.name, err, engine.Ready())
		}
		engine.Close()
	}
}

// RunSigner runs the signer as a block on sidecarhost.Run: its own service, GET /status on its port, ready on
// its engine, with no Postgres and no Redis handle; one that cannot start runs not ready rather than exit.
func TestRunSignerRunsABlockWithNoStore(t *testing.T) {
	keys := newHostTestKeys(t, sidecartest.DefaultClockStart())
	settings := hostTestSettings(t, keys)
	settings.Signer.TimeoutMilliseconds = 60 * 1000
	listener, err := net.Listen("unix", hostTestSocket(t))
	if err != nil {
		t.Fatal(err)
	}
	ran := 0
	err = runSigner(t.Context(), &HostSettings{Dns: settings}, &HostDeps{Zsk: keys.zsk, SignerListener: listener}, &HostPorts{Status: 80}, func(ctx context.Context, options *sidecarhost.RunOptions) error {
		ran += 1
		if err := options.Validate(); err != nil {
			t.Errorf("options no block could run: %v", err)
		}
		if options.Service != "dnssigner" || options.StatusPort != 80 || options.Postgres || len(options.Groups) != 0 || len(options.Listeners) != 0 {
			t.Errorf("options %+v", options)
		}
		if !options.Engine.Ready() {
			t.Error("the signer block is not ready with its key and socket")
		}
		options.Engine.Close()
		return nil
	})
	if err != nil || ran != 1 {
		t.Fatalf("ran %d: %v", ran, err)
	}

	err = runSigner(t.Context(), &HostSettings{Dns: settings, SecretDirectory: hostTestSecrets(t, nil)}, nil, &HostPorts{Status: 80}, func(ctx context.Context, options *sidecarhost.RunOptions) error {
		if options.Engine.Ready() {
			t.Error("a signer with no key or socket is ready")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
