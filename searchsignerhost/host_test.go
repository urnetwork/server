package searchsignerhost

// The search signer's block (CSRV-M13-01; D-CSRV-1, DESIGN-COMPUTE §14.2's Search signer row, §21.5, CA-93): run with
// its mTLS listener on a port of its own and no Postgres flag or group, its routes nowhere on the status port, reading
// only its own vault files, its Base sources from its own file with no URL in an error, and signing off unless its
// config turns it on. The block on the private stores is host_server_test.go's, and its jobs across two hosts
// host_jobs_test.go's (.stack/server-test.sh, the sidecar_pending leg).

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/searchsigner"

	"github.com/urnetwork/server"
)

// The block's options for sidecarhost.Run: the searchsigner service with its engine as a stream on the signer's port
// alone, no routes on the status port, no Postgres flag and no group, since server's shared check reads a table the
// signer's own database never holds; a block that could not start serves /status alone.
func TestSearchSignerBlockServesItsApiOnAPortOfItsOwn(t *testing.T) {
	world := newHostTestWorld(t)
	engine, err := NewHost(t.Context(), nil, world.deps(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	options := blockRunOptions(engine, 80, 9443, &HostDeps{})
	if options.Service != "searchsigner" || options.Postgres || 0 < len(options.Groups) || options.Http != nil || options.Stream == nil {
		t.Fatalf("options %+v", options)
	}
	if len(options.Listeners) != 1 || options.Listeners[0].Port != 9443 || options.Listeners[0].Wrap != nil {
		t.Fatalf("the listeners are %+v", options.Listeners)
	}
	if err := options.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, ok := sidecar.Engine(engine).(sidecar.HttpEngine); ok {
		t.Fatal("the signer's engine serves routes on the status port, outside its mTLS listener")
	}
	notReady := blockRunOptions(notReadyEngine{}, 80, 9443, &HostDeps{})
	if notReady.Stream != nil || 0 < len(notReady.Listeners) {
		t.Fatalf("a block that could not start listens on %+v", notReady.Listeners)
	}
	if err := notReady.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The block reads its own vault files and no other: not its role or instance files, which server's pools read, and
// not the compute block's client file.
func TestSearchSignerHostReadsOnlyItsOwnFiles(t *testing.T) {
	for _, name := range []string{"pg-searchsigner.yml", "redis-searchsigner.yml", "pg.yml", "redis.yml", "compute-searchsigner-client.yml", "grafana-push-searchsigner.yml"} {
		if _, err := vaultSecretFile(name); err == nil || !strings.Contains(err.Error(), "no file of the search signer's") {
			t.Errorf("%s read through the engine's seam: %v", name, err)
		}
	}
}

// The Base sources' file: two named sources over HTTPS; a duplicate or missing name, a URL that is not https, a field
// it does not know, a file past its bound or none: refused, no error quoting a URL, which holds its provider's key.
func TestSearchSignerHostReadsItsBaseSources(t *testing.T) {
	settings := DefaultHostSettings()
	signerSettings := searchsigner.DefaultSearchSignerSettings()
	keyedUrl := "https://base.example/v2/key-planted-canary"
	file := func(text string) func(name string) ([]byte, error) {
		return func(name string) ([]byte, error) {
			if name != HostBaseFileName || text == "" {
				return nil, errors.New("no such file")
			}
			return []byte(text), nil
		}
	}
	sources, err := baseSourcesFromFile(file("sources:\n  - name: cdp\n    url: "+keyedUrl+"\n  - name: alchemy\n    url: https://other.example/v2/key\n"), settings, signerSettings)
	if err != nil || len(sources) != 2 || sources[0].Name() != "cdp" || sources[1].Name() != "alchemy" {
		t.Fatalf("two sources: %v %v", sources, err)
	}
	for _, text := range []string{
		"",
		"sources: [\n",
		"sources:\n  - name: cdp\n    url: " + keyedUrl + "\n  - name: cdp\n    url: https://other.example/\n",
		"sources:\n  - url: " + keyedUrl + "\n",
		"sources:\n  - name: cdp\n    url: http://base.example/v2/key-planted-canary\n",
		"sources:\n  - name: cdp\n    url: " + keyedUrl + "\n    key: planted\n",
		"sources:\n  - name: cdp\n    url: " + keyedUrl + "\n" + strings.Repeat("# padding\n", 2_000),
	} {
		if _, err := baseSourcesFromFile(file(text), settings, signerSettings); err == nil {
			t.Fatalf("read %q", text)
		} else if strings.Contains(err.Error(), "planted-canary") {
			t.Fatal("an error quotes a source's URL")
		}
	}
}

// Signing stays off unless the block's config, searchsigner.yml, sets signing_enabled true (D-CPHASE-9): absent, the
// key absent or not a boolean, and false, each off.
func TestSearchSignerSigningIsOffUnlessItsConfigTurnsItOn(t *testing.T) {
	if configSigningEnabled() {
		t.Fatal("signing on with no config file")
	}
	for _, text := range []string{"other: true\n", "signing_enabled: maybe\n", "signing_enabled: false\n", "signing_enabled: [true]\n"} {
		pop := server.Config.PushSimpleResource(HostConfigFileName, []byte(text))
		on := configSigningEnabled()
		pop()
		if on {
			t.Fatalf("signing on from %q", text)
		}
	}
	pop := server.Config.PushSimpleResource(HostConfigFileName, []byte("signing_enabled: true\n"))
	defer pop()
	if !configSigningEnabled() {
		t.Fatal("signing off with signing_enabled true")
	}
}

// The host with every seam given builds its engine reading no vault file and no config: the listener's file through
// the test's own seam, and the switch the test sets.
func TestSearchSignerHostReadsNoVaultInTests(t *testing.T) {
	t.Setenv("WARP_VAULT_HOME", t.TempDir())
	world := newHostTestWorld(t)
	read := []string{}
	deps := world.deps(nil)
	secretFile := deps.SecretFile
	deps.SecretFile = func(name string) ([]byte, error) {
		read = append(read, name)
		return secretFile(name)
	}
	engine, err := NewHost(context.Background(), nil, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	if strings.Join(read, ",") != HostServerFileName {
		t.Fatalf("the host read %v before its engine started", read)
	}
}

// RunHost's block holds a policy of its own, none until one is read, and one it is given stays.
func TestTheSignerHoldsAPolicyOfItsOwn(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deps := newHostTestWorld(t).deps(nil)
	if err := holdPolicy(ctx, deps); err != nil || deps.Policy == nil {
		t.Fatalf("no holder: %v", err)
	}
	if policy := deps.Policy(); policy != nil {
		t.Fatalf("policy %d is held with none signed", policy.Version)
	}
	given := &sidecar.ComputePolicy{Version: 7}
	deps.Policy = func() *sidecar.ComputePolicy { return given }
	if err := holdPolicy(ctx, deps); err != nil || deps.Policy() != given {
		t.Fatalf("the given policy was replaced: %v", err)
	}
}
