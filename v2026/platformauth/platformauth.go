// Package platformauth issues and serves the post-quantum server keys of the
// platform's fronts (G2; connect PLATFORM-AUTH.md, protocol/platform_auth.go).
//
// The apps pin an ML-DSA-87 root. One issuing job holds it (the platformauth
// unit, cli/platformauth, and by hand platformauthctl issue): every day it
// makes a fresh ML-DSA-87 key for each front host of the edge inventory,
// certifies it for 72 hours, and records it (model.InsertPlatformAuthServerKey)
// with the key's seed sealed under the vault's wrapping secret for its host.
//
// Each front process (connect, which ends the platform's TLS) holds a Signer:
// it reads its host's newest key in date every ReloadInterval and at start,
// never on a connection's path, and signs the TLS exporter of each connection
// whose client asks, once a connection.
//
// No front ever holds the root, and the database alone yields no server key.
// Secrets are never logged: only key ids, certificate hashes and hosts.
package platformauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
)

// The vault file of the fronts' and the issuer's wrapping secret, mounted with
// the vault.
const WrapSecretVaultFile = "platform_auth.yml"

// Where the issuer unit reads the root: its one scoped secret.
const DefaultRootFile = "/srv/warp/secrets/platform_auth_root.yml"

// The tag of the key that seals a server key's seed for its host.
const serverKeyWrapSchema = "urnetwork-platform-auth-server-key-wrap-v1"

// The version byte of a sealed seed.
const serverKeyWrapVersion = 1

// The root file: the root's seed and what checks it. Secret.
type rootFile struct {
	Kind    string `yaml:"kind"`
	KeyId   string `yaml:"key_id"`
	SeedHex string `yaml:"seed_hex"`
}

// Reads the root from its file. The file's key id must be the id of the key
// its seed makes, so a damaged or swapped file is refused, not used. The
// error never holds the seed.
func LoadRoot(path string) (*mldsa.PrivateKey, [protocol.PlatformKeyIdSize]byte, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, [protocol.PlatformKeyIdSize]byte{}, err
	}
	return parseRoot(contents)
}

func parseRoot(contents []byte) (*mldsa.PrivateKey, [protocol.PlatformKeyIdSize]byte, error) {
	var file rootFile
	if err := yaml.Unmarshal(contents, &file); err != nil {
		return nil, [protocol.PlatformKeyIdSize]byte{}, errors.New("root file: not yaml")
	}
	if file.Kind != protocol.PlatformKeyKindName(protocol.PlatformKeyKindMlDsa87) {
		return nil, [protocol.PlatformKeyIdSize]byte{}, fmt.Errorf("root file: kind %q", file.Kind)
	}
	seed, err := hex.DecodeString(file.SeedHex)
	if err != nil || len(seed) != mldsa.PrivateKeySize {
		return nil, [protocol.PlatformKeyIdSize]byte{}, errors.New("root file: seed_hex is not a 32-byte seed")
	}
	root, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		return nil, [protocol.PlatformKeyIdSize]byte{}, errors.New("root file: the seed makes no key")
	}
	keyId, err := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
	if err != nil {
		return nil, [protocol.PlatformKeyIdSize]byte{}, err
	}
	if !strings.EqualFold(file.KeyId, hex.EncodeToString(keyId[:])) {
		return nil, [protocol.PlatformKeyIdSize]byte{}, fmt.Errorf("root file: key_id is not the seed's key (%x)", keyId[:8])
	}
	return root, keyId, nil
}

// The root file's contents for a new root: kind, key id and seed. Secret.
func EncodeRootFile(root *mldsa.PrivateKey, comment string) ([]byte, error) {
	keyId, err := protocol.PlatformKeyId(protocol.PlatformKeyKindMlDsa87, root.PublicKey().Bytes())
	if err != nil {
		return nil, err
	}
	encoded, err := yaml.Marshal(&rootFile{
		Kind:    protocol.PlatformKeyKindName(protocol.PlatformKeyKindMlDsa87),
		KeyId:   hex.EncodeToString(keyId[:]),
		SeedHex: hex.EncodeToString(root.Bytes()),
	})
	if err != nil {
		return nil, err
	}
	return append([]byte(comment), encoded...), nil
}

// The wrapping secret file: 32 bytes, hex. Secret.
type wrapSecretFile struct {
	ServerKeyWrapSecretHex string `yaml:"server_key_wrap_secret_hex"`
}

// Reads the wrapping secret from the vault (WrapSecretVaultFile). Read on each
// use, so a vault change applies without a restart.
func LoadWrapSecret() ([]byte, error) {
	resource, err := server.Vault.SimpleResource(WrapSecretVaultFile)
	if err != nil {
		return nil, err
	}
	contents, err := resource.BytesE()
	if err != nil {
		return nil, err
	}
	return parseWrapSecret(contents)
}

func parseWrapSecret(contents []byte) ([]byte, error) {
	var file wrapSecretFile
	if err := yaml.Unmarshal(contents, &file); err != nil {
		return nil, errors.New("wrap secret file: not yaml")
	}
	secret, err := hex.DecodeString(file.ServerKeyWrapSecretHex)
	if err != nil || len(secret) != 32 {
		return nil, errors.New("wrap secret file: server_key_wrap_secret_hex is not 32 bytes")
	}
	return secret, nil
}

// The wrapping secret file's contents for a new secret. Secret.
func EncodeWrapSecretFile(secret []byte, comment string) ([]byte, error) {
	if len(secret) != 32 {
		return nil, errors.New("a wrapping secret is 32 bytes")
	}
	encoded, err := yaml.Marshal(&wrapSecretFile{
		ServerKeyWrapSecretHex: hex.EncodeToString(secret),
	})
	if err != nil {
		return nil, err
	}
	return append([]byte(comment), encoded...), nil
}

// The AEAD that seals a seed for host: AES-256-GCM under HKDF-SHA-256 of the
// wrapping secret, with the tag and the host as its info.
func serverKeyWrapAead(wrapSecret []byte, host string) (cipher.AEAD, error) {
	if len(wrapSecret) != 32 {
		return nil, errors.New("a wrapping secret is 32 bytes")
	}
	if host == "" {
		return nil, errors.New("no host")
	}
	key, err := hkdf.Key(sha256.New, wrapSecret, nil, serverKeyWrapSchema+"\x00"+host, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seals a server key's seed for host, bound to its certificate's hash: the
// version byte, a random nonce, and the sealed seed. Only the same secret,
// host and certificate open it.
func WrapServerKeySeed(wrapSecret []byte, host string, certificateHash [protocol.PlatformCertificateHashSize]byte, seed []byte) ([]byte, error) {
	aead, err := serverKeyWrapAead(wrapSecret, host)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	wrapped := []byte{serverKeyWrapVersion}
	wrapped = append(wrapped, nonce...)
	return aead.Seal(wrapped, nonce, seed, certificateHash[:]), nil
}

// Opens a sealed seed (WrapServerKeySeed).
func UnwrapServerKeySeed(wrapSecret []byte, host string, certificateHash [protocol.PlatformCertificateHashSize]byte, wrapped []byte) ([]byte, error) {
	aead, err := serverKeyWrapAead(wrapSecret, host)
	if err != nil {
		return nil, err
	}
	if len(wrapped) < 1+aead.NonceSize()+aead.Overhead() || wrapped[0] != serverKeyWrapVersion {
		return nil, errors.New("sealed seed: version or width")
	}
	nonce := wrapped[1 : 1+aead.NonceSize()]
	seed, err := aead.Open(nil, nonce, wrapped[1+aead.NonceSize():], certificateHash[:])
	if err != nil {
		return nil, errors.New("sealed seed: does not open for this host and certificate")
	}
	return seed, nil
}

// The front hosts of a services.yml: the edge inventory's hosts, the hosts
// whose interfaces clients reach, sorted.
func InventoryHosts(servicesYamlBytes []byte) ([]string, error) {
	inventory, err := server.ParseServicesLbInventory(servicesYamlBytes)
	if err != nil {
		return nil, err
	}
	hosts := []string{}
	for host := range inventory.Interfaces {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	return hosts, nil
}

// The vault's services.yml.
func loadServicesYaml() ([]byte, error) {
	resource, err := server.Vault.SimpleResource("services.yml")
	if err != nil {
		return nil, err
	}
	return resource.BytesE()
}

// The inventory name of a process's WARP_HOST: the host as the inventory
// names it, or qualified with the services domain (connect EdgeInventory.WarpHost).
// False when the inventory has no such host.
func InventoryHostOf(servicesYamlBytes []byte, warpHost string) (string, bool) {
	inventory, err := server.ParseServicesLbInventory(servicesYamlBytes)
	if err != nil {
		return "", false
	}
	processHost := strings.ToLower(strings.TrimSpace(warpHost))
	if processHost == "" {
		return "", false
	}
	for host := range inventory.Interfaces {
		lowerHost := strings.ToLower(host)
		if processHost == lowerHost || (inventory.Domain != "" && processHost == lowerHost+"."+strings.ToLower(inventory.Domain)) {
			return host, true
		}
	}
	return "", false
}
