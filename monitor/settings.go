package monitor

import (
	"context"
	"fmt"
	"io"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// AddressMode selects which configured address is used for SSH.
type AddressMode string

const (
	AddressModeLAN     AddressMode = "lan"
	AddressModeOverlay AddressMode = "overlay"
)

// HostSettings describes one monitored host and its roles.
type HostSettings struct {
	Name           string
	LANAddress     string
	OverlayAddress string
	Roles          []string
	scopeEndpoints []string

	// SSHUser and SSHKeyPaths override the environment-wide SSH identity for
	// infrastructure hosts whose administrative account is deliberately
	// separate from service hosts, such as the management VPN server. Empty
	// values inherit SignalSettings.
	SSHUser     string
	SSHKeyPaths []string

	// PgBouncerInstances declares indexes 1 through this count on a pg-primary
	// host. Zero or a negative count leaves the pool census unknown.
	PgBouncerInstances int

	RedisEntryPort int
	RedisNodePorts []int
	// RedisExpectedReplicas arms SIGNALS.md §3.6 replica-cover. Zero is a
	// valid explicit dark state for today's no-replica topology.
	RedisExpectedReplicas int

	// Proxy arms SIGNALS.md §14.5 for this host. Live service allocations are
	// discovered from running containers on every probe; no dynamic port is
	// cached here.
	Proxy *ProxyHostSettings

	// EdgeIPv6 is derived from the active services.yml LB version. It is not
	// duplicated in monitor.yml, so public probes always compare the live host
	// with the same configured identity used by warpctl.
	EdgeIPv6 []EdgeIPv6InterfaceSettings

	// PublicLB is the complete non-transparent public-interface inventory from
	// the active services.yml version. Certificate probes use both configured
	// address families without allowing DNS health selection to hide one edge.
	PublicLB []PublicLBInterfaceSettings

	// Subtensor arms SIGNALS.md §17.1 for this host. Stable chain identity and
	// node endpoints live in monitor.yml so the reusable probe does not bake a
	// testnet/mainnet choice into its implementation.
	Subtensor *SubtensorHostSettings

	// Backup arms SIGNALS.md §11.22 for this host. These are the dedicated
	// direct SSH endpoints used for bulk archive traffic; the monitor's own
	// connection to the host can still use its management overlay address.
	Backup *BackupHostSettings
}

// BackupHostSettings identifies the direct bulk-transfer endpoints for the
// PostgreSQL and Redis archive sources. Source values include the SSH user so
// they can be compared losslessly with the effective systemd environment.
type BackupHostSettings struct {
	PGSource    string
	PGPort      int
	RedisSource string
	RedisPort   int
}

// SubtensorHostSettings describes one Subtensor deployment and its external
// reference chain. The reference RPC is observational only; node traffic keeps
// using the configured archive/lightnode gateways.
type SubtensorHostSettings struct {
	// The Compose launcher unit of the node this host serves; empty is the
	// original testnet archive's subtensor.service.
	LauncherUnit               string
	PublicRPCURL               string
	ExpectedChain              string
	ExpectedGenesisHash        string
	ExpectedSpecName           string
	ExpectedSpecVersion        int64
	ExpectedTransactionVersion int64
	ExpectedEVMChainID         string
	WarpMaxLag                 int64
	Nodes                      []SubtensorNodeSettings
}

// SubtensorNodeSettings is one independently checked local RPC/gateway pair.
type SubtensorNodeSettings struct {
	Name             string
	SyncMode         string
	RPCPort          int
	GatewayPort      int
	ContainerName    string
	ExpectedImage    string
	ExpectedDataPath string
}

// EdgeIPv6InterfaceSettings describes one configured public IPv6 LB path.
// ProbeHostname supplies TLS SNI while Address pins the request to this exact
// interface instead of allowing DNS health selection to hide one failed edge.
type EdgeIPv6InterfaceSettings struct {
	Interface string

	// Block is the exact Warp LB block argument. Warp deliberately uses the
	// shorter interface name in the systemd unit name, so the two identities
	// are not interchangeable.
	Block string

	Address       string
	ProbeHostname string
}

// PublicLBInterfaceSettings identifies both public addresses owned by one
// non-transparent load-balancer interface. An address family may be empty when
// that interface is intentionally single-stack.
type PublicLBInterfaceSettings struct {
	Interface   string
	IPv4Address string
	IPv6Address string
}

// ProxyHostSettings contains only stable public/routing identity. Address
// families are "ipv4" and/or "ipv6"; both are checked when omitted.
type ProxyHostSettings struct {
	PublicHostname   string
	PublicInterface  string
	RoutingTable     int
	LoadBalancerUnit string
	AddressFamilies  []string
}

// PostgreSQLSettings contains the connection facts used by the remote psql
// transport. Password is sent on stdin, never as a command-line argument.
type PostgreSQLSettings struct {
	Port          int
	PgBouncerPort int
	User          string
	Password      string
	Database      string
	// Zero inherits the existing 30-second statement budget. Negative,
	// fractional-millisecond or PostgreSQL-unrepresentable values refuse use.
	StatementTimeout time.Duration
	// The pg-freeze write heartbeat (SIGNALS.md §2.2b), which writes on its
	// own direct session to Port with these credentials. Zero fields take
	// DefaultPgFreezeHeartbeatSettings.
	FreezeHeartbeat PgFreezeHeartbeatSettings
}

// Connection and statement defaults have one source for both SQL paths.
func DefaultPostgreSQLSettings() PostgreSQLSettings {
	return PostgreSQLSettings{Port: 5432, PgBouncerPort: 6432, StatementTimeout: 30 * time.Second, FreezeHeartbeat: DefaultPgFreezeHeartbeatSettings()}
}

// PostgreSQL's integer millisecond GUC must represent the exact owner budget.
func pgStatementTimeoutMillis(timeout time.Duration) (int64, error) {
	if timeout == 0 {
		timeout = DefaultPostgreSQLSettings().StatementTimeout
	}
	milliseconds := int64(timeout / time.Millisecond)
	if timeout <= 0 || timeout%time.Millisecond != 0 || milliseconds != int64(int32(milliseconds)) {
		return 0, fmt.Errorf("monitor: PostgreSQL statement timeout must be positive whole representable milliseconds")
	}
	return milliseconds, nil
}

// Separate admin and query-role credentials stay in memory. QueryDomain is the
// native primary services domain, not an arbitrary endpoint or proxy override.
// The complete effective value participates in private generation comparison.
type GrafanaSettings struct {
	AdminPassword string
	QueryDomain   string
	QueryUsername string
	QueryPassword string
}

// AlertNotificationSettings configures the continuous watcher's optional
// outbound notifiers (alert_slack.go, alert_pager.go), from vault monitor.yml
// alerts. It is not a probe input, but it is compared with the rest of the
// settings so a changed webhook makes a running watcher that posts stale;
// cli/monitor drops each webhook for a watcher that never uses it. Both are
// credentials: neither is rendered into an alert, log line, or message.
type AlertNotificationSettings struct {
	SlackWebhookUrl string
	PagerWebhookUrl string
}

// GooglePlayReportingSettings carries the dedicated, read-only service-account
// identity used by SIGNALS.md §20.1. Enabled distinguishes an intentionally
// absent optional Vault resource from a present but incomplete credential. The
// latter must remain observable instead of silently disabling the probe.
type GooglePlayReportingSettings struct {
	Enabled      bool
	PackageName  string
	ClientEmail  string
	PrivateKey   string
	PrivateKeyID string
	TokenURL     string
	LoadError    error
}

// AppleReportingSettings carries the App Store Connect team key used by
// SIGNALS.md §20.2. The App ID comes from the existing apple.yml application
// identity; only the reporting key lives in the optional dedicated resource.
type AppleReportingSettings struct {
	Enabled    bool
	AppID      string
	IssuerID   string
	KeyID      string
	PrivateKey string
	LoadError  error
}

// CredentialRequirement is a secret-free readiness result assembled while
// loading an environment. It deliberately retains only resource names, status,
// and missing field names: credential values and parser input never enter a
// SignalSettings value, an Alert, or monitor state.
//
// Required means the integration is expected to work in this environment. An
// absent optional resource is healthy; once an optional resource is present,
// it must still be complete and parseable so a half-configured integration
// cannot disappear silently.
type CredentialRequirement struct {
	Key           string
	Resource      string
	Purpose       string
	Required      bool
	Present       bool
	Malformed     bool
	MissingFields []string
	// ActivationUnknown means the consumer's Config could not be loaded or
	// validated. No Vault inspection or required/optional verdict is implied.
	ActivationUnknown bool
}

// SourceAttributionSettings arms SIGNALS.md §8.8. Each configured expected
// address is checked through its family-specific endpoint from the monitor
// runner itself, so a healthy API process cannot hide lost client identity.
type SourceAttributionSettings struct {
	IPv4URL      string
	IPv6URL      string
	ExpectedIPv4 string
	ExpectedIPv6 string
}

// DNSAliasSettings arms SIGNALS.md §18.3. The expected records are an
// operator-owned desired state from monitor.yml; the probe never learns its
// baseline from the DNS answers it is intended to verify.
type DNSAliasSettings struct {
	Enabled        bool
	ManagedDomains []string
	ExpectedA      []string
	ExpectedAAAA   []string
}

// Publisher preferences come from the owning Xops inventory, not live hosts.
// Values are compared in memory and never rendered into alerts.
type MimirPublisherSettings struct {
	PreferredFronts map[string]string
	LoadState       string
}

// Row is one machine-readable PostgreSQL result row.
type Row []string

// SignalSource is the synthetic-test and alternate-transport seam for
// signals. Production leaves Source nil and uses the SSH implementation built
// from the remaining SignalSettings fields.
type SignalSource interface {
	PostgreSQL(ctx context.Context, query string) ([]Row, error)
	Redis(ctx context.Context, host HostSettings, port int, args ...string) (string, error)
	Host(ctx context.Context, host HostSettings, command string) (string, error)
}

// TimedSignalSource optionally supports commands whose timeout differs from
// SignalSettings.CommandTimeout.
type TimedSignalSource interface {
	HostTimeout(ctx context.Context, host HostSettings, command string, timeout time.Duration) (string, error)
}

// LocalSignalSource optionally provides local commands such as warpctl.
type LocalSignalSource interface {
	Local(ctx context.Context, name string, args ...string) (string, error)
}

// TCPExchangeSignalSource optionally supplies a synthetic or alternate raw
// TCP exchange. It is used for protocol-level probes where a listening socket
// alone is not proof that the expected service owns the public path.
type TCPExchangeSignalSource interface {
	TCPExchange(ctx context.Context, network, address string, payload []byte, responseBytes int) ([]byte, error)
}

// TLSCertificateObservation is the peer certificate chain from a bounded TLS
// handshake plus the ordinary system-root verification result. Certificates
// contain DER bytes in peer order; an expired or mismatched leaf remains
// available even when VerifyError is non-nil so a signal can classify it.
type TLSCertificateObservation struct {
	Certificates [][]byte
	VerifyError  error
}

// TLSCertificateSignalSource optionally supplies synthetic or alternate TLS
// certificate observations. Production uses the monitor's direct connector;
// tests implement this seam without opening network sockets.
type TLSCertificateSignalSource interface {
	TLSCertificates(ctx context.Context, network, address, serverName string) (TLSCertificateObservation, error)
}

// DNSRecordType is one DNS record type a probe asks for. SIGNALS.md §18.3
// checks only the address families, DNSRecordA and DNSRecordAAAA; §28.2 asks
// public resolvers for the extender record name's DNSRecordTXT over the wire
// query path.
type DNSRecordType string

const (
	DNSRecordA    DNSRecordType = "A"
	DNSRecordAAAA DNSRecordType = "AAAA"
	DNSRecordTXT  DNSRecordType = "TXT"
)

// DNSResponseCode is the bounded response classification retained by the DNS
// probe. Raw wire errors, nameserver identities, and answer addresses are not
// copied into alerts.
type DNSResponseCode string

const (
	DNSResponseSuccess       DNSResponseCode = "success"
	DNSResponseNameError     DNSResponseCode = "name-error"
	DNSResponseServerFailure DNSResponseCode = "server-failure"
	DNSResponseRefused       DNSResponseCode = "refused"
	DNSResponseOther         DNSResponseCode = "other"
)

// DNSResponseObservation is one structurally decoded DNS answer. Addresses
// are compared in memory and reduced to counts before an Alert is created.
type DNSResponseObservation struct {
	Addresses     []string
	ResponseCode  DNSResponseCode
	Authoritative bool
	CNAMECount    int
	// the values of a TXT question's answer, each record's character strings
	// joined as a client joins them, in answer order
	Texts []string
}

// DNSAuthoritativeObservation aggregates one direct response per discovered
// authoritative nameserver. FailedNameservers preserves partial visibility
// without retaining resolver or endpoint details.
type DNSAuthoritativeObservation struct {
	NameserverCount   int
	FailedNameservers int
	Responses         []DNSResponseObservation
}

// DNSAliasSignalSource optionally supplies synthetic or alternate DNS
// observations. Production uses native bounded DNS wire queries.
type DNSAliasSignalSource interface {
	DNSAuthoritative(ctx context.Context, zone, hostname string, recordType DNSRecordType) (DNSAuthoritativeObservation, error)
	DNSRecursive(ctx context.Context, hostname string, recordType DNSRecordType) (DNSResponseObservation, error)
}

// DNSTxtSignalSource optionally supplies one resolver's answer to a name's TXT
// question, with an EDNS client subnet when clientSubnet is valid, for
// SIGNALS.md §28.2. Production asks the resolver over the DNS wire protocol
// (UDP, then TCP when truncated).
type DNSTxtSignalSource interface {
	DNSTxt(ctx context.Context, resolver, hostname string, clientSubnet netip.Prefix) (DNSResponseObservation, error)
}

// DNSAddressSignalSource optionally supplies one resolver's answer to a name's
// A question, for SIGNALS.md §28.2, which asks it of a plain resolver that
// left the TXT question unanswered. Production asks over the DNS wire
// protocol (UDP, then TCP when truncated).
type DNSAddressSignalSource interface {
	DNSAddress(ctx context.Context, resolver, hostname string) (DNSResponseObservation, error)
}

// DNSDohSignalSource optionally supplies one DoH server's answer to a name's
// TXT question, with an EDNS client subnet when clientSubnet is valid, for
// SIGNALS.md §28.2: the HTTP status and the body, read to at most maxBytes+1
// bytes. Production asks the server over https as a client asks it (an RFC
// 8484 GET).
type DNSDohSignalSource interface {
	DNSDohTxt(ctx context.Context, dohUrl, hostname string, maxBytes int, clientSubnet netip.Prefix) (int, []byte, error)
}

// DNSAuthoritativeTxtSignalSource optionally supplies the authoritative
// nameservers of the zone that holds a name, and their answer to its TXT
// question, with an EDNS client subnet when clientSubnet is valid, for
// SIGNALS.md §28.2. Production discovers the nameservers through the platform
// resolver and asks them over TCP.
type DNSAuthoritativeTxtSignalSource interface {
	DNSNameservers(ctx context.Context, name string) ([]string, error)
	DNSTxtAuthoritative(ctx context.Context, hostname string, servers []string, clientSubnet netip.Prefix) (DNSResponseObservation, error)
}

// SettingsGenerationCheck compares the immutable settings already owned by a
// monitor with the effective settings available now. The implementation keeps
// the fresh values only for the duration of the comparison. Freshness Alerts
// may expose fixed mismatch categories, never resource contents, map keys,
// identifiers, endpoint values or credential-derived fingerprints.
type SettingsGenerationCheck func(ctx context.Context, startup SignalSettings) (current bool, err error)

// SignalSettingsLoader returns one complete effective settings snapshot.
// Command wrappers use it to reapply their immutable CLI overrides before a
// generation comparison.
type SignalSettingsLoader func() (SignalSettings, error)

// StreamingSignalSource optionally provides long-running local streams. It is
// used by the standing SIGNALS.md §1.5 log collector.
type StreamingSignalSource interface {
	StreamLocal(ctx context.Context, name string, args ...string) (*exec.Cmd, io.ReadCloser, error)
}

// SignalSettings is all runtime input shared by probes. SSHKeyPaths may hold
// multiple identity files for a mixed fleet; each becomes an explicit ssh -i
// option. Source can be supplied by tests to keep every probe synthetic.
type SignalSettings struct {
	Environment string
	// PublicDomain is the active services.yml domain used to construct
	// environment-scoped public health hostnames without duplicating them in
	// monitor.yml.
	PublicDomain string
	// WebsiteDomain is the canonical product site present in services.yml's
	// managed domains. It arms focused static-site contract probes without
	// hard-coding a production hostname into alternate environments.
	WebsiteDomain string
	// ManagerHostname is armed only when the active services.yml exposes the
	// manager alias. It prevents alternate environments from probing a hostname
	// they do not own while keeping the source of truth out of monitor.yml.
	ManagerHostname string
	// LogServices is the active services.yml service inventory used to start
	// standing log streams without querying the remote artifact registry.
	// Alternate callers may leave it empty to use warpctl discovery.
	LogServices []string
	// LogServiceBlocks is the active services.yml block inventory. Probes use
	// it for exact expected-process denominators, and a service-wide Loki
	// overlap uses it for bounded per-block continuation when the result cap is
	// reached.
	LogServiceBlocks map[string][]string
	// LogServiceHosts is active services.yml placement, independent of monitor
	// host exclusions. Hosts × blocks is the desired service-slot inventory;
	// missing placement remains unknown rather than an observed-series count.
	LogServiceHosts map[string][]string
	// ProxyPathExpectedHosts is the active services.yml proxy-host count. It
	// lets §14.5 distinguish an environment with no proxy service from a
	// broken inventory join that would otherwise produce a silent green run.
	ProxyPathExpectedHosts int
	// VerificationEnabled is the canonical st-subsystem feature intent. It lets
	// task probes distinguish a legitimately slow or misconfigured enabled
	// verification job from a stale recurring chain that must not exist while
	// the subsystem is explicitly disabled.
	VerificationEnabled bool
	// STConfigStatus is Main's privacy-safe desired-state classification.
	// It distinguishes an explicit disable from an enabled configuration whose
	// deployment namespace is invalid, without rendering that namespace or
	// treating the monitor process's environment as deployed-runtime evidence.
	STConfigStatus STConfigurationStatus
	// STDeploymentKey is the exact active chain/coordinator namespace used by
	// the ST mirror. It is compared in memory and must never be rendered into
	// alerts; an empty value keeps missing or disabled configuration distinct
	// from a deployment that legitimately finalized epoch zero.
	STDeploymentKey string

	// Reviewed §22.1--§22.5 read scope with the sn.yml deployment identity.
	SubnetCorrectness *SubnetCorrectnessSettings
	// Independently enrolled historical payout objects; missing inputs stay unknown.
	SubnetArtifacts *SubnetArtifactSettings
	// Subnet family read budgets and optional enrollment (SIGNALS.md §22.6-§22.9).
	SubnetReplay *SubnetReplaySettings
	// Reviewed public deployment identity from Config sn.yml; never rendered.
	SubnetDeployment *SubnetReplayPin

	// ContractDegradationConfig is strict desired degraded.yml authority,
	// separate from deployed consumer configuration and its cached decisions.
	ContractDegradationConfig ContractDegradationConfigStatus

	SSHUser     string
	SSHDevUser  string
	SSHKeyPaths []string
	AddressMode AddressMode

	Hosts []HostSettings
	// Routers are explicitly enrolled read-only targets, never Linux hosts.
	Routers   []RouterSettings
	PublicUdp PublicUdpSettings
	// LbAltStatus is the lb status enrollment of monitor.yml lbalt_status
	// (SIGNALS.md §16.10). It carries the route prefix from services.yml
	// lb_hidden_prefixes privately; absent enrollment leaves it off.
	LbAltStatus LbAltStatusSettings
	// ObserverOverlay is the operator's contract for the monitor host's own
	// route to inventory overlay addresses (SIGNALS.md §1.7). Empty leaves
	// overlay route attribution explicitly unknown.
	ObserverOverlay ObserverOverlaySettings
	// DnsCanary is §12.6's dns canary at this monitor (SIGNALS.md §34.1): monitor.yml's dns_canary block
	// beside dns.yml. nil reports the canary configured off.
	DnsCanary *DnsCanarySettings
	// SidecarStorage is the sidecar's storage signals (SIGNALS.md §30): monitor.yml's file_clusters and
	// sidecar_dump blocks. nil reports them configured off.
	SidecarStorage *SidecarStorageSettings
	// SidecarSlo is the sidecar services' SLO burn and failure signals (SIGNALS.md §31.1, §31.2):
	// monitor.yml's sidecar_services block. nil reports them configured off.
	SidecarSlo *SidecarSloSettings
	// LbSplitProbe is the lb interfaces' SNI split probe (SIGNALS.md §32.1): monitor.yml's lb_split_probe
	// block beside services.yml. nil reports it configured off.
	LbSplitProbe *LbSplitProbeSettings
	// Compute is DESIGN-COMPUTE §14.7's signal families (SIGNALS.md §33): monitor.yml's compute block. nil
	// reports every family configured off.
	Compute       *ComputeMonitorSettings
	disabledHosts []HostSettings
	// Private desired-input identity participates only in in-memory generation checks.
	routerDesiredGeneration [32]byte
	// ExcludedHosts is an exact, process-owned observation policy. Hosts remain
	// authoritative topology; exclusions never remove placements or capacity.
	ExcludedHosts []string
	PostgreSQL    PostgreSQLSettings
	// Nil selects fresh default census bounds; explicit nonpositive bounds
	// refuse the observation rather than removing planner admission.
	MigrationCensus   *MigrationCensusSettings
	Grafana           GrafanaSettings
	GooglePlay        GooglePlayReportingSettings
	AppleReporting    AppleReportingSettings
	Credentials       []CredentialRequirement
	SourceAttribution SourceAttributionSettings
	DNSAliases        DNSAliasSettings
	MimirPublishers   MimirPublisherSettings
	// AlertNotifications is read by cli/monitor only; signals ignore it.
	AlertNotifications AlertNotificationSettings
	// APIReleaseProof is an explicit, finite local release expectation. Nil
	// leaves the optional release diagnostic off without remote contact.
	APIReleaseProof *APIReleaseProofSettings
	// PGQuerySampleContinuous schedules bounded catalog samples indefinitely.
	// PGQuerySampleUntil instead arms one expiring sample; modes are exclusive.
	PGQuerySampleContinuous bool
	PGQuerySampleUntil      time.Time
	StateDir                string
	sharedSshAdmission      sshAdmissionBackend
	// SettingsGenerationCheck is armed by LoadSignalSettings. Embedders that
	// assemble SignalSettings directly may omit it; synthetic tests inject it
	// without touching Config or Vault.
	SettingsGenerationCheck SettingsGenerationCheck
	// Private process-only witness; only the scheduled freshness callback uses
	// it. It is excluded from complete desired-settings equality.
	settingsGenerationWitness *settingsGenerationWitness
	// Optional per-execution coverage sink, including healthy and unavailable
	// observations. The callback must return promptly; errors remain visible.
	UrlProbeCoverageObserver func(UrlProbeCoverageObservation) error
	// Retains every validated selection reason, including observations that do
	// not cross an alert threshold. No request or target identities are retained.
	ProviderSelectionObserver func(ProviderSelectionObservation) error

	SSHConnectTimeout time.Duration
	CommandTimeout    time.Duration

	Source SignalSource
	Now    func() time.Time

	runtime *signalRuntime
}

type signalRuntime struct {
	baseline       *baselineStore
	baselineErr    error
	remoteCommands *hostCommandLimiter
}

// ExcludeEdgeIPv6Hosts returns settings with exact public IPv6 probes disabled
// only for the named hosts. Other probes and other hosts remain enabled.
// Unknown names fail closed so an operational pause cannot silently miss its
// intended target.
func ExcludeEdgeIPv6Hosts(settings SignalSettings, names ...string) (SignalSettings, error) {
	requested := map[string]bool{}
	for _, name := range names {
		requested[name] = false
	}
	filtered := settings
	filtered.Hosts = append([]HostSettings(nil), settings.Hosts...)
	for i := range filtered.Hosts {
		if _, ok := requested[filtered.Hosts[i].Name]; !ok {
			continue
		}
		requested[filtered.Hosts[i].Name] = true
		filtered.Hosts[i].EdgeIPv6 = nil
	}
	for name, found := range requested {
		if !found {
			return SignalSettings{}, fmt.Errorf("monitor: excluded IPv6 host %q is not configured", name)
		}
	}
	return filtered, nil
}

func (s SignalSettings) withDefaults() SignalSettings {
	if s.MigrationCensus == nil {
		bounds := DefaultMigrationCensusSettings()
		s.MigrationCensus = &bounds
	} else {
		bounds := *s.MigrationCensus
		s.MigrationCensus = &bounds
	}
	s.APIReleaseProof = cloneAPIReleaseProofSettings(s.APIReleaseProof)
	s.SubnetCorrectness = cloneSubnetCorrectnessSettings(s.SubnetCorrectness)
	s.SubnetArtifacts = cloneSubnetArtifactSettings(s.SubnetArtifacts)
	s.SubnetReplay = cloneSubnetReplaySettings(s.SubnetReplay)
	s.SubnetDeployment = cloneSubnetReplayPin(s.SubnetDeployment)
	s.Routers = cloneRouterSettings(s.Routers)
	s.PublicUdp = clonePublicUdpSettings(s.PublicUdp)
	s.LbAltStatus = cloneLbAltStatusSettings(s.LbAltStatus)
	s.ObserverOverlay = cloneObserverOverlaySettings(s.ObserverOverlay)
	s.DnsCanary = cloneDnsCanarySettings(s.DnsCanary)
	s.SidecarStorage = cloneSidecarStorageSettings(s.SidecarStorage)
	s.SidecarSlo = cloneSidecarSloSettings(s.SidecarSlo)
	s.LbSplitProbe = cloneLbSplitProbeSettings(s.LbSplitProbe)
	s.Compute = cloneComputeMonitorSettings(s.Compute)
	s.disabledHosts = cloneRouterScopeHosts(s.disabledHosts)
	if s.AddressMode == "" {
		s.AddressMode = AddressModeOverlay
	}
	if s.PostgreSQL.Port == 0 {
		s.PostgreSQL.Port = DefaultPostgreSQLSettings().Port
	}
	if s.PostgreSQL.PgBouncerPort == 0 {
		s.PostgreSQL.PgBouncerPort = DefaultPostgreSQLSettings().PgBouncerPort
	}
	if s.PostgreSQL.StatementTimeout == 0 {
		s.PostgreSQL.StatementTimeout = DefaultPostgreSQLSettings().StatementTimeout
	}
	s.PostgreSQL.FreezeHeartbeat = s.PostgreSQL.FreezeHeartbeat.withDefaults()
	if s.SourceAttribution.IPv4URL == "" {
		s.SourceAttribution.IPv4URL = "https://api-v4.bringyour.com/my-ip-info"
	}
	if s.SourceAttribution.IPv6URL == "" {
		s.SourceAttribution.IPv6URL = "https://api-v6.bringyour.com/my-ip-info"
	}
	if s.SSHConnectTimeout <= 0 {
		s.SSHConnectTimeout = 10 * time.Second
	}
	if s.CommandTimeout <= 0 {
		s.CommandTimeout = 60 * time.Second
	}
	if s.Now == nil {
		s.Now = time.Now
	}
	return s
}

func (s SignalSettings) withRuntime() SignalSettings {
	if s.runtime != nil {
		return s
	}
	s.runtime = &signalRuntime{
		remoteCommands: newHostCommandLimiter(maxConcurrentRemoteCommandsPerHost),
	}
	if s.StateDir != "" {
		s.runtime.baseline, s.runtime.baselineErr = newBaselineStore(filepath.Join(s.StateDir, "baseline"))
	}
	return s
}

// Validate checks settings after applying the same defaults used by signals.
func (s SignalSettings) Validate() error { return s.withDefaults().validate() }

func (s SignalSettings) validate() error {
	if _, err := pgStatementTimeoutMillis(s.PostgreSQL.StatementTimeout); err != nil {
		return err
	}
	if err := s.PostgreSQL.FreezeHeartbeat.validate(); err != nil {
		return err
	}
	if s.MigrationCensus == nil {
		return fmt.Errorf("monitor: migration census bounds are absent")
	}
	if err := s.MigrationCensus.validate(); err != nil {
		return err
	}
	if !s.PGQuerySampleUntil.IsZero() && s.PGQuerySampleUntil.After(s.Now().Add(24*time.Hour)) {
		return fmt.Errorf("monitor: bounded PG query sample expiry exceeds 24 hours")
	}
	if s.PGQuerySampleContinuous && !s.PGQuerySampleUntil.IsZero() {
		return fmt.Errorf("monitor: continuous and expiring PG sample modes are mutually exclusive")
	}
	if (s.PGQuerySampleContinuous || !s.PGQuerySampleUntil.IsZero()) && s.StateDir == "" {
		return fmt.Errorf("monitor: bounded PG query sample requires a private state directory")
	}
	if s.APIReleaseProof != nil {
		if err := s.APIReleaseProof.validate(); err != nil {
			return err
		}
		if s.StateDir == "" {
			return fmt.Errorf("monitor: API release proof requires a private state directory")
		}
	}
	if s.AddressMode != AddressModeLAN && s.AddressMode != AddressModeOverlay {
		return fmt.Errorf("monitor: unsupported address mode %q", s.AddressMode)
	}
	if err := s.STConfigStatus.validate(s.VerificationEnabled, s.STDeploymentKey); err != nil {
		return err
	}
	seenLogServices := map[string]struct{}{}
	for _, service := range s.LogServices {
		if service == "" || strings.TrimSpace(service) != service {
			return fmt.Errorf("monitor: invalid log service %q", service)
		}
		if _, ok := seenLogServices[service]; ok {
			return fmt.Errorf("monitor: duplicate log service %q", service)
		}
		seenLogServices[service] = struct{}{}
	}
	for service, blocks := range s.LogServiceBlocks {
		if _, ok := seenLogServices[service]; !ok {
			return fmt.Errorf("monitor: log blocks configured for unknown service %q", service)
		}
		seenBlocks := map[string]struct{}{}
		for _, block := range blocks {
			if block == "" || strings.TrimSpace(block) != block {
				return fmt.Errorf("monitor: invalid log block %q for service %q", block, service)
			}
			if _, ok := seenBlocks[block]; ok {
				return fmt.Errorf("monitor: duplicate log block %q for service %q", block, service)
			}
			seenBlocks[block] = struct{}{}
		}
	}
	for service, hosts := range s.LogServiceHosts {
		if _, ok := seenLogServices[service]; !ok {
			return fmt.Errorf("monitor: log hosts configured for unknown service %q", service)
		}
		seen := map[string]bool{}
		for _, name := range hosts {
			if name == "" || strings.TrimSpace(name) != name || seen[name] {
				return fmt.Errorf("monitor: invalid or duplicate service host")
			}
			seen[name] = true
		}
	}
	if _, err := ExcludeHosts(s); err != nil {
		return err
	}
	if err := validateRouterSettings(s); err != nil {
		return err
	}
	if err := validateRedisClusterInventory(s.Hosts); err != nil {
		return err
	}
	if s.Source != nil {
		return nil
	}
	if s.SSHUser == "" && s.SSHDevUser == "" {
		return fmt.Errorf("monitor: SSH user is required")
	}
	if len(s.Hosts) == 0 && len(s.Routers) == 0 {
		return fmt.Errorf("monitor: at least one host is required")
	}
	return nil
}

// validateRedisClusterInventory keeps a cluster that spans redis-cluster hosts
// addressable: node ports are globally unique, so a port names one node on
// one host, and exactly one host serves the entry port that cluster-wide
// observations use. A single redis-cluster host, or hosts that carry the role
// without Redis inventory, keep their previous meaning.
func validateRedisClusterInventory(hosts []HostSettings) error {
	redisHosts := 0
	entryHosts := []string{}
	nodePortHosts := map[int]string{}
	for _, h := range hosts {
		if !slices.Contains(h.Roles, "redis-cluster") {
			continue
		}
		redisHosts++
		if h.RedisEntryPort != 0 {
			entryHosts = append(entryHosts, h.Name)
		}
		for _, port := range h.RedisNodePorts {
			if port <= 0 || 65535 < port {
				return fmt.Errorf("monitor: redis-cluster host %s has invalid node port %d", h.Name, port)
			}
			if owner, ok := nodePortHosts[port]; ok {
				return fmt.Errorf("monitor: redis node port %d is configured on both %s and %s; node ports must be unique across redis-cluster hosts", port, owner, h.Name)
			}
			nodePortHosts[port] = h.Name
		}
	}
	for _, h := range hosts {
		if slices.Contains(h.Roles, "redis-cluster") && h.RedisEntryPort != 0 {
			if owner, ok := nodePortHosts[h.RedisEntryPort]; ok {
				return fmt.Errorf("monitor: redis entry port %d on %s is also a node port on %s", h.RedisEntryPort, h.Name, owner)
			}
		}
	}
	if 1 < len(entryHosts) {
		return fmt.Errorf("monitor: exactly one redis-cluster host may set redis.entry_port; found %d (%s)", len(entryHosts), strings.Join(entryHosts, ", "))
	}
	if 1 < redisHosts && 0 < len(nodePortHosts) && len(entryHosts) != 1 {
		return fmt.Errorf("monitor: a Redis cluster spanning %d redis-cluster hosts needs exactly one host with redis.entry_port; found %d", redisHosts, len(entryHosts))
	}
	return nil
}

func newProbeEnv(settings SignalSettings) (*probeEnv, error) {
	cfg := configFromSignalSettings(settings)
	var transport probeRunner
	if settings.Source != nil {
		transport = &sourceRunner{source: settings.Source}
	} else {
		transport = newRunner(cfg)
	}
	if len(settings.ExcludedHosts) != 0 || len(cfg.disabledHosts) != 0 || cfg.hasDisabledRouter() {
		transport = newHostScopeRunner(transport, cfg, settings.ExcludedHosts)
	}

	var baseline *baselineStore
	if settings.runtime != nil {
		if settings.runtime.baselineErr == nil {
			baseline = settings.runtime.baseline
		}
	} else if settings.StateDir != "" {
		// Baselines refine static bands but never gate direct probes. An
		// unavailable local state directory therefore degrades to static
		// thresholds, matching MONITOR.md §3.3.
		baseline, _ = newBaselineStore(filepath.Join(settings.StateDir, "baseline"))
	}
	var queryClient grafanaHTTPClient
	if settings.Source != nil {
		queryClient, _ = settings.Source.(grafanaHTTPClient)
		if queryClient == nil {
			queryClient = unavailableMimirQuerySource{}
		}
	}
	var artifactClient grafanaHTTPClient
	if settings.Source != nil {
		artifactClient, _ = settings.Source.(grafanaHTTPClient)
		if artifactClient == nil {
			artifactClient = unavailableSubnetArtifactClient{}
		}
	}
	return &probeEnv{cfg: cfg, runner: transport, baseline: baseline, now: settings.Now, mimirQueryClient: queryClient, subnetArtifactClient: artifactClient}, nil
}

func configFromSignalSettings(settings SignalSettings) *monitorConfig {
	census := DefaultMigrationCensusSettings()
	if settings.MigrationCensus != nil {
		census = *settings.MigrationCensus
	}
	cfg := &monitorConfig{
		env:                       settings.Environment,
		publicDomain:              settings.PublicDomain,
		websiteDomain:             settings.WebsiteDomain,
		managerHostname:           settings.ManagerHostname,
		logServices:               append([]string(nil), settings.LogServices...),
		logServiceBlocks:          cloneLogServiceBlocks(settings.LogServiceBlocks),
		logServiceHosts:           cloneLogServiceBlocks(settings.LogServiceHosts),
		proxyPathExpectedHosts:    settings.ProxyPathExpectedHosts,
		verificationEnabled:       settings.VerificationEnabled,
		stConfigStatus:            settings.STConfigStatus.normalized(),
		stDeploymentKey:           settings.STDeploymentKey,
		subnetCorrectness:         cloneSubnetCorrectnessSettings(settings.SubnetCorrectness),
		subnetArtifacts:           cloneSubnetArtifactSettings(settings.SubnetArtifacts),
		subnetReplay:              effectiveSubnetReplaySettings(settings.SubnetReplay),
		subnetReplayPin:           cloneSubnetReplayPin(settings.SubnetDeployment),
		contractDegradationConfig: settings.ContractDegradationConfig.normalized(),
		sshUser:                   settings.SSHUser,
		sshDevUser:                settings.SSHDevUser,
		sshKeyPaths:               append([]string(nil), settings.SSHKeyPaths...),
		addressMode:               string(settings.AddressMode),
		pgPort:                    settings.PostgreSQL.Port,
		pgbouncerPort:             settings.PostgreSQL.PgBouncerPort,
		pgUser:                    settings.PostgreSQL.User,
		pgPassword:                settings.PostgreSQL.Password,
		pgDb:                      settings.PostgreSQL.Database,
		pgStatementTimeout:        settings.PostgreSQL.StatementTimeout,
		grafanaAdminPassword:      settings.Grafana.AdminPassword,
		mimirQueryDomain:          settings.Grafana.QueryDomain,
		mimirQueryUsername:        settings.Grafana.QueryUsername,
		mimirQueryPassword:        settings.Grafana.QueryPassword,
		sourceIPv4URL:             settings.SourceAttribution.IPv4URL,
		sourceIPv6URL:             settings.SourceAttribution.IPv6URL,
		expectedSourceIPv4:        settings.SourceAttribution.ExpectedIPv4,
		expectedSourceIPv6:        settings.SourceAttribution.ExpectedIPv6,
		dnsAliases:                cloneDNSAliasSettings(settings.DNSAliases),
		mimirPublishers:           cloneMimirPublisherSettings(settings.MimirPublishers),
		apiReleaseProof:           cloneAPIReleaseProofSettings(settings.APIReleaseProof),
		pgQuerySampleUntil:        settings.PGQuerySampleUntil,
		pgQuerySampleContinuous:   settings.PGQuerySampleContinuous,
		publicUdp:                 clonePublicUdpSettings(settings.PublicUdp),
		lbAltStatus:               cloneLbAltStatusSettings(settings.LbAltStatus),
		observerOverlay:           cloneObserverOverlaySettings(settings.ObserverOverlay),
		dnsCanary:                 cloneDnsCanarySettings(settings.DnsCanary),
		sidecarStorage:            cloneSidecarStorageSettings(settings.SidecarStorage),
		sidecarSlo:                cloneSidecarSloSettings(settings.SidecarSlo),
		lbSplitProbe:              cloneLbSplitProbeSettings(settings.LbSplitProbe),
		compute:                   cloneComputeMonitorSettings(settings.Compute),
		stateDir:                  settings.StateDir,
		sharedSshAdmission:        settings.sharedSshAdmission,
		sshConnectTimeout:         settings.SSHConnectTimeout,
		commandTimeout:            settings.CommandTimeout,
		migrationCensus:           census,
	}
	if settings.runtime != nil {
		cfg.remoteCommands = settings.runtime.remoteCommands
	}
	if settings.SettingsGenerationCheck != nil {
		startup := settings
		startup.SubnetCorrectness = cloneSubnetCorrectnessSettings(settings.SubnetCorrectness)
		startup.SubnetArtifacts = cloneSubnetArtifactSettings(settings.SubnetArtifacts)
		startup.SubnetReplay = cloneSubnetReplaySettings(settings.SubnetReplay)
		startup.SubnetDeployment = cloneSubnetReplayPin(settings.SubnetDeployment)
		startup.Routers = cloneRouterSettings(settings.Routers)
		startup.PublicUdp = clonePublicUdpSettings(settings.PublicUdp)
		startup.LbAltStatus = cloneLbAltStatusSettings(settings.LbAltStatus)
		startup.ObserverOverlay = cloneObserverOverlaySettings(settings.ObserverOverlay)
		cfg.routerGenerationCheck = func(ctx context.Context) (bool, error) {
			return startup.SettingsGenerationCheck(ctx, startup)
		}
	}
	for _, configured := range settings.Routers {
		cfg.routers = append(cfg.routers, &host{
			name: configured.Name, lanIp: configured.LANAddress, overlayIp: configured.OverlayAddress,
			sshUser: configured.SSHUser, sshKeyPaths: append([]string(nil), configured.SSHKeyPaths...), disabled: configured.Disabled,
		})
	}
	for _, configured := range settings.disabledHosts {
		cfg.disabledHosts = append(cfg.disabledHosts, &host{
			name: configured.Name, lanIp: configured.LANAddress, overlayIp: configured.OverlayAddress, disabled: true,
			edgeIPv6: cloneEdgeIPv6Settings(configured.EdgeIPv6), publicLB: clonePublicLBSettings(configured.PublicLB), proxy: cloneProxyHostSettings(configured.Proxy),
			scopeEndpoints: append([]string(nil), configured.scopeEndpoints...),
		})
	}
	for _, configured := range settings.Hosts {
		h := &host{
			name:                  configured.Name,
			lanIp:                 configured.LANAddress,
			overlayIp:             configured.OverlayAddress,
			roles:                 append([]string(nil), configured.Roles...),
			sshUser:               configured.SSHUser,
			sshKeyPaths:           append([]string(nil), configured.SSHKeyPaths...),
			pgbouncerInstances:    configured.PgBouncerInstances,
			redisEntryPort:        configured.RedisEntryPort,
			redisExpectedReplicas: configured.RedisExpectedReplicas,
			proxy:                 cloneProxyHostSettings(configured.Proxy),
			edgeIPv6:              cloneEdgeIPv6Settings(configured.EdgeIPv6),
			publicLB:              clonePublicLBSettings(configured.PublicLB),
			subtensor:             cloneSubtensorHostSettings(configured.Subtensor),
			backup:                cloneBackupHostSettings(configured.Backup),
		}
		if len(configured.RedisNodePorts) > 0 {
			h.redisPorts = append([]int(nil), configured.RedisNodePorts...)
			h.redisNodeLo = configured.RedisNodePorts[0]
			h.redisNodeHi = configured.RedisNodePorts[len(configured.RedisNodePorts)-1]
		}
		cfg.hosts = append(cfg.hosts, h)
	}
	return cfg
}

func cloneDNSAliasSettings(settings DNSAliasSettings) DNSAliasSettings {
	settings.ManagedDomains = append([]string(nil), settings.ManagedDomains...)
	settings.ExpectedA = append([]string(nil), settings.ExpectedA...)
	settings.ExpectedAAAA = append([]string(nil), settings.ExpectedAAAA...)
	return settings
}

func cloneMimirPublisherSettings(settings MimirPublisherSettings) MimirPublisherSettings {
	if settings.PreferredFronts != nil {
		fronts := make(map[string]string, len(settings.PreferredFronts))
		for publisher, front := range settings.PreferredFronts {
			fronts[publisher] = front
		}
		settings.PreferredFronts = fronts
	}
	return settings
}

func cloneLogServiceBlocks(source map[string][]string) map[string][]string {
	if source == nil {
		return nil
	}
	cloned := make(map[string][]string, len(source))
	for service, blocks := range source {
		cloned[service] = append([]string(nil), blocks...)
	}
	return cloned
}

func hostSettingsFromHost(h *host) HostSettings {
	if h == nil {
		return HostSettings{}
	}
	return HostSettings{
		Name:                  h.name,
		LANAddress:            h.lanIp,
		OverlayAddress:        h.overlayIp,
		Roles:                 append([]string(nil), h.roles...),
		SSHUser:               h.sshUser,
		SSHKeyPaths:           append([]string(nil), h.sshKeyPaths...),
		PgBouncerInstances:    h.pgbouncerInstances,
		RedisEntryPort:        h.redisEntryPort,
		RedisNodePorts:        h.redisNodePorts(),
		RedisExpectedReplicas: h.redisExpectedReplicas,
		Proxy:                 cloneProxyHostSettings(h.proxy),
		EdgeIPv6:              cloneEdgeIPv6Settings(h.edgeIPv6),
		PublicLB:              clonePublicLBSettings(h.publicLB),
		Subtensor:             cloneSubtensorHostSettings(h.subtensor),
		Backup:                cloneBackupHostSettings(h.backup),
	}
}

func cloneProxyHostSettings(settings *ProxyHostSettings) *ProxyHostSettings {
	if settings == nil {
		return nil
	}
	clone := *settings
	clone.AddressFamilies = append([]string(nil), settings.AddressFamilies...)
	return &clone
}

func cloneEdgeIPv6Settings(settings []EdgeIPv6InterfaceSettings) []EdgeIPv6InterfaceSettings {
	return append([]EdgeIPv6InterfaceSettings(nil), settings...)
}

func clonePublicLBSettings(settings []PublicLBInterfaceSettings) []PublicLBInterfaceSettings {
	return append([]PublicLBInterfaceSettings(nil), settings...)
}

func cloneSubtensorHostSettings(settings *SubtensorHostSettings) *SubtensorHostSettings {
	if settings == nil {
		return nil
	}
	clone := *settings
	clone.Nodes = append([]SubtensorNodeSettings(nil), settings.Nodes...)
	return &clone
}

func cloneBackupHostSettings(settings *BackupHostSettings) *BackupHostSettings {
	if settings == nil {
		return nil
	}
	clone := *settings
	return &clone
}

type sourceRunner struct {
	source SignalSource
}

// migrationCensusSource reads the migration census in its bounded parts, or
// never sends it to a database. The method is unexported because the marker
// that asks for parts is private to this package: a source from outside cannot
// see it, and would send the whole census as one statement.
type migrationCensusSource interface {
	readsMigrationCensusInParts()
}

func (r *sourceRunner) pg(ctx context.Context, sql string) ([]pgRow, error) {
	if observation := migrationCensusFromContext(ctx); observation != nil && observation.settings.MaximumStatementBytes < len(sql) {
		// PostgreSQL takes over 11 GB to plan the whole census and answers no
		// cancel, timeout or barrier until it is done (MIGRATION-CENSUS.txt).
		if _, inParts := r.source.(migrationCensusSource); !inParts {
			return nil, &migrationCensusBoundError{bound: "undivided-statement", over: fmt.Sprintf("source %T would send its %d bytes as one statement, over the bound of %d",
				r.source, len(sql), observation.settings.MaximumStatementBytes)}
		}
	}
	rows, err := r.source.PostgreSQL(ctx, sql)
	if err != nil {
		return nil, err
	}
	converted := make([]pgRow, len(rows))
	for i, row := range rows {
		converted[i] = pgRow(row)
	}
	return converted, nil
}

func (r *sourceRunner) redis(ctx context.Context, h *host, port int, args ...string) (string, error) {
	out, err := r.redisRaw(ctx, h, port, args...)
	return strings.TrimSpace(out), err
}

func (r *sourceRunner) redisRaw(ctx context.Context, h *host, port int, args ...string) (string, error) {
	return r.source.Redis(ctx, hostSettingsFromHost(h), port, args...)
}

func (r *sourceRunner) shell(ctx context.Context, h *host, command string) (string, error) {
	return r.source.Host(ctx, hostSettingsFromHost(h), command)
}

func (r *sourceRunner) sshTimeout(ctx context.Context, h *host, command string, stdin string, timeout time.Duration) (string, error) {
	if stdin != "" {
		if withStdin, ok := r.source.(HostStdinSignalSource); ok {
			return withStdin.HostStdin(ctx, hostSettingsFromHost(h), command, stdin, timeout)
		}
		return "", fmt.Errorf("monitor: synthetic SignalSource cannot provide host stdin")
	}
	if timed, ok := r.source.(TimedSignalSource); ok {
		return timed.HostTimeout(ctx, hostSettingsFromHost(h), command, timeout)
	}
	return r.source.Host(ctx, hostSettingsFromHost(h), command)
}

func (r *sourceRunner) local(ctx context.Context, name string, args ...string) (string, error) {
	local, ok := r.source.(LocalSignalSource)
	if !ok {
		return "", fmt.Errorf("monitor: SignalSource does not implement LocalSignalSource")
	}
	return local.Local(ctx, name, args...)
}

func (r *sourceRunner) tcpExchange(ctx context.Context, network, address string, payload []byte, responseBytes int) ([]byte, error) {
	source, ok := r.source.(TCPExchangeSignalSource)
	if !ok {
		return nil, fmt.Errorf("monitor: SignalSource does not implement TCPExchangeSignalSource")
	}
	return source.TCPExchange(ctx, network, address, payload, responseBytes)
}

func (r *sourceRunner) tlsCertificates(ctx context.Context, network, address, serverName string) (TLSCertificateObservation, error) {
	source, ok := r.source.(TLSCertificateSignalSource)
	if !ok {
		return TLSCertificateObservation{}, fmt.Errorf("monitor: SignalSource does not implement TLSCertificateSignalSource")
	}
	return source.TLSCertificates(ctx, network, address, serverName)
}

func (r *sourceRunner) dnsAuthoritative(ctx context.Context, zone, hostname string, recordType DNSRecordType) (DNSAuthoritativeObservation, error) {
	source, ok := r.source.(DNSAliasSignalSource)
	if !ok {
		return DNSAuthoritativeObservation{}, fmt.Errorf("monitor: SignalSource does not implement DNSAliasSignalSource")
	}
	return source.DNSAuthoritative(ctx, zone, hostname, recordType)
}

func (r *sourceRunner) dnsRecursive(ctx context.Context, hostname string, recordType DNSRecordType) (DNSResponseObservation, error) {
	source, ok := r.source.(DNSAliasSignalSource)
	if !ok {
		return DNSResponseObservation{}, fmt.Errorf("monitor: SignalSource does not implement DNSAliasSignalSource")
	}
	return source.DNSRecursive(ctx, hostname, recordType)
}

func (r *sourceRunner) dnsTxt(ctx context.Context, resolver, hostname string, clientSubnet netip.Prefix) (DNSResponseObservation, error) {
	source, ok := r.source.(DNSTxtSignalSource)
	if !ok {
		return DNSResponseObservation{}, fmt.Errorf("monitor: SignalSource does not implement DNSTxtSignalSource")
	}
	return source.DNSTxt(ctx, resolver, hostname, clientSubnet)
}

func (r *sourceRunner) dnsAddress(ctx context.Context, resolver, hostname string) (DNSResponseObservation, error) {
	source, ok := r.source.(DNSAddressSignalSource)
	if !ok {
		return DNSResponseObservation{}, fmt.Errorf("monitor: SignalSource does not implement DNSAddressSignalSource")
	}
	return source.DNSAddress(ctx, resolver, hostname)
}

func (r *sourceRunner) dnsDohTxt(ctx context.Context, dohUrl, hostname string, maxBytes int, clientSubnet netip.Prefix) (int, []byte, error) {
	source, ok := r.source.(DNSDohSignalSource)
	if !ok {
		return 0, nil, fmt.Errorf("monitor: SignalSource does not implement DNSDohSignalSource")
	}
	return source.DNSDohTxt(ctx, dohUrl, hostname, maxBytes, clientSubnet)
}

func (r *sourceRunner) dnsNameservers(ctx context.Context, name string) ([]string, error) {
	source, ok := r.source.(DNSAuthoritativeTxtSignalSource)
	if !ok {
		return nil, fmt.Errorf("monitor: SignalSource does not implement DNSAuthoritativeTxtSignalSource")
	}
	return source.DNSNameservers(ctx, name)
}

func (r *sourceRunner) dnsTxtAuthoritative(ctx context.Context, hostname string, servers []string, clientSubnet netip.Prefix) (DNSResponseObservation, error) {
	source, ok := r.source.(DNSAuthoritativeTxtSignalSource)
	if !ok {
		return DNSResponseObservation{}, fmt.Errorf("monitor: SignalSource does not implement DNSAuthoritativeTxtSignalSource")
	}
	return source.DNSTxtAuthoritative(ctx, hostname, servers, clientSubnet)
}

func (r *sourceRunner) warpctl(ctx context.Context, args ...string) (string, error) {
	return r.local(ctx, "warpctl", args...)
}

func (r *sourceRunner) warpctlStream(ctx context.Context, _ io.Writer, args ...string) (*exec.Cmd, io.ReadCloser, error) {
	streaming, ok := r.source.(StreamingSignalSource)
	if !ok {
		return nil, nil, fmt.Errorf("monitor: SignalSource does not implement StreamingSignalSource")
	}
	return streaming.StreamLocal(ctx, "warpctl", args...)
}
