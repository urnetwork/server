package server

// api's internal surface for the hosts with no Postgres (QD-055: plan-SOCK-gate-data, plan-QUOTA-host-reach):
// every route under InternalGatePathPrefix takes one caller's bearer, verified by hash. QD-055 also has the lb
// refuse the prefix from outside: warp's api.yml gives api internal_routes for it, and the lb answers 403 under it,
// on every name it serves api by, to every source outside the site's ranges the fragment lists (W8, QD-027), so a
// bearer that leaked is no use from outside the site. The blocks reach the prefix through the lb at
// https://api.<domain>, the url their fragments give them as UR_API_URL (sidecarhost.ServiceUrlFlag). An lb built
// by a warpctl older than internal_routes refuses nothing there, and the bearer is then the gate alone. The scheme
// is the one plan-TLS-internal-credentials and plan-DNS-internal-route-credential settle for the dns API's internal
// routes (QD-027):
//
//   - each caller holds 256 random bits, its current bearer and during a rotation its previous one, in
//     InternalGateCredentialFileName(<service>) among its secret_files, read once at start, and sends the
//     current one as `Authorization: Bearer <bearer>`;
//   - api holds only their SHA-256, by caller name with its class, in InternalGateVerifyFileName among its
//     secret_files, and compares a bearer's digest with every digest in constant time, so a rotation needs no
//     downtime: the verify file lists both while callers move;
//   - each route takes only the classes it lists, so one service's bearer reaches no other's reads.
//
// The two file names and the verify file's layout are this draft's reading: the decisions name what each file
// holds, not what it is called. A process whose file is missing or does not parse holds no credential: a caller
// sends nothing and its host stays not ready, and api answers every internal route 403.

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Where every internal route lives on api.
const InternalGatePathPrefix = "/internal/gate/"

// api's verify file among its secret_files: SHA-256 digests only, never a bearer.
const InternalGateVerifyFileName = "internal-gate-verify.yml"

// A caller's credential file among its secret_files.
func InternalGateCredentialFileName(caller InternalGateCaller) string {
	return "internal-gate-" + string(caller) + ".yml"
}

// The internal gate's credential format, each limit a field whose default is the format's value (QD-702).
type InternalGateSettings struct {
	// The bytes of one bearer: 256 bits, sent as unpadded base64url. A format limit both ends hold alike, so a
	// credential file of any other size is refused.
	BearerByteCount int
}

func DefaultInternalGateSettings() *InternalGateSettings {
	return &InternalGateSettings{
		BearerByteCount: 32,
	}
}

// A bearer's encoding.
var internalGateBearerEncoding = base64.RawURLEncoding

// Who calls an internal route, by the bearer it carries: §19.4's services with no Postgres, and the platform
// listener, whose role-mail notices only api files (§21.8). Each route lists the classes it takes.
type InternalGateCaller string

const (
	InternalGateCallerEvs     InternalGateCaller = "evs"
	InternalGateCallerGkm     InternalGateCaller = "gkm"
	InternalGateCallerSockets InternalGateCaller = "sockets"
	InternalGateCallerDns     InternalGateCaller = "dns"
	InternalGateCallerTlsedge InternalGateCaller = "tlsedge"
	InternalGateCallerMxedge  InternalGateCaller = "mxedge"
	// smtpedge's quota surface and its gate's reads (SMTP-M9-20)
	InternalGateCallerSmtpedge InternalGateCaller = "smtpedge"
	// connect's contract gate in CreateContract, which reads projections through api (QD-680)
	InternalGateCallerConnect InternalGateCaller = "connect"
	// an edge block's platform credential (QD-812): tlsedge, mxedge's router and smtpedge each mount it, and it
	// reaches only the route that mints the block's own urnetwork-edge clients' jwts and, beside each, the
	// client's sockets token (EdgeClientMintPath; QD-1054), and the route mxedge's direct-MX prober records each
	// probe's outcome on (MailDirectMxProbeGatePath; QD-1103), which moves only rows a Team's admin named
	InternalGateCallerEdge InternalGateCaller = "edge"
	// the platform listener's role-mail intake (owner decision 612; QD-1121): mxedge-platform alone mounts it, and it
	// reaches only the route that files a role mail's notice (AbuseNoticeGatePath), whose one effect is a page at
	// any hour, so no edge block's bearer can page the rota, and the route that answers the public mail key its report
	// intake seals a network's reports to (smtpedgeservice.SmtpReportKeyGatePath; plan-SMTP-report-seal-key)
	InternalGateCallerMxedgePlatform InternalGateCaller = "mxedge-platform"
	// taskworker, whose compute_direct_settle has a usage lookup signed on the compute hosts (DESIGN-COMPUTE §10.5): it
	// reaches only the compute block's own signing route (computesign.Path), whose verify file is the block's own
	InternalGateCallerTaskworker InternalGateCaller = "taskworker"
)

// Every class this release knows, in the order declared: the one list a class joins, which known reads and
// `sidecarctl internal bearer-keygen` draws for (QD-1102), so a class added here needs no change there.
func InternalGateCallers() []InternalGateCaller {
	return []InternalGateCaller{
		InternalGateCallerEvs,
		InternalGateCallerGkm,
		InternalGateCallerSockets,
		InternalGateCallerDns,
		InternalGateCallerTlsedge,
		InternalGateCallerMxedge,
		InternalGateCallerSmtpedge,
		InternalGateCallerConnect,
		InternalGateCallerEdge,
		InternalGateCallerMxedgePlatform,
		InternalGateCallerTaskworker,
	}
}

// Whether a class is one this release knows.
func (self InternalGateCaller) known() bool {
	return slices.Contains(InternalGateCallers(), self)
}

// A credential file or verify file that cannot be used. The text names the part, never a bearer.
var ErrInternalGateCredentialRefused = errors.New("internal gate credential refused")

// The line number a YAML decoder's error names first, which is the line it failed at.
var internalGateYamlLinePattern = regexp.MustCompile(`line ([0-9]+)`)

// What a refusal says of a file the YAML decoder refuses: that it does not parse, and at which line. The decoder's
// own words quote the start of a value, which in these files can be a bearer written where the format wants a map,
// so they are not passed on.
func internalGateYamlRefusal(err error) string {
	if match := internalGateYamlLinePattern.FindStringSubmatch(err.Error()); match != nil {
		return "does not parse at line " + match[1]
	}
	return "does not parse"
}

// One caller's entry in the verify file.
type internalGateVerifyEntryYaml struct {
	Class  string   `yaml:"class"`
	Sha256 []string `yaml:"sha256"`
}

// One digest a bearer may hash to, and its class.
type internalGateDigest struct {
	caller InternalGateCaller
	digest [sha256.Size]byte
}

// api's view of its verify file. Safe for concurrent use; no I/O.
type InternalGateVerifier struct {
	digests []internalGateDigest
}

// Reads the verify file: a map of caller name to its class and the SHA-256, in hex, of each bearer it may send,
// its current and its previous during a rotation:
//
//	evs: {class: evs, sha256: [<hex>, <hex>]}
func NewInternalGateVerifier(data []byte) (*InternalGateVerifier, error) {
	refuse := func(format string, arguments ...any) error {
		return fmt.Errorf("%w: %s: %s", ErrInternalGateCredentialRefused, InternalGateVerifyFileName, fmt.Sprintf(format, arguments...))
	}
	entries := map[string]internalGateVerifyEntryYaml{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&entries); err != nil {
		return nil, refuse("%s", internalGateYamlRefusal(err))
	}
	self := &InternalGateVerifier{}
	for callerName, entry := range entries {
		caller := InternalGateCaller(entry.Class)
		if !caller.known() {
			return nil, refuse("%s names no class", callerName)
		}
		if len(entry.Sha256) == 0 {
			return nil, refuse("%s holds no digest", callerName)
		}
		for _, text := range entry.Sha256 {
			digest, err := hex.DecodeString(text)
			if err != nil || len(digest) != sha256.Size {
				return nil, refuse("%s holds a digest that is not SHA-256 in hex", callerName)
			}
			self.digests = append(self.digests, internalGateDigest{caller: caller, digest: [sha256.Size]byte(digest)})
		}
	}
	if len(self.digests) == 0 {
		return nil, refuse("no caller")
	}
	return self, nil
}

// The class whose bearer the request carries, or false for none or one the verify file does not hold. It hashes
// the bearer and compares the digest with every digest in constant time, with no early exit, so the time taken
// says nothing of which caller, if any, it matched.
func (self *InternalGateVerifier) Authenticate(request *http.Request) (InternalGateCaller, bool) {
	bearer, ok := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !ok || bearer == "" {
		return "", false
	}
	digest := sha256.Sum256([]byte(bearer))
	var caller InternalGateCaller
	matched := 0
	for index := range self.digests {
		if subtle.ConstantTimeCompare(digest[:], self.digests[index].digest[:]) == 1 {
			caller = self.digests[index].caller
			matched = 1
		}
	}
	return caller, matched == 1
}

// api's verify file from its vault. An error names the part, and api then refuses every internal route.
func LoadInternalGateVerifier() (*InternalGateVerifier, error) {
	resource, err := Vault.SimpleResource(InternalGateVerifyFileName)
	if err != nil {
		return nil, fmt.Errorf("%w: no %s: %v", ErrInternalGateCredentialRefused, InternalGateVerifyFileName, err)
	}
	data, err := resource.BytesE()
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrInternalGateCredentialRefused, InternalGateVerifyFileName, err)
	}
	return NewInternalGateVerifier(data)
}

// One caller's credential file: its current bearer and, during a rotation, the previous one, each 256 bits in
// unpadded base64url.
type internalGateCredentialYaml struct {
	Current  string `yaml:"current"`
	Previous string `yaml:"previous"`
}

// Reads a caller's credential file and returns the bearer it sends: current. Both values must be well formed, so
// a file broken in its previous half is caught before a rotation needs it.
func ParseInternalGateCredential(data []byte) (string, error) {
	settings := DefaultInternalGateSettings()
	credential := &internalGateCredentialYaml{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(credential); err != nil {
		return "", fmt.Errorf("%w: credential file: %s", ErrInternalGateCredentialRefused, internalGateYamlRefusal(err))
	}
	for _, bearer := range []string{credential.Current, credential.Previous} {
		if bearer == "" {
			continue
		}
		raw, err := internalGateBearerEncoding.DecodeString(bearer)
		if err != nil || len(raw) != settings.BearerByteCount {
			return "", fmt.Errorf("%w: a bearer that is not 256 bits in base64url", ErrInternalGateCredentialRefused)
		}
	}
	if credential.Current == "" {
		return "", fmt.Errorf("%w: no current bearer", ErrInternalGateCredentialRefused)
	}
	return credential.Current, nil
}

// The caller's bearer from its vault. An error names the part, never the bearer, and the caller then sends
// nothing.
func LoadInternalGateCredential(caller InternalGateCaller) (string, error) {
	if !caller.known() {
		return "", fmt.Errorf("%w: %q is no caller", ErrInternalGateCredentialRefused, caller)
	}
	fileName := InternalGateCredentialFileName(caller)
	resource, err := Vault.SimpleResource(fileName)
	if err != nil {
		return "", fmt.Errorf("%w: no %s: %v", ErrInternalGateCredentialRefused, fileName, err)
	}
	data, err := resource.BytesE()
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrInternalGateCredentialRefused, fileName, err)
	}
	return ParseInternalGateCredential(data)
}
