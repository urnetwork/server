package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The hosted head reserved at a payment inside grace, or when a store took the log, the one request allowed to
// continue it, and its receipt.
// A retry can finish writing its immutable entries and return the same pin after the hosted log reopens.
type configLogHandback struct {
	id            server.Id
	base          *bridge.AuthPin
	request       []byte
	configVersion uint64
	adopted       *bridge.AuthPin
}

// Whether a fall's grace stands for the network, the statement's argument $1: its log went on at its own store. For a
// network that pays it is a hand-back not recorded yet: a balance written ahead of its window opens with no write, so
// the grace stands until the pass's next run or endPaidFallGrace, whichever is first.
const networkFallGraceSql = `EXISTS (
	SELECT 1 FROM network_quota_state
	WHERE network_id = $1 AND grace_end_time IS NOT NULL
)`

// Whether hand-backs are kept: always where the hosted log's rows are, since one that waits for a hand-back it did not
// need only waits, and one that reopens without it forks.
func configLogHandbackEnabled() bool {
	return server.SidecarMg2Linked()
}

// Records the existing hosted head in the transaction that clears the financial grace. An unfinished hand-back
// keeps its original pin and claim if the network lapses and pays again before finishing it.
func recordConfigLogHandbackInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO network_config_handback (network_id, handback_id, base_version, base_chain)
		SELECT network_id, $2, version, chain FROM network_acl_head WHERE network_id = $1
		ON CONFLICT (network_id) DO UPDATE SET
			handback_id = EXCLUDED.handback_id,
			base_version = EXCLUDED.base_version,
			base_chain = EXCLUDED.base_chain,
			request_sha256 = NULL,
			config_version = NULL,
			adopted_version = NULL,
			adopted_chain = NULL
		WHERE network_config_handback.adopted_version IS NOT NULL
	`, networkId, server.NewId()))
}

// Lets the hosted log of a network whose store is its own devices', Community's or a Pro one's with no compute plan
// (QD-1933), go to the store that takes it, at pin, its tip (§7.9's downgrade row): an Owner's device calls it before
// its store continues the log. The hand-back is recorded there and then, so whenever
// the network pays again, inside a grace or after hosted copies kept on credits, api appends nothing until the log
// comes back past pin (Adopt). The same call answers the same pin.
//
// An append judged before the stop was recorded may still land: its create carries a deadline (AppendPutTimeout), and
// the pin is answered only once every such deadline has passed and the log still ends there. One that ends past it stays
// stopped, at its own end, and is refused with that tip (409 config_tip_moved), so the store reads the entry before it
// asks again, and no entry api answered for is left behind the stop.
//
// The stop is the move home too (setNetworkLogMovedInTx), so it is refused while NetworkLogLocalSettings.MoveHome is off:
// the hosted log stays then, and api goes on with it.
func (self *ConfigLogSequencer) Release(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, callerId sidecar.Id) (*bridge.AuthPin, error) {
	if pin == nil || !configLogHandbackEnabled() || !GetNetworkLogLocalSettings().MoveHome {
		return nil, configLogAdoptRefused(errors.New("no hosted log of this network goes to a store of its own"))
	}
	hasDocument := false
	var letIn []*sidecarLetInSeed
	if err := self.Core().WithNetwork(ctx, sidecar.Id(networkId), func(log *sidecar.ConfigLog) error {
		if log == nil || log.State().Base() == nil || !equalConfigLogHandbackPin(log.Pin(), pin) {
			return configLogAdoptRefused(errors.New("the hosted log does not end at the pin"))
		}
		hasDocument, letIn = configLogHasDocument(log.State()), sidecarLetInSeeds(log.State())
		return configLogHandbackUploader(log.State(), callerId, self.now(), true)
	}); err != nil {
		var refused *ConfigLogError
		if errors.As(err, &refused) {
			return nil, refused
		}
		return nil, configLogHandbackUnavailable(nil, err)
	}
	stopId, err := stopConfigLog(ctx, networkId, pin, server.Id(callerId), hasDocument, letIn)
	if err != nil {
		return nil, err
	}
	if self.settings.Barrier != nil {
		if err := self.settings.Barrier(ctx, "release.recorded", networkId, pin.GetVersion()); err != nil {
			return nil, configLogHandbackUnavailable(pin, err)
		}
	}
	if err := waitConfigLogSettled(ctx, stopId, self.settings.ReleaseSettleTimeout); err != nil {
		return nil, configLogHandbackUnavailable(pin, err)
	}
	var tip *bridge.AuthPin
	if err := self.Core().WithNetwork(ctx, sidecar.Id(networkId), func(log *sidecar.ConfigLog) error {
		if log == nil {
			return errors.New("the hosted log is not read")
		}
		tip, hasDocument, letIn = log.Pin(), configLogHasDocument(log.State()), sidecarLetInSeeds(log.State())
		return nil
	}); err != nil {
		return nil, configLogHandbackUnavailable(pin, err)
	}
	if equalConfigLogHandbackPin(tip, pin) {
		return pin, nil
	}
	if _, err := stopConfigLog(ctx, networkId, tip, server.Id(callerId), hasDocument, letIn); err != nil {
		return nil, err
	}
	return nil, &ConfigLogError{Status: http.StatusConflict, Code: "config_tip_moved", Tip: tip, Err: errors.New("an entry landed as the hosted log stopped")}
}

// Records the hosted log stopped at pin, which the caller verified as its end, and answers the stop's id, whose time is
// when api first stopped it. A stop that waits already stays, whatever the network paid since, and is moved up to pin
// where an entry landed past it. A hand-back begun and never finished ends here: its request can no longer be taken.
// letIn are the devices that stand in the log at pin, which api can't ask from here on (sidecar_let_in_model.go).
//
// takerId is the device that takes the storage home, and our servers write it as the one that has it in the same transaction
// (network_client_remove_signed_storage.go): a stop that waits already is another device's no more, while the one that has
// the storage stands (409 storage_taken).
func stopConfigLog(ctx context.Context, networkId server.Id, pin *bridge.AuthPin, takerId server.Id, hasDocument bool, letIn []*sidecarLetInSeed) (stopId server.Id, returnErr error) {
	var paid, stopped, taken bool
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			paid, stopped, taken = false, false, false
			present := lockStorageHolderInTx(ctx, tx, networkId)
			lockedSidecarIds := []server.Id{takerId}
			if present != nil {
				lockedSidecarIds = append(lockedSidecarIds, present.sidecarId)
			}
			_, active := lockRemoveClientSignedIdentitiesInTx(ctx, tx, networkId, lockedSidecarIds)
			head, err := lockNetworkAclHeadInTx(ctx, tx, networkId)
			server.Raise(err)
			if head == nil || pin.GetVersion() < head.Version || pin.GetVersion() == head.Version && !bytes.Equal(pin.GetChain(), head.Chain) {
				return
			}
			var version int64
			var chain []byte
			waits := false
			err = tx.QueryRow(ctx, `
				SELECT handback_id, base_version, base_chain, adopted_version IS NULL AND request_sha256 IS NULL
				FROM network_config_handback WHERE network_id = $1
			`, networkId).Scan(&stopId, &version, &chain, &waits)
			if !errors.Is(err, pgx.ErrNoRows) {
				server.Raise(err)
			}
			if waits && (int64(pin.GetVersion()) < version || int64(pin.GetVersion()) == version && !bytes.Equal(pin.GetChain(), chain)) {
				return
			}
			if !waits {
				if networkStorageHostedInTx(ctx, tx, networkId) {
					paid = true
					return
				}
				stopId = server.NewId()
				// our servers had it, whoever did before them
				present = nil
			}
			if moveStorageHolderInTx(ctx, tx, networkId, present, active, nil, takerId, nil) != nil {
				taken = true
				return
			}
			// the head follows an append best effort, and no later append catches it up now
			if head.Version < pin.GetVersion() {
				_, err := AdvanceNetworkAclHeadInTx(ctx, tx, networkId, pin.GetVersion(), pin.GetChain(), hasDocument)
				server.Raise(err)
			}
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_config_handback (network_id, handback_id, base_version, base_chain)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (network_id) DO UPDATE SET
					handback_id = EXCLUDED.handback_id,
					base_version = EXCLUDED.base_version,
					base_chain = EXCLUDED.base_chain,
					request_sha256 = NULL,
					config_version = NULL,
					adopted_version = NULL,
					adopted_chain = NULL
			`, networkId, stopId, int64(pin.GetVersion()), pin.GetChain()))
			setNetworkLogMovedInTx(ctx, tx, networkId, server.NowUtc())
			if !waits || version < int64(pin.GetVersion()) {
				// asked again at the same end, the devices may have said more since
				seedSidecarLetInsInTx(ctx, tx, networkId, letIn, pin.GetVersion(), server.NowUtc())
			}
			stopped = true
		})
	}, func(err error) { returnErr = err })
	switch {
	case returnErr != nil:
		return server.Id{}, configLogHandbackUnavailable(pin, returnErr)
	case taken:
		return server.Id{}, &ConfigLogError{Status: http.StatusConflict, Code: RemoveClientSignedCodeStorageTaken, Tip: pin, Err: errors.New("another device took the network's storage home")}
	case paid:
		return server.Id{}, &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeAdopted, Tip: pin, Err: errors.New("the network's plan keeps its log here")}
	case !stopped:
		return server.Id{}, configLogAdoptRefused(errors.New("the hosted log does not end at the pin"))
	}
	return stopId, nil
}

// ctx for one create of an entry, which the store takes within timeout from now or not at all. The deadline is the
// store's, so real time and never a schedule's clock.
func configLogPutContext(ctx context.Context, timeout time.Duration) context.Context {
	if timeout <= 0 {
		return ctx
	}
	return sidecar.WithBlobDeadline(ctx, time.Now().Add(timeout))
}

// Waits until timeout has passed since the stop was recorded, which its id tells (an id's first 48 bits are its wall
// time in ms), and never longer than timeout: a retry of a release cut short waits only for the rest.
func waitConfigLogSettled(ctx context.Context, stopId server.Id, timeout time.Duration) error {
	recorded := time.UnixMilli(int64(binary.BigEndian.Uint64(append([]byte{0, 0}, stopId[:6]...))))
	left := min(time.Until(recorded.Add(timeout)), timeout)
	if left <= 0 {
		return nil
	}
	timer := time.NewTimer(left)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// The network's hand-back, nil with none. Where a paid network still stands in a fall's grace the grace is ended first,
// which records the one that is due: without it api would take an entry after its stale copy of a log that went on at
// the network's own store, and no continuation could follow it.
func readConfigLogHandback(ctx context.Context, networkId server.Id) (handback *configLogHandback, returnErr error) {
	if !configLogHandbackEnabled() {
		return nil, nil
	}
	server.HandleError(func() {
		var inFallGrace bool
		handback, inFallGrace = loadConfigLogHandback(ctx, networkId)
		if inFallGrace && (handback == nil || handback.adopted != nil) && endPaidFallGrace(ctx, networkId) {
			handback, _ = loadConfigLogHandback(ctx, networkId)
		}
	}, func(err error) { returnErr = err })
	return
}

// The network's hand-back as its row has it, and whether a fall's grace stands (networkFallGraceSql).
func loadConfigLogHandback(ctx context.Context, networkId server.Id) (handback *configLogHandback, inFallGrace bool) {
	server.Db(ctx, func(conn server.PgConn) {
		handback, inFallGrace = nil, false
		server.Raise(conn.QueryRow(ctx, `SELECT `+networkFallGraceSql, networkId).Scan(&inFallGrace))
		row := &configLogHandback{}
		var baseVersion int64
		var configVersion, adoptedVersion *int64
		var baseChain, adoptedChain []byte
		err := conn.QueryRow(ctx, `
			SELECT handback_id, base_version, base_chain, request_sha256, config_version, adopted_version, adopted_chain
			FROM network_config_handback WHERE network_id = $1
		`, networkId).Scan(&row.id, &baseVersion, &baseChain, &row.request, &configVersion, &adoptedVersion, &adoptedChain)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		row.base = &bridge.AuthPin{Version: uint64(baseVersion), Chain: baseChain}
		if configVersion != nil {
			row.configVersion = uint64(*configVersion)
		}
		if adoptedVersion != nil {
			row.adopted = &bridge.AuthPin{Version: uint64(*adoptedVersion), Chain: adoptedChain}
		}
		handback = row
	})
	return
}

// Ends the grace of a network that pays, as its payment's transaction ends one (endPaidNetworkDowngradeGraceInTx), and
// answers whether it did. A free network's stands, with no lock taken. The grace pass, which would do the same within
// the hour, writes the same row, so one of them records the hand-back.
func endPaidFallGrace(ctx context.Context, networkId server.Id) (ended bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		_, ended = clearPaidNetworkDowngradeGraceInTx(ctx, tx, networkId)
	})
	return
}

func configLogHandbackAppendCheck(ctx context.Context, networkId server.Id) error {
	handback, err := readConfigLogHandback(ctx, networkId)
	if err != nil {
		return configLogHandbackUnavailable(nil, err)
	}
	if handback != nil && handback.adopted == nil {
		return NewConfigLogLocalStoreError("the hosted log awaits its renewal hand-back")
	}
	return nil
}

// Claims a verified request before any write to the blob store. A concurrent matching retry may already have
// completed it. A different receipt or request cannot claim the same hand-back.
func claimConfigLogHandback(ctx context.Context, networkId server.Id, id server.Id, request []byte, configVersion uint64) (claimed bool, adopted *bridge.AuthPin, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			claimed, adopted = false, nil
			// by the plan: the network keeps its own storage until this very log is here
			if networkPlanLeavesLogAtHomeWithQuery(ctx, tx, networkId) {
				return
			}
			var version *int64
			var chain []byte
			err := tx.QueryRow(ctx, `
				UPDATE network_config_handback SET request_sha256 = $3, config_version = $4
				WHERE network_id = $1 AND handback_id = $2
					AND (request_sha256 IS NULL OR (request_sha256 = $3 AND config_version = $4))
				RETURNING adopted_version, adopted_chain
			`, networkId, id, request, int64(configVersion)).Scan(&version, &chain)
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			server.Raise(err)
			claimed = true
			if version != nil {
				adopted = &bridge.AuthPin{Version: uint64(*version), Chain: chain}
			}
		}, server.TxReadCommitted)
	}, func(err error) { returnErr = err })
	return
}

// Reopens hosted writes when the adopted pin is published as the ACL head. The pending receipt survives failures
// before publication, so the same request can finish after a restart.
func finishConfigLogHandback(ctx context.Context, networkId server.Id, id server.Id, request []byte, pin *bridge.AuthPin, hasDocument bool) (finished bool, returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			finished = false
			if networkPlanLeavesLogAtHomeWithQuery(ctx, tx, networkId) {
				return
			}
			var exists bool
			err := tx.QueryRow(ctx, `
				SELECT true FROM network_config_handback
				WHERE network_id = $1 AND handback_id = $2 AND request_sha256 = $3 AND adopted_version IS NULL
				FOR UPDATE
			`, networkId, id, request).Scan(&exists)
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			server.Raise(err)
			_, err = AdvanceNetworkAclHeadInTx(ctx, tx, networkId, pin.GetVersion(), pin.GetChain(), hasDocument)
			server.Raise(err)
			forgetNetworkLogMovedInTx(ctx, tx, networkId)
			tag := server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_config_handback AS handback SET adopted_version = $4, adopted_chain = $5
				FROM network_acl_head AS head
				WHERE handback.network_id = $1 AND handback.handback_id = $2 AND handback.request_sha256 = $3
					AND handback.adopted_version IS NULL
					AND head.network_id = handback.network_id AND head.version = $4 AND head.chain = $5
			`, networkId, id, request, int64(pin.GetVersion()), pin.GetChain()))
			finished = tag.RowsAffected() == 1
		}, server.TxReadCommitted)
		// again now that it committed: the device that brought the log asks where its storage is at once
		networkDowngradeGraceSnapshotLocal.forget(networkId)
	}, func(err error) { returnErr = err })
	return
}

func configLogHandbackDigest(adoption *ConfigLogAdoption) []byte {
	hash := sha256.New()
	hash.Write([]byte("urnetwork-sidecar-v1/config-log-handback\x00"))
	write := func(value []byte) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(value)))
		hash.Write(size[:])
		hash.Write(value)
	}
	var position [8]byte
	binary.BigEndian.PutUint64(position[:], adoption.Pin.GetVersion())
	hash.Write(position[:])
	write(adoption.Pin.GetChain())
	write(adoption.Genesis)
	for _, list := range [][][]byte{adoption.Entries, adoption.Rows, adoption.ConfigPushes} {
		binary.BigEndian.PutUint64(position[:], uint64(len(list)))
		hash.Write(position[:])
		for _, value := range list {
			write(value)
		}
	}
	return hash.Sum(nil)
}

func equalConfigLogHandbackPin(a, b *bridge.AuthPin) bool {
	return a != nil && b != nil && a.GetVersion() == b.GetVersion() && bytes.Equal(a.GetChain(), b.GetChain())
}

func configLogHandbackConflict(tip *bridge.AuthPin, text string) error {
	return &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeAdopted, Tip: tip, Err: errors.New(text)}
}

func configLogHandbackUnavailable(tip *bridge.AuthPin, err error) error {
	return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Tip: tip, Err: err}
}

func configLogHandbackUploader(state *sidecar.ConfigState, callerId sidecar.Id, now time.Time, empty bool) error {
	if err := configLogAdoptUploader(state, callerId, now); err != nil {
		return err
	}
	if empty {
		memberId, err := sidecar.IdFromBytes(state.SidecarRow(callerId).GetMemberId())
		if err != nil || state.Member(memberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
			return configLogAdoptRefused(errors.New("an Owner device must authorize an empty hand-back"))
		}
	}
	return nil
}

// A new continuation starts at the exact hosted head. A claimed retry can start from its already-written prefix,
// whose entry at the current verified tip must match the requested chain even if a fold retired its older pins.
func configLogHandbackSuffix(log *sidecar.ConfigLog, handback *configLogHandback, adoption *ConfigLogAdoption) (entries, configPushes [][]byte, returnErr error) {
	tip := log.Pin()
	if handback.request == nil {
		if !equalConfigLogHandbackPin(tip, handback.base) {
			return nil, nil, configLogAdoptRefused(errors.New("api's log no longer stands at the frozen pin"))
		}
		return adoption.Entries, adoption.ConfigPushes, nil
	}
	if tip.GetVersion() < handback.base.GetVersion() {
		return nil, nil, configLogAdoptRefused(errors.New("api's log is behind the frozen pin"))
	}
	written := tip.GetVersion() - handback.base.GetVersion()
	if written > uint64(len(adoption.Entries)) {
		return nil, nil, configLogAdoptRefused(errors.New("api's log advanced past the continuation"))
	}
	if written == 0 {
		if !equalConfigLogHandbackPin(tip, handback.base) {
			return nil, nil, configLogAdoptRefused(errors.New("api's log does not match the frozen pin"))
		}
	} else {
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(adoption.Entries[written-1], entry); err != nil {
			return nil, nil, configLogAdoptRefused(err)
		}
		chain, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
		if err != nil || entry.GetN() != tip.GetVersion() || !bytes.Equal(chain[:], tip.GetChain()) {
			return nil, nil, configLogAdoptRefused(errors.New("api's log does not match the verified continuation"))
		}
	}
	currentConfigVersion := log.State().Base().GetConfigVersion()
	if currentConfigVersion > handback.configVersion || handback.configVersion-currentConfigVersion > uint64(len(adoption.ConfigPushes)) {
		return nil, nil, configLogAdoptRefused(errors.New("api's config head does not match the verified continuation"))
	}
	remainingPushes := handback.configVersion - currentConfigVersion
	return adoption.Entries[written:], adoption.ConfigPushes[uint64(len(adoption.ConfigPushes))-remainingPushes:], nil
}

func (self *ConfigLogSequencer) adoptConfigLogHandback(ctx context.Context, networkId server.Id, handback *configLogHandback, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*bridge.AuthPin, error) {
	request := configLogHandbackDigest(adoption)
	if handback.request != nil && !bytes.Equal(handback.request, request) {
		return nil, configLogHandbackConflict(handback.base, "another request owns the renewal hand-back")
	}
	core := self.Core()
	empty := len(adoption.Entries) == 0
	if handback.adopted != nil {
		state, err := core.State(ctx, sidecar.Id(networkId))
		if err != nil {
			return nil, configLogHandbackUnavailable(handback.adopted, err)
		}
		if err := configLogHandbackUploader(state, caller.SidecarId, self.now(), empty); err != nil {
			return nil, err
		}
		return handback.adopted, nil
	}
	if adoption.Pin != nil && !equalConfigLogHandbackPin(adoption.Pin, handback.base) {
		return nil, configLogAdoptRefused(errors.New("the hand-back names a different hosted pin"))
	}

	verifyCore := core
	if handback.request != nil && self.control == nil {
		// A failed write can leave this process's sequencer checkpoint waiting for the same
		// run. Read the stored prefix with a fresh verifier and finish on the original core.
		verifyCore = core.Unread()
	}
	var run *sidecar.ConfigAdoptedRun
	var state *sidecar.ConfigState
	pin := handback.base
	err := verifyCore.WithNetwork(ctx, sidecar.Id(networkId), func(log *sidecar.ConfigLog) error {
		if log == nil || log.State().Base() == nil {
			return configLogAdoptRefused(errors.New("api's log does not have a verified base"))
		}
		if empty {
			if adoption.Pin == nil || !equalConfigLogHandbackPin(log.Pin(), handback.base) ||
				len(adoption.Genesis) != 0 || len(adoption.Rows) != 0 || len(adoption.ConfigPushes) != 0 {
				return configLogAdoptRefused(errors.New("an empty hand-back carries only the Owner's verified pin at the hosted head"))
			}
			state = log.State()
			return configLogHandbackUploader(state, caller.SidecarId, self.now(), true)
		}
		first := &bridge.AuthEntry{}
		if proto.Unmarshal(adoption.Entries[0], first) != nil ||
			first.GetN() != handback.base.GetVersion()+1 || !bytes.Equal(first.GetPrevChain(), handback.base.GetChain()) {
			return configLogAdoptRefused(errors.New("the continuation must start at the frozen pin"))
		}
		entries, configPushes, err := configLogHandbackSuffix(log, handback, adoption)
		if err != nil {
			return err
		}
		run, err = log.VerifyContinuation(entries, adoption.Rows, configPushes)
		if err != nil {
			return configLogAdoptRefused(err)
		}
		pin = run.Tip()
		state = run.State()
		if pin.GetVersion() != handback.base.GetVersion()+uint64(len(adoption.Entries)) {
			return configLogAdoptRefused(errors.New("the continuation ends before api's current log position"))
		}
		return configLogHandbackUploader(state, caller.SidecarId, self.now(), false)
	})
	if err != nil {
		var refused *ConfigLogError
		if errors.As(err, &refused) {
			return nil, refused
		}
		return nil, configLogHandbackUnavailable(handback.base, err)
	}
	if len(adoption.Genesis) != 0 {
		read, err := verifyCore.Read(ctx, sidecar.Id(networkId), 0)
		if err != nil {
			return nil, configLogHandbackUnavailable(handback.base, err)
		}
		if !bytes.Equal(read.SignedGenesis, adoption.Genesis) {
			return nil, configLogAdoptRefused(errors.New("a renewal returns api's own log"))
		}
	}
	claimed, adopted, err := claimConfigLogHandback(ctx, networkId, handback.id, request, state.Base().GetConfigVersion())
	if err != nil {
		return nil, configLogHandbackUnavailable(handback.base, err)
	}
	if !claimed {
		return nil, configLogHandbackConflict(handback.base, "the renewal hand-back changed before it was claimed")
	}
	if adopted != nil {
		return adopted, nil
	}
	if run != nil {
		if err := core.WriteRun(ctx, sidecar.Id(networkId), run); err != nil {
			if errors.Is(err, sidecar.ErrConfigAdoptDisagrees) || errors.Is(err, sidecar.ErrConfigAdoptNoRun) {
				return nil, &ConfigLogError{Status: http.StatusConflict, Code: ConfigLogCodeAdopted, Tip: handback.base, Err: err}
			}
			return nil, configLogCoreError(err)
		}
	}
	acl, err := state.Acl()
	if err != nil {
		return nil, configLogHandbackUnavailable(pin, err)
	}
	finished, err := finishConfigLogHandback(ctx, networkId, handback.id, request, pin, acl.HasDocument())
	if err != nil {
		return nil, configLogHandbackUnavailable(pin, err)
	}
	if finished {
		if run != nil {
			self.adoptedCache(ctx, networkId, run, adoption.Entries)
		}
		return pin, nil
	}
	current, err := readConfigLogHandback(ctx, networkId)
	if err == nil && current != nil && current.id == handback.id && equalConfigLogHandbackPin(current.adopted, pin) {
		return pin, nil
	}
	if err == nil {
		err = errors.New("the adopted tip is waiting for its hosted head")
	}
	return nil, configLogHandbackUnavailable(pin, err)
}
