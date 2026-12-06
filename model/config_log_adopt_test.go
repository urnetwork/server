package model_test

// POST /network/config/adopt's model at T2 (storage-log-adopt-server; FS-135's and FS-136's log clauses): an upgrade's
// handed-over log adopted at its positions; a log not chaining from its Genesis, a forged entry, a fork and a Genesis
// no client signed each refused with nothing written; a kill between the verify and proj/ and between proj/ and the
// cache, then a retry, giving one adoption; outside a grace a second adoption refused; and a renewal's empty
// continuation inside a grace reopening api at its own tip. MinIO's T3 leg is config_log_adopt_localstack_test.go's.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

type configLogAdoptTest struct {
	fixture     *sidecartest.ConfigLogAdoptFixture
	destination sidecar.BlobCluster
	settings    *model.ConfigLogSettings
	sequencer   *model.ConfigLogSequencer
	networkId   server.Id
	cacheWrites atomic.Int64
}

func newConfigLogAdoptTest(t *testing.T, source sidecar.BlobCluster, destination sidecar.BlobCluster) *configLogAdoptTest {
	t.Helper()
	fixture, err := sidecartest.NewConfigLogAdoptFixture(t.Context(), source, sidecart3.ConfigLogAdoptApi())
	if err != nil {
		t.Fatal(err)
	}
	test := &configLogAdoptTest{fixture: fixture, destination: destination, networkId: server.Id(fixture.World.NetworkId())}
	test.settings = model.DefaultConfigLogSettings()
	test.settings.Clock = fixture.World.Clock()
	test.settings.EntryCache = func(context.Context, server.Id, uint64, uint64, []byte) error {
		test.cacheWrites.Add(1)
		return nil
	}
	test.restart()
	// outside a grace unless a test says otherwise
	t.Cleanup(model.Testing_SetConfigLogAdoptInGrace(func(context.Context, server.Id) (bool, error) { return false, nil }))
	return test
}

// A new process over the same store.
func (self *configLogAdoptTest) restart() {
	self.sequencer = model.NewConfigLogSequencer(self.destination, self.settings, nil)
}

func (self *configLogAdoptTest) adoption() *model.ConfigLogAdoption {
	projection := self.fixture.Projection
	return &model.ConfigLogAdoption{
		Genesis:      projection.SignedGenesis,
		Entries:      projection.Entries,
		Rows:         projection.Rows,
		ConfigPushes: self.fixture.Pushes,
	}
}

func (self *configLogAdoptTest) caller() *model.ConfigLogAdoptCaller {
	return &model.ConfigLogAdoptCaller{
		SidecarId:    self.fixture.World.OwnerSidecarId(),
		CheckGenesis: func(*bridge.Genesis) error { return nil },
	}
}

func (self *configLogAdoptTest) adopt(adoption *model.ConfigLogAdoption, caller *model.ConfigLogAdoptCaller) (*bridge.AuthPin, error) {
	return self.sequencer.Adopt(context.Background(), self.networkId, adoption, caller)
}

func (self *configLogAdoptTest) requireNothingWritten(t *testing.T, what string) {
	t.Helper()
	tip, err := self.sequencer.Tip(context.Background(), self.networkId)
	if err != nil || tip != nil {
		t.Errorf("%s: a refused adoption left tip %v (%v)", what, tip, err)
	}
}

// After an adoption at want: the same run answers want again, and another run, a prefix of it or another network's
// log under its Genesis, is refused with the tip unmoved.
func (self *configLogAdoptTest) requireOneAdoption(t *testing.T, want *bridge.AuthPin) {
	t.Helper()
	again, err := self.adopt(self.adoption(), self.caller())
	if err != nil || again.GetVersion() != want.GetVersion() || !bytes.Equal(again.GetChain(), want.GetChain()) {
		t.Errorf("the same adoption again: %v %v", again, err)
	}
	prefix := self.adoption()
	prefix.Entries = prefix.Entries[:len(prefix.Entries)-1]
	if _, err := self.adopt(prefix, self.caller()); err == nil {
		t.Errorf("a second adoption, a prefix of the first, was taken")
	} else if status, code := configLogAdoptRefusal(err); status == http.StatusConflict && code != model.ConfigLogCodeAdopted {
		t.Errorf("a second adoption's refusal: %v", err)
	}
	tip, err := self.sequencer.Tip(context.Background(), self.networkId)
	if err != nil || tip.GetVersion() != want.GetVersion() || !bytes.Equal(tip.GetChain(), want.GetChain()) {
		t.Errorf("a refused second adoption moved the tip to %v (%v)", tip, err)
	}
}

func configLogAdoptRefusal(err error) (int, string) {
	configLogError := &model.ConfigLogError{}
	if !errors.As(err, &configLogError) {
		return 0, ""
	}
	return configLogError.Status, configLogError.Code
}

func testConfigLogAdoptOneAdoption(t *testing.T, newCluster func(t testing.TB) sidecar.BlobCluster) {
	test := newConfigLogAdoptTest(t, newCluster(t), newCluster(t))
	want := test.fixture.Projection.Tip
	pin, err := test.adopt(test.adoption(), test.caller())
	if err != nil {
		t.Fatal(err)
	}
	if pin.GetVersion() != want.GetVersion() || !bytes.Equal(pin.GetChain(), want.GetChain()) {
		t.Fatalf("adopted %v, the source's tip is %v", pin, want)
	}
	read, err := test.sequencer.Read(t.Context(), test.networkId, 0)
	if err != nil || !bytes.Equal(read.SignedGenesis, test.fixture.Projection.SignedGenesis) || len(read.Entries) != len(test.fixture.Projection.Entries) {
		t.Fatalf("the adopted log reads back otherwise: %v", err)
	}
	for i, entry := range read.Entries {
		if !bytes.Equal(entry, test.fixture.Projection.Entries[i]) {
			t.Errorf("entry %d is not the source's bytes", i+1)
		}
	}
	if test.cacheWrites.Load() != 1 {
		t.Errorf("the adoption INCRed {acl_}v %d times", test.cacheWrites.Load())
	}

	// outside a grace a second adoption is refused, while the same one again answers its adoption
	test.restart()
	test.requireOneAdoption(t, want)

	// a renewal inside a grace: an empty continuation reopens api at its own tip
	restore := model.Testing_SetConfigLogAdoptInGrace(func(context.Context, server.Id) (bool, error) { return true, nil })
	defer restore()
	reopened, err := test.adopt(&model.ConfigLogAdoption{}, test.caller())
	if err != nil || reopened.GetVersion() != want.GetVersion() {
		t.Errorf("a renewal's empty continuation: %v %v", reopened, err)
	}
	// and a renewal returns api's own log, not another
	other := &model.ConfigLogAdoption{Genesis: []byte("another genesis")}
	if _, err := test.adopt(other, test.caller()); err == nil {
		t.Errorf("a renewal with another genesis was taken")
	}
}

func TestConfigLogAdoptOneAdoption(t *testing.T) {
	testConfigLogAdoptOneAdoption(t, testConfigLogCoreCluster)
}

func testConfigLogAdoptRefusesWithNothingWritten(t *testing.T, newCluster func(t testing.TB) sidecar.BlobCluster) {
	ctx := t.Context()
	cases := map[string]func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller){
		"ForgedEntry": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			adoption := test.adoption()
			last := len(adoption.Entries) - 1
			forged := bytes.Clone(adoption.Entries[last])
			forged[len(forged)-1] ^= 0x01
			adoption.Entries = append(append([][]byte{}, adoption.Entries[:last]...), forged)
			return adoption, test.caller()
		},
		"GenesisNoClientSigned": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			adoption := test.adoption()
			genesis := bytes.Clone(adoption.Genesis)
			genesis[len(genesis)-1] ^= 0x01
			adoption.Genesis = genesis
			return adoption, test.caller()
		},
		"NotChainingFromItsGenesis": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			// another network's log of the same shape, under this log's Genesis
			other, err := sidecartest.NewConfigLogAdoptFixture(ctx, newCluster(t), sidecart3.ConfigLogAdoptApi())
			if err != nil {
				t.Fatal(err)
			}
			adoption := test.adoption()
			adoption.Entries = other.Projection.Entries
			adoption.Rows = other.Projection.Rows
			return adoption, test.caller()
		},
		"ForkFromAPin": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			// the run with an entry missing: the next one's prev_chain names no entry it holds
			adoption := test.adoption()
			if len(adoption.Entries) < 2 {
				t.Fatal("the fixture's log is too short to fork")
			}
			adoption.Entries = [][]byte{adoption.Entries[len(adoption.Entries)-1]}
			return adoption, test.caller()
		},
		"NoConfigDescent": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			adoption := test.adoption()
			adoption.ConfigPushes = nil
			return adoption, test.caller()
		},
		"CallerNotAdmitted": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			caller := test.caller()
			caller.SidecarId = sidecar.NewId()
			return test.adoption(), caller
		},
		"GenesisCheckRefuses": func(test *configLogAdoptTest) (*model.ConfigLogAdoption, *model.ConfigLogAdoptCaller) {
			caller := test.caller()
			caller.CheckGenesis = func(*bridge.Genesis) error {
				return &model.ConfigLogError{Status: http.StatusForbidden, Code: "config_unadmitted", Err: errors.New("not the owner's")}
			}
			return test.adoption(), caller
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			test := newConfigLogAdoptTest(t, newCluster(t), newCluster(t))
			adoption, caller := build(test)
			_, err := test.adopt(adoption, caller)
			if status, _ := configLogAdoptRefusal(err); status != http.StatusForbidden {
				t.Errorf("refused as %v, want 403", err)
			}
			test.requireNothingWritten(t, name)
			if 0 < test.cacheWrites.Load() {
				t.Errorf("a refused adoption INCRed {acl_}v")
			}
			// the true log is still taken after
			if _, err := test.adopt(test.adoption(), test.caller()); err != nil {
				t.Errorf("the true log after a refusal: %v", err)
			}
		})
	}
}

func TestConfigLogAdoptRefusesWithNothingWritten(t *testing.T) {
	testConfigLogAdoptRefusesWithNothingWritten(t, testConfigLogCoreCluster)
}

func testConfigLogAdoptKillThenRetry(t *testing.T, newCluster func(t testing.TB) sidecar.BlobCluster) {
	killed := errors.New("killed")
	// adopt.verified lies between the verify and proj/; adopt.written between proj/ and the head and cache
	for _, step := range []string{"adopt.verified", "adopt.written", "adopt.published"} {
		t.Run(step, func(t *testing.T) {
			test := newConfigLogAdoptTest(t, newCluster(t), newCluster(t))
			test.settings.Barrier = func(_ context.Context, at string, _ server.Id, _ uint64) error {
				if at == step {
					return killed
				}
				return nil
			}
			test.restart()
			if _, err := test.adopt(test.adoption(), test.caller()); err == nil {
				t.Fatal("the kill did not stop the adoption")
			}
			if 0 < test.cacheWrites.Load() {
				t.Errorf("a killed adoption INCRed {acl_}v")
			}
			test.settings.Barrier = nil
			test.restart()
			pin, err := test.adopt(test.adoption(), test.caller())
			if err != nil {
				t.Fatalf("the retry: %v", err)
			}
			if want := test.fixture.Projection.Tip; pin.GetVersion() != want.GetVersion() || !bytes.Equal(pin.GetChain(), want.GetChain()) {
				t.Fatalf("the retry adopted %v, want %v", pin, want)
			}
			read, err := test.sequencer.Read(t.Context(), test.networkId, 0)
			if err != nil || len(read.Entries) != len(test.fixture.Projection.Entries) {
				t.Fatalf("one adoption reads back otherwise: %v", err)
			}
			// and it was one
			test.restart()
			test.requireOneAdoption(t, test.fixture.Projection.Tip)
		})
	}
}

func TestConfigLogAdoptKillThenRetry(t *testing.T) {
	testConfigLogAdoptKillThenRetry(t, testConfigLogCoreCluster)
}
