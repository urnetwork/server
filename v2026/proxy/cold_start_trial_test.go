package proxy

import (
	"context"
	"encoding/base64"
	"errors"
	"math/rand/v2"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/sdk/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

func newColdStartTestTrial(t *testing.T, percent int, draw func(n int) int, now func() time.Time) *coldStartTrial {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	trial := newColdStartTrial(registry, defaultColdStartTrialSettings(), func(time.Time) int { return percent }, draw, now)
	// every series' names, labels and help agree
	if _, err := registry.Gather(); err != nil {
		t.Fatal(err)
	}
	return trial
}

// The draw that gives a device the way, at 20 percent.
func coldStartTestDraw(firstExit string) func(n int) int {
	return func(int) int {
		return map[string]int{coldStartFull: 0, coldStartHedge: 20, coldStartHold: 40}[firstExit]
	}
}

// A new proxy with nothing named.
func coldStartTestConfig() *model.ProxyDeviceConfig {
	proxyDeviceConfig := &model.ProxyDeviceConfig{}
	proxyDeviceConfig.ProxyId = server.NewId()
	return proxyDeviceConfig
}

// What the device's windows are given as they start.
func coldStartTestSettings(t *testing.T, ctx context.Context, arm *coldStartArm) *sdk.DeviceLocalSettings {
	t.Helper()
	manager := budgetTestManager(t, ctx)
	defer manager.CloseAndWait(context.Background())
	settings := manager.proxyDeviceSettings()
	if settings.coldStartTrial != defaultColdStartTrial {
		t.Fatal("the manager's devices are outside the process's comparison")
	}
	settings.DisableWindowIdentityPersistence = true
	deviceLocalSettings := newProxyDeviceLocalSettings(ctx, &model.ProxyDeviceConfig{}, settings, false)
	var activityDevice atomic.Pointer[ProxyDevice]
	setProxyDeviceWindowActivity(deviceLocalSettings, &activityDevice)
	arm.apply(deviceLocalSettings)
	return deviceLocalSettings
}

// Each way changes the hosted defaults to its own state and nothing else. A
// device that drew none, and one of the hold, starts as before.
func TestColdStartArmsSetTheirState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	trial := newColdStartTestTrial(t, 20, rand.IntN, time.Now)
	seen := []string{}
	for _, arm := range append([]*coldStartArm{nil}, trial.arms...) {
		firstExit := ""
		var stats *connect.ColdStartStats
		if arm != nil {
			firstExit, stats = arm.firstExit, arm.stats
			seen = append(seen, firstExit)
			if stats == nil {
				t.Errorf("%s: no counters", firstExit)
			}
		}
		deviceLocalSettings := coldStartTestSettings(t, ctx, arm)
		held, hedged := deviceLocalSettings.UserTrafficCarried != nil, deviceLocalSettings.SilentExitHedgeBudget != nil
		if held != (firstExit != coldStartFull) || hedged != (firstExit == coldStartHedge) {
			t.Errorf("way %q: held %t, hedged %t", firstExit, held, hedged)
		}
		if deviceLocalSettings.ColdStartStats != stats || deviceLocalSettings.UserActivitySince == nil {
			t.Errorf("way %q: the device does not count for its way, or lost its record of activity", firstExit)
		}
	}
	if len(seen) != 3 || seen[0] != coldStartFull || seen[1] != coldStartHedge || seen[2] != coldStartHold {
		t.Errorf("the ways are %v", seen)
	}
}

// Of 20 percent, a tenth of the devices goes the full way and a tenth the
// hedge, and a further tenth is counted as today's; seven tenths draw nothing.
// So never more than the percentage starts another way.
func TestColdStartArmsShareThePercentage(t *testing.T) {
	for _, percent := range []int{20, 7, 1, 0} {
		counts := map[string]int{}
		drawn := 0
		trial := newColdStartTestTrial(t, percent, func(n int) int {
			if n != 200 {
				t.Fatalf("a draw of %d", n)
			}
			return drawn
		}, time.Now)
		for ; drawn < 200; drawn += 1 {
			arm, device := trial.open(coldStartTestConfig(), server.NewId())
			if (arm == nil) != (device == nil) || device != nil && device.arm != arm {
				t.Fatal("a device's way and its record differ")
			}
			if arm == nil {
				counts[""] += 1
			} else {
				counts[arm.firstExit] += 1
			}
		}
		if counts[coldStartFull] != percent || counts[coldStartHedge] != percent || counts[coldStartHold] != percent || counts[""] != 200-3*percent {
			t.Errorf("at %d percent, of 200 devices: %v", percent, counts)
		}
	}
}

// What the release names: at most a fifth of the devices, hours that end within
// a day of their start, a process that is two hours old, and a config that is
// read again within the minute. The default draw follows the config.
func TestColdStartTrialOfTheRelease(t *testing.T) {
	settings := defaultColdStartTrialSettings()
	share := settings.Share
	if share.MaxPercent != 20 || 200 < 3*share.MaxPercent {
		t.Errorf("at most %d percent", share.MaxPercent)
	}
	if duration := share.Until.Sub(share.From); duration <= 0 || 24*time.Hour < duration {
		t.Errorf("the hours are %s until %s", share.From, share.Until)
	}
	if share.MinProcessAge < 2*time.Hour || time.Minute < share.ConfigReadInterval {
		t.Errorf("drawn on a process %s old, read again after %s", share.MinProcessAge, share.ConfigReadInterval)
	}
	defer server.Config.PushSimpleResource("proxy.yml", []byte(coldStartTrialKey+": 100\n"))()
	if percent := newProxyTrialShare(share, share.From.Add(-3*time.Hour)).percent(share.From); percent != 20 {
		t.Errorf("a config of 100 gives %d percent, want the release's 20", percent)
	}
}

// A device counts once in each series, whatever its clients retry: its first
// request, its first dial, and the first byte any of its connections returned,
// timed from the first request.
func TestColdStartTrialCountsADeviceOnce(t *testing.T) {
	now := time.Now()
	trial := newColdStartTestTrial(t, 20, coldStartTestDraw(coldStartHedge), func() time.Time { return now })
	proxyDeviceConfig := coldStartTestConfig()
	_, device := trial.open(proxyDeviceConfig, server.NewId())
	setup := &proxyDeviceSetup{trial: device}
	setup.built(proxyDeviceConfig.ProxyId, now, now)
	requestTime := now
	setup.observeRouteWait(requestTime, true, 0)
	setup.observeDial(time.Second, context.DeadlineExceeded)
	setup.observeRouteWait(requestTime.Add(5*time.Second), true, 0)
	setup.observeDial(time.Second, nil)
	setup.observeDial(time.Second, errors.New("refused"))
	now = now.Add(7 * time.Second)
	setup.connectSetup("http", newProxyConnectStages(requestTime.Add(5*time.Second))).observe()
	now = now.Add(time.Minute)
	setup.connectSetup("http", newProxyConnectStages(requestTime.Add(time.Minute))).observe()

	labels := prometheus.Labels{"first_exit": coldStartHedge, "open": proxyOpenCold, "payers": "others"}
	for name, counter := range map[string]*prometheus.CounterVec{"devices": trial.devices, "requested": trial.requested} {
		if count := testutil.ToFloat64(counter.With(labels)); count != 1 {
			t.Errorf("%s counts the device %.0f times", name, count)
		}
		if series := testutil.CollectAndCount(counter); series != 1 {
			t.Errorf("%s holds %d series for one device", name, series)
		}
	}
	dialLabels := prometheus.Labels{"outcome": "timeout"}
	for name, value := range labels {
		dialLabels[name] = value
	}
	if count := testutil.ToFloat64(trial.firstDial.With(dialLabels)); count != 1 || testutil.CollectAndCount(trial.firstDial) != 1 {
		t.Errorf("the first dial's timeout counts %.0f times", count)
	}
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(trial.firstByte)
	families, err := registry.Gather()
	if err != nil || len(families) != 1 || len(families[0].Metric) != 1 {
		t.Fatalf("the first byte is in %v, %v", families, err)
	}
	if histogram := families[0].Metric[0].Histogram; histogram.GetSampleCount() != 1 || histogram.GetSampleSum() != 7 {
		t.Errorf("the first byte counts %d times, %.0f s in all, want once at 7 s", histogram.GetSampleCount(), histogram.GetSampleSum())
	}
}

// A device that drew nothing, as every device a test builds by hand, counts
// nothing.
func TestColdStartTrialWithoutAWay(t *testing.T) {
	var trial *coldStartTrial
	arm, device := trial.open(coldStartTestConfig(), server.NewId())
	if arm != nil || device != nil {
		t.Fatal("a device without a comparison drew a way")
	}
	setup := &proxyDeviceSetup{trial: device}
	setup.built(server.NewId(), time.Now(), time.Now())
	setup.observeRouteWait(time.Now(), true, 0)
	setup.observeDial(time.Second, nil)
	setup.connectSetup("http", newProxyConnectStages(time.Now())).observe()
	setup.closed()
}

// The devices of a proxy that names one provider, a unique exit's too, and those
// whose kind of open takes no part, draw nothing, and count nowhere, not even
// toward the largest customer. One with a place, with the best available or
// with nothing named draws.
func TestColdStartTrialLeavesDevicesOut(t *testing.T) {
	now := time.Now()
	trial := newColdStartTestTrial(t, 20, coldStartTestDraw(coldStartFull), func() time.Time { return now })
	config := func(proxyId server.Id, uniqueExit bool, connectLocationId *sdk.ConnectLocationId) *model.ProxyDeviceConfig {
		proxyDeviceConfig := &model.ProxyDeviceConfig{UniqueExit: uniqueExit}
		proxyDeviceConfig.ProxyId = proxyId
		if connectLocationId != nil {
			proxyDeviceConfig.InitialDeviceState = &model.ProxyDeviceState{Location: &sdk.ConnectLocation{ConnectLocationId: connectLocationId}}
		}
		return proxyDeviceConfig
	}
	provider := func() *sdk.ConnectLocationId {
		return &sdk.ConnectLocationId{ClientId: sdk.RequireIdFromBytes(server.NewId().Bytes())}
	}
	leftOutNetworkId, networkId := server.NewId(), server.NewId()
	for name, proxyDeviceConfig := range map[string]*model.ProxyDeviceConfig{
		"one provider":                     config(server.NewId(), false, provider()),
		"a unique exit":                    config(server.NewId(), true, provider()),
		"a unique exit not yet determined": config(server.NewId(), true, nil),
	} {
		for range 3 {
			if arm, device := trial.open(proxyDeviceConfig, leftOutNetworkId); arm != nil || device != nil {
				t.Errorf("%s: the device drew %s", name, arm.firstExit)
			}
		}
	}
	for name, connectLocationId := range map[string]*sdk.ConnectLocationId{
		"a place":        {LocationId: sdk.RequireIdFromBytes(server.NewId().Bytes())},
		"best available": {BestAvailable: true},
		"nothing named":  nil,
	} {
		if _, device := trial.open(config(server.NewId(), false, connectLocationId), networkId); device == nil {
			t.Errorf("%s: the device drew nothing", name)
		} else {
			device.built(proxyOpenCold)
		}
	}
	if series := testutil.CollectAndCount(trial.devices); series != 1 {
		t.Errorf("%d series count the devices, want the one of those that drew", series)
	}

	// an old proxy: its id leads with the time it was made
	reopened := config(server.Id{}, false, nil)
	if _, device := trial.open(reopened, networkId); device == nil {
		t.Error("a device that opens again drew nothing")
	}
	trial.settings.Opens = []string{proxyOpenCold}
	if _, device := trial.open(reopened, leftOutNetworkId); device != nil {
		t.Error("a device that opens again drew while only new ones may")
	}
	if _, device := trial.open(config(server.NewId(), false, nil), networkId); device == nil {
		t.Error("a new proxy's device drew nothing")
	}

	// The next window. A proxy made just now is ten minutes old there, the age
	// where a new one's open becomes a reopen, so the old proxy opens, and its
	// kind takes part again.
	now = now.Add(trial.settings.PayersWindow)
	trial.settings.Opens = []string{proxyOpenReopen}
	if _, device := trial.open(reopened, networkId); device == nil {
		t.Error("a device that opens again drew nothing in the next window")
	} else if device.payers != "largest" {
		t.Error("devices that drew nothing made another customer the largest")
	}
}

// Once nothing is in force no device draws, and one that drew before keeps its
// way and its record.
func TestColdStartTrialEndsForNewDevicesOnly(t *testing.T) {
	percent := 20
	trial := newColdStartTestTrial(t, 0, coldStartTestDraw(coldStartFull), time.Now)
	trial.percent = func(time.Time) int { return percent }
	arm, device := trial.open(coldStartTestConfig(), server.NewId())
	if arm == nil || arm.firstExit != coldStartFull {
		t.Fatal("a device that opens during the comparison drew nothing")
	}
	device.built(proxyOpenCold)
	percent = 0
	if arm, record := trial.open(coldStartTestConfig(), server.NewId()); arm != nil || record != nil {
		t.Errorf("a device drew %s after the end", arm.firstExit)
	}
	device.noteRequest(time.Now())
	if count := testutil.CollectAndCount(trial.requested); count != 1 || device.arm != arm {
		t.Errorf("%d series count the requests of the device that drew before the end", count)
	}
}

// A way's open devices are those published and not closed, however often a
// device is closed.
func TestColdStartTrialCountsItsOpenDevices(t *testing.T) {
	trial := newColdStartTestTrial(t, 20, coldStartTestDraw(coldStartHold), time.Now)
	arm, published := trial.open(coldStartTestConfig(), server.NewId())
	_, dropped := trial.open(coldStartTestConfig(), server.NewId())
	live := func() float64 {
		return testutil.ToFloat64(trial.live.WithLabelValues(arm.firstExit))
	}
	published.built(proxyOpenCold)
	(&proxyDeviceSetup{trial: dropped}).closed()
	if count := live(); count != 1 {
		t.Errorf("%.0f devices are open, want 1", count)
	}
	setup := &proxyDeviceSetup{trial: published}
	setup.closed()
	setup.closed()
	if count := live(); count != 0 {
		t.Errorf("%.0f devices are open after the last closed", count)
	}
}

type coldStartTestControl struct {
	result *connect.ConnectControlResult
	err    error
}

func (self *coldStartTestControl) ConnectControl(context.Context, string, *connect.ConnectControlArgs) (*connect.ConnectControlResult, error) {
	return self.result, self.err
}

// A device's contracts count for its way: one for each contract a result gives,
// none for a refusal, another answer, a pack that does not decode or a request
// that failed. The device gets the result as it was.
func TestColdStartTrialCountsContracts(t *testing.T) {
	trial := newColdStartTestTrial(t, 20, coldStartTestDraw(coldStartFull), time.Now)
	_, device := trial.open(coldStartTestConfig(), server.NewId())
	frame := func(messageType protocol.MessageType, message proto.Message) *protocol.Frame {
		messageBytes, err := proto.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		return &protocol.Frame{MessageType: messageType, MessageBytes: messageBytes}
	}
	given := frame(protocol.MessageType_TransferCreateContractResult, &protocol.CreateContractResult{Contract: &protocol.Contract{}})
	refused := frame(protocol.MessageType_TransferCreateContractResult, &protocol.CreateContractResult{Error: protocol.ContractError_InsufficientBalance.Enum()})
	other := frame(protocol.MessageType_TransferCreateContract, &protocol.CreateContract{})
	packBytes, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{given, refused, given, other}})
	if err != nil {
		t.Fatal(err)
	}
	control := &coldStartTestControl{}
	counted := device.countContracts(control)
	for _, test := range []struct {
		result *connect.ConnectControlResult
		err    error
	}{
		{&connect.ConnectControlResult{Pack: base64.StdEncoding.EncodeToString(packBytes)}, nil},
		{&connect.ConnectControlResult{Pack: "no pack"}, nil},
		{&connect.ConnectControlResult{}, nil},
		{nil, errors.New("refused")},
		{nil, nil},
	} {
		control.result, control.err = test.result, test.err
		if result, err := counted.ConnectControl(context.Background(), "", nil); result != test.result || err != test.err {
			t.Errorf("the device got %v, %v, want %v, %v", result, err, test.result, test.err)
		}
	}
	if count := testutil.ToFloat64(trial.contracts.WithLabelValues(device.arm.firstExit, device.payers)); count != 2 {
		t.Errorf("the way was given %.0f contracts, want 2", count)
	}
	var outside *coldStartTrialDevice
	if outside.countContracts(control) != connect.NetworkClientControl(control) {
		t.Error("a device that drew nothing has its control wrapped")
	}
}

// The network with the most devices in the last whole window is the largest,
// from the next window on and only for that one; a window with no devices
// between forgets it, and a tie is the smaller id.
func TestColdStartTrialSetsTheLargestPayerApart(t *testing.T) {
	window := defaultColdStartTrialSettings().PayersWindow
	now := time.Now().Truncate(window)
	trial := newColdStartTestTrial(t, 20, coldStartTestDraw(coldStartFull), func() time.Time { return now })
	a, b := server.NewId(), server.NewId()
	if b.Less(a) {
		a, b = b, a
	}
	payers := func(networkId server.Id) string {
		_, device := trial.open(coldStartTestConfig(), networkId)
		return device.payers
	}
	for range 3 {
		if payers(b) != "others" {
			t.Fatal("a network is the largest before a window ended")
		}
	}
	payers(a)
	now = now.Add(window)
	if payers(b) != "largest" || payers(a) != "others" {
		t.Fatal("the network with the most devices is not the largest in the next window")
	}
	now = now.Add(window)
	if payers(a) != "largest" || payers(b) != "others" {
		t.Fatal("a tie is not the smaller id")
	}
	now = now.Add(2 * window)
	if payers(a) != "others" || payers(b) != "others" {
		t.Fatal("a network is still the largest after an empty window")
	}
}
