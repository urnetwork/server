package computehost

// The block's second Redis (admissions.go): a block without it starts and is ready, holding none, and one whose file
// names a server hands it to the engine, whether or not the server answers.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

func TestComputeBlockSecondRedis(t *testing.T) {
	const good = "authority: 127.0.0.1:1\npassword: synthetic\ndb: 0\ncluster: false\n"
	for _, c := range []struct {
		title string
		data  string
		opens bool
	}{
		{title: "none"},
		{title: "a cluster", data: "authority: 127.0.0.1:1\npassword: synthetic\ndb: 0\ncluster: true\n"},
		{title: "one server", data: good, opens: true},
	} {
		t.Run(c.title, func(t *testing.T) {
			vault := filepath.Join(t.TempDir(), "vault")
			if err := os.MkdirAll(vault, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WARP_VAULT_HOME", vault)
			if c.data != "" {
				if err := os.WriteFile(filepath.Join(vault, HostAdmissionsRedisFileName), []byte(c.data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
			engine := newBlockEngine(t.Context(), DefaultHostSettings(), &HostDeps{
				AuthState:   hostTestAuthState{},
				Clusters:    &hostTestClusters{FakeBlobs: sidecartest.NewFakeBlobs(clock, nil, nil, nil)},
				Clock:       clock,
				GroupLinked: func(group computeservice.ComputeMigrationGroup) bool { return true },
				SecretFile:  func(name string) ([]byte, error) { return []byte("throwaway"), nil },
			})
			host, ok := engine.(*Host)
			if !ok || !host.Ready() {
				t.Fatalf("the block did not become ready: %T", engine)
			}
			defer host.Close()
			_, err := host.Engine().AdmissionsRedis(computeservice.ComputeSearchAdmissionsRedisKey())
			if (err == nil) != c.opens {
				t.Fatalf("the engine's second Redis: %v", err)
			}
		})
	}
}
