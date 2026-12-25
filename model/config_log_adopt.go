package model

// POST /network/config/adopt at api (DESIGN.md §7.9's upgrade and downgrade rows; D-TEAM-36; D-EVS-80; owner decision
// 816's answer 20; storage-log-adopt-server): a local store's log handed to api whole.
//
//	upgrade   with no entry 0 at api, the run from the retention point checked as a new device and as a site-loss
//	          upload, by descent from C_0 (sidecar.VerifyConfigHandoff), its Genesis naming an untagged sidecar of the
//	          network's owner (the caller's check, as base 1's)
//	renewal   a payment inside grace records a hand-back at api's existing head. The holder's continuation starts
//	          there, or an Owner device presents that pin in an empty continuation (QD-1569).
//	retry     the same upgrade run again, ending at the store's tip, completes and answers its adoption once more
//	second    any other adoption once entry 0 exists is refused, 409 config_adopted
//
// Who may call: an untagged, not read_only, unpaired member device whose sidecar the verified run admits standing at
// its tip (the site loss's uploader rule). The run is written by the core (sidecar.ConfigSequencer.WriteRun), whose
// immutable creates make a retry after a kill at any step give one adoption; the core's Answered hook raises
// network_acl_head, and this then INCRs {acl_}v through the entry cache's script so gates load the adopted log. An
// adoption whose head did not rise is a 503, never an answer: without the head no gate knows that the log is here.
//
// A log that a device moves here, whatever its network's plan, is reserved before the device stops it
// (network_log_arrival.go); AdoptMove takes it by the reservation, through the same write.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// A second adoption's code.
const ConfigLogCodeAdopted = "config_adopted"

// The handed-over log, each message verbatim.
type ConfigLogAdoption struct {
	// The Owner's verified hosted pin for an empty renewal hand-back.
	Pin *bridge.AuthPin
	// The Signed Genesis; required with no entry 0 at api.
	Genesis []byte
	// The entries from the retention point, or with entry 0 at api those past its tip.
	Entries [][]byte
	// The rows of each base among Entries.
	Rows [][]byte
	// The Signed EvsPush of each config version, from version 1.
	ConfigPushes [][]byte
}

// What api knows of the caller, which the route checks before the run is read.
type ConfigLogAdoptCaller struct {
	// The caller's own client's sidecar.
	SidecarId sidecar.Id
	// The Genesis's binding to the network's owner (an untagged sidecar of the owner's), as base 1's check.
	CheckGenesis func(genesis *bridge.Genesis) error
}

// The in-memory continuation fixture's grace check. Paid renewals use a durable hand-back receipt.
var configLogAdoptInGrace = func(context.Context, server.Id) (bool, error) { return false, nil }

// Replaces the renewal's grace check, returning a restore function. For tests.
func Testing_SetConfigLogAdoptInGrace(inGrace func(ctx context.Context, networkId server.Id) (bool, error)) func() {
	previous := configLogAdoptInGrace
	configLogAdoptInGrace = inGrace
	return func() {
		configLogAdoptInGrace = previous
	}
}

func configLogAdoptRefused(err error) error {
	return &ConfigLogError{Status: http.StatusForbidden, Code: "config_refused", Err: err}
}

// Verifies the handed-over log and writes it at its positions, answering its tip.
func (self *ConfigLogSequencer) Adopt(ctx context.Context, networkId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*bridge.AuthPin, error) {
	if adoption == nil || caller == nil || caller.SidecarId == (sidecar.Id{}) {
		return nil, &ConfigLogError{Status: http.StatusBadRequest, Code: "bad_request", Err: errors.New("an adoption names its caller")}
	}
	handback, err := readConfigLogHandback(ctx, networkId)
	if err != nil {
		return nil, configLogHandbackUnavailable(nil, err)
	}
	if handback != nil {
		return self.adoptConfigLogHandback(ctx, networkId, handback, adoption, caller)
	}
	core := self.Core()
	tip, err := self.adoptTip(ctx, networkId)
	if err != nil {
		return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
	}
	var run *sidecar.ConfigAdoptedRun
	if tip == nil {
		if len(adoption.Genesis) == 0 || len(adoption.Entries) == 0 {
			return nil, &ConfigLogError{Status: http.StatusBadRequest, Code: "bad_request", Err: errors.New("an upgrade's adoption carries its genesis and entries")}
		}
		genesis, err := configLogAdoptGenesis(networkId, adoption.Genesis)
		if err != nil {
			return nil, configLogAdoptRefused(err)
		}
		if caller.CheckGenesis == nil {
			return nil, configLogAdoptRefused(errors.New("no genesis check"))
		}
		if err := caller.CheckGenesis(genesis); err != nil {
			return nil, err
		}
		run, err = core.VerifyConfigHandoff(adoption.Genesis, adoption.Entries, adoption.Rows, adoption.ConfigPushes)
		if err != nil {
			return nil, configLogAdoptRefused(err)
		}
	} else if retry, err := self.adoptRetry(ctx, networkId, tip, adoption); err != nil {
		return nil, err
	} else if retry != nil {
		// the same run again: a retry after a kill, or after a lost answer, answers its adoption once more
		run = retry
	} else {
		inGrace, err := configLogAdoptInGrace(ctx, networkId)
		if err != nil {
			return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
		}
		if !inGrace {
			return nil, &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeAdopted, Tip: tip, Err: errors.New("the log is adopted, and no renewal's grace stands")}
		}
		if adoption.Genesis != nil {
			read, err := self.Read(ctx, networkId, 0)
			if err != nil {
				return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
			}
			if !bytes.Equal(read.SignedGenesis, adoption.Genesis) {
				return nil, configLogAdoptRefused(errors.New("a renewal returns api's own log"))
			}
		}
		if len(adoption.Entries) == 0 {
			// an empty continuation: api appends again from its own tip, once the caller stands admitted there
			state, err := core.State(ctx, sidecar.Id(networkId))
			if err != nil || state == nil {
				return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
			}
			if err := configLogAdoptUploader(state, caller.SidecarId, self.now()); err != nil {
				return nil, err
			}
			return tip, nil
		}
		err = core.WithNetwork(ctx, sidecar.Id(networkId), func(log *sidecar.ConfigLog) error {
			var verifyErr error
			run, verifyErr = log.VerifyContinuation(adoption.Entries, adoption.Rows, adoption.ConfigPushes)
			return verifyErr
		})
		if err != nil {
			return nil, configLogAdoptRefused(err)
		}
	}
	if err := configLogAdoptUploader(run.State(), caller.SidecarId, self.now()); err != nil {
		return nil, err
	}
	if err := self.writeAdoption(ctx, networkId, run, func(ctx context.Context, pin *bridge.AuthPin, hasDocument bool) error {
		return self.raiseHead(ctx, networkId, pin, hasDocument)
	}); err != nil {
		conflict := &ConfigLogError{}
		if errors.As(err, &conflict) && conflict.Status == http.StatusConflict {
			conflict.Tip = tip
		}
		return nil, err
	}
	adopted := run.Tip()
	self.adoptedCache(ctx, networkId, run, adoption.Entries)
	return adopted, nil
}

// The tip of the log our servers hold, nil where they hold none. Entries without a Genesis, which a write puts last,
// are no log yet but an adoption cut half way: the same run again finishes it, and another one meets its entries.
func (self *ConfigLogSequencer) adoptTip(ctx context.Context, networkId server.Id) (*bridge.AuthPin, error) {
	tip, err := self.Tip(ctx, networkId)
	if err != nil || tip == nil {
		return nil, err
	}
	if _, err := self.Read(ctx, networkId, 0); errors.Is(err, ErrConfigLogGenesisMissing) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return tip, nil
}

// What stands at the end of an adoption's write in place of an append's best effort (ConfigLogSequencer.answered):
// raising the head, whose failure fails the write, so nothing follows a log that no gate knows.
type configLogAdoptionKey struct{}

type configLogAdoptionFinish func(ctx context.Context, pin *bridge.AuthPin, hasDocument bool) error

// Writes a verified run, finish ending it. It goes on after the caller has gone, for at most
// configLogAdoptWriteMaxTime. A failure is a 503 that the same run again finishes, and a store that holds something
// else is 409 config_adopted.
func (self *ConfigLogSequencer) writeAdoption(ctx context.Context, networkId server.Id, run *sidecar.ConfigAdoptedRun, finish configLogAdoptionFinish) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), configLogAdoptWriteMaxTime)
	defer cancel()
	if err := self.Core().WriteRun(context.WithValue(ctx, configLogAdoptionKey{}, finish), sidecar.Id(networkId), run); err != nil {
		if errors.Is(err, sidecar.ErrConfigAdoptDisagrees) || errors.Is(err, sidecar.ErrConfigAdoptNoRun) {
			return &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeAdopted, Err: err}
		}
		return configLogCoreError(err)
	}
	// a run that this process had written already ends without its hook
	return finish(ctx, run.Tip(), configLogHasDocument(run.State()))
}

// The longest one write of a handed-over log takes: it runs on after the caller has gone, so that a lost connection
// leaves a log half written as seldom as it can.
const configLogAdoptWriteMaxTime = 2 * time.Minute

// An upgrade's adoption whose Genesis is the store's and whose run ends at the store's tip: the same adoption again,
// after a kill between its writes or a lost answer, which WriteRun completes once. nil for any other adoption,
// whatever its run: a renewal may carry api's own Genesis beside the entries past api's tip, which verify as no
// handoff alone, so a run that is not a whole handoff is left to the grace's check and VerifyContinuation, never
// refused here.
func (self *ConfigLogSequencer) adoptRetry(ctx context.Context, networkId server.Id, tip *bridge.AuthPin, adoption *ConfigLogAdoption) (*sidecar.ConfigAdoptedRun, error) {
	if len(adoption.Genesis) == 0 || len(adoption.Entries) == 0 {
		return nil, nil
	}
	read, err := self.Read(ctx, networkId, 0)
	if err != nil {
		return nil, &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
	}
	if !bytes.Equal(read.SignedGenesis, adoption.Genesis) {
		return nil, nil
	}
	run, err := self.Core().VerifyConfigHandoff(adoption.Genesis, adoption.Entries, adoption.Rows, adoption.ConfigPushes)
	if err != nil {
		return nil, nil
	}
	if adopted := run.Tip(); adopted.GetVersion() != tip.GetVersion() || !bytes.Equal(adopted.GetChain(), tip.GetChain()) {
		return nil, nil
	}
	return run, nil
}

// The Signed Genesis, naming this network.
func configLogAdoptGenesis(networkId server.Id, signedGenesisBytes []byte) (*bridge.Genesis, error) {
	signedGenesis := &bridge.Signed{}
	if err := proto.Unmarshal(signedGenesisBytes, signedGenesis); err != nil {
		return nil, err
	}
	message, err := sidecar.ParseConfigStatement(bridge.SignedPurposeAuthority, bridge.SignedType_SIGNED_GENESIS, signedGenesis.GetBody())
	if err != nil {
		return nil, err
	}
	genesis, ok := message.(*bridge.Genesis)
	if !ok || !bytes.Equal(genesis.GetNetworkId(), sidecar.Id(networkId).Bytes()) {
		return nil, errors.New("the genesis names another network")
	}
	return genesis, nil
}

// The site loss's uploader rule at the run's tip: an untagged member device, not ephemeral, not read_only, not
// paired, standing and not suspended.
func configLogAdoptUploader(state *sidecar.ConfigState, sidecarId sidecar.Id, now time.Time) error {
	unadmitted := &ConfigLogError{Status: http.StatusForbidden, Code: "config_unadmitted", Err: errors.New("the run does not admit the caller's sidecar as an uploader at its tip")}
	if state == nil {
		return unadmitted
	}
	unadmitted.Tip = state.Pin()
	row := state.SidecarRow(sidecarId)
	if row == nil || row.GetRevokedAt() != 0 || row.GetParkedAt() != 0 || len(row.GetTagIds()) != 0 ||
		len(row.GetMemberId()) == 0 || row.GetEphemeral() {
		return unadmitted
	}
	if row.GetNotAfter() != 0 && row.GetNotAfter() <= now.UnixMilli() {
		return unadmitted
	}
	readOnlyOrPaired := uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY) |
		uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED)
	if row.GetCapabilities()&readOnlyOrPaired != 0 {
		return unadmitted
	}
	if acl, err := state.Acl(); err != nil || acl.Suspended(sidecarId) {
		return unadmitted
	}
	return nil
}

// After a run is written: {acl_}v INCRed and {acl_}e holding the tip's entry, so gates load the adopted log. Best
// effort, as an append's: a lost INCR costs the gates their next reload trigger, which the next append gives.
func (self *ConfigLogSequencer) adoptedCache(ctx context.Context, networkId server.Id, run *sidecar.ConfigAdoptedRun, entries [][]byte) {
	if self.settings.EntryCache == nil || len(entries) == 0 {
		return
	}
	tip := run.Tip()
	base := uint64(0)
	if state := run.State(); state != nil {
		base = state.Base().GetVersion()
	}
	if err := self.settings.EntryCache(ctx, networkId, tip.GetVersion(), base, entries[len(entries)-1]); err != nil {
		glog.Warningf("[config]%s {acl_}v misses the adoption at %d: %v\n", networkId, tip.GetVersion(), err)
	}
}

// The process's issuer adopts.
func AdoptConfigLog(ctx context.Context, networkId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*bridge.AuthPin, error) {
	sequencer, err := CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	return sequencer.Adopt(ctx, networkId, adoption, caller)
}
