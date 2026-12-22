// Pins that the tracked use of several hosted devices counts what they share
// once. A device's total includes memory that is not its own (sdk
// DeviceLocalMemoryUsage), so a sum of totals counts it once per device.
package proxy

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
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

// The tracked use of the hosted devices of a process counts what its pools hold
// free once, whatever number of devices reports it. Root cause: the sum of the
// devices' totals took the pools once per device, so at n devices the pools
// were n times in it.
func TestProxyDeviceManagerCountsTheProcessPoolsOnce(t *testing.T) {
	networkSpace := newMemoryMetricsTestNetworkSpace(t)
	manager, deviceLocals := newMemoryMetricsTestManager(t, networkSpace, networkSpace, networkSpace)
	fillMemoryMetricsTestPools()

	usage, deviceUsages := readMemoryMetricsTestSample(t, manager, deviceLocals)
	poolByteCount := memoryMetricsTestPoolByteCount(&deviceUsages[0])
	if poolByteCount < 64*4096 {
		t.Fatalf("the pools hold %d bytes free", poolByteCount)
	}
	want := poolByteCount
	for i := range deviceUsages {
		want += deviceUsages[i].TotalByteCount - poolByteCount
	}
	if usage.DeviceCount != len(deviceLocals) || usage.UsedByteCount != want {
		t.Errorf("TRACKED_MEMORY_COUNTS_THE_POOLS_PER_DEVICE: %d devices use %d bytes, want %d with the pools' %d once",
			usage.DeviceCount, usage.UsedByteCount, want, poolByteCount)
	}
}
