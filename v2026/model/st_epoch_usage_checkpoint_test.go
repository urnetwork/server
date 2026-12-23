// The epoch usage checkpoint's pure parts (st_epoch_usage_checkpoint.go): its
// encoding, the inputs it belongs to, the slice grid, and when one may be
// resumed. A failure names the rule rather than a database or a clock.
package model

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A checkpoint store in memory, for the tests: every checkpoint each key was
// given, in order.
type stEpochUsageMemoryStore struct {
	lock  sync.Mutex
	saved map[string][]stEpochUsageMemoryCheckpoint
}

type stEpochUsageMemoryCheckpoint struct {
	through time.Time
	data    []byte
}

func newStEpochUsageMemoryStore() *stEpochUsageMemoryStore {
	return &stEpochUsageMemoryStore{saved: map[string][]stEpochUsageMemoryCheckpoint{}}
}

func (self *stEpochUsageMemoryStore) Throughs(ctx context.Context, key string) ([]time.Time, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	throughs := []time.Time{}
	for _, checkpoint := range self.saved[key] {
		throughs = append(throughs, checkpoint.through)
	}
	slices.SortFunc(throughs, func(a, b time.Time) int { return b.Compare(a) })
	return throughs, nil
}

func (self *stEpochUsageMemoryStore) Read(ctx context.Context, key string, through time.Time) ([]byte, bool, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	for _, checkpoint := range self.saved[key] {
		if checkpoint.through.Equal(through) {
			return bytes.Clone(checkpoint.data), true, nil
		}
	}
	return nil, false, nil
}

func (self *stEpochUsageMemoryStore) Put(ctx context.Context, key string, through time.Time, data []byte, replace bool) error {
	self.lock.Lock()
	defer self.lock.Unlock()
	if at := slices.IndexFunc(self.saved[key], func(checkpoint stEpochUsageMemoryCheckpoint) bool { return checkpoint.through.Equal(through) }); 0 <= at {
		if replace {
			self.saved[key][at].data = bytes.Clone(data)
		}
		return nil
	}
	self.saved[key] = append(self.saved[key], stEpochUsageMemoryCheckpoint{through: through, data: bytes.Clone(data)})
	return nil
}

// Every end of reading saved, over all keys, in order.
func (self *stEpochUsageMemoryStore) throughs() []time.Time {
	self.lock.Lock()
	defer self.lock.Unlock()
	out := []time.Time{}
	for _, checkpoints := range self.saved {
		for _, checkpoint := range checkpoints {
			out = append(out, checkpoint.through)
		}
	}
	slices.SortFunc(out, time.Time.Compare)
	return out
}

func (self *stEpochUsageMemoryStore) count() int {
	return len(self.throughs())
}

// An amended checkpoint holding two providers, a pool and the usage before
// its split.
func stEpochUsageTestCheckpoint(t *testing.T) *stEpochUsageCheckpoint {
	t.Helper()
	start := time.Date(2026, 11, 27, 18, 33, 0, 0, time.UTC)
	reader := newStEpochAmendedUsage(8, StExtenderAmendment{FirstEpoch: 8}, map[server.Id]bool{})
	a, b := contractPayoutTestId(1), contractPayoutTestId(2)
	reader.clientIdUsages[a] = &StProviderUsage{ClientId: a, NetworkId: contractPayoutTestId(101), PayoutByteCount: 7_000_000_001}
	reader.clientIdUsages[b] = &StProviderUsage{ClientId: b, NetworkId: contractPayoutTestId(102), PayoutByteCount: 3}
	reader.pool = StEpochExtenderPool{IntraPlatform: 11, IntraNetwork: 12, UnfundedBytes: 13, MeasurementBytes: 14, Contracts: 3, UnfundedContracts: 1, MeasurementContracts: 2,
		ClientIdPooledBytes: map[server.Id]ByteCount{contractPayoutTestId(3): 11, contractPayoutTestId(4): 12}}
	reader.payerNetworkIds[contractPayoutTestId(103)] = true
	return &stEpochUsageCheckpoint{fingerprint: "f", epoch: 8, earningStart: start, span: time.Hour, through: start.Add(3 * time.Hour), rows: 9, slices: 3, usage: reader,
		hasBefore: true, before: map[server.Id]*StProviderUsage{a: {ClientId: a, NetworkId: contractPayoutTestId(101), PayoutByteCount: 5}}}
}

// A checkpoint decodes to exactly what was encoded, and only for the read it
// belongs to; damaged or foreign bytes are refused, never resumed.
func TestStEpochUsageCheckpointEncoding(t *testing.T) {
	checkpoint := stEpochUsageTestCheckpoint(t)
	data, err := encodeStEpochUsageCheckpoint(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	want := &stEpochUsageCheckpoint{fingerprint: "f", epoch: 8, earningStart: checkpoint.earningStart, span: time.Hour}
	newReader := func() *stEpochAmendedUsage {
		return newStEpochAmendedUsage(8, StExtenderAmendment{FirstEpoch: 8}, map[server.Id]bool{})
	}
	decoded, err := decodeStEpochUsageCheckpoint(data, want, newReader)
	if err != nil {
		t.Fatal(err)
	}
	if !decoded.through.Equal(checkpoint.through) || decoded.rows != 9 || decoded.slices != 3 || !decoded.hasBefore || decoded.before[contractPayoutTestId(1)].PayoutByteCount != 5 {
		t.Fatalf("decoded %+v", decoded)
	}
	usages, pool := decoded.usage.result()
	wantUsages, wantPool := checkpoint.usage.result()
	if !stAmendedSameRead(usages, pool, wantUsages, wantPool) {
		t.Fatalf("decoded totals %+v %+v, want %+v %+v", usages, pool, wantUsages, wantPool)
	}
	again, err := encodeStEpochUsageCheckpoint(decoded)
	if err != nil || !bytes.Equal(stGunzip(t, again), stGunzip(t, data)) {
		t.Fatal("a decoded checkpoint does not encode to the same bytes")
	}

	// another read's inputs
	for name, other := range map[string]*stEpochUsageCheckpoint{
		"fingerprint": {fingerprint: "g", epoch: 8, earningStart: want.earningStart, span: time.Hour},
		"epoch":       {fingerprint: "f", epoch: 7, earningStart: want.earningStart, span: time.Hour},
		"start":       {fingerprint: "f", epoch: 8, earningStart: want.earningStart.Add(time.Second), span: time.Hour},
		"span":        {fingerprint: "f", epoch: 8, earningStart: want.earningStart, span: time.Minute},
		"kind":        {fingerprint: "f", epoch: 8, earningStart: want.earningStart, span: time.Hour, plain: true},
	} {
		if _, err := decodeStEpochUsageCheckpoint(data, other, newReader); err == nil {
			t.Errorf("a checkpoint of another %s decoded", name)
		}
	}
	// damaged bytes: the digest refuses any change to the body
	raw := stGunzip(t, data)
	for _, at := range []int{len(stEpochUsageCheckpointMagic) + 3, len(raw) / 2, len(raw) - 1} {
		damaged := bytes.Clone(raw)
		damaged[at] ^= 0x40
		if _, err := decodeStEpochUsageCheckpoint(stGzip(t, damaged), want, newReader); err == nil {
			t.Errorf("a checkpoint damaged at byte %d decoded", at)
		}
	}
	if _, err := decodeStEpochUsageCheckpoint(data[:len(data)/2], want, newReader); err == nil {
		t.Error("a truncated checkpoint decoded")
	}
	if _, err := decodeStEpochUsageCheckpoint([]byte("not a checkpoint"), want, newReader); err == nil {
		t.Error("other bytes decoded")
	}

	// a plain checkpoint holds no pool
	plain := &stEpochUsageCheckpoint{fingerprint: "p", epoch: 7, earningStart: want.earningStart, span: time.Hour, plain: true, through: want.earningStart.Add(time.Hour), usage: newStEpochPlainUsage(7)}
	plain.usage.clientIdUsages[contractPayoutTestId(1)] = &StProviderUsage{ClientId: contractPayoutTestId(1), NetworkId: contractPayoutTestId(101), PayoutByteCount: 2}
	data, err = encodeStEpochUsageCheckpoint(plain)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err = decodeStEpochUsageCheckpoint(data, plain, func() *stEpochAmendedUsage { return newStEpochPlainUsage(7) })
	if err != nil || !decoded.plain || decoded.hasBefore || len(decoded.usage.clientIdUsages) != 1 || !stExtenderPoolEmpty(&decoded.usage.pool) {
		t.Fatalf("plain checkpoint: %v %+v", err, decoded)
	}
}

func stGunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func stGzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	if _, err := writer.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A checkpoint belongs to every input that changes what its rows add: the
// pool, the epoch, its earning start, the span, the split, and for an amended
// epoch the amendment's first epoch, its platform endpoints' registrations
// and the measurement networks. A plain epoch's read depends on neither of
// the last two.
func TestStEpochUsageFingerprint(t *testing.T) {
	start := time.Date(2026, 11, 27, 18, 33, 0, 0, time.UTC)
	split := start.Add(60 * time.Hour)
	revoked := start.Add(time.Hour)
	endpoints := StPlatformEndpointSet{contractPayoutTestId(5): {{ClientId: contractPayoutTestId(5), RegisterTime: start.Add(-time.Hour)}}}
	base := StEpochUsageSpec{Epoch: 8, StartTime: start, Amendment: StExtenderAmendment{FirstEpoch: 8, PlatformEndpoints: endpoints}, MeasurementNetworkIds: map[server.Id]bool{contractPayoutTestId(104): true}}
	fingerprint := func(spec StEpochUsageSpec, scope string, span time.Duration) string {
		return stEpochUsageFingerprint(&spec, scope, spec.StartTime, span, !spec.Amendment.InForce(spec.Epoch))
	}
	want := fingerprint(base, "945:0x41|1", time.Hour)
	if again := fingerprint(base, "945:0x41|1", time.Hour); again != want {
		t.Fatal("the fingerprint is not stable")
	}
	// the measurement set's false entries and the order of maps do not count
	same := base
	same.MeasurementNetworkIds = map[server.Id]bool{contractPayoutTestId(104): true, contractPayoutTestId(105): false}
	if fingerprint(same, "945:0x41|1", time.Hour) != want {
		t.Error("an unmeasured network changed the fingerprint")
	}
	changes := map[string]func(*StEpochUsageSpec) (string, time.Duration){
		"scope": func(spec *StEpochUsageSpec) (string, time.Duration) { return "945:0x41|2", time.Hour },
		"epoch": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.Epoch = 9
			return "945:0x41|1", time.Hour
		},
		"start": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.StartTime = start.Add(time.Microsecond)
			return "945:0x41|1", time.Hour
		},
		"span": func(spec *StEpochUsageSpec) (string, time.Duration) { return "945:0x41|1", 30 * time.Minute },
		"split": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.Split = &split
			return "945:0x41|1", time.Hour
		},
		"first epoch": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.Amendment.FirstEpoch = 7
			return "945:0x41|1", time.Hour
		},
		"revocation": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.Amendment.PlatformEndpoints = StPlatformEndpointSet{contractPayoutTestId(5): {{ClientId: contractPayoutTestId(5), RegisterTime: start.Add(-time.Hour), RevokeTime: &revoked}}}
			return "945:0x41|1", time.Hour
		},
		"endpoint": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.Amendment.PlatformEndpoints = StPlatformEndpointSet{}
			return "945:0x41|1", time.Hour
		},
		"measurement": func(spec *StEpochUsageSpec) (string, time.Duration) {
			spec.MeasurementNetworkIds = map[server.Id]bool{contractPayoutTestId(106): true}
			return "945:0x41|1", time.Hour
		},
	}
	for name, change := range changes {
		spec := base
		scope, span := change(&spec)
		if fingerprint(spec, scope, span) == want {
			t.Errorf("a change of %s kept the fingerprint", name)
		}
	}

	// epoch 7, before E_x, reads plain: the amendment and the measurement
	// networks do not change what it adds
	plain := base
	plain.Epoch = 7
	plainWant := fingerprint(plain, "945:0x41|1", time.Hour)
	plain.MeasurementNetworkIds = map[server.Id]bool{}
	plain.Amendment.PlatformEndpoints = StPlatformEndpointSet{}
	if fingerprint(plain, "945:0x41|1", time.Hour) != plainWant {
		t.Error("a plain epoch's fingerprint depends on the amendment's endpoints or the measurement networks")
	}
	plain.Amendment.FirstEpoch = 7
	if fingerprint(plain, "945:0x41|1", time.Hour) == plainWant {
		t.Error("an amendment that comes to cover the epoch kept its plain fingerprint")
	}
}

// Slices are cut on a grid of spans from the earning start, and a checkpoint
// is resumed only where a slice ends: on the grid, at the split or at the
// epoch's end, inside the window, with the totals before the split exactly
// once it has passed it.
func TestStEpochUsageCheckpointGridAndResume(t *testing.T) {
	start := time.Date(2026, 11, 27, 18, 33, 7, 0, time.UTC)
	for _, c := range []struct{ t, want time.Time }{
		{start.Add(-time.Second), start},
		{start, start},
		{start.Add(59 * time.Minute), start},
		{start.Add(time.Hour), start.Add(time.Hour)},
		{start.Add(167*time.Hour + 30*time.Minute), start.Add(167 * time.Hour)},
	} {
		if got := stEpochUsageGridFloor(start, time.Hour, c.t); !got.Equal(c.want) {
			t.Errorf("floor of %s = %s, want %s", c.t, got, c.want)
		}
	}
	end := start.Add(168*time.Hour + 41*time.Second)
	split := start.Add(61*time.Hour + 20*time.Minute)
	at := func(through time.Time, hasBefore bool) *stEpochUsageCheckpoint {
		return &stEpochUsageCheckpoint{earningStart: start, span: time.Hour, through: through, hasBefore: hasBefore}
	}
	for _, c := range []struct {
		name       string
		checkpoint *stEpochUsageCheckpoint
		end, cut   *time.Time
		usable     bool
	}{
		{"on the grid, end unknown", at(start.Add(5*time.Hour), false), nil, nil, true},
		{"off the grid", at(start.Add(5*time.Hour+time.Minute), false), nil, nil, false},
		{"before the start", at(start.Add(-time.Hour), false), nil, nil, false},
		{"at the end", at(end, false), &end, nil, true},
		{"past the end", at(end.Add(time.Hour), false), &end, nil, false},
		{"at the split, with its totals", at(split, true), nil, &split, true},
		{"at the split, without them", at(split, false), nil, &split, false},
		{"past the split, with them", at(start.Add(62*time.Hour), true), &end, &split, true},
		{"past the split, without them", at(start.Add(62*time.Hour), false), &end, &split, false},
		{"before the split, with them", at(start.Add(61*time.Hour), true), &end, &split, false},
		{"before the split, without them", at(start.Add(61*time.Hour), false), &end, &split, true},
		{"totals before a split that is not read", at(start.Add(61*time.Hour), true), &end, nil, false},
	} {
		if got := c.checkpoint.usableFor(c.end, c.cut); got != c.usable {
			t.Errorf("%s: usable %v, want %v", c.name, got, c.usable)
		}
	}
}

// Merging slices is adding their rows: the same totals in any cut and order,
// and the same refusal of a client with two networks. The checkpointed read
// relies on it, as the sliced read does.
func TestStEpochUsageMergeIsAddingTheRows(t *testing.T) {
	type contract struct {
		providers []contractProviderUsage
	}
	a, b, c := contractPayoutTestId(1), contractPayoutTestId(2), contractPayoutTestId(3)
	netA, netB, netC := contractPayoutTestId(101), contractPayoutTestId(102), contractPayoutTestId(103)
	contracts := []contract{}
	for i := range 24 {
		contracts = append(contracts, contract{providers: []contractProviderUsage{
			{ClientId: a, NetworkId: netA, ByteCount: ByteCount(1_000 + i)},
			{ClientId: []server.Id{b, c}[i%2], NetworkId: []server.Id{netB, netC}[i%2], ByteCount: ByteCount(7 * i)},
		}})
	}
	add := func(reader *stEpochAmendedUsage, from, to int) {
		for _, c := range contracts[from:to] {
			total := ByteCount(0)
			for _, provider := range c.providers {
				total += provider.ByteCount
			}
			if err := reader.add(&stEpochUsageRow{}, &contractUsageSnapshot{ByteCount: total, Providers: c.providers}); err != nil {
				t.Fatal(err)
			}
		}
	}
	whole := newStEpochPlainUsage(7)
	add(whole, 0, len(contracts))
	wantUsages, _ := whole.result()
	for _, cuts := range [][]int{{0, 24}, {0, 1, 24}, {0, 5, 6, 17, 24}, {0, 3, 6, 9, 12, 15, 18, 21, 24}} {
		merged := newStEpochPlainUsage(7)
		// the slices merged last first
		for i := len(cuts) - 1; 0 < i; i-- {
			slice := newStEpochPlainUsage(7)
			add(slice, cuts[i-1], cuts[i])
			if err := merged.merge(slice); err != nil {
				t.Fatal(err)
			}
		}
		usages, _ := merged.result()
		if !slices.EqualFunc(usages, wantUsages, func(x, y *StProviderUsage) bool { return *x == *y }) {
			t.Errorf("cut at %v: %+v, want %+v", cuts, usages, wantUsages)
		}
	}
	// a client seen on two networks is refused whether its rows meet in one
	// slice or across two
	other := newStEpochPlainUsage(7)
	if err := other.add(&stEpochUsageRow{}, &contractUsageSnapshot{ByteCount: 1, Providers: []contractProviderUsage{{ClientId: a, NetworkId: netB, ByteCount: 1}}}); err != nil {
		t.Fatal(err)
	}
	if err := whole.merge(other); err == nil || !strings.Contains(err.Error(), "ambiguous network") {
		t.Errorf("a client on two networks across slices: %v", err)
	}
	if err := whole.add(&stEpochUsageRow{}, &contractUsageSnapshot{ByteCount: 1, Providers: []contractProviderUsage{{ClientId: a, NetworkId: netB, ByteCount: 1}}}); err == nil {
		t.Error("a client on two networks in one slice was added")
	}
}
