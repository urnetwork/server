// Pins that the tracked use of several hosted devices counts what they share
// once: the process's pools, the API requests that outlived their device, and
// each network space's extender directory. A device's total includes them (sdk
// DeviceLocalMemoryUsage), so a sum of totals counts them once per device.
package proxy

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The hosted devices' space as the manager builds it, except that it reaches
// nothing: a single-label host starts no extender network client or node, its
// names resolve in the process, to nothing, and its dials are refused.
func newMemoryMetricsTestNetworkSpace(t *testing.T) *sdk.NetworkSpace {
	t.Helper()
	refused := errors.New("the test reaches nothing")
	connectSettings := newProxyDeviceConnectSettings(nil)
	connectSettings.Resolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, refused
		},
	}
	connectSettings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			return nil, refused
		},
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) {
			return nil, refused
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	networkSpace := sdk.NewPlatformNetworkSpace(ctx, "test", "test", connectSettings)
	// after its devices, whose cleanups are added later
	t.Cleanup(func() {
		networkSpace.Close()
		cancel()
	})
	return networkSpace
}

// One hosted device on each of the spaces, installed in a manager that only
// samples them, and the devices in the order of their spaces.
func newMemoryMetricsTestManager(t *testing.T, networkSpaces ...*sdk.NetworkSpace) (*ProxyDeviceManager, []*sdk.DeviceLocal) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	settings := DefaultProxyDeviceSettings()
	settings.DisableWindowIdentityPersistence = true
	manager := &ProxyDeviceManager{proxyDevices: map[server.Id]*proxyDeviceState{}}
	deviceLocals := []*sdk.DeviceLocal{}
	for _, networkSpace := range networkSpaces {
		deviceLocal, err := sdk.NewPlatformDeviceLocal(
			nil,
			networkSpace,
			proxyDeviceTransportTestJwt(connect.NewId()),
			"proxy memory metrics test",
			"proxy memory metrics test",
			"test",
			sdk.NewId(),
			newProxyDeviceLocalSettings(ctx, &model.ProxyDeviceConfig{}, settings, false),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer closeCancel()
			if err := deviceLocal.CloseAndWait(closeCtx); err != nil {
				t.Error(err)
			}
		})
		manager.proxyDevices[server.NewId()] = &proxyDeviceState{ProxyDevice: &ProxyDevice{deviceLocal: deviceLocal}}
		deviceLocals = append(deviceLocals, deviceLocal)
	}
	return manager, deviceLocals
}

// Has the process's message pools hold buffers free, which every device then
// reports.
func fillMemoryMetricsTestPools() {
	messages := [][]byte{}
	for range 64 {
		messages = append(messages, connect.MessagePoolGet(4096))
	}
	for _, message := range messages {
		connect.MessagePoolReturn(message)
	}
}

// The manager's sample and its devices' own samples of the same instant: the
// devices read the same before the manager's sample and after it.
func readMemoryMetricsTestSample(t *testing.T, manager *ProxyDeviceManager, deviceLocals []*sdk.DeviceLocal) (proxyDeviceMemoryUsage, []sdk.DeviceLocalMemoryUsage) {
	t.Helper()
	read := func() []sdk.DeviceLocalMemoryUsage {
		deviceUsages := []sdk.DeviceLocalMemoryUsage{}
		for _, deviceLocal := range deviceLocals {
			deviceUsages = append(deviceUsages, *deviceLocal.MemoryUsed())
		}
		return deviceUsages
	}
	still := func(before []sdk.DeviceLocalMemoryUsage, after []sdk.DeviceLocalMemoryUsage) bool {
		for i := range before {
			if before[i] != after[i] {
				return false
			}
		}
		// one reading of the pools for all of them
		for i := range before {
			if memoryMetricsTestPoolByteCount(&before[i]) != memoryMetricsTestPoolByteCount(&before[0]) {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		before := read()
		usage := manager.DeviceMemoryUsage()
		if still(before, read()) {
			return usage, before
		}
	}
	t.Fatal("the devices' memory did not hold still")
	return proxyDeviceMemoryUsage{}, nil
}

// What the process's pools hold free, as one device reports it.
func memoryMetricsTestPoolByteCount(usage *sdk.DeviceLocalMemoryUsage) sdk.ByteCount {
	return usage.MessagePoolRetainedByteCount + usage.SendItemPoolRetainedByteCount +
		usage.DecodedPackPoolRetainedByteCount + usage.QuicFreeListRetainedByteCount
}

// What the devices' own samples come to with what they share counted once: the
// pools and the API requests no device holds for the process, and a directory
// for each space.
func memoryMetricsTestSharedOnceByteCount(deviceUsages []sdk.DeviceLocalMemoryUsage, networkSpaces []*sdk.NetworkSpace) sdk.ByteCount {
	byteCount := memoryMetricsTestPoolByteCount(&deviceUsages[0]) + deviceUsages[0].UnownedApiByteCount
	directories := map[*sdk.NetworkSpace]bool{}
	for i := range deviceUsages {
		usage := &deviceUsages[i]
		byteCount += usage.TotalByteCount - memoryMetricsTestPoolByteCount(usage) - usage.UnownedApiByteCount - usage.ExtenderDirectoryByteCount
		if !directories[networkSpaces[i]] {
			directories[networkSpaces[i]] = true
			byteCount += usage.ExtenderDirectoryByteCount
		}
	}
	return byteCount
}

// The tracked use of a process's hosted devices counts what they share once,
// whatever number of them reports it: what the process's pools hold free, and
// what the extender directory of their space holds. Root cause: the sum of the
// devices' totals took both once per device, so at n devices the pools and the
// directory were n times in it.
func TestProxyDeviceManagerCountsWhatDevicesOnOneSpaceShareOnce(t *testing.T) {
	networkSpace := newMemoryMetricsTestNetworkSpace(t)
	networkSpaces := []*sdk.NetworkSpace{networkSpace, networkSpace, networkSpace}
	checkMemoryMetricsTestSharedOnce(t, networkSpaces)
}

// Devices on two spaces share the pools and not a directory: the tracked use
// has the pools once and each space's directory once, though the two hold the
// same bytes.
func TestProxyDeviceManagerCountsEachSpacesDirectoryOnce(t *testing.T) {
	first, second := newMemoryMetricsTestNetworkSpace(t), newMemoryMetricsTestNetworkSpace(t)
	checkMemoryMetricsTestSharedOnce(t, []*sdk.NetworkSpace{first, second, first, second, first})
}

// An API request that outlived the device it began under is in every hosted
// device's total and once in the tracked use. Root cause: the sum of the
// devices' totals took it once per device, so one closing device's 64 KiB
// showed as 64 KiB for each device the process hosts.
func TestProxyDeviceManagerCountsApiRequestsNoDeviceHoldsOnce(t *testing.T) {
	networkSpace := newMemoryMetricsTestNetworkSpace(t)
	networkSpaces := []*sdk.NetworkSpace{networkSpace, networkSpace, networkSpace}
	manager, deviceLocals := newMemoryMetricsTestManager(t, networkSpaces...)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	strategy := connect.NewClientStrategyWithDefaults(ctx)
	defer strategy.Close()
	const requestByteCount = 64 * 1024
	closedDeviceLedger := connect.NewTransferMemoryBudget(1024 * 1024)
	strategy.SetResponseBodyBudget(closedDeviceLedger)
	uncount := strategy.CountApiMemory(requestByteCount)
	defer uncount()
	strategy.ReleaseResponseBodyBudget(closedDeviceLedger)

	usage, deviceUsages := readMemoryMetricsTestSample(t, manager, deviceLocals)
	for i := range deviceUsages {
		if deviceUsages[i].UnownedApiByteCount < requestByteCount {
			t.Fatalf("device %d reports %d bytes of API requests no device holds, want the test's %d", i, deviceUsages[i].UnownedApiByteCount, requestByteCount)
		}
	}
	if want := memoryMetricsTestSharedOnceByteCount(deviceUsages, networkSpaces); usage.UsedByteCount != want {
		t.Errorf("TRACKED_MEMORY_COUNTS_UNOWNED_API_PER_DEVICE: %d devices use %d bytes, want %d with the %d of API requests no device holds once",
			usage.DeviceCount, usage.UsedByteCount, want, deviceUsages[0].UnownedApiByteCount)
	}
	want := memoryMetricsTestPoolByteCount(&deviceUsages[0]) + deviceUsages[0].UnownedApiByteCount + deviceUsages[0].ExtenderDirectoryByteCount
	if usage.SharedByteCount != want {
		t.Errorf("the shared memory is %d bytes, want the pools, the requests and the directory's %d", usage.SharedByteCount, want)
	}
}

// Hosts one device on each of the spaces and checks the manager's sample.
func checkMemoryMetricsTestSharedOnce(t *testing.T, networkSpaces []*sdk.NetworkSpace) {
	t.Helper()
	manager, deviceLocals := newMemoryMetricsTestManager(t, networkSpaces...)
	fillMemoryMetricsTestPools()

	usage, deviceUsages := readMemoryMetricsTestSample(t, manager, deviceLocals)
	poolByteCount := memoryMetricsTestPoolByteCount(&deviceUsages[0])
	directoryByteCount := deviceUsages[0].ExtenderDirectoryByteCount
	if poolByteCount < 64*4096 || directoryByteCount <= 0 {
		t.Fatalf("the pools hold %d bytes free and the first space's directory %d", poolByteCount, directoryByteCount)
	}
	want := memoryMetricsTestSharedOnceByteCount(deviceUsages, networkSpaces)
	if usage.DeviceCount != len(deviceLocals) || usage.UsedByteCount != want {
		t.Errorf("TRACKED_MEMORY_COUNTS_SHARED_MEMORY_PER_DEVICE: %d devices use %d bytes, want %d with the pools' %d and each directory's %d once",
			usage.DeviceCount, usage.UsedByteCount, want, poolByteCount, directoryByteCount)
	}
}
