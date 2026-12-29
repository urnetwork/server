// Package acceptance drives the deployed proxy control plane and each public
// proxy data plane without changing the host's routes or proxy settings.
package acceptance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/server/v2026/proxy/flowtrace"
	xproxy "golang.org/x/net/proxy"
)

const (
	Platform               = "server/proxy"
	DefaultTargetURL       = "https://connectivitycheck.gstatic.com/generate_204"
	defaultProbeTimeout    = 120 * time.Second
	defaultSoakDuration    = 5 * time.Minute
	defaultSoakInterval    = 5 * time.Second
	readinessRetryInterval = 2 * time.Second
	maxAPIResponseBytes    = 1024 * 1024
	maxProbeResponseBytes  = 64 * 1024
	localNetworkLogTimeout = 5 * time.Second
	minPeerTCPStallSYNs    = 2
	minPeerTCPStallPIDs    = 2
)

// The rows of the first temporary proxy, which carries WireGuard.
var protocolNames = []string{"socks", "http", "wireguard"}

// The rows of the second temporary proxy, which carries OpenVPN: a proxy
// carries WireGuard or OpenVPN, not both. One row per transport.
var openVPNProtocolNames = []string{"openvpn-udp", "openvpn-tcp"}

// The paths each row's campaign proves, in its PASS detail.
var protocolLabels = map[string]string{
	"socks":       "SOCKS5",
	"http":        "HTTP CONNECT",
	"wireguard":   "userspace WireGuard",
	"openvpn-udp": "userspace OpenVPN over UDP",
	"openvpn-tcp": "userspace OpenVPN over TCP",
}

// resultNames are the rows a campaign reports, in order.
func resultNames(opts Options) []string {
	if !opts.OpenVPN {
		return protocolNames
	}
	return append(append([]string(nil), protocolNames...), openVPNProtocolNames...)
}

// Options identifies one production acceptance campaign.
type Options struct {
	APIURL          string
	TargetURL       string
	CredentialsPath string
	Repeat          int
	ProbeTimeout    time.Duration
	SoakDuration    time.Duration
	SoakInterval    time.Duration
	// TrackHostedDevice records a redacted control-plane timeline for the
	// temporary hosted DeviceLocal. It does not change device settings; failures
	// can then be joined to the provider and reliability state that carried them.
	TrackHostedDevice bool
	// OverlapProtocols repeats the sustained campaigns concurrently on the
	// same provisioned proxy device. Users may enable HTTP, SOCKS, and
	// WireGuard at the same time; a sequential-only check cannot detect a
	// device-wide return-path switch that makes those protocols steal packets
	// from one another. On the OpenVPN proxy each transport in turn overlaps
	// that proxy's own HTTP and SOCKS, while the first proxy's campaigns run.
	OverlapProtocols bool
	// OpenVPN adds the openvpn-udp and openvpn-tcp rows. They run on a
	// second temporary proxy, created with a UDP profile and given a TCP one
	// through the profile route; cleanup revokes both. A proxy holds one
	// OpenVPN tunnel at a time, so the transports run one after the other.
	OpenVPN bool
	// RequireOpenVPN fails the OpenVPN rows when the api answers that no
	// proxy host serves OpenVPN. Without it those rows are SKIP, with a
	// detail that starts "unavailable: ": before OpenVPN goes live that is
	// a state of the deployment, not a failure of the product.
	RequireOpenVPN bool
	// TraceTLSFlows explicitly arms bounded TLS and UDP DNS egress/return
	// metadata for this temporary fixture, using the same shared capacity.
	// It requires a server that positively advertises DNS trace support.
	TraceTLSFlows bool
	// Progress receives identity-free, redacted campaign milestones. It is
	// optional so package callers that only consume the result matrix remain
	// silent.
	Progress func(string)
}

// Result is one row in the root acceptance matrix.
type Result struct {
	Case   string
	Status string
	Detail string
}

type credentials struct {
	user     string
	password string
}

type apiError struct {
	Message string `json:"message"`
	// an OpenVPN create's answer that no proxy host serves OpenVPN
	OpenVPNUnavailable bool `json:"openvpn_unavailable,omitempty"`
	// a new OpenVPN profile's answer that the proxy's host does not serve it
	Unavailable bool `json:"unavailable,omitempty"`
}

type loginResult struct {
	Network *struct {
		ByJWT string `json:"by_jwt"`
	} `json:"network,omitempty"`
	VerificationRequired *struct {
		UserAuth string `json:"user_auth"`
	} `json:"verification_required,omitempty"`
	Error *apiError `json:"error,omitempty"`
}

type proxyConfigResult struct {
	flowTrace     *flowTraceClient
	SocksProxyURL string           `json:"socks_proxy_url"`
	HTTPProxyURL  string           `json:"http_proxy_url"`
	APIBaseURL    string           `json:"api_base_url"`
	AuthToken     string           `json:"auth_token"`
	ProxyHost     string           `json:"proxy_host"`
	Block         string           `json:"block"`
	InstanceID    string           `json:"instance_id"`
	WgConfig      *wireGuardConfig `json:"wg_config"`
	// the profile an OpenVPN proxy is created with, every field
	OpenVPNProfile *openVPNProfileResult `json:"openvpn_profile,omitempty"`
	// the OpenVPN proxy's live profiles by transport: the create's, and the
	// one the profile route added
	openVPNProfiles map[string]*openVPNProfileResult
}

type wireGuardConfig struct {
	ProxyPort        int    `json:"wg_proxy_port"`
	ClientPrivateKey string `json:"client_private_key"`
	ClientPublicKey  string `json:"client_public_key"`
	ProxyPublicKey   string `json:"proxy_public_key"`
	ClientIPv4       string `json:"client_ipv4"`
	// the shared secret of a config that has one
	PresharedKey string `json:"preshared_key"`
	Config       string `json:"config"`
}

type provisionResult struct {
	ClientID          string             `json:"client_id"`
	ByClientJWT       string             `json:"by_client_jwt"`
	ProxyConfigResult *proxyConfigResult `json:"proxy_config_result,omitempty"`
	Error             *apiError          `json:"error,omitempty"`
}

func urlPort(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "invalid"
	}
	if port := parsed.Port(); port != "" {
		return port
	}
	switch parsed.Scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return "missing"
	}
}

func wireGuardPort(config *proxyConfigResult) int {
	if config == nil || config.WgConfig == nil {
		return 0
	}
	return config.WgConfig.ProxyPort
}

type removeResult struct {
	Error *apiError `json:"error,omitempty"`
}

type apiClient struct {
	baseURL string
	client  *http.Client
}

type protocolProbe func(context.Context) error
type protocolProbeFactory func(*proxyConfigResult) map[string]protocolProbe

// httpsRequestTrace records the last completed transport milestone. Callbacks
// can arrive from transport goroutines, so snapshots are safe for concurrent
// use while an HTTP request is being canceled.
type httpsRequestTrace struct {
	stateLock         sync.Mutex
	started           time.Time
	phase             string
	dialAddress       string
	resolvedAddresses string
	peerAddress       string
	originAddress     netip.AddrPort
	originLocalPort   uint16
	dnsQueries        []flowtrace.DnsQuery
	certificate       string
	gotConn           bool
	reused            bool
	// Zero means CONNECT is not in use; -1 means its response is still pending.
	proxyConnectStatus int
}

type httpsRequestTraceContextKey struct{}

// Called by an origin dialer before TLS starts. Proxy-listener addresses and
// resolver candidates are not evidence of the connected origin endpoint.
func recordHTTPSOrigin(ctx context.Context, address netip.AddrPort) {
	trace, ok := ctx.Value(httpsRequestTraceContextKey{}).(*httpsRequestTrace)
	if !ok || !address.IsValid() {
		return
	}
	trace.stateLock.Lock()
	defer trace.stateLock.Unlock()
	trace.originAddress = address
}

// Retains one request's time boundary so terminal campaign handling can add a
// bounded local-host diagnostic without querying the host on readiness retries.
type httpsRequestFailure struct {
	started       time.Time
	finished      time.Time
	originAddress netip.AddrPort
	detail        string
	cause         error
}

// Preserves the existing identity-free request trace.
func (self *httpsRequestFailure) Error() string {
	return fmt.Sprintf("%s: %v", self.detail, self.cause)
}

// Keeps errors.Is/errors.As behavior for transport and target-status callers.
func (self *httpsRequestFailure) Unwrap() error {
	return self.cause
}

// Adds host provenance while leaving the underlying transport failure intact.
type localNetworkDiagnosticError struct {
	cause      error
	diagnostic string
}

// Appends the bounded, identity-free host observation to the request failure.
func (self *localNetworkDiagnosticError) Error() string {
	return fmt.Sprintf("%v; %s", self.cause, self.diagnostic)
}

// Keeps the original request and transport errors available to errors.Is/As.
func (self *localNetworkDiagnosticError) Unwrap() error {
	return self.cause
}

// Resolves one failed request interval to fixed-schema local-host evidence.
type localNetworkFailureCollector func(time.Time, time.Time) string

// Abstracts the bounded unified-log command for deterministic tests.
type localNetworkLogCommand func(context.Context, string, ...string) ([]byte, error)

// Counts only the exact Darwin allocation, Wi-Fi, route, and repeated TCP SYN
// signatures used to distinguish local path pressure from a remote Proxy
// failure. Peer identities and flow identifiers never leave the parser.
type localNetworkSignals struct {
	skywalkSlabFailures     int
	gsoFailures             int
	wifiStalls              int
	maxWifiStallScore       int
	ipv6RouterLifetimeZeros int
	ipMonitorNetworkChanges int
	peerTCPStallFlows       int
	peerTCPStallProcesses   int
}

type peerTCPSummaryKey struct {
	socketGeneration uint64
	processPID       int
}

// Darwin emits a detailed TCP summary and its SYN counters as separate log
// records. Both records carry this ephemeral socket-generation/PID join key.
func parsePeerTCPSummaryKey(line string) (peerTCPSummaryKey, bool) {
	const socketGenerationPrefix = "so_gencnt:"
	socketGenerationIndex := strings.Index(line, socketGenerationPrefix)
	if socketGenerationIndex < 0 {
		return peerTCPSummaryKey{}, false
	}
	socketGenerationFields := strings.Fields(line[socketGenerationIndex+len(socketGenerationPrefix):])
	if len(socketGenerationFields) == 0 {
		return peerTCPSummaryKey{}, false
	}
	socketGeneration, err := strconv.ParseUint(socketGenerationFields[0], 10, 64)
	if err != nil {
		return peerTCPSummaryKey{}, false
	}

	const processPrefix = "process:"
	processIndex := strings.Index(line, processPrefix)
	if processIndex < 0 {
		return peerTCPSummaryKey{}, false
	}
	processField := line[processIndex+len(processPrefix):]
	processFieldEnd := len(processField)
	for _, suffix := range []string{" Duration:", " flowctl:"} {
		if suffixIndex := strings.Index(processField, suffix); suffixIndex >= 0 {
			processFieldEnd = min(processFieldEnd, suffixIndex)
		}
	}
	processField = strings.TrimSpace(processField[:processFieldEnd])
	pidSeparator := strings.LastIndex(processField, ":")
	if pidSeparator < 0 {
		return peerTCPSummaryKey{}, false
	}
	processPID, err := strconv.Atoi(processField[pidSeparator+1:])
	if err != nil || processPID <= 0 {
		return peerTCPSummaryKey{}, false
	}
	return peerTCPSummaryKey{socketGeneration: socketGeneration, processPID: processPID}, true
}

// Extracts the opaque flow identity from the detailed summary record. It is
// retained only long enough to deduplicate the corresponding SYN counters.
func parsePeerTCPFlowID(line string) string {
	const flowPrefix = "flow:"
	flowIndex := strings.LastIndex(line, flowPrefix)
	if flowIndex < 0 {
		return ""
	}
	flowFields := strings.Fields(line[flowIndex+len(flowPrefix):])
	if len(flowFields) == 0 {
		return ""
	}
	flowID := strings.TrimRight(flowFields[0], ",;)")
	if !strings.HasPrefix(flowID, "0x") || len(flowID) <= 2 {
		return ""
	}
	return flowID
}

// Darwin compact unified-log records begin with a fixed-width local timestamp.
// Continuation lines do not. Reset record-scoped join state at this boundary so
// an orphan socket summary cannot claim a flow field from a later record.
func isDarwinUnifiedLogRecordStart(line string) bool {
	return len(line) >= len("2006-01-02 15:04:05") &&
		line[4] == '-' && line[7] == '-' && line[10] == ' ' &&
		line[13] == ':' && line[16] == ':'
}

// Selects only sockets which stayed in SYN_SENT after repeated outbound SYNs
// and received no SYN. A one-SYN Happy Eyeballs loser is not path-stall proof.
func isPeerTCPSYNStall(line string) bool {
	if !strings.Contains(line, "t_state: SYN_SENT") {
		return false
	}
	const synPrefix = "SYN in/out:"
	synIndex := strings.Index(line, synPrefix)
	if synIndex < 0 {
		return false
	}
	synFields := strings.Fields(line[synIndex+len(synPrefix):])
	if len(synFields) == 0 {
		return false
	}
	synCounts := strings.SplitN(strings.TrimRight(synFields[0], ",;"), "/", 2)
	if len(synCounts) != 2 {
		return false
	}
	inboundSYNs, inboundErr := strconv.Atoi(synCounts[0])
	outboundSYNs, outboundErr := strconv.Atoi(synCounts[1])
	return inboundErr == nil && outboundErr == nil && inboundSYNs == 0 && outboundSYNs >= minPeerTCPStallSYNs
}

// Parses bounded unified-log output without retaining raw log lines.
func parseLocalNetworkSignals(output []byte, runnerPID int) localNetworkSignals {
	signals := localNetworkSignals{}
	lines := strings.Split(string(output), "\n")
	// The command may echo its predicate before the records. Its search terms
	// are query metadata, not evidence of matching network events.
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "Filtering the log data using ") {
			lines[i] = ""
		}
	}
	flowBySummary := map[peerTCPSummaryKey]string{}
	currentSummary := peerTCPSummaryKey{}
	haveCurrentSummary := false
	for _, line := range lines {
		if isDarwinUnifiedLogRecordStart(line) {
			haveCurrentSummary = false
		}
		if summary, ok := parsePeerTCPSummaryKey(line); ok {
			currentSummary = summary
			haveCurrentSummary = true
		}
		if flowID := parsePeerTCPFlowID(line); flowID != "" && haveCurrentSummary {
			flowBySummary[currentSummary] = flowID
			haveCurrentSummary = false
		}
	}

	peerFlows := map[string]struct{}{}
	peerProcesses := map[int]struct{}{}
	for _, line := range lines {
		if strings.Contains(line, "skmem_slab_alloc_locked") && strings.Contains(line, "failed to allocate slab") {
			signals.skywalkSlabFailures++
		}
		if strings.Contains(line, "netif_gso_tcp_segment_mbuf failed to alloc") {
			signals.gsoFailures++
		}
		if strings.Contains(line, "RTADV ") && strings.Contains(line, "router lifetime became zero") {
			signals.ipv6RouterLifetimeZeros++
		}
		if strings.Contains(line, "IPMonitor") && strings.Contains(line, "network changed:") {
			signals.ipMonitorNetworkChanges++
		}
		summary, hasSummary := parsePeerTCPSummaryKey(line)
		flowID := flowBySummary[summary]
		if hasSummary && flowID != "" && summary.processPID != runnerPID && isPeerTCPSYNStall(line) {
			if _, duplicate := peerFlows[flowID]; !duplicate {
				peerFlows[flowID] = struct{}{}
				peerProcesses[summary.processPID] = struct{}{}
			}
		}
		remaining := line
		for {
			const prefix = "StallScore:"
			index := strings.Index(remaining, prefix)
			if index < 0 {
				break
			}
			remaining = remaining[index+len(prefix):]
			digitCount := 0
			for digitCount < len(remaining) && remaining[digitCount] >= '0' && remaining[digitCount] <= '9' {
				digitCount++
			}
			if digitCount == 0 {
				if len(remaining) == 0 {
					break
				}
				remaining = remaining[1:]
				continue
			}
			score, err := strconv.Atoi(remaining[:digitCount])
			if err == nil && score > 0 {
				signals.wifiStalls++
				signals.maxWifiStallScore = max(signals.maxWifiStallScore, score)
			}
			remaining = remaining[digitCount:]
		}
	}
	signals.peerTCPStallFlows = len(peerFlows)
	signals.peerTCPStallProcesses = len(peerProcesses)
	return signals
}

// Classifies only affirmative local signals. One unrelated stalled process is
// retained as an aggregate but cannot attribute the request failure.
func (self localNetworkSignals) classification() string {
	causes := []string{}
	if self.skywalkSlabFailures > 0 || self.gsoFailures > 0 {
		causes = append(causes, "kernel-buffer-pressure")
	}
	if self.wifiStalls > 0 {
		causes = append(causes, "wifi-stall")
	}
	if self.ipv6RouterLifetimeZeros > 0 {
		causes = append(causes, "network-path-churn")
	}
	if self.peerTCPStallProcesses >= minPeerTCPStallPIDs {
		causes = append(causes, "peer-tcp-stall")
	}
	if len(causes) == 0 {
		return "no-local-kernel-signal"
	}
	return "local-" + strings.Join(causes, "+")
}

// Executes one bounded unified-log query in production.
func runLocalNetworkLogCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Produces a fixed-schema observation; command failures remain explicit and
// never become evidence that the remote Proxy caused the request failure.
func collectLocalNetworkFailureDiagnosticWith(
	started time.Time,
	finished time.Time,
	goos string,
	executablePath string,
	pid int,
	runCommand localNetworkLogCommand,
) string {
	if finished.Before(started) {
		finished = started
	}
	executable := compactDiagnosticToken(filepath.Base(executablePath))
	requestInterval := fmt.Sprintf("%s/%s", started.UTC().Format(time.RFC3339Nano), finished.UTC().Format(time.RFC3339Nano))
	if goos != "darwin" {
		return fmt.Sprintf(
			"local_host{os=%s executable=%s pid=%d source=unsupported request_interval=%s classification=query-unavailable}",
			compactDiagnosticToken(goos),
			executable,
			pid,
			requestInterval,
		)
	}

	queryCtx, cancel := context.WithTimeout(context.Background(), localNetworkLogTimeout)
	defer cancel()
	const predicate = `(process == "kernel" && (eventMessage CONTAINS "skmem_slab_alloc_locked" || eventMessage CONTAINS "netif_gso_tcp_segment_mbuf" || eventMessage CONTAINS "DPS Symptoms" || (eventMessage CONTAINS "tcp_connection_summary" && eventMessage CONTAINS "t_state: SYN_SENT"))) || (process == "configd" && ((eventMessage CONTAINS "RTADV " && eventMessage CONTAINS "router lifetime became zero") || (category == "IPMonitor" && eventMessage CONTAINS "network changed:")))`
	queryStart := started.Add(-2 * time.Second).Truncate(time.Second)
	queryEnd := finished.Add(2 * time.Second).Truncate(time.Second).Add(time.Second)
	output, err := runCommand(
		queryCtx,
		"/usr/bin/log",
		"show",
		"--style", "compact",
		"--info",
		"--debug",
		"--start", queryStart.Local().Format("2006-01-02 15:04:05"),
		"--end", queryEnd.Local().Format("2006-01-02 15:04:05"),
		"--predicate", predicate,
	)
	if err != nil {
		queryStatus := "failed"
		if queryCtx.Err() != nil {
			queryStatus = "deadline"
		}
		return fmt.Sprintf(
			"local_host{os=darwin executable=%s pid=%d source=darwin-unified-log request_interval=%s classification=query-unavailable query_status=%s}",
			executable,
			pid,
			requestInterval,
			queryStatus,
		)
	}

	signals := parseLocalNetworkSignals(output, pid)
	return fmt.Sprintf(
		"local_host{os=darwin executable=%s pid=%d source=darwin-unified-log request_interval=%s classification=%s skywalk_slab_failures=%d gso_allocation_failures=%d wifi_stalls=%d max_wifi_stall_score=%d ipv6_router_lifetime_zeros=%d ip_monitor_network_changes=%d peer_tcp_stall_flows=%d peer_tcp_stall_processes=%d}",
		executable,
		pid,
		requestInterval,
		signals.classification(),
		signals.skywalkSlabFailures,
		signals.gsoFailures,
		signals.wifiStalls,
		signals.maxWifiStallScore,
		signals.ipv6RouterLifetimeZeros,
		signals.ipMonitorNetworkChanges,
		signals.peerTCPStallFlows,
		signals.peerTCPStallProcesses,
	)
}

// Collects provenance for the local host running the acceptance binary.
func collectLocalNetworkFailureDiagnostic(started time.Time, finished time.Time) string {
	return collectLocalNetworkFailureDiagnosticWith(
		started,
		finished,
		runtime.GOOS,
		os.Args[0],
		os.Getpid(),
		runLocalNetworkLogCommand,
	)
}

// Annotates only request failures at their terminal campaign boundary. A
// completed target response and a caller cancellation do not need a host query.
func appendLocalNetworkFailureDiagnostic(err error, collect localNetworkFailureCollector) error {
	if err == nil || collect == nil {
		return err
	}
	var existingDiagnostic *localNetworkDiagnosticError
	if errors.As(err, &existingDiagnostic) {
		return err
	}
	var statusErr *targetHTTPStatusError
	if errors.As(err, &statusErr) {
		return err
	}
	var requestFailure *httpsRequestFailure
	if !errors.As(err, &requestFailure) {
		return err
	}
	diagnostic := collect(requestFailure.started, requestFailure.finished)
	if diagnostic == "" {
		return err
	}
	return &localNetworkDiagnosticError{cause: err, diagnostic: diagnostic}
}

// Summarizes the public peer chain without retaining certificate contents.
// Failed net/http handshakes instead retain this chain in the verification
// error; both paths use the same bounded public certificate summary.
func tlsPeerCertificateDiagnostic(state tls.ConnectionState) string {
	if len(state.PeerCertificates) == 0 {
		return "peer_certs=none"
	}
	const maxCertificates = 4
	certificates := make([]string, 0, min(len(state.PeerCertificates), maxCertificates))
	for _, certificate := range state.PeerCertificates {
		if len(certificates) == cap(certificates) {
			break
		}
		fingerprint := sha256.Sum256(certificate.Raw)
		certificates = append(certificates, fmt.Sprintf(
			"%s>%s/%x",
			compactDiagnosticToken(certificate.Subject.CommonName),
			compactDiagnosticToken(certificate.Issuer.CommonName),
			fingerprint[:6],
		))
	}
	return fmt.Sprintf(
		"peer_certs=%d verified_chains=%d chain=[%s]",
		len(state.PeerCertificates),
		len(state.VerifiedChains),
		strings.Join(certificates, ","),
	)
}

// net/http supplies an empty ConnectionState on failed TLS handshakes, but
// CertificateVerificationError retains the full unverified peer chain. A bare
// UnknownAuthorityError holds only the certificate where building its chain
// failed, which can be an intermediate or root. Neither path changes verification.
func tlsVerificationErrorCertificateDiagnostic(err error) string {
	var verification *tls.CertificateVerificationError
	if errors.As(err, &verification) && len(verification.UnverifiedCertificates) != 0 {
		return tlsPeerCertificateDiagnostic(tls.ConnectionState{
			PeerCertificates: verification.UnverifiedCertificates,
		}) + " certificate_source=verification_error"
	}
	var unknownAuthority x509.UnknownAuthorityError
	if !errors.As(err, &unknownAuthority) || unknownAuthority.Cert == nil {
		return ""
	}
	certificate := unknownAuthority.Cert
	fingerprint := sha256.Sum256(certificate.Raw)
	return fmt.Sprintf(
		"peer_certs=unavailable verified_chains=0 rejected_cert=%s>%s/%x",
		compactDiagnosticToken(certificate.Subject.CommonName),
		compactDiagnosticToken(certificate.Issuer.CommonName),
		fingerprint[:6],
	)
}

// Builds the net/http trace that advances one request's diagnostic phase.
func (self *httpsRequestTrace) clientTrace() *httptrace.ClientTrace {
	setPhase := func(phase string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.phase = phase
	}
	return &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { setPhase("resolving_target") },
		DNSDone: func(info httptrace.DNSDoneInfo) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if info.Err != nil {
				self.phase = "resolving_target_failed"
				return
			}
			self.phase = "target_resolved"
			addresses := make([]string, 0, min(len(info.Addrs), 4))
			for _, address := range info.Addrs {
				if len(addresses) == cap(addresses) {
					break
				}
				addresses = append(addresses, compactDiagnosticToken(address.IP.String()))
			}
			self.resolvedAddresses = strings.Join(addresses, ",")
		},
		ConnectStart: func(_, address string) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.phase = "connecting_tcp"
			self.dialAddress = compactDiagnosticToken(address)
		},
		ConnectDone: func(_, address string, err error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.dialAddress = compactDiagnosticToken(address)
			if err != nil {
				self.phase = "connecting_tcp_failed"
			} else {
				self.phase = "tcp_connected"
			}
		},
		TLSHandshakeStart: func() { setPhase("tls_handshake") },
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if err != nil {
				self.phase = "tls_handshake_failed"
				self.certificate = tlsPeerCertificateDiagnostic(state)
				if len(state.PeerCertificates) == 0 {
					if fallback := tlsVerificationErrorCertificateDiagnostic(err); fallback != "" {
						self.certificate = fallback
					}
				}
			} else {
				self.phase = "tls_complete"
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.phase = "sending_request"
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				self.peerAddress = compactDiagnosticToken(info.Conn.RemoteAddr().String())
			}
			self.gotConn = true
			self.reused = info.Reused
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err != nil {
				setPhase("sending_request_failed")
			} else {
				setPhase("waiting_for_response_headers")
			}
		},
		GotFirstResponseByte: func() { setPhase("reading_response") },
	}
}

// Adds identity-free timing and phase evidence to a transport error.
func (self *httpsRequestTrace) wrap(err error, finished time.Time) error {
	self.stateLock.Lock()
	connection := "not_established"
	if self.gotConn {
		connection = "new"
		if self.reused {
			connection = "reused"
		}
	}
	path := ""
	if self.proxyConnectStatus < 0 {
		path += "; proxy_connect_status pending"
	} else if self.proxyConnectStatus > 0 {
		path += fmt.Sprintf("; proxy_connect_status %d", self.proxyConnectStatus)
	}
	if self.dialAddress != "" {
		path += "; dial " + self.dialAddress
	}
	if self.peerAddress != "" && self.peerAddress != self.dialAddress {
		path += "; peer " + self.peerAddress
	}
	if self.resolvedAddresses != "" {
		path += "; resolved " + self.resolvedAddresses
	}
	if self.originAddress.IsValid() {
		path += "; origin " + self.originAddress.String()
	} else {
		path += "; origin unavailable"
	}
	if self.certificate != "" {
		path += "; " + self.certificate
	}
	detail := fmt.Sprintf(
		"request started %s; elapsed %s; phase %s; connection %s%s",
		self.started.UTC().Format(time.RFC3339Nano),
		finished.Sub(self.started).Round(time.Millisecond),
		self.phase,
		connection,
		path,
	)
	started := self.started
	originAddress := self.originAddress
	self.stateLock.Unlock()
	return &httpsRequestFailure{
		started:       started,
		finished:      finished,
		originAddress: originAddress,
		detail:        detail,
		cause:         err,
	}
}

type runDependencies struct {
	credentials *credentials
	httpClient  *http.Client
	probes      protocolProbeFactory
	tracker     hostedDeviceTrackerFactory
}

type runner struct {
	opts         Options
	api          *apiClient
	creds        credentials
	redactor     *redactor
	newProbes    protocolProbeFactory
	newTracker   hostedDeviceTrackerFactory
	progressLock sync.Mutex
}

// progressf emits one redacted milestone without making diagnostics part of
// the result contract. Overlapping campaigns report from several goroutines;
// serialize cleaning and delivery so every milestone remains one complete
// line and non-concurrent callbacks are safe.
func (r *runner) progressf(format string, args ...any) {
	if r.opts.Progress == nil {
		return
	}
	r.progressLock.Lock()
	defer r.progressLock.Unlock()
	message := fmt.Sprintf(format, args...)
	if r.redactor != nil {
		message = r.redactor.cleanProgress(message)
	}
	r.opts.Progress(message)
}

// Run executes every protocol for every requested repetition: SOCKS5, HTTP
// CONNECT and WireGuard, and with OpenVPN its UDP and TCP rows. It always
// returns exactly one result per supported protocol so orchestration can
// distinguish a failed check from a runner that did not report it.
func Run(ctx context.Context, opts Options) []Result {
	return runWithDependencies(ctx, opts, runDependencies{})
}

func runWithDependencies(ctx context.Context, opts Options, deps runDependencies) []Result {
	if opts.ProbeTimeout == 0 {
		opts.ProbeTimeout = defaultProbeTimeout
	}
	if opts.SoakDuration == 0 {
		opts.SoakDuration = defaultSoakDuration
	}
	if opts.SoakInterval == 0 {
		opts.SoakInterval = defaultSoakInterval
	}
	names := resultNames(opts)
	if err := validateOptions(opts); err != nil {
		return failedResults(names, err.Error())
	}

	var creds credentials
	var err error
	if deps.credentials != nil {
		creds = *deps.credentials
	} else {
		creds, err = readCredentials(opts.CredentialsPath)
		if err != nil {
			return failedResults(names, fmt.Sprintf("credentials: %v", err))
		}
	}

	httpClient := deps.httpClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 45 * time.Second}
	}
	r := &runner{
		opts:       opts,
		api:        &apiClient{baseURL: strings.TrimRight(opts.APIURL, "/"), client: httpClient},
		creds:      creds,
		redactor:   newRedactor(creds.user, creds.password),
		newProbes:  deps.probes,
		newTracker: deps.tracker,
	}
	if r.newProbes == nil {
		r.newProbes = r.productionProbes
	}
	if r.newTracker == nil && opts.TrackHostedDevice {
		r.newTracker = r.productionHostedDeviceTracker
	}

	passes := map[string]int{}
	failures := map[string][]string{}
	// the api's answers that OpenVPN is unavailable, by row, one per
	// repetition that got one
	unavailable := map[string][]*openVPNUnavailableError{}
	for repetition := 1; repetition <= opts.Repeat; repetition++ {
		r.progressf("repetition %d/%d started at %s", repetition, opts.Repeat, time.Now().UTC().Format(time.RFC3339Nano))
		iteration := r.runIteration(ctx)
		for _, name := range names {
			err := iteration[name]
			if unavailableErr, ok := err.(*openVPNUnavailableError); ok {
				unavailable[name] = append(unavailable[name], unavailableErr)
			} else if err != nil {
				failures[name] = append(failures[name], fmt.Sprintf("repetition %d: %v", repetition, err))
			} else {
				passes[name]++
			}
		}
		r.progressf("repetition %d/%d finished at %s", repetition, opts.Repeat, time.Now().UTC().Format(time.RFC3339Nano))
		if ctx.Err() != nil {
			for remaining := repetition + 1; remaining <= opts.Repeat; remaining++ {
				for _, name := range names {
					failures[name] = append(failures[name], fmt.Sprintf("repetition %d: %v", remaining, ctx.Err()))
				}
			}
			break
		}
	}

	results := make([]Result, 0, len(names))
	for _, name := range names {
		if len(failures[name]) == 0 && 0 < len(unavailable[name]) {
			// Not required, and the api said no proxy host serves OpenVPN:
			// a state of the deployment. The detail starts with its answer.
			detail := fmt.Sprintf("%v (%d/%d repetitions)", unavailable[name][0], len(unavailable[name]), opts.Repeat)
			if 0 < passes[name] {
				detail += fmt.Sprintf("; %d/%d sustained campaigns succeeded through %s", passes[name], opts.Repeat, protocolLabels[name])
			}
			results = append(results, Result{Case: name, Status: "SKIP", Detail: r.redactor.clean(detail)})
			continue
		}
		if len(failures[name]) == 0 && passes[name] == opts.Repeat {
			successfulRequestsPerCampaign := 1 + int(opts.SoakDuration/opts.SoakInterval)
			results = append(results, Result{
				Case:   name,
				Status: "PASS",
				Detail: fmt.Sprintf(
					"%d/%d sustained campaigns succeeded through %s (%d HTTPS requests each over %s)",
					passes[name],
					opts.Repeat,
					protocolLabels[name],
					successfulRequestsPerCampaign,
					opts.SoakDuration,
				),
			})
			if opts.OverlapProtocols {
				results[len(results)-1].Detail += "; the same campaign also passed while all proxy protocols overlapped"
			}
			continue
		}
		detail := strings.Join(failures[name], "; ")
		if detail == "" {
			detail = fmt.Sprintf("only %d/%d repetitions completed", passes[name], opts.Repeat)
		}
		for _, unavailableErr := range unavailable[name] {
			detail += fmt.Sprintf("; a repetition: %v", unavailableErr)
		}
		results = append(results, Result{Case: name, Status: "FAIL", Detail: r.redactor.clean(detail)})
	}
	return results
}

func validateOptions(opts Options) error {
	if opts.APIURL == "" || opts.TargetURL == "" || opts.CredentialsPath == "" || opts.Repeat < 1 {
		return errors.New("API URL, target URL, credentials path, and a positive repeat are required")
	}
	if opts.ProbeTimeout < 0 {
		return errors.New("probe timeout cannot be negative")
	}
	if opts.SoakDuration < 0 {
		return errors.New("soak duration cannot be negative")
	}
	if opts.SoakInterval <= 0 {
		return errors.New("soak interval must be positive")
	}
	if opts.SoakDuration < opts.SoakInterval {
		return errors.New("soak duration must include at least one soak interval")
	}
	for label, raw := range map[string]string{"API": opts.APIURL, "target": opts.TargetURL} {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return fmt.Errorf("%s URL must be an absolute HTTP(S) URL", label)
		}
	}
	return nil
}

func (r *runner) runIteration(ctx context.Context) map[string]error {
	names := resultNames(r.opts)
	result := map[string]error{}
	jwt, err := r.login(ctx)
	if err != nil {
		return errorsForProtocols(names, fmt.Errorf("password login: %w", err))
	}
	r.redactor.add(jwt)
	if ctx.Err() != nil {
		return errorsForProtocols(names, ctx.Err())
	}

	// Client creation is mutating. Once its request starts, let it finish even
	// if the campaign is interrupted so the response's client ID remains
	// available for deterministic cleanup instead of becoming ambiguous.
	provisionCtx, provisionCancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	provisioned, provisionErr := r.provision(provisionCtx, jwt)
	provisionCancel()
	r.redactProvisioned(provisioned)

	var device *campaignDevice
	if provisionErr != nil {
		setProtocolErrors(result, protocolNames, fmt.Errorf("provision proxy client: %w", provisionErr))
	} else if provisioned.ProxyConfigResult == nil {
		setProtocolErrors(result, protocolNames, errors.New("provision proxy client returned no proxy configuration"))
	} else if ctx.Err() != nil {
		setProtocolErrors(result, protocolNames, ctx.Err())
	} else {
		r.progressf(
			"temporary client assigned to proxy host %s block %s",
			provisioned.ProxyConfigResult.ProxyHost,
			provisioned.ProxyConfigResult.Block,
		)
		r.progressf(
			"temporary client public ports http=%s socks=%s wireguard=%d",
			urlPort(provisioned.ProxyConfigResult.HTTPProxyURL),
			urlPort(provisioned.ProxyConfigResult.SocksProxyURL),
			wireGuardPort(provisioned.ProxyConfigResult),
		)
		device = r.startCampaignDevice(ctx, provisioned, "")
		defer r.disarmFlowTrace(device)
	}

	// The OpenVPN rows' own proxy: a proxy carries WireGuard or OpenVPN, not
	// both.
	var openVPN *openVPNFixture
	if r.opts.OpenVPN {
		openVPN = r.provisionOpenVPN(ctx, jwt)
		for name, err := range openVPN.errors {
			result[name] = err
		}
	}
	if openVPN != nil && 0 < len(openVPN.ready) {
		if err := ctx.Err(); err != nil {
			setProtocolErrors(result, openVPN.ready, err)
			openVPN.ready = nil
		} else {
			openVPN.device = r.startCampaignDevice(ctx, openVPN.provisioned, "OpenVPN proxy ")
			defer r.disarmFlowTrace(openVPN.device)
		}
	}

	// Establish an isolated baseline first. HTTP stays first because it opens
	// and warms a newly placed hosted device; the optional concurrent pass
	// below then proves the paths do not interfere with one another. The
	// OpenVPN rows follow on their own proxy, one transport after the other:
	// a proxy holds one OpenVPN tunnel, and a new session replaces the last.
	if device != nil {
		for _, name := range []string{"http", "socks", "wireguard"} {
			result[name] = r.runCampaign(ctx, name, device.probes[name], device.tracker)
		}
	}
	if openVPN != nil && openVPN.device != nil {
		for _, name := range openVPN.ready {
			result[name] = r.runCampaign(ctx, name, openVPN.device.probes[name], openVPN.device.tracker)
		}
	}
	if r.opts.OverlapProtocols && ctx.Err() == nil && (device != nil || (openVPN != nil && openVPN.device != nil)) {
		r.runOverlap(ctx, result, device, openVPN)
	}
	if device != nil {
		r.stopCampaignDevice(device)
	}
	if openVPN != nil && openVPN.device != nil {
		r.stopCampaignDevice(openVPN.device)
	}

	if provisioned.ClientID != "" {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		cleanupErr := r.remove(cleanupCtx, jwt, provisioned.ClientID)
		cancel()
		if cleanupErr != nil {
			for _, name := range protocolNames {
				result[name] = errors.Join(result[name], fmt.Errorf("remove temporary client: %w", cleanupErr))
			}
		}
		if cleanupErr == nil {
			r.progressf("temporary client cleanup completed")
		}
	}
	if openVPN != nil && openVPN.provisioned.ClientID != "" {
		if cleanupErr := r.cleanupOpenVPN(jwt, openVPN); cleanupErr != nil {
			for _, name := range openVPNProtocolNames {
				result[name] = errors.Join(result[name], cleanupErr)
			}
		} else {
			r.progressf("temporary OpenVPN client cleanup completed")
		}
	}

	for _, name := range names {
		if _, ok := result[name]; !ok {
			result[name] = errors.New("protocol did not run")
		}
	}
	return result
}

// campaignDevice is a provisioned temporary proxy while its campaigns run:
// its probes and the diagnostics armed for it.
type campaignDevice struct {
	config  *proxyConfigResult
	probes  map[string]protocolProbe
	tracker hostedDeviceTracker
	// names the device in its diagnostics' milestones; empty for the first
	progressPrefix string
}

// startCampaignDevice arms a provisioned proxy's optional diagnostics and
// makes its probes.
func (r *runner) startCampaignDevice(ctx context.Context, provisioned provisionResult, progressPrefix string) *campaignDevice {
	device := &campaignDevice{config: provisioned.ProxyConfigResult, progressPrefix: progressPrefix}
	if r.newTracker != nil {
		tracker, err := r.newTracker(ctx, provisioned)
		if err != nil {
			r.progressf("%shosted device diagnostics unavailable: %v", progressPrefix, err)
		} else {
			device.tracker = tracker
			r.progressf("%shosted device diagnostics started", progressPrefix)
		}
	}
	if r.opts.TraceTLSFlows {
		trace, err := startFlowTrace(ctx, device.config, r.opts.TargetURL)
		if err != nil {
			r.progressf("%sprovider flow diagnostics unavailable: %v", progressPrefix, err)
		} else {
			device.config.flowTrace = trace
			r.progressf("%sprovider flow diagnostics armed; local channel aliases are not provider identities", progressPrefix)
		}
	}
	device.probes = r.newProbes(device.config)
	return device
}

// stopCampaignDevice reports and closes the device's timeline. A clean
// campaign is measurement too: the same redacted, bounded provider lifecycle
// summary used on failures lets repeated runs compare churn and quarantine
// cost against user-visible errors.
func (r *runner) stopCampaignDevice(device *campaignDevice) {
	if device.tracker != nil {
		r.progressf("%shosted device final diagnostics: %s", device.progressPrefix, device.tracker.Diagnostic())
		device.tracker.Close()
	}
}

// disarmFlowTrace disarms the device's flow trace, if armed, even after the
// probes' context has ended; server expiry is only the bounded fallback.
func (r *runner) disarmFlowTrace(device *campaignDevice) {
	if device.config.flowTrace == nil {
		return
	}
	if err := device.config.flowTrace.stop(); err != nil {
		r.progressf("%sprovider flow diagnostics disarm unconfirmed: %v", device.progressPrefix, err)
	} else {
		r.progressf("%sprovider flow diagnostics disarmed", device.progressPrefix)
	}
}

// runCampaign runs one protocol's sustained campaign alone, reports its
// milestones, and adds the hosted device's timeline to a failure.
func (r *runner) runCampaign(ctx context.Context, name string, probe protocolProbe, tracker hostedDeviceTracker) error {
	if probe == nil {
		return errors.New("runner did not configure this protocol")
	}
	started := time.Now()
	r.progressf("%s campaign started at %s", name, started.UTC().Format(time.RFC3339Nano))
	err := probe(ctx)
	if err != nil {
		err = withHostedDeviceDiagnostics(err, tracker)
		r.progressf("%s campaign failed after %s: %v", name, time.Since(started).Round(time.Millisecond), err)
	} else {
		r.progressf("%s campaign passed after %s", name, time.Since(started).Round(time.Millisecond))
	}
	return err
}

// runOverlapCampaign is runCampaign for a campaign that overlaps others.
func (r *runner) runOverlapCampaign(ctx context.Context, name string, probe protocolProbe, tracker hostedDeviceTracker) error {
	if probe == nil {
		return errors.New("runner did not configure this protocol")
	}
	started := time.Now()
	r.progressf("%s overlapping campaign started at %s", name, started.UTC().Format(time.RFC3339Nano))
	err := probe(ctx)
	if err != nil {
		err = withHostedDeviceDiagnostics(err, tracker)
		r.progressf("%s overlapping campaign failed after %s: %v", name, time.Since(started).Round(time.Millisecond), err)
	} else {
		r.progressf("%s overlapping campaign passed after %s", name, time.Since(started).Round(time.Millisecond))
	}
	return err
}

// runOverlap repeats the campaigns concurrently. The first proxy's HTTP
// CONNECT, SOCKS5 and WireGuard overlap, as users may enable them together.
// Meanwhile on the OpenVPN proxy each transport in turn overlaps that proxy's
// own HTTP CONNECT and SOCKS5: a proxy holds one OpenVPN tunnel, so its two
// transports cannot overlap each other. A failure of the OpenVPN proxy's HTTP
// CONNECT or SOCKS5 here is the overlapping transport's row's.
func (r *runner) runOverlap(ctx context.Context, result map[string]error, device *campaignDevice, openVPN *openVPNFixture) {
	var group sync.WaitGroup
	var lock sync.Mutex
	overlapErrors := map[string]error{}
	record := func(name string, err error) {
		lock.Lock()
		defer lock.Unlock()
		overlapErrors[name] = errors.Join(overlapErrors[name], err)
	}
	if device != nil {
		r.progressf("overlapping HTTP CONNECT, SOCKS5, and WireGuard campaigns started")
		for _, name := range []string{"http", "socks", "wireguard"} {
			group.Add(1)
			go func(name string, probe protocolProbe) {
				defer group.Done()
				record(name, r.runOverlapCampaign(ctx, name, probe, device.tracker))
			}(name, device.probes[name])
		}
	}
	if openVPN != nil && openVPN.device != nil {
		group.Add(1)
		go func() {
			defer group.Done()
			for _, name := range openVPN.ready {
				if err := ctx.Err(); err != nil {
					record(name, err)
					continue
				}
				r.progressf("overlapping %s, HTTP CONNECT, and SOCKS5 campaigns on the OpenVPN proxy started", openVPNTransportLabel(openVPNRowTransport(name)))
				var transportGroup sync.WaitGroup
				for _, member := range []string{name, "http", "socks"} {
					progressName := name
					if member != name {
						progressName = "OpenVPN proxy " + member
					}
					transportGroup.Add(1)
					go func(member string, progressName string, probe protocolProbe) {
						defer transportGroup.Done()
						err := r.runOverlapCampaign(ctx, progressName, probe, openVPN.device.tracker)
						if err != nil && member != name {
							err = fmt.Errorf("%s on the OpenVPN proxy: %w", protocolLabels[member], err)
						}
						record(name, err)
					}(member, progressName, openVPN.device.probes[member])
				}
				transportGroup.Wait()
			}
		}()
	}
	group.Wait()
	for _, name := range resultNames(r.opts) {
		if overlapErr := overlapErrors[name]; overlapErr != nil {
			result[name] = errors.Join(result[name], fmt.Errorf("overlapping protocols: %w", overlapErr))
		}
	}
	r.progressf("overlapping proxy protocol campaigns finished")
}

// redactProvisioned adds a provisioned proxy's credentials, endpoints and
// OpenVPN profile to the redactor.
func (r *runner) redactProvisioned(provisioned provisionResult) {
	r.redactor.add(provisioned.ClientID)
	r.redactor.add(provisioned.ByClientJWT)
	if provisioned.ProxyConfigResult != nil {
		r.redactor.addProxyConfig(provisioned.ProxyConfigResult)
	}
}

func (r *runner) login(ctx context.Context) (string, error) {
	var result loginResult
	err := r.api.post(ctx, "/auth/login-with-password", map[string]any{
		"user_auth": r.creds.user,
		"password":  r.creds.password,
	}, "", &result)
	if err != nil {
		return "", err
	}
	if result.Error != nil {
		return "", errors.New(result.Error.Message)
	}
	if result.VerificationRequired != nil {
		return "", errors.New("configured data-plane account unexpectedly requires verification")
	}
	if result.Network == nil || result.Network.ByJWT == "" {
		return "", errors.New("response contained no network JWT")
	}
	return result.Network.ByJWT, nil
}

func (r *runner) provision(ctx context.Context, jwt string) (provisionResult, error) {
	var result provisionResult
	err := r.api.post(ctx, "/network/auth-client", map[string]any{
		"description": "URnetwork proxy acceptance",
		"device_spec": runtime.GOOS + "/" + runtime.GOARCH,
		"proxy_config": map[string]any{
			"lock_caller_ip": false,
			"enable_wg":      true,
			"initial_device_state": map[string]any{
				"country_code": "us",
			},
		},
	}, jwt, &result)
	if err != nil {
		return result, err
	}
	if result.Error != nil {
		return result, errors.New(result.Error.Message)
	}
	if result.ClientID == "" {
		return result, errors.New("response contained no client ID")
	}
	return result, nil
}

func (r *runner) remove(ctx context.Context, jwt, clientID string) error {
	var result removeResult
	if err := r.api.post(ctx, "/network/remove-client", map[string]any{"client_id": clientID}, jwt, &result); err != nil {
		return err
	}
	if result.Error != nil && result.Error.Message != "Client does not exist." {
		return errors.New(result.Error.Message)
	}
	return nil
}

func (a *apiClient) post(ctx context.Context, path string, body any, jwt string, output any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Client-Version", "1.0.0-proxy-acceptance")
	if jwt != "" {
		request.Header.Set("Authorization", "Bearer "+jwt)
	}
	requestTrace := newAPIRequestTrace()
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), requestTrace.clientTrace()))
	response, err := a.client.Do(request)
	if err != nil {
		return requestTrace.failure(path, err, 0)
	}
	defer response.Body.Close()
	requestTrace.responseReceived(response.StatusCode)
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAPIResponseBytes+1))
	if err != nil {
		return requestTrace.failure(path, err, len(data))
	}
	if len(data) > maxAPIResponseBytes {
		return fmt.Errorf("%s response exceeded %d bytes", path, maxAPIResponseBytes)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var envelope struct {
			Error *apiError `json:"error"`
		}
		_ = json.Unmarshal(data, &envelope)
		if envelope.Error != nil && envelope.Error.Message != "" {
			return fmt.Errorf("%s returned HTTP %d: %s", path, response.StatusCode, envelope.Error.Message)
		}
		return fmt.Errorf("%s returned HTTP %d", path, response.StatusCode)
	}
	if err := json.Unmarshal(data, output); err != nil {
		return fmt.Errorf("decode %s response: %w", path, err)
	}
	return nil
}

func (r *runner) productionProbes(config *proxyConfigResult) map[string]protocolProbe {
	return map[string]protocolProbe{
		"http": func(ctx context.Context) error {
			if config.HTTPProxyURL == "" || config.AuthToken == "" {
				return errors.New("HTTP proxy URL or authentication token is missing")
			}
			proxyURL, err := url.Parse(config.HTTPProxyURL)
			if err != nil || proxyURL.Host == "" {
				return errors.New("HTTP proxy URL is invalid")
			}
			proxyURL.User = url.UserPassword(config.AuthToken, "acceptance")
			transport := newHTTPConnectTransport(proxyURL)
			defer transport.CloseIdleConnections()
			_, err = probeHTTPSCampaign(
				ctx,
				"HTTP CONNECT",
				r.opts.TargetURL,
				withFlowTrace(config, "http", transport),
				r.opts.ProbeTimeout,
				r.opts.SoakDuration,
				r.opts.SoakInterval,
				waitForProbeInterval,
				r.progressf,
				collectLocalNetworkFailureDiagnostic,
			)
			return err
		},
		"socks": func(ctx context.Context) error {
			if config.SocksProxyURL == "" || config.AuthToken == "" {
				return errors.New("SOCKS proxy is unavailable; verify that the acceptance account includes the SOCKS feature")
			}
			proxyURL, err := url.Parse(config.SocksProxyURL)
			if err != nil || proxyURL.Host == "" {
				return errors.New("SOCKS proxy URL is invalid")
			}
			dialer, err := xproxy.SOCKS5("tcp", proxyURL.Host, &xproxy.Auth{User: config.AuthToken, Password: "acceptance"}, xproxy.Direct)
			if err != nil {
				return fmt.Errorf("create SOCKS5 dialer: %w", err)
			}
			contextDialer, ok := dialer.(xproxy.ContextDialer)
			if !ok {
				return errors.New("SOCKS5 dialer does not support request cancellation")
			}
			transport := &http.Transport{DialContext: contextDialer.DialContext}
			defer transport.CloseIdleConnections()
			_, err = probeHTTPSCampaign(
				ctx,
				"SOCKS5",
				r.opts.TargetURL,
				withFlowTrace(config, "socks", transport),
				r.opts.ProbeTimeout,
				r.opts.SoakDuration,
				r.opts.SoakInterval,
				waitForProbeInterval,
				r.progressf,
				collectLocalNetworkFailureDiagnostic,
			)
			return err
		},
		"openvpn-udp": r.openVPNProbe(config, "openvpn-udp"),
		"openvpn-tcp": r.openVPNProbe(config, "openvpn-tcp"),
		"wireguard": func(ctx context.Context) error {
			if config.WgConfig == nil {
				return errors.New("WireGuard configuration is unavailable; verify that the acceptance account includes the WireGuard feature")
			}
			transport, closeClient, err := newWireGuardTransport(ctx, config.ProxyHost, config.WgConfig)
			if err != nil {
				return err
			}
			defer func() {
				transport.CloseIdleConnections()
				closeClient()
			}()
			_, err = probeHTTPSCampaign(
				ctx,
				"WireGuard",
				r.opts.TargetURL,
				withFlowTrace(config, "wireguard", transport),
				r.opts.ProbeTimeout,
				r.opts.SoakDuration,
				r.opts.SoakInterval,
				waitForProbeInterval,
				r.progressf,
				collectLocalNetworkFailureDiagnostic,
			)
			return err
		},
	}
}

type targetHTTPStatusError struct {
	statusCode int
}

func (e *targetHTTPStatusError) Error() string {
	return fmt.Sprintf("target returned HTTP %d", e.statusCode)
}

type probeIntervalWait func(context.Context, time.Duration) error

func probeHTTPSCampaign(
	ctx context.Context,
	protocol string,
	target string,
	transport http.RoundTripper,
	retryWindow time.Duration,
	soakDuration time.Duration,
	soakInterval time.Duration,
	wait probeIntervalWait,
	progress func(string, ...any),
	collectLocalNetworkFailure localNetworkFailureCollector,
) (int, error) {
	if wait == nil {
		wait = waitForProbeInterval
	}
	probeCtx, cancel := context.WithTimeout(ctx, retryWindow)
	defer cancel()
	dnsReadiness := new(wireGuardDNSReadiness)
	probeCtx = context.WithValue(probeCtx, wireGuardDNSReadinessKey{}, dnsReadiness)
	defer dnsReadiness.freeze()
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	var lastErr error
	for {
		lastErr = probeHTTPSRequest(probeCtx, client, target)
		if lastErr == nil {
			break
		}
		var statusErr *targetHTTPStatusError
		if errors.As(lastErr, &statusErr) && statusErr.statusCode == http.StatusTooManyRequests {
			return 0, fmt.Errorf("%s readiness was rate limited: %w", protocol, dnsReadiness.failure(lastErr))
		}
		if probeCtx.Err() != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			lastErr = appendLocalNetworkFailureDiagnostic(dnsReadiness.failure(lastErr), collectLocalNetworkFailure)
			return 0, fmt.Errorf("%s path did not reach the HTTPS target within %s: %w", protocol, retryWindow, lastErr)
		}
		if err := wait(probeCtx, readinessRetryInterval); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			lastErr = appendLocalNetworkFailureDiagnostic(dnsReadiness.failure(lastErr), collectLocalNetworkFailure)
			return 0, fmt.Errorf("%s path did not reach the HTTPS target within %s: %w", protocol, retryWindow, lastErr)
		}
	}
	dnsReadiness.freeze() // successful readiness must not retain tuples through the soak

	successfulRequests := 1
	sustainedRequests := int(soakDuration / soakInterval)
	if progress != nil {
		progress("%s readiness request passed; starting %d sustained requests", protocol, sustainedRequests)
	}
	for requestIndex := 1; requestIndex <= sustainedRequests; requestIndex++ {
		if err := wait(ctx, soakInterval); err != nil {
			return successfulRequests, err
		}
		if err := probeHTTPSRequest(ctx, client, target); err != nil {
			if ctx.Err() == nil {
				err = appendLocalNetworkFailureDiagnostic(err, collectLocalNetworkFailure)
			}
			return successfulRequests, fmt.Errorf(
				"%s sustained request %d/%d failed after %d successful requests: %w",
				protocol,
				requestIndex,
				sustainedRequests,
				successfulRequests,
				err,
			)
		}
		successfulRequests++
		if progress != nil && (requestIndex == sustainedRequests || requestIndex%12 == 0) {
			progress("%s sustained progress %d/%d", protocol, requestIndex, sustainedRequests)
		}
	}
	return successfulRequests, nil
}

func probeHTTPSRequest(ctx context.Context, client *http.Client, target string) error {
	flowTransport, traceEnabled := client.Transport.(flowTraceTransport)
	var flowBefore flowtrace.Snapshot
	var flowBeforeErr error
	if traceEnabled {
		flowBefore, flowBeforeErr = flowTransport.trace.call(ctx, http.MethodGet, "?cursor_only=1", nil)
	}
	requestTrace := &httpsRequestTrace{started: time.Now(), phase: "starting_request"}
	wrapFailure := func(err error) error {
		finished := time.Now()
		if traceEnabled {
			err = flowTransport.failure(ctx, requestTrace, flowBefore, flowBeforeErr, err)
		}
		return requestTrace.wrap(err, finished)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	traceCtx := context.WithValue(request.Context(), httpsRequestTraceContextKey{}, requestTrace)
	request = request.WithContext(httptrace.WithClientTrace(traceCtx, requestTrace.clientTrace()))
	request.Header.Set("Accept", "text/plain, */*")
	request.Header.Set("User-Agent", "urnetwork-proxy-acceptance/1")
	request.Close = true
	response, err := client.Do(request)
	if err != nil {
		return wrapFailure(err)
	}
	requestTrace.stateLock.Lock()
	requestTrace.phase = "reading_response_body"
	requestTrace.stateLock.Unlock()
	_, readErr := io.Copy(io.Discard, io.LimitReader(response.Body, maxProbeResponseBytes))
	closeErr := response.Body.Close()
	if readErr != nil {
		return wrapFailure(readErr)
	}
	if closeErr != nil {
		return wrapFailure(closeErr)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// A target-side status is still boundary evidence: preserve when the
		// request started and prove that the tunnel, TLS handshake, response
		// headers, and body all completed. Without the trace, an LB-generated
		// 429 looked indistinguishable from a WireGuard transport failure.
		return wrapFailure(&targetHTTPStatusError{statusCode: response.StatusCode})
	}
	return nil
}

func waitForProbeInterval(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func readCredentials(path string) (credentials, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return credentials{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return credentials{}, errors.New("credentials path must be a regular file, not a symlink")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return credentials{}, errors.New("credentials file must be owner-only (mode 0600)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return credentials{}, err
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || strings.TrimSpace(lines[0]) == "" || strings.TrimSpace(lines[1]) == "" {
		return credentials{}, errors.New("credentials file must have exactly two non-empty lines")
	}
	return credentials{user: strings.TrimSpace(lines[0]), password: strings.TrimSpace(lines[1])}, nil
}

// WriteResults atomically writes the strict TSV contract consumed by the root
// orchestrator. The file is private because failure details can contain host
// and account-adjacent diagnostics even after explicit secret redaction.
func WriteResults(path string, results []Result) error {
	if path == "" {
		return errors.New("result path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".proxy-results-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return err
	}
	for _, result := range results {
		detail := cleanDetail(result.Detail)
		if _, err := fmt.Fprintf(temporary, "%s\t%s\t%s\t%s\n", Platform, cleanField(result.Case), cleanField(result.Status), detail); err != nil {
			temporary.Close()
			return err
		}
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// Failed reports whether any required protocol failed. A SKIP row is an
// OpenVPN row while the api answers that no proxy host serves OpenVPN and
// OpenVPN is not required: a state of the deployment, not a failure.
func Failed(results []Result) bool {
	for _, result := range results {
		if result.Status != "PASS" && result.Status != "SKIP" {
			return true
		}
	}
	return false
}

func errorsForProtocols(names []string, err error) map[string]error {
	result := map[string]error{}
	setProtocolErrors(result, names, err)
	return result
}

func setProtocolErrors(result map[string]error, names []string, err error) {
	for _, name := range names {
		result[name] = err
	}
}

func failedResults(names []string, detail string) []Result {
	result := make([]Result, 0, len(names))
	for _, name := range names {
		result = append(result, Result{Case: name, Status: "FAIL", Detail: cleanDetail(detail)})
	}
	return result
}

type redactor struct {
	values []string
}

func newRedactor(values ...string) *redactor {
	r := &redactor{}
	for _, value := range values {
		r.add(value)
	}
	return r
}

func (r *redactor) add(value string) {
	if value == "" {
		return
	}
	for _, existing := range r.values {
		if existing == value {
			return
		}
	}
	r.values = append(r.values, value)
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

func (r *redactor) addProxyConfig(config *proxyConfigResult) {
	if config == nil {
		return
	}
	r.add(config.AuthToken)
	r.add(config.SocksProxyURL)
	r.add(config.HTTPProxyURL)
	r.add(config.APIBaseURL)
	r.add(config.InstanceID)
	if config.WgConfig != nil {
		r.add(config.WgConfig.ClientPrivateKey)
		r.add(config.WgConfig.PresharedKey)
		r.add(config.WgConfig.Config)
	}
	r.addOpenVPNProfile(config.OpenVPNProfile)
}

// addOpenVPNProfile redacts a profile's id and contents: the file, its
// certificates and both keys, as issued and as the file inlines them.
func (r *redactor) addOpenVPNProfile(profile *openVPNProfileResult) {
	if profile == nil {
		return
	}
	r.add(profile.ProfileID)
	for _, value := range []string{profile.Ovpn, profile.CACert, profile.ClientCert, profile.ClientKey, profile.TLSCryptV2Key} {
		r.add(value)
		r.add(strings.TrimSpace(value))
	}
}

func (r *redactor) clean(value string) string {
	return cleanDetail(r.redact(value))
}

func (r *redactor) cleanProgress(value string) string {
	return cleanField(r.redact(value))
}

func (r *redactor) redact(value string) string {
	for _, secret := range r.values {
		value = strings.ReplaceAll(value, secret, "[REDACTED]")
	}
	return value
}

func cleanField(value string) string {
	return cleanFieldWithLimit(value, 1000)
}

// Failure details are written to a private 0600 artifact and intentionally
// have a larger bound than console milestones. WireGuard root-cause evidence
// spans inner TCP, encrypted UDP, and hosted-device boundaries; truncating it
// to one progress line made the durable artifact less useful than the console.
func cleanDetail(value string) string {
	return cleanFieldWithLimit(value, 16*1024)
}

func cleanFieldWithLimit(value string, maxBytes int) string {
	value = strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(value)
	value = strings.Join(strings.Fields(value), " ")
	if maxBytes < len(value) {
		value = value[:maxBytes] + "..."
	}
	return value
}
