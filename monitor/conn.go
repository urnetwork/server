// Transport to the production environment.
//
// Every SIGNALS.md command is written as a run-on-the-host command, and that
// is exactly how the monitor executes it: ssh into the host and run psql /
// redis-cli / shell there. ssh authentication is delegated to ~/.ssh/config
// (assumed set up), so no key material lives in the monitor. warpctl runs
// locally on the monitor machine (fleet-wide log reads, version registry).
// Direct tcp connectors (pgx, go-redis) are a later in-lan optimization
// behind the same helpers.
//
// Everything here is read-only against production: pg sessions set
// default_transaction_read_only, and only observational shell commands are
// ever run. Every command carries a hard timeout — a probe that times out is
// an observation (often the strongest one, e.g. a wedged redis ping), never a
// hot retry. All functions here are safe for concurrent use.
package monitor

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/server"
)

const (
	// address modes select which host address the monitor dials
	addressModeLan     = "lan"     // deployed in-environment
	addressModeOverlay = "overlay" // local dev over the vpn

	// Keep the monitor below OpenSSH's default MaxStartups=10 even when one
	// signal fans out internally and other signal cadences collide. The budget
	// is per destination host, so unrelated hosts remain observable in
	// parallel. It is shared by every probe through signalRuntime.
	maxConcurrentRemoteCommandsPerHost = 2
)

// hostCommandLimiter is the monitor-wide SSH admission budget. Probe-local
// semaphores bound their own fan-out but cannot account for other probes; this
// transport-level limiter is therefore the final authority before a new SSH
// handshake starts.
type hostCommandLimiter struct {
	limit int

	mu    sync.Mutex
	slots map[string]*hostCommandSlots
}

func newHostCommandLimiter(limit int) *hostCommandLimiter {
	if limit <= 0 {
		limit = maxConcurrentRemoteCommandsPerHost
	}
	return &hostCommandLimiter{
		limit: limit,
		slots: map[string]*hostCommandSlots{},
	}
}

func (l *hostCommandLimiter) forHost(host string) *hostCommandSlots {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.slots == nil {
		l.slots = map[string]*hostCommandSlots{}
	}
	slots := l.slots[host]
	if slots == nil {
		limit := l.limit
		if limit <= 0 {
			limit = maxConcurrentRemoteCommandsPerHost
		}
		slots = &hostCommandSlots{permits: make(chan struct{}, limit)}
		l.slots[host] = slots
	}
	return slots
}

// Existing capacity controls inspect the occupied slots of the actual semaphore.
func (l *hostCommandLimiter) hostSlots(host string) chan struct{} {
	return l.forHost(host).permits
}

func (l *hostCommandLimiter) acquire(ctx context.Context, host string) (func(), error) {
	slots := l.forHost(host)
	key := admissionSignalKey(ctx)
	observation := pgSampleTransportFromContext(ctx)
	var releaseStart uint64
	if observation != nil {
		slots.mu.Lock()
		releaseStart = slots.released
		observation.receipt.HostPermitHolders = &pgSampleHostPermitHolders{Schema: 1, AtRequest: slots.snapshotWithLock(0)}
		slots.mu.Unlock()
	}
	select {
	case slots.permits <- struct{}{}:
		slots.mu.Lock()
		slots.finishPgObservationWithLock(observation, releaseStart, true)
		holder := slots.rememberGrantWithLock(key)
		slots.mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() { slots.release(holder) })
		}, nil
	case <-ctx.Done():
		if observation != nil {
			slots.mu.Lock()
			slots.finishPgObservationWithLock(observation, releaseStart, false)
			slots.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

// host is one monitored host from the inventory (vault/<env>/monitor.yml).
type host struct {
	scopeEndpoints     []string
	disabled           bool
	name               string
	lanIp              string // resolved from config settings.yml routes (lan mode)
	overlayIp          string // from monitor.yml (overlay mode)
	roles              []string
	sshUser            string // optional host-specific override
	sshKeyPaths        []string
	pgbouncerInstances int // expected indexes 1..N on a pg-primary host
	// redis-cluster hosts only
	redisEntryPort        int
	redisPorts            []int
	redisNodeLo           int
	redisNodeHi           int
	redisExpectedReplicas int
	proxy                 *ProxyHostSettings
	edgeIPv6              []EdgeIPv6InterfaceSettings
	publicLB              []PublicLBInterfaceSettings
	subtensor             *SubtensorHostSettings
	backup                *BackupHostSettings
}

func (self *host) hasRole(role string) bool {
	for _, r := range self.roles {
		if r == role {
			return true
		}
	}
	return false
}

// addr returns the address to dial for the given address mode.
func (self *host) addr(mode string) string {
	if mode == addressModeOverlay {
		return self.overlayIp
	}
	return self.lanIp
}

// redisNodePorts is the inclusive port range of cluster nodes on this host.
func (self *host) redisNodePorts() []int {
	if len(self.redisPorts) > 0 {
		return append([]int(nil), self.redisPorts...)
	}
	if self.redisNodeLo == 0 || self.redisNodeHi < self.redisNodeLo {
		return nil
	}
	ports := make([]int, 0, self.redisNodeHi-self.redisNodeLo+1)
	for p := self.redisNodeLo; p <= self.redisNodeHi; p += 1 {
		ports = append(ports, p)
	}
	return ports
}

// monitorConfig is the monitor's view of the environment
// (from monitor.yml + pg.yml + config settings.yml).
type monitorConfig struct {
	env                       string              // WARP_ENV
	publicDomain              string              // active services.yml domain
	websiteDomain             string              // canonical managed product website, when present
	managerHostname           string              // configured manager alias, when exposed
	logServices               []string            // active services.yml service inventory
	logServiceBlocks          map[string][]string // active blocks and expected-process denominators
	logServiceHosts           map[string][]string // active host placements, including excluded hosts
	proxyPathExpectedHosts    int                 // active services.yml proxy placements
	verificationEnabled       bool
	stConfigStatus            STConfigurationStatus
	stDeploymentKey           string
	subnetCorrectness         *SubnetCorrectnessSettings
	subnetArtifacts           *SubnetArtifactSettings
	subnetReplay              *SubnetReplaySettings
	subnetReplayPin           *SubnetReplayPin
	contractDegradationConfig ContractDegradationConfigStatus

	sshUser     string // deployed login user
	sshDevUser  string // login user for local dev over the overlay
	sshKeyPaths []string
	addressMode string

	hosts                 []*host
	routers               []*host
	disabledHosts         []*host
	routerGenerationCheck func(context.Context) (bool, error)

	pgPort             int
	pgbouncerPort      int
	pgUser             string
	pgPassword         string
	pgDb               string
	pgStatementTimeout time.Duration

	grafanaAdminPassword string
	mimirQueryDomain     string
	mimirQueryUsername   string
	mimirQueryPassword   string

	sourceIPv4URL           string
	sourceIPv6URL           string
	expectedSourceIPv4      string
	expectedSourceIPv6      string
	dnsAliases              DNSAliasSettings
	mimirPublishers         MimirPublisherSettings
	apiReleaseProof         *APIReleaseProofSettings
	pgQuerySampleUntil      time.Time
	pgQuerySampleContinuous bool
	publicUdp               PublicUdpSettings
	// the lb status enrollment (§16.10), with the services.yml route prefix
	lbAltStatus LbAltStatusSettings
	// the operator's observer overlay route contract (§1.7)
	observerOverlay ObserverOverlaySettings
	// §12.6's dns canary (SIGNALS.md §34.1), nil where monitor.yml has no dns_canary block
	dnsCanary *DnsCanarySettings
	// the sidecar's storage signals (SIGNALS.md §30), nil where monitor.yml has neither block
	sidecarStorage *SidecarStorageSettings
	// §31's sidecar service signals (SIGNALS.md §31.1, §31.2): monitor.yml's sidecar_services block
	sidecarSlo *SidecarSloSettings
	// the lb interfaces' split probe (SIGNALS.md §32.1), nil where monitor.yml has no lb_split_probe block
	lbSplitProbe *LbSplitProbeSettings
	// DESIGN-COMPUTE §14.7's families (SIGNALS.md §33), nil where monitor.yml has no compute block
	compute *ComputeMonitorSettings

	// state dir for baselines and other local persistence
	stateDir string

	// hard timeouts; a command exceeding these is recorded as unreachable
	sshConnectTimeout time.Duration
	commandTimeout    time.Duration
	migrationCensus   MigrationCensusSettings

	// Shared across the fresh probe environments created by Signal.Run. It
	// bounds actual SSH handshakes rather than just top-level signal calls.
	remoteCommands     *hostCommandLimiter
	sharedSshAdmission sshAdmissionBackend
}

func (self *monitorConfig) activeSshUser() string {
	if self.addressMode == addressModeOverlay && self.sshDevUser != "" {
		return self.sshDevUser
	}
	return self.sshUser
}

// hostsWithRole returns every host carrying the role.
func (self *monitorConfig) hostsWithRole(role string) []*host {
	hosts := []*host{}
	for _, h := range self.hosts {
		if h.hasRole(role) {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// hostByRole returns the first host carrying the role, or nil.
func (self *monitorConfig) hostByRole(role string) *host {
	if hosts := self.hostsWithRole(role); len(hosts) > 0 {
		return hosts[0]
	}
	return nil
}

// The Redis cluster may span several redis-cluster hosts. Node ports are
// globally unique across them (settings validation), so a port identifies
// both its node and the host that runs it.

// redisEntryHost returns the redis-cluster host that serves the cluster entry
// port. Cluster-wide observations (CLUSTER INFO/NODES, -c reads) go there.
// Validation requires exactly one such host once node inventory spans hosts;
// the first-host fallback keeps a single host without an entry port, or a
// host carrying the role without Redis inventory, behaving as before.
func (self *monitorConfig) redisEntryHost() *host {
	hosts := self.hostsWithRole("redis-cluster")
	for _, h := range hosts {
		if h.redisEntryPort != 0 {
			return h
		}
	}
	if len(hosts) > 0 {
		return hosts[0]
	}
	return nil
}

// redisNodeHosts returns the redis-cluster hosts that run cluster nodes, in
// inventory order. Per-node observations run on each host over its own ports.
func (self *monitorConfig) redisNodeHosts() []*host {
	hosts := []*host{}
	for _, h := range self.hostsWithRole("redis-cluster") {
		if len(h.redisNodePorts()) > 0 {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// redisSweepHosts is redisNodeHosts, or the entry host alone when no host
// carries node inventory, so a probe reports that host's missing inventory
// exactly as it did for a single host.
func (self *monitorConfig) redisSweepHosts() []*host {
	if hosts := self.redisNodeHosts(); len(hosts) > 0 {
		return hosts
	}
	if h := self.redisEntryHost(); h != nil {
		return []*host{h}
	}
	return nil
}

// redisAllNodePorts returns every cluster node port across hosts.
func (self *monitorConfig) redisAllNodePorts() []int {
	ports := []int{}
	for _, h := range self.redisNodeHosts() {
		ports = append(ports, h.redisNodePorts()...)
	}
	return ports
}

// redisNodeHost returns the redis-cluster host running the node on port, or
// nil when no host lists it.
func (self *monitorConfig) redisNodeHost(port int) *host {
	for _, h := range self.redisNodeHosts() {
		for _, nodePort := range h.redisNodePorts() {
			if nodePort == port {
				return h
			}
		}
	}
	return nil
}

// redisNodeHostOrEntry is redisNodeHost with the entry host as fallback, for
// node follow-ups whose port came from an unexpected source.
func (self *monitorConfig) redisNodeHostOrEntry(port int) *host {
	if h := self.redisNodeHost(port); h != nil {
		return h
	}
	return self.redisEntryHost()
}

// runner executes commands on hosts over ssh, and warpctl locally.
type runner struct {
	cfg                 *monitorConfig
	remoteCommands      *hostCommandLimiter
	runSSH              sshCommandRunner
	runLocal            localCommandRunner
	operatorDiagnostics io.Writer
	// the TLS configuration of DoH questions (dnsDohTxt); nil verifies against
	// the system roots. Only tests set it, to trust an in-process DoH server.
	dohTLSConfig *tls.Config
	// dials the pin of an lb status attempt (lbAltStatus); nil is a fresh
	// net.Dialer's. Only tests set it, to stand a loopback server in for the
	// pin and see the deadline the dial runs under.
	lbAltStatusDial func(ctx context.Context, network string, address string) (net.Conn, error)
	// opens the socket of a public UDP attempt (publicUdp); nil is a fresh
	// net.ListenConfig's. Only tests set it, to see the deadline the socket
	// is opened under.
	publicUdpListen func(ctx context.Context, network string, address string) (net.PacketConn, error)
}

func newRunner(cfg *monitorConfig) *runner {
	remoteCommands := cfg.remoteCommands
	if remoteCommands == nil {
		remoteCommands = newHostCommandLimiter(maxConcurrentRemoteCommandsPerHost)
	}
	return &runner{
		cfg:                 cfg,
		remoteCommands:      remoteCommands,
		runSSH:              runSSHCommand,
		runLocal:            runLocalCommand,
		operatorDiagnostics: os.Stderr,
	}
}

type sshCommandRunner func(ctx context.Context, args []string, stdin string) (stdout string, stderr string, err error)

// sshCommandError preserves the execution source as well as the native process
// status. An exit-255-shaped string from another command is not SSH evidence.
// OpenSSH's status 255 does not locate the fault: it can also be the remote
// command's own status, so this type must not imply observer or host route loss.
// The diagnostic marker retains a target-matched spelling, not phase authority.
type sshCommandError struct {
	err                      error
	connectTimeoutDiagnostic bool
	boundedMimirExit255      bool
}

func (e *sshCommandError) Error() string { return e.err.Error() }
func (e *sshCommandError) Unwrap() error { return e.err }

var errMimirSshConnectTimeoutDiagnostic = errors.New("Mimir SSH selected-address connect-timeout diagnostic")

// Keep the raw spelling and status on their own attempt when errors are joined.
func (e *sshCommandError) Is(target error) bool {
	return target == errMimirSshConnectTimeoutDiagnostic && e.connectTimeoutDiagnostic && e.boundedMimirExit255
}

// Start followed by exactly one Wait preserves Run's lifecycle while allowing
// the optional PG observer to distinguish an attempted start from a child.
func runSSHCommand(ctx context.Context, args []string, stdin string) (string, string, error) {
	if limit, _ := ctx.Value(mimirShellContextKey{}).(int); limit > 0 {
		if pgSampleTransportFromContext(ctx) != nil {
			return "", "", errors.New("Mimir observation cannot share the PG transport contract")
		}
		boundedArgs, marker, err := mimirShellBudgetArgs(args, limit)
		if err != nil {
			return "", "", err
		}
		return runMimirShellCommand(ctx, "ssh", boundedArgs, stdin, limit, marker)
	}
	observation := pgSampleTransportFromContext(ctx)
	observation.beginLocalPhase(pgLocalNativeSetup)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	var pgOut, pgErr *pgSampleNativeBuffer
	if observation != nil {
		pgOut, pgErr = &pgSampleNativeBuffer{}, &pgSampleNativeBuffer{}
		cmd.Stdout, cmd.Stderr = pgOut, pgErr
	}
	observation.endLocalPhase(pgLocalNativeSetup)
	observation.stage("ssh_start", "not_attempted")
	observation.beginLocalPhase(pgLocalFinalGuard)
	admissionErr := observation.admitNativeStart(ctx)
	observation.endLocalPhase(pgLocalFinalGuard)
	if admissionErr != nil {
		return "", "", &observationBoundaryError{err: admissionErr, boundary: observationBoundaryNativeGuard}
	}
	boundary := observationBoundaryNativeStart
	var nativeStartEntered, nativeStartReturned, nativeWaitEntered, nativeWaitReturned time.Time
	if observation != nil {
		nativeStartEntered = time.Now()
	}
	err := cmd.Start()
	if observation != nil {
		nativeStartReturned = time.Now()
	}
	if err == nil {
		observation.started(ctx)
		if observation != nil {
			nativeWaitEntered = time.Now()
		}
		err = cmd.Wait()
		if observation != nil {
			nativeWaitReturned = time.Now()
		}
		boundary = observationBoundaryNativeWaitUnknown
		if cmd.ProcessState != nil {
			boundary = observationBoundaryNativeWait
		}
		if observation != nil {
			observation.joined(cmd.ProcessState, pgErr.String())
		}
	} else {
		observation.stage("ssh_start", "start_failed")
	}
	if observation != nil {
		observation.recordNativeLifecycle(nativeStartEntered, nativeStartReturned, nativeWaitEntered, nativeWaitReturned, pgOut, pgErr)
		observation.nativeDiagnosticComplete = !pgOut.eofAt.IsZero() && !pgErr.eofAt.IsZero()
	}
	if err != nil {
		err = &observationBoundaryError{err: err, boundary: boundary}
	}
	if observation != nil {
		return pgOut.String(), pgErr.String(), err
	}
	return out.String(), errOut.String(), err
}

// unreachableError wraps an error where the command could not be run or timed
// out. The monitor treats this distinctly from a command that ran and returned
// a value: it means the target is currently unobservable.
type unreachableError struct {
	host string
	err  error
}

func (self *unreachableError) Error() string {
	return fmt.Sprintf("unreachable %s: %s", self.host, self.err)
}

func (self *unreachableError) Unwrap() error { return self.err }

// ssh runs remoteCmd on h, feeding stdin, returning stdout. It applies the
// config's hard timeout; a timeout or missing address is returned as
// *unreachableError.
func (self *runner) ssh(ctx context.Context, h *host, remoteCmd string, stdin string) (string, error) {
	return self.sshTimeout(ctx, h, remoteCmd, stdin, self.cfg.commandTimeout)
}

// sshTimeout is ssh with an explicit per-command timeout, for the few
// deliberately slow reads (the daily keyspace scan) that exceed the default
// budget.
func (self *runner) sshTimeout(ctx context.Context, h *host, remoteCmd string, stdin string, timeout time.Duration) (output string, resultErr error) {
	observation := pgSampleTransportFromContext(ctx)
	observation.localPoint(pgLocalTransportEntry)
	observation.stage("transport_preflight", "not_attempted")
	if err := ctx.Err(); err != nil {
		return "", &observationBoundaryError{err: err, boundary: observationBoundaryPreflight}
	}
	addr := h.addr(self.cfg.addressMode)
	if addr == "" {
		return "", &observationBoundaryError{err: &unreachableError{host: h.name, err: fmt.Errorf("no address for mode %q", self.cfg.addressMode)}, boundary: observationBoundaryPreflight}
	}

	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	connectTimeout := self.cfg.sshConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = 10 * time.Second
	}
	observation.stage("host_admission", "not_attempted")
	observation.beginLocalPhase(pgLocalHostAdmission)
	release, err := self.remoteCommands.acquire(ctx, addr)
	observation.endLocalPhase(pgLocalHostAdmission)
	if err != nil {
		return "", &observationBoundaryError{err: &unreachableError{host: h.name, err: fmt.Errorf("waiting for remote command slot: %w", err)}, boundary: observationBoundaryHost}
	}
	defer release()
	observation.localPoint(pgLocalHostGranted)
	if self.cfg.sharedSshAdmission != nil {
		observation.stage("shared_admission", "not_attempted")
		observation.beginLocalPhase(pgLocalSharedAdmission)
		releaseShared, err := self.cfg.sharedSshAdmission.acquire(ctx, h.name)
		observation.endLocalPhase(pgLocalSharedAdmission)
		if err != nil {
			return "", &sshAdmissionUnavailableError{err: err, phase: sshAdmissionFailureAcquire}
		}
		observation.localPoint(pgLocalSharedGranted)
		defer func() {
			if err := releaseShared(); err != nil {
				resultErr = errors.Join(resultErr, &sshAdmissionUnavailableError{err: err, phase: sshAdmissionFailureRelease})
			}
		}()
	}

	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sshUser := self.cfg.activeSshUser()
	sshKeyPaths := self.cfg.sshKeyPaths
	if strings.TrimSpace(h.sshUser) != "" {
		sshUser = h.sshUser
	}
	if len(h.sshKeyPaths) > 0 {
		sshKeyPaths = h.sshKeyPaths
	}
	target := fmt.Sprintf("%s@%s", sshUser, addr)
	sshArgs := self.sshArgsWithKeys(target, remoteCmd, connectTimeout, sshKeyPaths)
	observation.localPoint(pgLocalCommandReady)
	observation.stage("ssh_start", "unknown")
	out, errOut, err := self.runSSH(cmdCtx, sshArgs, stdin)
	observation.recordSshConnectDiagnostic(ctx, cmdCtx, addr, out, errOut, err)
	if cmdCtx.Err() == context.DeadlineExceeded {
		return out, carryObservationBoundary(err, &unreachableError{host: h.name, err: fmt.Errorf("timeout after %s", timeout)})
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return out, carryObservationBoundary(err, contextErr)
	}
	if err != nil {
		stderr := strings.TrimSpace(errOut)
		var boundedFailure *mimirShellNativeError
		if errors.As(err, &boundedFailure) {
			stderr = strings.TrimSpace(boundedFailure.stderr)
		}
		connectTimeoutDiagnostic := sshConnectTimeoutDiagnostic(addr, out, stderr)

		var boundedMimirExit255 bool
		if boundedFailure != nil {
			stderr = ""
			status, ok := boundedFailure.err.(*exec.ExitError)
			boundedMimirExit255 = ok && status.ExitCode() == 255
		}
		// Retain native SSH status for the fixed error classifier. Neither 255
		// nor stderr alone proves a local VPN, network, or remote-host cause.
		return out, &sshCommandError{
			err:                      fmt.Errorf("%s: %w: %s", h.name, err, stderr),
			connectTimeoutDiagnostic: connectTimeoutDiagnostic,
			boundedMimirExit255:      boundedMimirExit255,
		}
	}
	return out, nil
}

func (self *runner) sshArgs(target, remoteCmd string, connectTimeout time.Duration) []string {
	return self.sshArgsWithKeys(target, remoteCmd, connectTimeout, self.cfg.sshKeyPaths)
}

func (self *runner) sshArgsWithKeys(target, remoteCmd string, connectTimeout time.Duration, keyPaths []string) []string {
	return append(sshOptionArgs(connectTimeout, keyPaths), target, remoteCmd)
}

// The options of every monitor ssh session: no prompt, only the given
// identities, a bounded connect, and a pinned host key.
func sshOptionArgs(connectTimeout time.Duration, keyPaths []string) []string {
	sshArgs := []string{
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", int(connectTimeout.Seconds())),
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UpdateHostKeys=no",
	}
	for _, keyPath := range keyPaths {
		if strings.TrimSpace(keyPath) != "" {
			sshArgs = append(sshArgs, "-i", keyPath)
		}
	}
	return sshArgs
}

// pg runs a read-only sql battery on the pg-primary host, direct to 5432
// (never through pgbouncer — under load pgbouncer kills queued clients with
// query_wait_timeout while direct connects fine, SIGNALS.md 5.8). The password
// is passed on stdin line 1, never on argv. The read-only guard and statement
// timeout are applied via PGOPTIONS at connection, not as inline set
// statements — set prints a command tag to stdout that would pollute the
// parsed rows. PostgreSQL CSV framing keeps embedded newlines and delimiter
// characters inside their source cell.
func (self *runner) pg(ctx context.Context, sql string) ([]pgRow, error) {
	h := self.cfg.hostByRole("pg-primary")
	if h == nil {
		return nil, fmt.Errorf("no pg-primary host in inventory")
	}
	statementMillis, err := pgStatementTimeoutMillis(self.cfg.pgStatementTimeout)
	if err != nil {
		return nil, err
	}
	if observation := migrationCensusFromContext(ctx); observation != nil {
		return runMigrationCensus(ctx, sql, observation, func(_ *migrationCensusPlan, script string) (string, error) {
			remoteCmd := fmt.Sprintf(
				"IFS= read -r PGPASSWORD; export PGPASSWORD; "+
					"export PGOPTIONS='-c statement_timeout=%d -c default_transaction_read_only=on'; "+
					"exec psql -h localhost -p %d -U %s %s -X -q --csv -t -v ON_ERROR_STOP=1 -f -",
				statementMillis, self.cfg.pgPort, self.cfg.pgUser, self.cfg.pgDb,
			)
			return self.ssh(ctx, h, remoteCmd, self.cfg.pgPassword+"\n"+script)
		})
	}
	remoteCmd := fmt.Sprintf(
		"IFS= read -r PGPASSWORD; export PGPASSWORD; "+
			"export PGOPTIONS='-c statement_timeout=%d -c default_transaction_read_only=on'; "+
			"exec psql -h localhost -p %d -U %s %s -X --csv -t -v ON_ERROR_STOP=1 -f -",
		statementMillis, self.cfg.pgPort, self.cfg.pgUser, self.cfg.pgDb,
	)
	stdin := self.cfg.pgPassword + "\n" + sql
	out, err := self.ssh(ctx, h, remoteCmd, stdin)
	if err != nil {
		return nil, err
	}
	rows, err := parsePgRows(out)
	if err != nil {
		return nil, fmt.Errorf("parse PostgreSQL CSV output: %w", err)
	}
	return rows, nil
}

// pgRow is one structurally decoded psql CSV output row.
type pgRow []string

func (self pgRow) str(i int) string {
	if i < 0 || i >= len(self) {
		return ""
	}
	return strings.TrimSpace(self[i])
}

// Parse structurally so arbitrary PostgreSQL text cannot create a synthetic
// row or column. A successful psql result terminates every record; rejecting a
// missing terminator keeps truncated SSH output from becoming an observation.
func parsePgRows(out string) ([]pgRow, error) {
	if out == "" {
		return []pgRow{}, nil
	}
	if !strings.HasSuffix(out, "\n") {
		return nil, fmt.Errorf("unterminated final record")
	}
	records, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	if err != nil {
		return nil, err
	}
	rows := make([]pgRow, 0, len(records))
	for _, record := range records {
		if len(record) == 1 && strings.TrimSpace(record[0]) == "" {
			continue
		}
		rows = append(rows, pgRow(record))
	}
	return rows, nil
}

// redis runs redis-cli against a node port on a redis host and returns raw
// stdout. args are the redis-cli arguments (e.g. "CLUSTER", "INFO").
func (self *runner) redis(ctx context.Context, h *host, port int, args ...string) (string, error) {
	out, err := self.redisRaw(ctx, h, port, args...)
	return strings.TrimSpace(out), err
}

// redisRaw preserves binary command output. redis-cli appends a newline, but
// decoders such as encoding/gob safely stop after their value; trimming all
// whitespace could corrupt a legitimate first/last payload byte.
func (self *runner) redisRaw(ctx context.Context, h *host, port int, args ...string) (string, error) {
	remoteCmd := fmt.Sprintf("redis-cli -p %d %s", port, strings.Join(args, " "))
	return self.ssh(ctx, h, remoteCmd, "")
}

// shell runs an observational shell command on a host (top, ss, dmesg,
// journalctl, docker ps).
func (self *runner) shell(ctx context.Context, h *host, remoteCmd string) (string, error) {
	return self.ssh(ctx, h, remoteCmd, "")
}

// local runs a bounded command on the monitor machine. Output is combined
// stdout+stderr because several operational tools emit useful structured
// context on stderr even on success.
func (self *runner) local(ctx context.Context, name string, args ...string) (string, error) {
	logQuery := isBoundedWarpctlLogQuery(name, args)
	if logQuery && ctx.Err() != nil {
		return "", newWarpctlLogQueryError(ctx.Err(), "")
	}
	timeout := self.cfg.commandTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	runCommand := self.runLocal
	if runCommand == nil {
		runCommand = runLocalCommand
	}
	out, stderr, err := runCommand(cmdCtx, name, args...)
	if logQuery && (err != nil || cmdCtx.Err() != nil) {
		return out, newWarpctlLogQueryError(errors.Join(cmdCtx.Err(), err), stderr)
	}
	if cmdCtx.Err() == context.DeadlineExceeded {
		return out, fmt.Errorf("%s timeout after %s", name, timeout)
	}
	if err != nil {
		return out, fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return out, nil
}

func (self *runner) tcpExchange(ctx context.Context, network, address string, payload []byte, responseBytes int) ([]byte, error) {
	timeout := self.cfg.commandTimeout
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	connection, err := server.NewDialer(timeout).DialContext(commandCtx, network, address)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	if len(payload) > 0 {
		if _, err := connection.Write(payload); err != nil {
			return nil, err
		}
	}
	response := make([]byte, responseBytes)
	if responseBytes == 0 {
		return response, nil
	}
	if _, err := io.ReadFull(connection, response); err != nil {
		return response, err
	}
	return response, nil
}

// tlsCertificates performs a bounded handshake while deliberately deferring
// peer verification until after the certificate chain is captured. This lets
// expiry and hostname probes describe an invalid leaf instead of reducing it
// to an opaque handshake error. No application bytes are sent.
func (self *runner) tlsCertificates(ctx context.Context, network, address, serverName string) (TLSCertificateObservation, error) {
	timeout := self.cfg.commandTimeout
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	connection, err := (&tls.Dialer{
		NetDialer: server.NewDialer(timeout),
		Config: &tls.Config{
			ServerName:         serverName,
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // verification follows against the captured chain
		},
	}).DialContext(commandCtx, network, address)
	if err != nil {
		return TLSCertificateObservation{}, err
	}
	defer connection.Close()

	tlsConnection, ok := connection.(*tls.Conn)
	if !ok {
		return TLSCertificateObservation{}, fmt.Errorf("TLS dial returned %T", connection)
	}
	peer := tlsConnection.ConnectionState().PeerCertificates
	if len(peer) == 0 {
		return TLSCertificateObservation{}, fmt.Errorf("TLS peer returned no certificate")
	}
	observation := TLSCertificateObservation{Certificates: make([][]byte, 0, len(peer))}
	for _, certificate := range peer {
		observation.Certificates = append(observation.Certificates, append([]byte(nil), certificate.Raw...))
	}

	intermediates := x509.NewCertPool()
	for _, certificate := range peer[1:] {
		intermediates.AddCert(certificate)
	}
	_, observation.VerifyError = peer[0].Verify(x509.VerifyOptions{
		DNSName:       serverName,
		Intermediates: intermediates,
		CurrentTime:   time.Now(),
	})
	return observation, nil
}

// warpctl runs warpctl locally on the monitor machine (assumed present, like
// by-ip/by-pass). Used for fleet-wide log reads (`warpctl logs`) and the
// publish side of the deploy clock (`warpctl ls versions`).
func (self *runner) warpctl(ctx context.Context, args ...string) (string, error) {
	return self.local(ctx, "warpctl", args...)
}

// warpctlStream starts a long-running warpctl command (e.g. `logs ... -f`) and
// returns the running cmd plus a pipe carrying stdout. warpctl writes its own
// transport/retry diagnostics to stderr; those remain monitor diagnostics and
// must never be classified as lines emitted by the remote service. The caller
// owns reading the pipe and waiting on the cmd; ctx cancellation kills the
// process, which closes the pipe and unblocks the reader.
func (self *runner) warpctlStream(ctx context.Context, diagnostics io.Writer, args ...string) (*exec.Cmd, io.ReadCloser, error) {
	cmd := exec.CommandContext(ctx, "warpctl", args...)
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd.Stdout = pw
	cmd.Stderr = self.operatorDiagnostics
	if diagnostics != nil {
		// Preserve local operator diagnostics while giving the standing monitor
		// a separate, explicitly parsed self-health channel. They must never be
		// folded into the requested service's stdout log stream.
		cmd.Stderr = io.MultiWriter(self.operatorDiagnostics, diagnostics)
	}
	if err := cmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return nil, nil, err
	}
	// the child holds its own dup of pw; closing the parent's copy makes the
	// reader see eof when the child exits
	pw.Close()
	return cmd, pr, nil
}
