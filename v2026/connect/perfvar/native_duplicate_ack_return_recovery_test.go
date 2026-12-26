// Controlled full-TUN tests exercise real duplicate acknowledgements and recovery.
// A lost first response segment makes real gVisor produce unchanged ACKs while
// the original full-TUN download and its concurrent UDP probes stay intact.
package perfvar

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
)

// Only scalar headers survive the borrowed callback. These tests use the
// existing IPv4 bulk fixture; unrelated UDP probes never enter this parser.
type nativeDuplicateAckTcpHeader struct {
	sourceIp, destinationIp     [4]byte
	sourcePort, destinationPort uint16
	sequence, ack               uint32
	window                      uint16
	flags                       byte
	payloadByteCount            int
}

// Reads fixed IPv4/TCP fields without retaining or allocating packet storage.
func nativeDuplicateAckHeader(packet []byte) (header nativeDuplicateAckTcpHeader, ok bool) {
	if len(packet) < 40 || packet[0]>>4 != 4 || packet[9] != 6 {
		return header, false
	}
	ipHeaderByteCount := int(packet[0]&15) * 4
	packetByteCount := int(binary.BigEndian.Uint16(packet[2:4]))
	if ipHeaderByteCount < 20 || packetByteCount > len(packet) || packetByteCount < ipHeaderByteCount+20 ||
		binary.BigEndian.Uint16(packet[6:8])&0x3fff != 0 {
		return header, false
	}
	tcp := packet[ipHeaderByteCount:packetByteCount]
	tcpHeaderByteCount := int(tcp[12]>>4) * 4
	if tcpHeaderByteCount < 20 || len(tcp) < tcpHeaderByteCount {
		return header, false
	}
	copy(header.sourceIp[:], packet[12:16])
	copy(header.destinationIp[:], packet[16:20])
	header.sourcePort, header.destinationPort = binary.BigEndian.Uint16(tcp[:2]), binary.BigEndian.Uint16(tcp[2:4])
	header.sequence, header.ack = binary.BigEndian.Uint32(tcp[4:8]), binary.BigEndian.Uint32(tcp[8:12])
	header.window, header.flags = binary.BigEndian.Uint16(tcp[14:16]), tcp[13]
	header.payloadByteCount = len(tcp) - tcpHeaderByteCount
	return header, true
}

// The window scale a SYN offers.
func nativeSynWindowScale(packet []byte) (scale int, ok bool) {
	tcp := packet[int(packet[0]&15)*4:]
	for options := tcp[20 : int(tcp[12]>>4)*4]; 0 < len(options) && options[0] != 0; {
		if options[0] == 1 {
			options = options[1:]
			continue
		}
		if len(options) < 2 || options[1] < 2 || len(options) < int(options[1]) {
			return 0, false
		}
		if options[0] == 3 && options[1] == 3 {
			return int(options[2]), true
		}
		options = options[options[1]:]
	}
	return 0, false
}

// The window the provider sees of a connection that has received nothing yet:
// the client lets out at most its start window, in whole units of the scale.
func nativeStartWindow(window uint16, windowScale int) uint16 {
	startByteCount := int64(clientconnect.DefaultMultiClientSettings().DownloadStartWindowByteCount)
	if startByteCount <= 0 {
		return window
	}
	unit := int64(1) << windowScale
	return uint16(min(int64(window), (startByteCount+unit-1)/unit))
}

// The tuple is taken from the measured flow's real SYN-ACK. Reversal matches
// the actual application output and provider ingress without a port-only join.
func (self nativeDuplicateAckTcpHeader) sameFlow(other nativeDuplicateAckTcpHeader, reverse bool) bool {
	if reverse {
		return self.sourceIp == other.destinationIp && self.destinationIp == other.sourceIp &&
			self.sourcePort == other.destinationPort && self.destinationPort == other.sourcePort
	}
	return self.sourceIp == other.sourceIp && self.destinationIp == other.destinationIp &&
		self.sourcePort == other.sourcePort && self.destinationPort == other.destinationPort
}

type nativeDuplicateAckScalars struct {
	Sequence, Ack uint32
	Window        uint16
}

// The fixed census adds no sampler, queue, packet root, or recovery timer.
// stateLock guards only scalar updates and is never held across packet I/O.
type nativeDuplicateAckRecoveryState struct {
	stateLock                            sync.Mutex
	loss                                 bool
	targetPort                           uint16
	flow                                 nativeDuplicateAckTcpHeader
	flowSet                              bool
	base                                 uint32
	windowScale                          int
	windowScaleSet                       bool
	bridgePreface, providerPreface       nativeDuplicateAckScalars
	bridgePrefaceSet, providerPrefaceSet bool
	started, firstDrop, firstReplay      time.Time
	firstDataPackets, laterPackets       int
	droppedPackets                       int
	dataBeforeStart                      int
	generatedSame, providerSame          int
	generatedChanged, providerChanged    int
	generatedAtReplay, providerAtReplay  int
	generatedTimes, providerTimes        [3]time.Duration
	legacyFrames, invalidFrames          int
	invalid                              bool
}

// Watches the actual ReadBatch result before Multi takes any packet. GRO
// remains enabled, so the census counts emitted ACKs, never input segments.
func (self *nativeDuplicateAckRecoveryState) observeOutgoing(packet []byte, provider bool) {
	header, ok := nativeDuplicateAckHeader(packet)
	if !ok {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !provider && !self.flowSet && header.destinationPort == self.targetPort && header.flags&0x12 == 0x02 {
		self.windowScale, self.windowScaleSet = nativeSynWindowScale(packet)
	}
	if !self.flowSet || !header.sameFlow(self.flow, true) {
		return
	}
	if self.started.IsZero() && header.payloadByteCount > 0 {
		control := nativeDuplicateAckScalars{Sequence: header.sequence + uint32(header.payloadByteCount), Ack: header.ack, Window: header.window}
		if provider {
			self.providerPreface, self.providerPrefaceSet = control, true
		} else {
			self.bridgePreface, self.bridgePrefaceSet = control, true
		}
		return
	}
	if self.firstDrop.IsZero() || header.payloadByteCount != 0 || header.flags&0x17 != 0x10 || header.ack != self.base {
		return
	}
	// Each side repeats its own preface: the provider takes an acknowledgement
	// for a repeat only when it has the window of the one before.
	control, preface := nativeDuplicateAckScalars{Sequence: header.sequence, Ack: header.ack, Window: header.window}, self.bridgePreface
	if provider {
		preface = self.providerPreface
	}
	if control != preface {
		if provider {
			self.providerChanged++
		} else {
			self.generatedChanged++
		}
		return
	}
	if provider {
		if self.providerSame < len(self.providerTimes) {
			self.providerTimes[self.providerSame] = time.Since(self.started)
		}
		self.providerSame++
	} else {
		if self.generatedSame < len(self.generatedTimes) {
			self.generatedTimes[self.generatedSame] = time.Since(self.started)
		}
		self.generatedSame++
	}
}

// The first dropped response has no earlier payload custody on this fresh
// zero-warmup flow. Every later original or replay passes unchanged to gVisor.
func (self *nativeDuplicateAckRecoveryState) admitReturn(packet []byte) bool {
	header, ok := nativeDuplicateAckHeader(packet)
	if !ok {
		return true
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if header.sourcePort == self.targetPort && header.flags&0x12 == 0x12 {
		if self.flowSet && (!header.sameFlow(self.flow, false) || header.sequence+1 != self.base) {
			self.invalid = true
		}
		self.flow, self.flowSet, self.base = header, true, header.sequence+1
	}
	if !self.flowSet || !header.sameFlow(self.flow, false) || header.payloadByteCount == 0 {
		return true
	}
	if self.started.IsZero() {
		self.dataBeforeStart++
		return true
	}
	if header.sequence != self.base {
		self.laterPackets++
		return true
	}
	self.firstDataPackets++
	if self.loss && self.firstDrop.IsZero() {
		self.firstDrop = time.Now()
		self.droppedPackets++
		return false
	}
	if self.loss && self.firstReplay.IsZero() {
		self.firstReplay = time.Now()
		self.generatedAtReplay, self.providerAtReplay = self.generatedSame, self.providerSame
	}
	return true
}

// The lower timer bound precedes origin release; the original helper then
// closes startMeasured before its first origin Write. No timeout is changed.
func (self *nativeDuplicateAckRecoveryState) start() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	// The provider has the app's sequence and acknowledgement, and the window
	// the client lets out while a download starts.
	provider := self.bridgePreface
	provider.Window = nativeStartWindow(provider.Window, self.windowScale)
	if self.invalid || !self.flowSet || !self.windowScaleSet || !self.bridgePrefaceSet || !self.providerPrefaceSet ||
		self.providerPreface != provider || self.bridgePreface.Ack != self.base || self.dataBeforeStart != 0 {
		return fmt.Errorf("fresh flow did not join native/provider preface state before origin release: bridge %+v, window scale %d, provider %+v, want %+v",
			self.bridgePreface, self.windowScale, self.providerPreface, provider)
	}
	self.started = time.Now()
	return nil
}

// Install the native ingress and observe each original before the consuming bridge call.
func (self *nativeDuplicateAckRecoveryState) installNativeBridge(path *fullTunPath, mixedBroker *nativeMixedAckBroker) {
	path.nativeIngressForTest = true
	path.bridgeSends.observeAdmission = true
	// Keep every mode open through its device completion prefix, before either
	// application socket sends FIN. In plain loss mode a retained native ACK
	// replay can otherwise reach serialization after the local FIN and before
	// the marker's peer ACK, and is disposed with the generic supersession.
	path.joinDownloadCompletionBeforeClose = true
	if mixedBroker != nil {
		mixedBroker.bind(path)
	}
	path.beforeBridgeSendBatchForTest = func(packets [][]byte) {
		for _, packet := range packets {
			self.observeOutgoing(packet, false)
		}
	}
}

// Apply measured ACK accounting only while the exact indexed native bridge is observed.
func (self *fullTunPath) beginNativeDuplicateAckAccounting() func() {
	previous := self.setAllowDeviceNativeAckPressure(self.bridgeSends.observeAdmission)
	return func() { self.setAllowDeviceNativeAckPressure(previous) }
}

// Healthy native delivery retains the original full-TUN/H1 bulk/probe gates.
func TestFullTunNativeDownloadHealthyReturnWithoutReplay(t *testing.T) {
	testFullTunNativeDownloadDuplicateAckRecovery(t, false)
}

// A real gVisor ACK train must reach the provider and repair before its timer.
func TestFullTunNativeDownloadDuplicateAcksRepairBeforeRto(t *testing.T) {
	testFullTunNativeDownloadDuplicateAckRecovery(t, true)
}

// Both top-level cases use the same plain full-TUN fixture and workload. This
// is separate from SDK memory qualification and historical browsing attribution.
func testFullTunNativeDownloadDuplicateAckRecovery(t *testing.T, loss bool) {
	t.Helper()
	testFullTunNativeDownloadDuplicateAckRecoveryMode(t, loss, false)
}

// The controlled broker is opt-in; existing recovery tests retain their path.
func testFullTunNativeDownloadDuplicateAckRecoveryMode(t *testing.T, loss bool, controlledMixed bool) {
	t.Helper()
	if testing.Short() {
		t.Skip("full H1/TUN recovery topology")
	}
	testEnvironment := &server.TestEnv{ApplyDbMigrations: true, RerunCount: 0}
	var deferredCausalFailure string
	testEnvironment.Run(t, func(t testing.TB) {
		state := &nativeDuplicateAckRecoveryState{loss: loss}
		var mixedBroker *nativeMixedAckBroker
		if controlledMixed {
			mixedBroker = newNativeMixedAckBroker(state, loss)
		}
		var returnResendTimeout time.Duration
		var tcpGro bool
		hooks := &fullTunConstructionTestHooks{
			configureProviderLocalNatSettings: func(settings *clientconnect.LocalUserNatSettings) {
				returnResendTimeout = settings.TcpBufferSettings.ReturnResendTimeout
				if mixedBroker != nil {
					mixedBroker.returnResendTimeout = returnResendTimeout
				}
			},
			configureApplicationTunSettings: func(settings *clientconnect.TunSettings) {
				tcpGro = settings.TcpGro
				if mixedBroker != nil {
					mixedBroker.applicationMtu = settings.Mtu
				}
			},
			afterStage: func(stage fullTunConstructionStage, path *fullTunPath) error {
				if stage == fullTunConstructionStageMultiClient {
					state.installNativeBridge(path, mixedBroker)
				}
				return nil
			},
		}
		poolBefore := routeMessagePoolOutstanding()
		profile := initialNetworkProfiles(4017)["clean-lan"]
		fixture, err := newPerfvarCorrectnessFixtureWithHooks(t, fullTunRouteExchangeH1, profile, profile, profile,
			defaultTunResourceProfile(), 5*time.Minute, hooks)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			fixture.close()
			if mixedBroker != nil {
				mixedBroker.reportAfterClose(t, loss)
			}
			if after, balanced := routeMessagePoolBalance(poolBefore); !balanced {
				t.Errorf("joined full-TUN pool ownership: %d -> %d classes=%v", poolBefore, after.outstanding, after.classes)
			}
		}()
		path := fixture.path
		defer path.beginNativeDuplicateAckAccounting()()
		_, native := any(path.multiClient).(nativeBrowsingResultsClient)
		if !native || returnResendTimeout <= 0 {
			t.Fatalf("native capability or actual provider timer absent: native=%t timeout=%s", native, returnResendTimeout)
		}
		path.beforeWorkloadClientDialForTest = func(_ context.Context, address string) error {
			_, port, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			value, err := strconv.ParseUint(port, 10, 16)
			state.stateLock.Lock()
			state.targetPort = uint16(value)
			state.stateLock.Unlock()
			return err
		}
		unsub := path.providerClient.AddReceiveCallback(func(_ clientconnect.TransferPath, frames []*protocol.Frame, _ clientconnect.Peer) {
			for _, frame := range frames {
				if frame.MessageType != protocol.MessageType_IpIpPacketToProvider {
					continue
				}
				packet := frame.MessageBytes
				if !frame.Raw {
					message, err := clientconnect.FromFrame(frame)
					state.stateLock.Lock()
					state.legacyFrames++
					if err != nil {
						state.invalidFrames++
					}
					state.stateLock.Unlock()
					if err != nil {
						continue
					}
					packet = message.(*protocol.IpPacketToProvider).IpPacket.PacketBytes
				}
				if mixedBroker != nil {
					mixedBroker.observeProvider(packet)
				}
				state.observeOutgoing(packet, true)
			}
		})
		if mixedBroker != nil {
			mixedBroker.unsubscribe = unsub
		} else {
			defer unsub()
		}
		path.multiClient.SetReceivePacketCallback(func(_ clientconnect.TransferPath, _ protocol.ProvideMode, _ *clientconnect.IpPath, packet []byte) {
			admitted := state.admitReturn(packet)
			if mixedBroker != nil {
				mixedBroker.observeReturn(packet)
			}
			if admitted {
				_, _ = path.appTun.Write(packet)
			}
		})
		path.multiClient.SetReceivePacketsCallback(func(_ clientconnect.TransferPath, _ protocol.ProvideMode, _ *clientconnect.IpPath, packets [][]byte) {
			admittedPackets := make([][]byte, 0, len(packets))
			for _, packet := range packets {
				admitted := state.admitReturn(packet)
				if mixedBroker != nil {
					mixedBroker.observeReturn(packet)
				}
				if admitted {
					admittedPackets = append(admittedPackets, packet)
				}
			}
			_, _ = path.appTun.WriteBatch(admittedPackets)
		})
		const bulkByteCount = int64(2 * 1024 * 1024)
		observation, measureErr := fixture.measure(perfvarWorkloadLatencyUnderLoad, perfvarDirectionDownload,
			func(ctx context.Context, path *fullTunPath) (workloadResult, error) {
				previousDatagramAllowance := path.setAllowProviderDatagramPackFailures(true)
				defer path.setAllowProviderDatagramPackFailures(previousDatagramAllowance)
				start := func() error {
					if mixedBroker != nil {
						if err := mixedBroker.waitCovered(ctx); err != nil {
							return err
						}
					}
					if err := state.start(); err != nil {
						return err
					}
					if mixedBroker != nil {
						return mixedBroker.arm()
					}
					return nil
				}
				result, err := measureFullTunLatencyUnderLoadDirectionWithStartHook(ctx, path, bulkByteCount, false, start)
				if err == nil {
					err = path.waitForPostWorkloadBoundary(ctx)
				}
				return result, err
			})
		var mixedObservation *nativeMixedAckBrokerObservation
		if mixedBroker != nil {
			observation := mixedBroker.snapshot()
			mixedObservation = &observation
		}
		state.stateLock.Lock()
		dropAfterStart, repairAfterStart, blockedUntilRepair := time.Duration(0), time.Duration(0), time.Duration(0)
		if !state.firstDrop.IsZero() {
			dropAfterStart = state.firstDrop.Sub(state.started)
		}
		if !state.firstReplay.IsZero() {
			repairAfterStart = state.firstReplay.Sub(state.started)
			blockedUntilRepair = state.firstReplay.Sub(state.firstDrop)
		}
		census := struct {
			Loss                           bool
			Native                         bool
			TcpGro                         bool
			Control                        nativeDuplicateAckScalars
			ProviderControl                nativeDuplicateAckScalars
			WindowScale                    int
			ConfiguredReturnResendTimeout  time.Duration
			FirstDropAfterOriginRelease    time.Duration
			FirstReplayAfterOriginRelease  time.Duration
			ReceiverHoleDuration           time.Duration
			GeneratedSame                  int
			ProviderSame                   int
			GeneratedChanged               int
			ProviderChanged                int
			GeneratedAtReplay              int
			ProviderAtReplay               int
			GeneratedAckAfterOriginRelease [3]time.Duration
			ProviderAckAfterOriginRelease  [3]time.Duration
			FirstSegmentCopies             int
			LaterReturnPackets             int
			ForcedDrops                    int
			DataBeforeOriginRelease        int
			LegacyFrames                   int
			InvalidFrames                  int
			Invalid                        bool
			MixedBroker                    *nativeMixedAckBrokerObservation `json:"mixed_broker,omitempty"`
		}{
			Loss:                           loss,
			Native:                         native,
			TcpGro:                         tcpGro,
			Control:                        state.bridgePreface,
			ProviderControl:                state.providerPreface,
			WindowScale:                    state.windowScale,
			ConfiguredReturnResendTimeout:  returnResendTimeout,
			FirstDropAfterOriginRelease:    dropAfterStart,
			FirstReplayAfterOriginRelease:  repairAfterStart,
			ReceiverHoleDuration:           blockedUntilRepair,
			GeneratedSame:                  state.generatedSame,
			ProviderSame:                   state.providerSame,
			GeneratedChanged:               state.generatedChanged,
			ProviderChanged:                state.providerChanged,
			GeneratedAtReplay:              state.generatedAtReplay,
			ProviderAtReplay:               state.providerAtReplay,
			GeneratedAckAfterOriginRelease: state.generatedTimes,
			ProviderAckAfterOriginRelease:  state.providerTimes,
			FirstSegmentCopies:             state.firstDataPackets,
			LaterReturnPackets:             state.laterPackets,
			ForcedDrops:                    state.droppedPackets,
			DataBeforeOriginRelease:        state.dataBeforeStart,
			LegacyFrames:                   state.legacyFrames,
			InvalidFrames:                  state.invalidFrames,
			Invalid:                        state.invalid,
			MixedBroker:                    mixedObservation,
		}
		state.stateLock.Unlock()
		encoded, _ := json.Marshal(census)
		bridgeAdmission, _ := json.Marshal(observation.Carrier.BridgeBatches)
		t.Logf("[perfvar] native-bridge-admission %s", bridgeAdmission)
		t.Logf("[perfvar] native-duplicate-ack-recovery %s workload_duration=%s useful_bytes=%d content_hash=%s loaded_probe_successes=%d measure_error=%v baseline_eligible=false", encoded,
			observation.Result.Duration, observation.Result.UsefulByteCount, observation.Result.ContentHash, observation.Result.LoadedProbeSuccessCount, measureErr)
		if measureErr != nil {
			t.Fatal(measureErr)
		}
		// The app's TCP may send a segment again, such as its FIN on duplicate
		// ACKs. TCP collapse prevention refuses that copy while Transfer owns
		// the first, so a refused copy of an accepted segment is no loss.
		if bridge := observation.Carrier.BridgeBatches; bridge.AdmissionInvalid || bridge.AdmissionRefused[1] != bridge.AdmissionRefusedCopies {
			t.Fatal("native bridge reported invalid accounting or refused a non-pure-ACK input which is no copy of an accepted one")
		}
		result := observation.Result
		if result.UsefulByteCount != bulkByteCount || result.ContentHash != deterministicPayloadHash(bulkByteCount) ||
			result.IdleLatency.P50 <= 0 || result.PostLoadLatency.P50 <= 0 || result.LoadedProbeSuccessCount < minimumLatencyProbeSuccessCount {
			t.Fatalf("unchanged latency-under-load contract: %+v", result)
		}
		if census.Invalid || census.InvalidFrames != 0 || census.DataBeforeOriginRelease != 0 {
			t.Fatal("fresh measured flow provenance was invalid")
		}
		if mixedObservation != nil {
			if mixedObservation.Invalid || !mixedObservation.CoveredBeforeOriginRelease ||
				(loss && (mixedObservation.SameControlAckOffersBeforeRto < 3 ||
					mixedObservation.SameControlAckAcceptedBeforeRto+mixedObservation.SameControlAckRefusedBeforeRto < 3 ||
					mixedObservation.DataAcceptedBeforeReplay != 0 || mixedObservation.ReturnPureAcksBeforeReplay != 0)) {
				t.Fatal("controlled mixed native premise NOT_EXERCISED: need covered data and three unmodified data-driven ACK offers before the unchanged return timer")
			}
		}
		if !loss {
			if census.ForcedDrops != 0 || census.FirstSegmentCopies != 1 {
				t.Fatal("healthy control dropped or replayed its first response segment")
			}
			return
		}
		if census.ForcedDrops != 1 || census.FirstSegmentCopies < 2 || census.LaterReturnPackets < 3 ||
			census.GeneratedSame < 3 || census.GeneratedChanged != 0 || census.ProviderChanged != 0 {
			t.Fatal("mechanism NOT_EXERCISED: need one first-segment loss and three real unchanged gVisor ACKs with no changing-control repair")
		}
		if mixedObservation != nil {
			providerBeforeTimer := 0
			for index := 0; index < min(census.ProviderSame, len(census.ProviderAckAfterOriginRelease)); index++ {
				if census.ProviderAckAfterOriginRelease[index] < returnResendTimeout {
					providerBeforeTimer++
				}
			}
			// Retention starts the provider timer before original Transfer delivery.
			// Origin release precedes retention; the later receiver drop cannot
			// define a full-RTO interval. Keep its measured hole without that gate.
			if mixedObservation.SameControlAckRefusedBeforeRto >= 3 && mixedObservation.SameControlAckAcceptedBeforeRto == 0 &&
				providerBeforeTimer == 0 && returnResendTimeout <= repairAfterStart {
				deferredCausalFailure = fmt.Sprintf("controlled mixed native ACKs starved before return timer: offered=%d refused=%d provider_before_timer=%d origin_to_replay_ns=%d hole_ns=%d", mixedObservation.SameControlAckOffersBeforeRto, mixedObservation.SameControlAckRefusedBeforeRto, providerBeforeTimer, repairAfterStart.Nanoseconds(), blockedUntilRepair.Nanoseconds())
				return
			}
		}
		if census.ProviderSame < 3 {
			deferredCausalFailure = fmt.Sprintf("real duplicate ACKs disappeared between native bridge and provider ingress: generated=%d provider=%d", census.GeneratedSame, census.ProviderSame)
			return
		}
		if census.GeneratedAtReplay < 3 || repairAfterStart <= 0 || returnResendTimeout <= repairAfterStart {
			t.Fatalf("missing first byte did not repair before the unchanged provider timer: repair=%s timer=%s", repairAfterStart, returnResendTimeout)
		}
	})
	if deferredCausalFailure != "" {
		t.Fatalf("%s", deferredCausalFailure)
	}
}

// All four diagnostic modes use the same measured bridge and lifecycle boundaries.
// Genuine ready-only feedback remains a raw failure; an admitted error stays fatal.
func TestNativeDuplicateAckRecoveryAccountsReadyFeedback(t *testing.T) {
	tracker := newSendPackLifecycleTracker()
	t.Cleanup(tracker.close)
	observer := tracker.newObserver()
	deviceId, providerId := clientconnect.NewId(), clientconnect.NewId()
	publish := func(token uint64, first, terminal error) perfvarPackFailureCounts {
		event := clientconnect.SendPackLifecycleObservation{
			ClientId: deviceId, DestinationId: providerId, Token: token, AckRequired: true,
			MessageType: protocol.MessageType_IpIpPacketToProvider,
			Phase:       clientconnect.SendPackLifecyclePhaseStarted,
		}
		observer(event)
		event.Phase, event.Err = clientconnect.SendPackLifecyclePhaseFirstRouteWrite, first
		observer(event)
		event.Phase, event.Err = clientconnect.SendPackLifecyclePhaseTerminal, terminal
		observer(event)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		boundary, ok := tracker.workloadBoundary(ctx)
		if !ok || !tracker.waitThrough(ctx, boundary) {
			t.Fatal("native diagnostic could not join its exact lifecycle receipts")
		}
		return snapshotPerfvarPackFailures(&fullTunPath{devicePackSends: tracker})
	}
	ready := &clientconnect.SendPackAdmissionError{
		Boundary: "pack-admission", NativeReadyPureTcpAck: true, Err: clientconnect.ErrSendPackNotAdmitted,
	}
	pressure := publish(1, ready, ready)
	admittedError := publish(2, nil, context.Canceled)
	if pressure != (perfvarPackFailureCounts{deviceFailureCount: 1, deviceNativeReadyPureAckRefusalCount: 1}) ||
		admittedError != (perfvarPackFailureCounts{deviceFailureCount: 2, deviceNativeReadyPureAckRefusalCount: 1}) {
		t.Fatalf("exact native refusal or independent admitted terminal lost its raw outcome: %+v %+v", pressure, admittedError)
	}

	nat := clientconnect.NewLocalUserNatWithDefaults(t.Context(), "native ACK diagnostic observer")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := nat.CloseAndWait(ctx); err != nil {
			t.Error(err)
		}
	})
	ack := make([]byte, 40)
	ack[0], ack[3], ack[8], ack[9], ack[32], ack[33] = 0x45, 40, 64, 6, 0x50, 0x10
	copy(ack[12:16], net.IPv4(192, 0, 2, 1).To4())
	copy(ack[16:20], net.IPv4(198, 51, 100, 1).To4())
	data := append(append([]byte(nil), ack...), 1)
	data[3] = byte(len(data))
	for _, mode := range []struct {
		name                  string
		loss, mixed, wantJoin bool
	}{
		{name: "healthy", wantJoin: true},
		{name: "loss", loss: true, wantJoin: true},
		{name: "mixed healthy", mixed: true, wantJoin: true},
		{name: "mixed loss", loss: true, mixed: true, wantJoin: true},
	} {
		state := &nativeDuplicateAckRecoveryState{loss: mode.loss}
		path := &fullTunPath{bridgeSends: newFullTunBridgeSendTracker(), appTun: &clientconnect.Tun{}, providerLocalNat: nat}
		var broker *nativeMixedAckBroker
		if mode.mixed {
			broker = newNativeMixedAckBroker(state, mode.loss)
		}
		state.installNativeBridge(path, broker)
		if path.joinDownloadCompletionBeforeClose != mode.wantJoin {
			t.Errorf("%s: unexpected download completion fence=%t", mode.name, path.joinDownloadCompletionBeforeClose)
		}
		if !mode.loss {
			t.Run(mode.name+"/completion", func(t *testing.T) {
				testNativeDownloadCompletionClose(t, path.joinDownloadCompletionBeforeClose, nil)
			})
		}
		if broker != nil {
			t.Cleanup(broker.natUnsubscribe)
			t.Cleanup(broker.natBatchUnsubscribe)
		}
		reset := path.beginNativeDuplicateAckAccounting()
		before := path.bridgeSends.batchSnapshot()
		sendFullTunBridgeBatch(path.bridgeSends, [][]byte{ack, data}, 0, nil, func(_ [][]byte, accepted []bool) int {
			accepted[1] = true
			return 1
		})
		bridge := observeFullTunBridgeBatches(before, path.bridgeSends.batchSnapshot())
		path.setActivePackFailureFloor(perfvarCarrierBoundary{})
		err := path.validateMeasuredPackFailures(perfvarCarrierBoundary{packFailures: pressure})
		if err != nil || bridge.AdmissionInvalid || bridge.AdmissionOffered != [2]uint64{1, 1} ||
			bridge.AdmissionAccepted != [2]uint64{0, 1} || bridge.AdmissionRefused != [2]uint64{1, 0} {
			t.Errorf("%s: exact native ACK pressure lost its measured evidence: bridge=%+v err=%v", mode.name, bridge, err)
		}
		if err := path.validateMeasuredPackFailures(perfvarCarrierBoundary{packFailures: admittedError}); err == nil {
			t.Errorf("%s: exact native ACK pressure concealed an admitted terminal", mode.name)
		}
		reset()
		path.setActivePackFailureFloor(perfvarCarrierBoundary{})
		if err := path.validateMeasuredPackFailures(perfvarCarrierBoundary{packFailures: pressure}); err == nil {
			t.Errorf("%s: native pressure permission survived its measured scope", mode.name)
		}
	}
}
