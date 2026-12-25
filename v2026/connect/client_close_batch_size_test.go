package connect

// The close listener's batch size (client_close.go): measured once for each
// change of the settings values it reads, and remembered for the listeners
// after it. Every resident starts a listener, and a measurement builds
// carriers of a whole batch.

import (
	"sync"
	"testing"

	connectlib "github.com/urnetwork/connect/v2026"
)

// A listener start after the first reads the remembered size: it builds no
// carrier, so it allocates nothing. Before the memo every start measured
// again, about 800 allocations of ids and a 13.5 KB frame.
func TestClientCloseBatchSizeMeasuresOncePerSettingsChange(t *testing.T) {
	settings := DefaultExchangeSettings()
	batchSize := clientCloseBatchSize(settings)
	if batchSize <= 0 {
		t.Fatalf("the default settings give batch size %d", batchSize)
	}
	allocations := testing.AllocsPerRun(100, func() {
		if clientCloseBatchSize(settings) != batchSize {
			t.Fatal("the batch size changed while the settings did not")
		}
	})
	if allocations != 0 {
		t.Fatalf("a listener start with unchanged settings allocated %v times, want 0", allocations)
	}
	// another exchange's settings with the same values read the same memo
	other := DefaultExchangeSettings()
	if allocations := testing.AllocsPerRun(100, func() {
		if clientCloseBatchSize(other) != batchSize {
			t.Fatal("settings with the same values gave another batch size")
		}
	}); allocations != 0 {
		t.Fatalf("settings with the same values measured again (%v allocations), want 0", allocations)
	}
}

// Each change of the batch setting or the carrier ceiling measures again:
// the memo never answers for settings other than its own, in any order.
func TestClientCloseBatchSizeFollowsEachSettingsChange(t *testing.T) {
	settings := DefaultExchangeSettings()
	defaultBatchSize := measureClientCloseBatchSize(settings.ClientCloseBatchSize, settings.FramerSettings.MaxMessageLen)
	cases := []struct {
		configuredBatchSize int
		maxMessageLen       int
		want                int
	}{
		{configuredBatchSize: settings.ClientCloseBatchSize, maxMessageLen: settings.FramerSettings.MaxMessageLen, want: defaultBatchSize},
		{configuredBatchSize: 3, maxMessageLen: settings.FramerSettings.MaxMessageLen, want: 3},
		// non-positive takes the default batch
		{configuredBatchSize: 0, maxMessageLen: settings.FramerSettings.MaxMessageLen, want: defaultBatchSize},
		// below the control coalescer's envelope nothing is taken
		{configuredBatchSize: 3, maxMessageLen: 1024, want: 0},
		{configuredBatchSize: 3, maxMessageLen: settings.FramerSettings.MaxMessageLen, want: 3},
		{configuredBatchSize: 2048, maxMessageLen: 4096, want: measureClientCloseBatchSize(2048, 4096)},
		{configuredBatchSize: settings.ClientCloseBatchSize, maxMessageLen: settings.FramerSettings.MaxMessageLen, want: defaultBatchSize},
	}
	for _, c := range cases {
		settings.ClientCloseBatchSize = c.configuredBatchSize
		settings.FramerSettings = connectlib.DefaultFramerSettings(c.maxMessageLen)
		for range 2 {
			if batchSize := clientCloseBatchSize(settings); batchSize != c.want {
				t.Fatalf("batch %d under a %d byte ceiling gave %d, want %d", c.configuredBatchSize, c.maxMessageLen, batchSize, c.want)
			}
		}
	}
}

// Exchanges with different settings in one process start listeners at once:
// each gets its own settings' size. Run with -race.
func TestClientCloseBatchSizeConcurrentSettings(t *testing.T) {
	small := DefaultExchangeSettings()
	small.ClientCloseBatchSize = 5
	large := DefaultExchangeSettings()
	largeBatchSize := measureClientCloseBatchSize(large.ClientCloseBatchSize, large.FramerSettings.MaxMessageLen)
	var wait sync.WaitGroup
	for i := range 8 {
		wait.Go(func() {
			for range 200 {
				if i%2 == 0 {
					if batchSize := clientCloseBatchSize(small); batchSize != 5 {
						t.Errorf("the small settings gave %d, want 5", batchSize)
						return
					}
				} else if batchSize := clientCloseBatchSize(large); batchSize != largeBatchSize {
					t.Errorf("the default settings gave %d, want %d", batchSize, largeBatchSize)
					return
				}
			}
		})
	}
	wait.Wait()
}

// A listener start's batch size with settings that do not change, as every
// resident start reads it.
func BenchmarkClientCloseBatchSize(b *testing.B) {
	settings := DefaultExchangeSettings()
	clientCloseBatchSize(settings)
	b.ReportAllocs()
	for b.Loop() {
		clientCloseBatchSize(settings)
	}
}
