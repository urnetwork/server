package monitor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Monitor owns a configured, ordered set of registered signals.
type Monitor struct {
	settings SignalSettings
	signals  []Signal
	// Opens the pg-freeze write heartbeat's sessions in place of ssh to the
	// pg-primary (preparePgFreezeHeartbeat). Nil in production; a test sets it
	// to reach its own database.
	openPgFreezeHeartbeat pgFreezeHeartbeatOpen
}

// New constructs a monitor with every named probe registered in one explicit
// slice. Adding SIGNALS.md §X.Y (`short-key`) therefore means adding
// signal_short_key.go, signal_short_key_test.go, and its constructor here.
func New(settings SignalSettings) *Monitor {
	return &Monitor{
		settings: settings.withDefaults().withRuntime(),
		signals:  NewSignals(),
	}
}

// NewMonitor is the descriptive alias for New.
func NewMonitor(settings SignalSettings) *Monitor { return New(settings) }

// NewWithSignals constructs a monitor with an explicit signal set. It is
// useful for focused embedding and synthetic integration tests; production
// normally uses New and the complete catalog registry.
func NewWithSignals(settings SignalSettings, signals ...Signal) *Monitor {
	return &Monitor{
		settings: settings.withDefaults().withRuntime(),
		signals:  append([]Signal(nil), signals...),
	}
}

// NewSignals returns fresh stateful signal instances in catalog order.
func NewSignals() []Signal {
	return []Signal{
		NewContractRateSignal(),
		NewProviderConnectionsSignal(),
		NewDeliveredTrafficFloorSignal(),
		NewTaskCanariesSignal(),
		NewNetEscrowSignal(),
		NewPostgresStateSignal(),
		NewPgCapacitySignal(),
		NewPoolRetentionSignal(),
		NewPgCpuSignal(),
		NewEscrowAmplificationSignal(),
		NewTaskLockChainSignal(),
		NewRedisClusterSignal(),
		NewRedisRatesSignal(),
		NewLogErrorsSignal(),
		NewSettingsFreshnessSignal(),
		NewObserverRouteSignal(),
		NewActiveQueriesSignal(),
		NewPgQuerySampleSignal(),
		NewWaitEventsSignal(),
		NewPgAutovacuumDiscardSignal(),
		// SIGNALS.md §2.4e pg-autovacuum-cancel is disabled (disabledSignals)
		NewReindexDebrisSignal(),
		NewPgFreezeSignal(),
		NewPlannerFlipsSignal(),
		NewVacuumHealthSignal(),
		NewTransactionHorizonSignal(),
		NewPgDiskSpaceSignal(),
		NewPgDiskRunwaySignal(),
		NewPgFreezeAgeSignal(),
		NewStorageRunwaySignal(),
		NewRetentionLivenessSignal(),
		NewContractHorizonReaperSignal(),
		NewSessionStateRetentionSignal(),
		NewClientLocationReliabilityRetentionSignal(),
		NewUsageArchiveHashBudgetSignal(),
		NewContractPartitionRunwaySignal(),
		NewContractPartitionRetentionBlockedSignal(),
		NewContractPartitionCutoverPendingSignal(),
		NewTableBloatSignal(),
		NewPartitionRunwaySignal(),
		NewPartitionRetentionBlockedSignal(),
		NewTaskHealthSignal(),
		NewTransferDebitsSignal(),
		NewOpenContractsSignal(),
		NewCloseDurationSignal(),
		NewContractDegradationSignal(),
		NewRebootCollisionSignal(),
		NewConnectionRateSignal(),
		NewSelectionFreshnessSignal(),
		NewSelectionPopulationSignal(),
		NewProviderCountSignal(),
		NewProviderScoreReadErrorsSignal(),
		NewProviderPickerSignal(),
		NewProviderSelectionSignal(),
		NewArindbCanarySignal(),
		NewPgBouncerStallsSignal(),
		NewPgBouncerPoolStarvationSignal(),
		NewContractStageLatencySignal(),
		NewContractFailureShareSignal(),
		NewConnectHandshakeRefusalsSignal(),
		NewApiRouteErrorsSignal(),
		NewHttpIdempotencySignal(),
		NewWorkerMemorySignal(),
		NewWorkerChurnSignal(),
		NewWorkerCapSignal(),
		NewReliabilityDriftSignal(),
		NewReliabilityFreshnessSignal(),
		NewConnectionOrphansSignal(),
		NewConnectionReconcileSignal(),
		NewConnectionLiveFailuresSignal(),
		NewMissingOriginSignal(),
		NewOriginWaitSignal(),
		NewStaleDestinationSignal(),
		NewEgressCoverageSignal(),
		NewEgressAdmissionSignal(),
		NewEgressSitePoolSignal(),
		NewEgressCountrySitesSignal(),
		NewDerivedLocationsSignal(),
		NewControlRoutePressureSignal(),
		NewUrlProbeCoverageSignal(),
		NewCapabilityProbeSignal(),
		NewEgressDestinationPoolSignal(),
		NewStaleContractsSignal(),
		NewPaymentReconciliationSignal(),
		NewPaymentFailuresSignal(),
		NewGammaPaymentFailuresSignal(),
		NewGammaWatcherSignal(),
		NewStoreNotificationsSignal(),
		NewAppleOfferCodesSignal(),
		NewReengagementOutboundSignal(),
		NewEgressOutcomesSignal(),
		NewHMACCutoverSignal(),
		NewProbeCleanupSignal(),
		NewSignupQualitySignal(),
		NewSubscriptionMetricsSignal(),
		NewSignupLivenessSignal(),
		NewModernGateReadinessSignal(),
		NewEgressTlsJudgeSignal(),
		NewZeroCarryVerdictsSignal(),
		NewInferenceOverrunsSignal(),
		NewRedisMemorySignal(),
		NewRedisBuffersSignal(),
		NewKeyFamiliesSignal(),
		NewTTLLeaksSignal(),
		NewRedisBytesSignal(),
		NewRedisNonexpiringSignal(),
		NewRedisProcessSignal(),
		NewRedisConnectionsSignal(),
		NewRedisRefusalsSignal(),
		NewRedisPoolSignal(),
		NewRedisTopologySignal(),
		NewRedisShardSubscriptionsSignal(),
		NewReliabilityPipelineSignal(),
		NewCredentialsSignal(),
		NewSourceAttributionSignal(),
		NewMigrationsSignal(),
		NewReliabilityIndexSignal(),
		NewRolloutGuardSignal(),
		NewContainerRuntimeSignal(),
		NewJournalBufferSignal(),
		NewProvenanceSignal(),
		NewAPIReleaseProofSignal(),
		NewReleaseBuilderSignal(),
		NewHostLoadSignal(),
		NewHostPressureSignal(),
		NewPgHugePagesSignal(),
		NewServiceLoadSignal(),
		NewRedisKeyEventsSignal(),
		NewStuckLeasesSignal(),
		NewTaskConvergenceSignal(),
		NewProxyPathSignal(),
		NewHostedProxySetupSignal(),
		NewProxyMemorySignal(),
		NewProxyPoolSignal(),
		NewProxyTransportSignal(),
		NewProxyRuntimeSignal(),
		NewProxyCacheSignal(),
		NewProxyDeviceTargetSignal(),
		NewIdentityChurnSignal(),
		NewKeyPublicationSignal(),
		NewPublicUdpSignal(),
		NewLbAltStatusSignal(),
		NewSubtensorSignal(),
		NewSubtensorConvergenceSignal(),
		NewPointsReadinessSignal(),
		NewOperatorBlockPointsSignal(),
		NewEdgeIPv6Signal(),
		NewTLSExpirySignal(),
		NewJwtRejectionsSignal(),
		NewDNSAliasesSignal(),
		NewRouterConfigSignal(),
		NewRouterNeighborsSignal(),
		NewRouterConntrackSignal(),
		NewGrafanaDatasourcesSignal(),
		NewGrafanaIngressSignal(),
		NewGrafanaNodeSignal(),
		NewMinioStorageSignal(),
		NewMinioRunwaySignal(),
		NewMimirIndexSignal(),
		NewLogShipperSignal(),
		NewLokiTailersSignal(),
		NewMimirContinuitySignal(),
		NewMimirAdmissionSignal(),
		NewMimirBalanceSignal(),
		NewMimirPublishersSignal(),
		NewCardinalitySignal(),
		NewMimirShutdownSignal(),
		NewBackupArchivesSignal(),
		NewAssociationFilesSignal(),
		NewEmailAssetsSignal(),
		NewAccountMessagesSignal(),
		NewPlayCrashesSignal(),
		NewAppleCrashesSignal(),
		NewVPNSessionsSignal(),
		NewHostpowerSignal(),
		NewSubnetCoverageSignal(),
		NewSubnetChainSignal(),
		NewSubnetIdentitySignal(),
		NewSubnetDepositsSignal(),
		NewSubnetDemandEventsSignal(),
		NewSubnetValidationSignal(),
		NewSubnetHeadSignal(),
		NewSubnetArtifactsSignal(),
		NewSubnetWeightsSignal(),
		NewSubnetSettlementSignal(),
		NewSubnetRootDeadlineSignal(),
		NewSubnetEvidenceSignal(),
		NewSubnetProcessSignal(),
		NewConnectH1PlusSignal(),
		NewProxyH1PlusSignal(),
		NewConnectCloseCohortsSignal(),
		NewMoveOutcomesSignal(),
		NewMoverSignal(),
		NewDrainMovesSignal(),
		NewPgBouncerBacklogSignal(),
		NewServicesCpuSignal(),
		NewDbAcquireWaitSignal(),
		NewContractCreationsStuckSignal(),
		NewReservationReleaseSignal(),
		NewRedisPoolTimeoutsSignal(),
		NewRedisMainThreadSignal(),
		NewProxyHostCpuSignal(),
		NewContractReplyCollapseSignal(),
		NewHostedContractCapSignal(),
		NewProxyMintRefusalsSignal(),
		NewProxyHeapLimitSignal(),
		NewProxyConnectsAbandonedSignal(),
		NewContractStageInflightSignal(),
		NewExtenderSeedMirrorsSignal(),
		NewDnsCanarySignal(),
		NewFileClusterStateSignal(),
		NewFileClusterWritesSignal(),
		NewFileClusterSettleSignal(),
		NewFileClusterWearSignal(),
		NewFileClusterCohortSignal(),
		NewEvsFormat2Signal(),
		NewDowngradeGraceSignal(),
		NewWriteBudgetSignal(),
		NewSidecarDumpSignal(),
		NewSloBurnSignal(),
		NewSidecarServiceFailuresSignal(),
		NewPostgresPrimarySignal(),
		NewLbSplitProbeSignal(),
		NewLbMapStaleSignal(),
		// DESIGN-COMPUTE §14.7's families (SIGNALS.md §33; compute_signals.go)
		NewComputeLedgerSignal(),
		NewComputeProvidersSignal(),
		NewComputePolicySignal(),
		NewComputeSearchSignal(),
		NewComputeEnclavesSignal(),
		NewExtenderPublishingSignal(),
		NewExtenderReleaseSignal(),
		NewExtenderDnsRecordsSignal(),
		NewProviderFleetDepartureSignal(),
		NewGossipMeshSignal(),
		NewExtenderSupplySignal(),
		NewExtenderWebRtcRelaySignal(),
		NewEmailAuthSignal(),
		NewEmailDkimKeysSignal(),
	}
}

// IncludeSignals returns only the registered signals named by short key,
// SIGNALS.md number, or probe ID. At least one identifier is required, and
// every identifier must resolve to exactly one signal. This fail-closed
// contract prevents an empty, misspelled, or ambiguous focused invocation
// from silently expanding to the complete production registry.
func IncludeSignals(signals []Signal, identifiers ...string) ([]Signal, error) {
	if len(identifiers) == 0 {
		return nil, fmt.Errorf("monitor: at least one included signal is required")
	}

	requested := make([]string, 0, len(identifiers))
	matches := make(map[string]int, len(identifiers))
	for _, identifier := range identifiers {
		if _, duplicate := matches[identifier]; duplicate {
			continue
		}
		requested = append(requested, identifier)
		matches[identifier] = 0
	}

	selected := make([]Signal, 0, len(signals))
	for _, signal := range signals {
		matched := false
		for _, identifier := range requested {
			if identifier == signal.Key() || identifier == signal.Number() || identifier == signal.ID() {
				matches[identifier]++
				matched = true
			}
		}
		if matched {
			selected = append(selected, signal)
		}
	}
	for _, identifier := range requested {
		switch matches[identifier] {
		case 0:
			if disabled, ok := disabledSignalOf(identifier); ok {
				return nil, fmt.Errorf("monitor: included signal %q is disabled: %s", identifier, disabled.reason)
			}
			return nil, fmt.Errorf("monitor: included signal %q is not registered", identifier)
		case 1:
		default:
			return nil, fmt.Errorf("monitor: included signal %q matches multiple registered signals", identifier)
		}
	}
	return selected, nil
}

// A catalog signal whose code is kept but which the monitor does not run, and
// why. It is not in NewSignals. Naming it in an included set fails with the
// reason; naming it in an excluded set is accepted, as it never runs.
type disabledSignal struct {
	number string
	key    string
	id     string
	reason string
}

var disabledSignals = []disabledSignal{
	{
		number: "2.4e",
		key:    "pg-autovacuum-cancel",
		id:     "pg/autovacuum-cancel",
		reason: "it reads PostgreSQL's jsonlog destination, which the database play refuses so that no log line holds an unhashed identifier and which no earlier configuration wrote, so the reader has no data (SIGNALS.md §2.4e); pg-autovacuum-discard still finds passes that ended without completing",
	},
}

// The disabled signal an identifier (short key, SIGNALS.md number or probe ID)
// names, if any.
func disabledSignalOf(identifier string) (disabledSignal, bool) {
	for _, signal := range disabledSignals {
		if identifier == signal.key || identifier == signal.number || identifier == signal.id {
			return signal, true
		}
	}
	return disabledSignal{}, false
}

// The tier-0 vitals every focused run includes besides the signals it names:
// PgBouncer pool starvation (§2.11a), connected providers (§1.1a) and open
// connection handler ownership (§2.16). On 2026-10-19 a focused verification
// that ran only the signals under change came back clean at 10:17Z, twenty
// minutes into a pool livelock that went on to disconnect nearly every
// provider (RUN-MAIN.md, "Tier-0 vitals in every verification").
var TierZeroVitalSignalKeys = []string{
	"pgbouncer-pool-starvation",
	"provider-connections",
	"connection-orphans",
}

// IncludeSignalsWithTierZeroVitals returns IncludeSignals' selection plus each
// tier-0 vital it left out, in registry order. The named identifiers keep
// IncludeSignals' fail-closed contract, and a tier-0 vital missing from the
// registry fails closed too, so a focused run cannot silently lose one.
func IncludeSignalsWithTierZeroVitals(signals []Signal, identifiers ...string) ([]Signal, error) {
	if len(identifiers) == 0 {
		return nil, fmt.Errorf("monitor: at least one included signal is required")
	}
	// the operator's identifiers resolve exactly as a plain focused run's
	if _, err := IncludeSignals(signals, identifiers...); err != nil {
		return nil, err
	}
	withVitals := append(append([]string{}, identifiers...), TierZeroVitalSignalKeys...)
	return IncludeSignals(signals, withVitals...)
}

// ExcludeSignals returns the registered signals except those named by short
// key, SIGNALS.md number, or probe ID. Unknown names fail closed so a typo
// cannot silently re-enable a signal an operator intended to pause; a disabled
// signal's name is accepted, as it never runs.
func ExcludeSignals(signals []Signal, identifiers ...string) ([]Signal, error) {
	requested := map[string]bool{}
	for _, identifier := range identifiers {
		requested[identifier] = false
	}
	selected := make([]Signal, 0, len(signals))
	for _, signal := range signals {
		excluded := false
		for identifier := range requested {
			if identifier == signal.Key() || identifier == signal.Number() || identifier == signal.ID() {
				requested[identifier] = true
				excluded = true
			}
		}
		if !excluded {
			selected = append(selected, signal)
		}
	}
	for identifier, found := range requested {
		if _, disabled := disabledSignalOf(identifier); !found && !disabled {
			return nil, fmt.Errorf("monitor: excluded signal %q is not registered", identifier)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("monitor: every registered signal was excluded")
	}
	return selected, nil
}

// Signals returns a copy of the registered slice.
func (m *Monitor) Signals() []Signal {
	return append([]Signal(nil), m.signals...)
}

// Run executes all registered signals and returns every active alert. A probe
// execution failure also becomes a structured visibility alert while the
// joined error lets callers choose a non-zero exit status.
func (m *Monitor) Run(ctx context.Context) (Alerts, error) {
	alerts := Alerts{}
	errs := []error{}
	for _, signal := range m.signals {
		signalAlerts, err := signal.Run(ctx, m.settings)
		if err != nil {
			errs = append(errs, fmt.Errorf("signal %s: %w", signal.Number(), err))
			alerts = append(alerts, visibilityAlert(m.settings, signal, err))
		}
		alerts = append(alerts, signalAlerts...)
	}
	sort.SliceStable(alerts, func(i, j int) bool {
		return alerts[i].Identity() < alerts[j].Identity()
	})
	return alerts, errors.Join(errs...)
}

// Keep probe-specific details on the existing generic visibility identity.
func visibilityAlert(settings SignalSettings, signal Signal, err error) Alert {
	legacy, prepared := splitPoolRetentionPreparedError(signal, err)
	legacy, archiveStage := splitBackupArchiveReadError(signal.ID(), legacy)
	alert := legacyVisibilityAlert(settings, signal, legacy)
	if archiveStage != "" && alert.Class == "cannot-observe" {
		alert.Observed += archiveStage
	}
	if prepared != nil && alert.SignalNumber == "1.3b" && alert.SignalKey == "pool-retention" &&
		alert.SignalID == "monitor/visibility" && alert.Class == "cannot-observe" &&
		alert.Target == "pg/pool-retention" && alert.Severity == SeverityWarn &&
		alert.Sustain == 2 && alert.unobservable {
		alert.Observed += " " + prepared.details()
	}
	return alert
}

// Preserve the previous generic renderer with only the legacy normalized error.
func legacyVisibilityAlert(settings SignalSettings, signal Signal, err error) Alert {
	if signal.ID() == "pg/query-sample" {
		return pgSampleFailureAlert(settings, signal, err)
	}
	var interrupted *signalContextError
	parentEnded := errors.As(err, &interrupted)
	var providerFailure interface{ monitorVisibilityClass() string }
	if !parentEnded && errors.As(err, &providerFailure) {
		return providerFailureAlert(settings, signal, err, providerFailure.monitorVisibilityClass())
	}
	if target, ok := sshAdmissionResetTarget(err); ok && !parentEnded {
		return Alert{
			SignalNumber: signal.Number(),
			SignalKey:    signal.Key(),
			SignalID:     "monitor/visibility",
			SignalName:   signal.Name(),
			Severity:     SeverityWarn,
			Class:        "ssh-admission-reset",
			Target:       target,
			Environment:  settings.Environment,
			ObservedAt:   settings.Now(),
			Sustain:      2,
			unobservable: true,
			Symptom:      fmt.Sprintf("SSH admission to %s was reset while running signal %s (%s)", target, signal.Number(), signal.ID()),
			Mechanism:    "The SSH connection closed during key exchange, before the remote observation command could run. On this fleet the same signature occurred when slow public pre-auth clients occupied OpenSSH's global MaxStartups pool and concurrent monitor probes supplied the trip connection. An sshd reload/restart or a network reset can look similar; the host journal is the discriminator.",
			Baseline:     "Every monitor SSH command authenticates without an sshd MaxStartups throttle, key-exchange reset, or connection close.",
			Observed:     "error_class=ssh-admission-reset",
			Context:      fmt.Sprintf("failed_signal=%s failed_probe=%s; this is observation-path failure, not evidence that the probed database or service rejected the command", signal.Key(), signal.ID()),
			Action:       "On the target, read the ssh/sshd journal across this timestamp and inspect the listener's current startup count plus [accepted]/[net] children. If it reports beginning MaxStartups/past MaxStartups, keep the monitor's shared per-host command cap and deploy the shared xops SSH pre-auth hardening; restrict public SSH where operational access permits. Do not blame PostgreSQL or merely raise MaxStartups. If the journal instead shows an sshd lifecycle or host network event, repair that event.",
			Verify:       "The target journal records no new MaxStartups throttle or key-exchange drop through monitor startup and at least two recurring cadences, and the failed signal returns a concrete observation.",
			Playbook:     "SIGNALS.md monitor SSH-admission note and MONITOR.md §4",
		}
	}
	errorClass := classifyObservationError(err)
	return Alert{
		SignalNumber: signal.Number(),
		SignalKey:    signal.Key(),
		SignalID:     "monitor/visibility",
		SignalName:   signal.Name(),
		Severity:     SeverityWarn,
		Class:        "cannot-observe",
		Target:       signal.ID(),
		Environment:  settings.Environment,
		ObservedAt:   settings.Now(),
		Sustain:      2,
		unobservable: true,
		Symptom:      fmt.Sprintf("Signal %s (%s) could not run (error_class=%s)", signal.Number(), signal.ID(), errorClass),
		Mechanism:    "The monitor could not reach or parse a source of truth, so the associated production condition is currently unknown.",
		Baseline:     "Every registered signal completes within its command timeout.",
		Observed:     observationFailureDetails(err, errorClass),
		Action:       observationFailureAction(err, errorClass, "Restore access to the signal source, then rerun the failed signal; also check whether the unreachable target is itself the incident."),
		Verify:       "The signal completes and reports either no alert or a concrete target alert.",
		Playbook:     "SIGNALS.md §1.7 and MONITOR.md §3.6",
	}
}

func providerFailureAlert(settings SignalSettings, signal Signal, err error, class string) Alert {
	errorText := providerErrorText(err)
	symptom := fmt.Sprintf("Signal %s (%s) lost provider visibility: %s", signal.Number(), signal.ID(), errorText)
	mechanism := "The external reporting provider could not complete a bounded API request, so the associated crash condition is unknown rather than healthy."
	action := "Check provider availability, rate limits, and the request contract; preserve the last committed cursor and rerun without bypassing validation."
	verify := "The provider API completes every page and the signal returns either explicit current data or a concrete crash alert."
	switch class {
	case providerAuthenticationClass:
		symptom = fmt.Sprintf("Signal %s (%s) could not authenticate to its reporting provider: %s", signal.Number(), signal.ID(), errorText)
		mechanism = "The reporting credential could not obtain or use its short-lived token, so no crash response is authoritative. A 401/403 can mean a revoked key, clock error, disabled API, wrong app access, or insufficient read-only role."
		action = "Validate the dedicated Vault resource, local clock, provider API enablement, and least-privilege app role. Rotate a revoked key through Vault; do not paste tokens into logs or disable the probe."
		verify = "A fresh OAuth/JWT token authenticates, the configured app is readable, and the next signal run reaches an explicit provider freshness/data boundary."
	case providerDataClass:
		symptom = fmt.Sprintf("Signal %s (%s) rejected invalid provider report data: %s", signal.Number(), signal.ID(), errorText)
		mechanism = "The provider response violated its bounded schema, pagination, size, checksum, compression, or app-identity contract. Advancing the cursor would lose or double-count crash evidence."
		action = "Compare the response shape with the current provider contract and status page. Fix the parser only after a sanitized fixture reproduces a legitimate schema change; otherwise retry after the provider repairs the data."
		verify = "Every response page and segment validates, the cursor advances exactly once, and the deterministic malformed-data fixture still fails closed."
	}
	return Alert{
		SignalNumber: signal.Number(), SignalKey: signal.Key(), SignalID: "monitor/visibility", SignalName: signal.Name(),
		Severity: SeverityWarn, Class: class, Target: signal.ID(), Environment: settings.Environment,
		ObservedAt: settings.Now(), Sustain: 1, unobservable: true,
		Symptom: symptom, Mechanism: mechanism,
		Baseline: "The configured external provider authenticates and publishes a complete, bounded, schema-valid observation on every signal cadence.",
		Observed: errorText, Action: action, Verify: verify,
		Playbook: "SIGNALS.md §" + signal.Number(),
	}
}

// sshAdmissionResetTarget recognizes the client-side OpenSSH text emitted
// when a connection dies before authentication. It intentionally does not
// assert MaxStartups from this text alone; visibilityAlert directs the
// operator to the authoritative sshd journal for that discriminator.
func sshAdmissionResetTarget(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	message := err.Error()
	keyExchangeReset := strings.Contains(message, "kex_exchange_identification")
	port22Close := strings.Contains(message, "port 22") &&
		(strings.Contains(message, "Connection reset by") || strings.Contains(message, "Connection closed by"))
	if !keyExchangeReset && !port22Close {
		return "", false
	}
	target, _, found := strings.Cut(message, ":")
	target = strings.TrimSpace(target)
	if !found || target == "" || strings.ContainsAny(target, " \t\r\n") {
		target = "ssh-target"
	}
	return target, true
}
