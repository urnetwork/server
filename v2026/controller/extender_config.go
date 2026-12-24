package controller

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	mathrand "math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/gossip"

	"github.com/urnetwork/server/v2026"
)

// The operator half of the extender trust anchor (connect/EXTENDER.md B1, B4,
// A5).
//
// Everything an operator needs to sign and publish extender records lives in
// one vault resource, `extender.yml`, whose complete key set is:
//
//	root_private_key_hex: <ed25519 seed>
//	root_public_keys_hex:
//	  - <hex public key>
//	network_host: ur.example
//	network_hosts:
//	  - ur.example
//	  - migration.example
//	api_url: https://api.ur.example
//	gossip_identity_key_hex: <ed25519 seed>
//	directory:
//	  durable_network_ids:
//	    - <operator account network id>
//	  volunteer_gated_share: 0.5
//	  release_disabled: false
//	  capability_cohorts:
//	    - capability: tcp-camouflage-v1
//	      extender_public_keys_hex:
//	        - <extender identity public key, hex>
//	dns:
//	  enabled: false
//	  hosted_zone_id: <zone>
//	  hosted_zone_name: ur.example
//	  record_name: extender.ur.example
//	  ttl: 60
//	  sample_count: 8
//	  aws_region: <region>
//	  aws_access_key_id: <key id>
//	  aws_secret_access_key: <secret>
//	measurement:
//	  enabled: false
//	  zone_name: extender.ur.example
//	  hosted_zone_id: <zone>
//	  acme_directory_url: https://acme.example/directory
//	  acme_account_key: <pem, ecdsa p-256>
//	  acme_contact: mailto:<address>
//	  dns_ttl: 60
//	  issue_cap_per_week: 30
//	  aws_region: <region>
//	  aws_access_key_id: <key id>
//	  aws_secret_access_key: <secret>
//	seed:
//	  enabled: false
//	  record_count: 8
//	  mirrors:
//	    - name: origin
//	      url: https://api.ur.example/v1/seed.bin
//	      dial_addresses:
//	        - <address>
//	camouflage_report:
//	  enabled: false
//
// The private key signs; the public list is what clients accept, and is a list
// so a key can be rotated by publishing both before the old one is dropped.
// network_host names the space a record belongs to and network_hosts is every
// host the api and connect answer on, which is what an extender is allowed to
// forward to. api_url is the url a forward probe reaches through an extender.
// gossip_identity_key_hex is the mesh identity of the operator's gossip node
// (C6): the service runs under it and hello publishes the peer id derived from
// it, so it must outlive a redeploy or every member loses the operator it was
// told to dial. The dns block is read by the Route 53 publisher (C5), and is
// carried here so operations configure one resource rather than two. The
// measurement block is the lag.dev measurement certificates and their zone
// (lag.dev/PLAN.md C), read by the issuance and dns tasks and the activation.
// The seed block is the public seed bundle and its mirrors
// (connect/EXTENDER-UPDATE2.md §2, extender_seed_config.go), read by the seed
// publisher, the mirror check and the api's ExtenderSeedPath. The
// camouflage_report block turns the camouflage report route on, and off again
// (extender_camouflage_report.go).
//
// The resource is optional. An operator that has not configured it runs with
// no extender network at all: hello serves no root keys and activation
// refuses, rather than the process failing to start.

// Extender configuration as it appears in the vault resource. Absent fields
// leave their zero value; nothing here is required to parse.
type ExtenderConfig struct {
	RootPrivateKeyHex string   `yaml:"root_private_key_hex"`
	RootPublicKeysHex []string `yaml:"root_public_keys_hex"`
	// the operator's primary host, which is the NetworkHost of every record
	// signed here
	NetworkHost string `yaml:"network_host"`
	// every host the api and connect answer on, normally the primary host and
	// a migration host
	NetworkHosts []string `yaml:"network_hosts"`
	// the public api url a forward probe reaches through an extender
	ApiUrl string `yaml:"api_url"`
	// the ed25519 seed of the operator's gossip node identity (C6, C7)
	GossipIdentityKeyHex string `yaml:"gossip_identity_key_hex"`
	// Omission permits the public mesh. An empty list closes inbound operator peering.
	GossipAllowedInboundPeerIds []string          `yaml:"gossip_allowed_inbound_peer_ids"`
	Dns                         ExtenderDnsConfig `yaml:"dns"`
	// the tiers of the directory (connect/EXTENDER.md R1)
	Directory ExtenderDirectoryConfig `yaml:"directory"`
	// the lag.dev measurement certificates and names (lag.dev/PLAN.md C)
	Measurement ExtenderMeasurementConfig `yaml:"measurement"`
	// the public seed bundle and its mirrors (connect/EXTENDER-UPDATE2.md §2)
	Seed ExtenderSeedConfig `yaml:"seed"`
	// the camouflage report route (extender_camouflage_report.go)
	CamouflageReport ExtenderCamouflageReportConfig `yaml:"camouflage_report"`

	// the last gossip peer id derived, with the key text it came from
	gossipPeerIdMemo atomic.Pointer[extenderGossipPeerIdMemo]
}

// A gossip peer id and the key text it was derived from. Hello serves the id
// on every call, and the derivation (an ed25519 key from the seed, then the
// peer id encoding) cost 0.15 api cores at 1.9k calls a second (CPUOPT10.md,
// api item 8). The derivation is a function of the text alone, so an error is
// kept as well as an id.
type extenderGossipPeerIdMemo struct {
	gossipIdentityKeyHex string
	gossipPeerId         string
	err                  error
}

// The camouflage report route. Disabled, the default, it answers disabled to
// every report and counts nothing, which is also the kill switch. Like the rest
// of this resource it is read once per process, so a change takes an api restart.
type ExtenderCamouflageReportConfig struct {
	Enabled bool `yaml:"enabled"`
}

// The lag.dev measurement certificates (lag.dev/PLAN.md C5-C10). Disabled, the
// default, issues nothing and leaves the zone alone; activation still stores
// a certificate request, which waits until the block is enabled.
//
// The zone is its own Route 53 hosted zone (C1), named like the dns block's:
// by zone_name, with hosted_zone_id as the override. The aws keys are the dns
// block's rule too: static credentials only when both halves are set, else
// the default chain. Unset values take the defaults of
// extender_measurement_config.go.
type ExtenderMeasurementConfig struct {
	Enabled      bool   `yaml:"enabled"`
	ZoneName     string `yaml:"zone_name"`
	HostedZoneId string `yaml:"hosted_zone_id"`
	// the ACME directory of the CA (C5)
	AcmeDirectoryUrl string `yaml:"acme_directory_url"`
	// the ACME account key, PEM, ECDSA P-256 (X3)
	AcmeAccountKey string `yaml:"acme_account_key"`
	// a mailto: contact for the account
	AcmeContact string `yaml:"acme_contact"`
	// seconds a measurement name's A and AAAA records may be cached (C1)
	DnsTtl int `yaml:"dns_ttl"`
	// new certificates per seven days (C7)
	IssueCapPerWeek    int    `yaml:"issue_cap_per_week"`
	AwsRegion          string `yaml:"aws_region"`
	AwsAccessKeyId     string `yaml:"aws_access_key_id"`
	AwsSecretAccessKey string `yaml:"aws_secret_access_key"`
}

// The directory tiers (connect/EXTENDER.md R1). An extender activated by a
// client of one of the durable networks -- the operator's own account
// networks, whose extenders are its hosts -- is signed into the gated tier.
// So is a share of the volunteers' new extenders (owner 2026-12-12: "segment
// some of the extenders to slow release them, so not every extender would be
// released to the open extenders by default"): a key the share selects
// (ExtenderVolunteerGatedSelects) is gated when it is new to the operator and
// its address was never in an open record, and a published extender stays
// open (model.ActivateNetworkExtender). Every other activation is the open
// tier. An unset list and an unset share gate nothing, which is the directory
// as it was.
type ExtenderDirectoryConfig struct {
	DurableNetworkIds []string `yaml:"durable_network_ids"`
	// The share of new volunteer extenders signed into the gated tier, from 0
	// to 1; unset is 0. Raising it gates more new keys and never a published
	// one. Lowering it moves the gated keys it no longer selects to the open
	// tier at their next activation, which publishes them, so it is only ever
	// raised: the rollback is ReleaseDisabled. Gated volunteers earn as open ones do:
	// the pools exclude only the operator's own networks
	// (model/extender_eligibility.go).
	VolunteerGatedShare float64 `yaml:"volunteer_gated_share"`
	// The kill switch of the gated tier's two routes. True answers every
	// release unavailable, with a retry time a client keeps, and records no
	// block report; neither route reads or writes the ledger. Read once per
	// process like the rest of this resource, so a change takes a restart of
	// every process that serves the api routes.
	ReleaseDisabled bool `yaml:"release_disabled"`
	// The gated extenders whose records require a client capability
	// (connect/EXTENDER-UPDATE2.md §3.2, extender_capability.go). Unset
	// requires nothing, which is the directory as it was.
	CapabilityCohorts []ExtenderCapabilityCohortConfig `yaml:"capability_cohorts"`
	// The secrets the release's receipts are sealed under, hex, 32 bytes or
	// more each (connect ExtenderReleaseReceiptSealer; owner, 2026-12-12): the
	// first seals and every one opens, so a replaced secret is kept second for
	// the client window. Unset, they are sealed under one derived from the
	// root seed (ReceiptSealer).
	ReceiptSecretsHex []string `yaml:"receipt_secrets_hex"`
}

// The hmac domain the directory secret is derived under.
const extenderDirectorySecretDomain = "ur-extender-directory-secret-v1"

// The hmac domain the fallback receipt secret is derived under.
const extenderReceiptSecretDomain = "ur-extender-receipt-secret-v1"

// ReceiptSealer seals and opens the release's receipts (connect
// ExtenderReleaseReceiptSealer) under the configured secrets
// (directory.receipt_secrets_hex). A secret derived from the root seed under
// a fixed domain always opens, last, and seals while none is configured, so
// nothing new need be stored to start and the receipts sealed before ops sets
// secrets still open. A root key's rotation replaces the derived secret, so
// configured secrets are the ones that outlive it.
func (self *ExtenderConfig) ReceiptSealer() (*connect.ExtenderReleaseReceiptSealer, error) {
	secrets := [][]byte{}
	for _, secretHex := range self.Directory.ReceiptSecretsHex {
		secret, err := hex.DecodeString(strings.TrimSpace(secretHex))
		if err != nil || len(secret) < connect.ExtenderReleaseReceiptMinSecretSize {
			return nil, &extenderConfigError{message: "a receipt secret is not readable"}
		}
		secrets = append(secrets, secret)
	}
	if strings.TrimSpace(self.RootPrivateKeyHex) != "" {
		seed, err := connect.ParseExtenderKeySeedHex(self.RootPrivateKeyHex)
		if err != nil {
			return nil, &extenderConfigError{message: "the extender root key is not readable", cause: err}
		}
		mac := hmac.New(sha256.New, seed)
		mac.Write([]byte(extenderReceiptSecretDomain))
		secrets = append(secrets, mac.Sum(nil))
	}
	if len(secrets) == 0 {
		return nil, &extenderConfigError{message: "the extender network has no receipt secret"}
	}
	return connect.NewExtenderReleaseReceiptSealer(secrets...)
}

// DirectorySecret keys every partition of the directory the operator serves
// (connect/EXTENDER.md R2, R3): the dns sets' locations and the gated tier's
// identities. It is derived from the root seed under a fixed domain, so every
// replica computes the same secret, nothing new is stored, and the secret
// rotates with the root key. It is never served.
func (self *ExtenderConfig) DirectorySecret() ([]byte, error) {
	if strings.TrimSpace(self.RootPrivateKeyHex) == "" {
		return nil, &extenderConfigError{message: "the extender network has no root key"}
	}
	seed, err := connect.ParseExtenderKeySeedHex(self.RootPrivateKeyHex)
	if err != nil {
		return nil, &extenderConfigError{message: "the extender root key is not readable", cause: err}
	}
	mac := hmac.New(sha256.New, seed)
	mac.Write([]byte(extenderDirectorySecretDomain))
	return mac.Sum(nil), nil
}

// DurableNetworkIds is the configured list parsed, an entry that is not an id
// dropped rather than gating by accident.
func (self *ExtenderConfig) DurableNetworkIds() []server.Id {
	networkIds := []server.Id{}
	for _, networkIdStr := range self.Directory.DurableNetworkIds {
		networkId, err := server.ParseId(strings.TrimSpace(networkIdStr))
		if err != nil {
			continue
		}
		networkIds = append(networkIds, networkId)
	}
	return networkIds
}

// DirectoryTierForNetwork is the tier an activation by a client of the
// network is signed into (R1).
func (self *ExtenderConfig) DirectoryTierForNetwork(networkId server.Id) int {
	if slices.Contains(self.DurableNetworkIds(), networkId) {
		return connect.ExtenderDirectoryTierGated
	}
	return connect.ExtenderDirectoryTierOpen
}

// The hash domain the volunteer share orders keys under. A fixed domain and no
// secret: the order must outlive every restart, deploy and root key rotation,
// so nothing but the share moves an extender between tiers.
const extenderVolunteerGatedDomain = "ur-extender-volunteer-gated-v1"

// VolunteerGatedShare is volunteer_gated_share bounded to [0, 1]: a value
// that is not a number, or is at most 0, gates nothing, and one above 1 gates
// every new key.
func (self *ExtenderConfig) VolunteerGatedShare() float64 {
	return extenderVolunteerGatedShareBounded(self.Directory.VolunteerGatedShare)
}

func extenderVolunteerGatedShareBounded(share float64) float64 {
	if math.IsNaN(share) || share <= 0 {
		return 0
	}
	return min(share, 1)
}

// ExtenderVolunteerGatedPosition is a key's place in the volunteer share, in
// [0, 1): the first 53 bits of SHA-256 over a fixed domain and the key. It
// depends on the key alone, so it never changes for an extender.
func ExtenderVolunteerGatedPosition(publicKey []byte) float64 {
	message := make([]byte, 0, len(extenderVolunteerGatedDomain)+1+len(publicKey))
	message = append(message, extenderVolunteerGatedDomain...)
	message = append(message, 0)
	message = append(message, publicKey...)
	digest := sha256.Sum256(message)
	return float64(binary.BigEndian.Uint64(digest[:8])>>11) / (1 << 53)
}

// ExtenderVolunteerGatedSelects reports whether a share selects the key for
// the gated tier: the key's position is below the share. A larger share
// selects every key a smaller one does, so raising the share only adds keys.
func ExtenderVolunteerGatedSelects(publicKey []byte, share float64) bool {
	share = extenderVolunteerGatedShareBounded(share)
	if share <= 0 {
		return false
	}
	return 1 <= share || ExtenderVolunteerGatedPosition(publicKey) < share
}

// VolunteerGatedSelects is ExtenderVolunteerGatedSelects under the configured
// share.
func (self *ExtenderConfig) VolunteerGatedSelects(publicKey []byte) bool {
	return ExtenderVolunteerGatedSelects(publicKey, self.VolunteerGatedShare())
}

// ReleaseDisabled is the kill switch of the gated routes
// (directory.release_disabled).
func (self *ExtenderConfig) ReleaseDisabled() bool {
	return self.Directory.ReleaseDisabled
}

// Geo dns publishing (C5), read by the dns half of the publish tick. An unset
// ttl is 60 seconds and an unset sample_count is 8 addresses per set. The
// record name is configured rather than derived from the host, since which
// name an operator serves is an operations decision.
//
// cn_record_count caps the signed records in China's own set, which answers
// China in place of the Asia set and rotates each tick (the publisher's
// extenderDnsCnSet). Unset, the cap is 4 and the set holds as many records as
// Alidns delivers whole, about 3 (2 when they are near the longest Main
// signs): the best for users (owner, 2026-11-12). DNSPod, the sdk's other
// resolver for China, trims that answer at record boundaries to one whole
// record, as it was measured to on 2026-11-12. Setting it to 1 gives every
// client in China the one record both deliver whole.
//
// The zone is named either way: hosted_zone_id is the zone verbatim, and
// hosted_zone_name is the zone's domain, which the publisher resolves to an id
// through the aws api once per process. The name is what operations knows, and
// naming it means a zone recreated under a new id does not need this resource
// edited; an explicit id still wins, which is the escape hatch for two zones of
// the same name.
type ExtenderDnsConfig struct {
	Enabled            bool   `yaml:"enabled"`
	HostedZoneId       string `yaml:"hosted_zone_id"`
	HostedZoneName     string `yaml:"hosted_zone_name"`
	RecordName         string `yaml:"record_name"`
	Ttl                int    `yaml:"ttl"`
	SampleCount        int    `yaml:"sample_count"`
	CnRecordCount      int    `yaml:"cn_record_count"`
	AwsRegion          string `yaml:"aws_region"`
	AwsAccessKeyId     string `yaml:"aws_access_key_id"`
	AwsSecretAccessKey string `yaml:"aws_secret_access_key"`
}

// The parse outcome, cached whole so a missing resource is remembered as
// cheaply as a present one and the failure is reported identically at every
// call.
type extenderConfigResult struct {
	config *ExtenderConfig
	err    error
}

var envExtenderConfigOnce = sync.OnceValue(readExtenderConfig)

// An extender configuration error. A refusal may quote its message but never
// its cause, which can quote the vault's paths, the api url or a character of
// a key.
type extenderConfigError struct {
	message string
	cause   error
}

func (self *extenderConfigError) Error() string {
	if self.cause == nil {
		return self.message
	}
	return fmt.Sprintf("%s: %s", self.message, self.cause)
}

func (self *extenderConfigError) Unwrap() error {
	return self.cause
}

// EnvExtenderConfig reads `extender.yml` once per process.
//
// The error is the resource being absent or unparseable, which is a deployment
// without an extender network rather than a fault: every caller answers with
// "not configured" instead of failing.
func EnvExtenderConfig() (*ExtenderConfig, error) {
	result := envExtenderConfigOnce()
	return result.config, result.err
}

// Testing_ResetExtenderConfig drops the cached configuration so the next read
// sees an `extender.yml` a test pushed through the vault resolver. Call it
// from the test goroutine only, before anything else reads the configuration.
func Testing_ResetExtenderConfig() {
	envExtenderConfigOnce = sync.OnceValue(readExtenderConfig)
}

func readExtenderConfig() *extenderConfigResult {
	resource, err := server.Vault.SimpleResource("extender.yml")
	if err != nil {
		return &extenderConfigResult{
			err: &extenderConfigError{message: "the extender network is not configured", cause: err},
		}
	}
	config := &ExtenderConfig{}
	if err := resource.UnmarshalYamlE(config); err != nil {
		return &extenderConfigResult{
			err: &extenderConfigError{message: "the extender configuration is not readable", cause: err},
		}
	}
	warnUnknownExtenderCapabilities(config)
	return &extenderConfigResult{config: config}
}

// RootPrivateKey derives the signing key of the configured seed.
func (self *ExtenderConfig) RootPrivateKey() (ed25519.PrivateKey, error) {
	if strings.TrimSpace(self.RootPrivateKeyHex) == "" {
		return nil, &extenderConfigError{message: "the extender network has no root key"}
	}
	seed, err := connect.ParseExtenderKeySeedHex(self.RootPrivateKeyHex)
	if err != nil {
		return nil, &extenderConfigError{message: "the extender root key is not readable", cause: err}
	}
	return connect.ExtenderPrivateKeyFromSeed(seed)
}

// RootPublicKeys is the accepted key list served by hello (B4, C7). Entries
// that are not ed25519 keys are dropped rather than served, since a client
// that cannot parse one has no way to tell a typo from a key it should trust.
func (self *ExtenderConfig) RootPublicKeys() []string {
	rootPublicKeyHexes := []string{}
	for _, rootPublicKeyHex := range self.RootPublicKeysHex {
		rootPublicKeyHex = strings.TrimSpace(rootPublicKeyHex)
		if rootPublicKeyHex == "" {
			continue
		}
		if _, err := connect.ParseExtenderPublicKeyHex(rootPublicKeyHex); err != nil {
			continue
		}
		rootPublicKeyHexes = append(rootPublicKeyHexes, rootPublicKeyHex)
	}
	return rootPublicKeyHexes
}

// GossipIdentityKeySeed is the ed25519 seed the operator's gossip node runs
// its mesh identity under (C6). It is stored as a seed rather than as a key so
// that one hex form serves every ed25519 identity in the design (B1).
//
// An absent or unreadable key is an error naming the key, since the gossip
// service cannot pick one for itself: a generated identity would change on
// every redeploy and every member would be left dialing a peer id that no
// longer answers.
func (self *ExtenderConfig) GossipIdentityKeySeed() ([]byte, error) {
	return extenderGossipIdentityKeySeed(self.GossipIdentityKeyHex)
}

func extenderGossipIdentityKeySeed(gossipIdentityKeyHex string) ([]byte, error) {
	if strings.TrimSpace(gossipIdentityKeyHex) == "" {
		return nil, fmt.Errorf("the extender network has no gossip_identity_key_hex")
	}
	seed, err := connect.ParseExtenderKeySeedHex(gossipIdentityKeyHex)
	if err != nil {
		return nil, fmt.Errorf("the extender gossip_identity_key_hex is not readable: %w", err)
	}
	return seed, nil
}

// GossipPeerId is the mesh identity hello serves (C7), which is what lets a
// member demand the operator it meant to reach at the other end of its dial
// (D3). A member with no peer id makes no operator dial at all, so an operator
// with no gossip key answers with none rather than with something unverifiable.
//
// The answer is derived once per key text and kept on the config. A config
// whose key text changes derives again, so the answer is always the one of the
// text read at the call. Safe for concurrent use.
func (self *ExtenderConfig) GossipPeerId() (string, error) {
	gossipIdentityKeyHex := self.GossipIdentityKeyHex
	if memo := self.gossipPeerIdMemo.Load(); memo != nil && memo.gossipIdentityKeyHex == gossipIdentityKeyHex {
		return memo.gossipPeerId, memo.err
	}
	gossipPeerId, err := extenderGossipPeerId(gossipIdentityKeyHex)
	self.gossipPeerIdMemo.Store(&extenderGossipPeerIdMemo{
		gossipIdentityKeyHex: gossipIdentityKeyHex,
		gossipPeerId:         gossipPeerId,
		err:                  err,
	})
	return gossipPeerId, err
}

func extenderGossipPeerId(gossipIdentityKeyHex string) (string, error) {
	seed, err := extenderGossipIdentityKeySeed(gossipIdentityKeyHex)
	if err != nil {
		return "", err
	}
	publicKey, err := connect.ExtenderPublicKeyFromSeed(seed)
	if err != nil {
		return "", err
	}
	peerId, err := gossip.PeerIdForExtenderPublicKey(publicKey)
	if err != nil {
		return "", err
	}
	return peerId.String(), nil
}

// AllowedHosts is the operator half of an extender's whitelist (A5): for every
// host the api and connect answer on, the host itself and one wildcard level
// under it. An extender forwards only to these, so the list is what an
// activation hands back for the extender to configure itself with.
//
// The primary host is always included, even when network_hosts is empty or
// does not repeat it, so an operator that configured only network_host still
// gets a usable whitelist.
func (self *ExtenderConfig) AllowedHosts() []string {
	allowedHosts := []string{}
	add := func(host string) {
		host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
		if host == "" {
			return
		}
		for _, pattern := range []string{host, "*." + host} {
			if !slices.Contains(allowedHosts, pattern) {
				allowedHosts = append(allowedHosts, pattern)
			}
		}
	}
	add(self.NetworkHost)
	for _, networkHost := range self.NetworkHosts {
		add(networkHost)
	}
	return allowedHosts
}

// ApiHost is the host of the public api url, which is the destination every
// probe asks an extender to forward to. It must be on the extender's
// whitelist, which AllowedHosts is what put it there.
func (self *ExtenderConfig) ApiHost() (string, error) {
	if strings.TrimSpace(self.ApiUrl) == "" {
		return "", &extenderConfigError{message: "the extender network has no api url"}
	}
	apiUrl, err := url.Parse(self.ApiUrl)
	if err != nil {
		return "", &extenderConfigError{message: "the extender network api url is not readable", cause: err}
	}
	if apiUrl.Hostname() == "" {
		return "", &extenderConfigError{message: "the extender network api url has no host"}
	}
	return apiUrl.Hostname(), nil
}

// ProbeServerName picks the outer sni one probe fronts an extender with (A10).
//
// A bundled spoof domain is the realistic choice, since that is what a client
// dial presents. The bundled list ships empty, so until operations provide it
// the name is a random label under the operator's own host: still a name the
// extender will issue a certificate for, still different on every probe, and
// never a name that belongs to someone else.
func (self *ExtenderConfig) ProbeServerName() (string, error) {
	spoofDomains := connect.SpoofDomains()
	if 0 < len(spoofDomains) {
		return spoofDomains[mathrand.IntN(len(spoofDomains))], nil
	}
	networkHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(self.NetworkHost), "."))
	if networkHost == "" {
		return "", &extenderConfigError{message: "the extender network has no host"}
	}
	label := make([]byte, 8)
	if _, err := rand.Read(label); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s.%s", hex.EncodeToString(label), networkHost), nil
}
