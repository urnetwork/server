package server

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The vault files only some services may read. Each is mounted read-only into
// the containers that compute with it, at /srv/warp/secrets/<name> (warp's
// secret_files, sourced from the host's vault-scoped directory), and is kept
// out of the shared vault that every other container mounts
// (keys-and-ledger.md §1.2):
//   - client.yml, the connection pepper (ip.go);
//   - verify.yml, the verify signing seeds and egress hash key
//     (controller/verify_controller.go);
//   - unique_exit.yml, the unique-exit key (model/proxy_unique_exit_model.go).

// DefaultSecretsHome is where warp mounts a container's scoped secret files.
const DefaultSecretsHome = "/srv/warp/secrets"

// ScopedVault reads a scoped vault file: from the secrets home when the
// container has it there, else from the vault as before, so local runs,
// tests and operator tools keep their layout. A value pushed over the vault's
// file (Vault.PushSimpleResource) still stands in first.
var ScopedVault = &ScopedVaultResolver{vault: Vault}

type ScopedVaultResolver struct {
	vault *Resolver
}

// SecretsHome is the directory scoped secret files are mounted in, and whether
// to look there. WARP_SECRETS_HOME names another one. A test binary looks only
// where WARP_SECRETS_HOME names, never at the default, so a test reads its own
// fixtures whatever the machine holds.
func SecretsHome() (string, bool) {
	if home := os.Getenv("WARP_SECRETS_HOME"); home != "" {
		return home, true
	}
	if testing.Testing() {
		return "", false
	}
	return DefaultSecretsHome, true
}

// The scoped file at the secrets home, when it is there. A file that exists
// but is no regular file, or that cannot be inspected, is an error rather than
// an absence: the container was given something, and it is not readable.
func (self *ScopedVaultResolver) secretsPath(name string) (path string, ok bool, err error) {
	if name == "" || filepath.Base(name) != name || !filepath.IsLocal(name) {
		return "", false, fmt.Errorf("%w: scoped vault file %q is not a file name", ErrResourceUnavailable, name)
	}
	home, look := SecretsHome()
	if !look {
		return "", false, nil
	}
	path = filepath.Join(home, name)
	info, err := os.Stat(path)
	switch {
	case err == nil && info.Mode().IsRegular():
		return path, true, nil
	case err == nil:
		return "", false, fmt.Errorf("%w: %s is not a regular file", ErrResourceUnavailable, path)
	case resolverPathAbsent(err):
		return "", false, nil
	default:
		return "", false, fmt.Errorf("%w: inspect %s: %w", ErrResourceUnavailable, path, err)
	}
}

// SimpleResource is the scoped file name: a pushed override of the vault's
// file, else the container's mounted copy, else the vault's file.
func (self *ScopedVaultResolver) SimpleResource(name string) (*SimpleResource, error) {
	if _, pushed := self.vault.override(name); !pushed {
		path, ok, err := self.secretsPath(name)
		if err != nil {
			return nil, err
		}
		if ok {
			// a mounted file is read as it is at each read; a fresh generation
			// keeps any value derived from it from outliving a change
			return &SimpleResource{
				path:    path,
				version: ResourceVersion{resolution: resolverGeneration.Add(1)},
			}, nil
		}
	}
	return self.vault.SimpleResource(name)
}

func (self *ScopedVaultResolver) RequireSimpleResource(name string) *SimpleResource {
	resource, err := self.SimpleResource(name)
	if err != nil {
		panic(err)
	}
	return resource
}
