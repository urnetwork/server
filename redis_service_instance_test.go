// Which vault file a process's Redis connects with (CSRV-M13-01, as QD-992 resolves the Postgres role file): its
// service's own instance, redis-<service>.yml, where its vault holds one, and the platform's redis.yml only where that
// file is proved absent. Each test's vault is a directory of synthetic files it writes itself; the resolution is read
// and nothing connects.
package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Points the process at a vault holding exactly files, by resource name, as a block's mount holds exactly its
// secret_files.
func redisInstanceTestVault(t *testing.T, files map[string]string) {
	root := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	for resourceName, authority := range files {
		instance := fmt.Sprintf("authority: %s\npassword: synthetic\ndb: 0\ncluster: false\n", authority)
		if err := os.WriteFile(filepath.Join(root, resourceName), []byte(instance), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("WARP_VAULT_HOME", root)
	t.Setenv("WARP_ENV", "synthetic")
}

// The authority the process's Redis would dial, or why it resolves none.
func redisInstanceTestAuthority() (authority string, err error) {
	defer func() {
		if r := recover(); r != nil {
			if recovered, ok := r.(error); ok {
				err = recovered
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	return redisVaultResource().RequireString("authority"), nil
}

func TestRedisInstanceOfTheServiceComesBeforeRedisYml(t *testing.T) {
	redisInstanceTestVault(t, map[string]string{
		"redis.yml":              "platform.example:6379",
		"redis-searchsigner.yml": "signer.example:6379",
	})
	t.Setenv("WARP_SERVICE", "searchsigner")
	if got, err := redisInstanceTestAuthority(); err != nil || got != "signer.example:6379" {
		t.Fatal("searchsigner, holding its own instance and the platform's, connected with", got, err)
	}
	// a service with no file of its own reads the platform's, never another service's
	for _, service := range []string{"compute", "api", "taskworker"} {
		t.Setenv("WARP_SERVICE", service)
		if got, err := redisInstanceTestAuthority(); err != nil || got != "platform.example:6379" {
			t.Fatalf("%s, holding no instance of its own, connected with %q (%v)", service, got, err)
		}
	}
}

func TestRedisInstanceAbsentReadsRedisYml(t *testing.T) {
	redisInstanceTestVault(t, map[string]string{
		"redis.yml": "platform.example:6379",
	})
	for _, service := range []string{"searchsigner", "compute", "api", ""} {
		t.Setenv("WARP_SERVICE", service)
		if got, err := redisInstanceTestAuthority(); err != nil || got != "platform.example:6379" {
			t.Fatalf("service %q, whose vault holds only redis.yml, connected with %q (%v)", service, got, err)
		}
	}
}

// The signer's mount holds its own instance and not the platform's. The block connects with it, and a process of any
// other service beside that file resolves nothing: not the file, which names another service, and not redis.yml,
// which is not there.
func TestRedisInstanceAloneIsReadOnlyByItsService(t *testing.T) {
	redisInstanceTestVault(t, map[string]string{
		"redis-searchsigner.yml": "signer.example:6379",
	})
	t.Setenv("WARP_SERVICE", "searchsigner")
	if got, err := redisInstanceTestAuthority(); err != nil || got != "signer.example:6379" {
		t.Fatal("searchsigner, holding only its own instance, connected with", got, err)
	}
	for _, service := range []string{"compute", "searchsigner-1", "signer", ""} {
		t.Setenv("WARP_SERVICE", service)
		got, err := redisInstanceTestAuthority()
		if err == nil {
			t.Fatalf("service %q connected with %q from a vault holding only the signer's instance", service, got)
		}
		if !errors.Is(err, ErrResourceNotFound) {
			t.Fatalf("service %q beside only the signer's instance was refused with %v; want redis.yml not found", service, err)
		}
	}
}

// A service name that could not be a file name names no file: refused, never read as the platform's.
func TestRedisInstanceRefusesAServiceNameThatIsNoFileName(t *testing.T) {
	redisInstanceTestVault(t, map[string]string{
		"redis.yml": "platform.example:6379",
	})
	for _, service := range []string{"../searchsigner", "Search Signer", "-searchsigner"} {
		t.Setenv("WARP_SERVICE", service)
		if got, err := redisInstanceTestAuthority(); err == nil {
			t.Fatalf("service %q resolved %q", service, got)
		}
	}
}
