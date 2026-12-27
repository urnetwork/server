package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// §17.9's cross-network shares as api holds them (§17.16, §2.8 api-9):
// network_bridge_share, one row per share. The sharing network X files the row
// with its targets table at its invite, and the invited network Y binds itself
// at accept with its alias table and the accept status. Both tables are sealed
// under K, which the invite code derives and the server, holding only the code's
// hash, cannot, so the row holds no prefix, address or key in the clear (I-2):
// api stores, versions and serves bytes. A sidecar of either network reads both
// tables. The invited network replaces its own at a higher version only, so a
// replay of an older table is refused. The sharing network replaces nothing: what
// the invited side looked at and accepted is what the share stays (§17.9: "A
// target table never changes: other targets are another share").
//
// POST /acl/invite and POST /acl/accept-invite are ACL-M6-03's, and their
// handlers call CreateNetworkBridgeShareInTx and AcceptNetworkBridgeShareInTx in
// their own transactions. A share's end removes its row: either network's act,
// DELETE /network/bridge/share/<share_id> (network_bridge_share_end.go), after which
// nothing at api binds the two and neither takes the share up again. A
// network's deletion removes every row naming it on either side. The table belongs to MG6 (server.SidecarMg6Linked): with it
// unlinked, every function here refuses and touches nothing.
//
// An outbound share is X's: §21.7 gives a network on probation or restricted
// none (C-20). That standing is ABUSE's to read (model.AbuseStandingLimits), so
// X's filing asks a check that refuses until ABUSE installs it
// (SetNetworkBridgeShareOutboundCheck): a share fails closed rather than
// skipping §21.7.

// network_bridge_share.accept_status (§17.9's status row).
type NetworkBridgeShareAcceptStatus string

const (
	NetworkBridgeShareAcceptStatusActive          NetworkBridgeShareAcceptStatus = "active"
	NetworkBridgeShareAcceptStatusRefusedTooLarge NetworkBridgeShareAcceptStatus = "refused_too_large"
	NetworkBridgeShareAcceptStatusRefusedNoSpace  NetworkBridgeShareAcceptStatus = "refused_no_space"
)

// Whether the status is one §17.9 names.
func (self NetworkBridgeShareAcceptStatus) valid() bool {
	switch self {
	case NetworkBridgeShareAcceptStatusActive,
		NetworkBridgeShareAcceptStatusRefusedTooLarge,
		NetworkBridgeShareAcceptStatusRefusedNoSpace:
		return true
	default:
		return false
	}
}

// Tunables of the share rows.
type NetworkBridgeShareSettings struct {
	// The largest sealed table either side stores: §17.9's targets and aliases,
	// each padded to a multiple of 256 B, with room for a share of many hosts.
	TableMaxByteCount int
	// How long DELETE and the list wait for a network's verified state to load.
	StateLoadWait time.Duration
	// The most shares GET /network/bridge/shares answers, and the most granted
	// hosts of one sharing network in it.
	ListMaxCount    int
	GrantedMaxCount int
	// How long an invite or an accept waits for X's standing while it is still
	// being read, and how often it asks again.
	StandingWaitTimeout  time.Duration
	StandingPollInterval time.Duration
}

func DefaultNetworkBridgeShareSettings() *NetworkBridgeShareSettings {
	return &NetworkBridgeShareSettings{
		TableMaxByteCount:    256 * 1024,
		StateLoadWait:        2 * time.Second,
		ListMaxCount:         1000,
		GrantedMaxCount:      1000,
		StandingWaitTimeout:  5 * time.Second,
		StandingPollInterval: 50 * time.Millisecond,
	}
}

var (
	// MG6 is not linked: no share table exists yet.
	ErrNetworkBridgeShareUnavailable = errors.New("Bridge shares are not available yet.")
	// No such share, or none the caller's network is a side of.
	ErrNetworkBridgeShareNotFound = errors.New("No such bridge share.")
	// A table at or below the version already stored, a replay included.
	ErrNetworkBridgeShareVersion = errors.New("A bridge share table's version must rise.")
	// An empty or oversized table, a version below 1, an unknown status, a
	// second accept, or a network accepting its own share.
	ErrNetworkBridgeShareInvalid = errors.New("Invalid bridge share.")
	// The sharing network's write to a share it filed already.
	ErrNetworkBridgeShareTargetsFixed = errors.New("A share's targets never change. Share again to share something else.")
	// §21.7: the sharing network's standing gives it no outbound share, or its
	// standing could not be read.
	ErrNetworkBridgeShareOutboundRefused = errors.New("This network may not share outbound.")
)

// Whether a network may share outbound now, by its §21.7 standing. Safe for
// concurrent use.
type NetworkBridgeShareOutboundCheck func(ctx context.Context, networkId server.Id) (allowed bool, err error)

// The two readings of one standing that a process installs together.
type networkBridgeShareOutboundChecks struct {
	// for a caller that holds a transaction: from memory alone, unknown for a
	// network the process has not read
	inTx NetworkBridgeShareOutboundCheck
	// for every other caller: reads a network the memory cannot answer for
	loaded NetworkBridgeShareOutboundCheck
}

var networkBridgeShareOutboundCheckLock sync.Mutex
var networkBridgeShareOutboundCheck networkBridgeShareOutboundChecks

// Installs the standing check X's filings ask, which ABUSE supplies from
// model.AbuseStandingLimits. Until one is installed every outbound filing is
// refused.
func SetNetworkBridgeShareOutboundCheck(check NetworkBridgeShareOutboundCheck) {
	setNetworkBridgeShareOutboundChecks(networkBridgeShareOutboundChecks{inTx: check, loaded: check})
}

// Installs both readings and answers the ones before.
func setNetworkBridgeShareOutboundChecks(checks networkBridgeShareOutboundChecks) (previous networkBridgeShareOutboundChecks) {
	networkBridgeShareOutboundCheckLock.Lock()
	defer networkBridgeShareOutboundCheckLock.Unlock()
	previous = networkBridgeShareOutboundCheck
	networkBridgeShareOutboundCheck = checks
	return
}

// Installs a check for a test and returns what restores the one before.
func Testing_SetNetworkBridgeShareOutboundCheck(check NetworkBridgeShareOutboundCheck) func() {
	previous := setNetworkBridgeShareOutboundChecks(networkBridgeShareOutboundChecks{inTx: check, loaded: check})
	return func() {
		setNetworkBridgeShareOutboundChecks(previous)
	}
}

// Installs the standing of gate as the check, and answers what puts the one
// before back. A caller with no transaction reads a network the gate has not
// cached, so the first invite, look, claim or contract about a network a process
// has not met is judged by its standing and not refused for being the first.
func installNetworkBridgeShareStanding(gate *NetworkAbuseGate, settings *AbuseSettings) (restore func()) {
	checkOf := func(standingOf func(networkId connect.Id) (sidecar.AbuseStanding, bool)) NetworkBridgeShareOutboundCheck {
		return func(ctx context.Context, networkId server.Id) (bool, error) {
			standing, ok := standingOf(connect.Id(networkId))
			if !ok {
				return false, ErrAbuseStandingUnknown
			}
			return AbuseStandingLimits(standing, settings).OutboundShares, nil
		}
	}
	previous := setNetworkBridgeShareOutboundChecks(networkBridgeShareOutboundChecks{
		inTx:   checkOf(gate.Standing),
		loaded: checkOf(gate.StandingLoaded),
	})
	return func() {
		setNetworkBridgeShareOutboundChecks(previous)
	}
}

// ErrNetworkBridgeShareOutboundRefused unless the installed check allows
// networkId to share outbound. Not for a caller that holds a transaction.
func checkNetworkBridgeShareOutbound(ctx context.Context, networkId server.Id) error {
	networkBridgeShareOutboundCheckLock.Lock()
	check := networkBridgeShareOutboundCheck.loaded
	networkBridgeShareOutboundCheckLock.Unlock()
	return networkBridgeShareOutboundError(ctx, check, networkId)
}

// checkNetworkBridgeShareOutbound for a caller that holds a transaction, and so
// opens no second connection: the memory's answer, which the check before the
// transaction has just filled.
func checkNetworkBridgeShareOutboundInTx(ctx context.Context, networkId server.Id) error {
	networkBridgeShareOutboundCheckLock.Lock()
	check := networkBridgeShareOutboundCheck.inTx
	networkBridgeShareOutboundCheckLock.Unlock()
	return networkBridgeShareOutboundError(ctx, check, networkId)
}

func networkBridgeShareOutboundError(ctx context.Context, check NetworkBridgeShareOutboundCheck, networkId server.Id) error {
	if check == nil {
		return ErrNetworkBridgeShareOutboundRefused
	}
	allowed, err := check(ctx, networkId)
	switch {
	case errors.Is(err, ErrAbuseStandingUnknown):
		return errors.Join(ErrNetworkBridgeShareOutboundRefused, err)
	case err != nil || !allowed:
		return ErrNetworkBridgeShareOutboundRefused
	}
	return nil
}

// checkNetworkBridgeShareOutbound ahead of a filing's transaction. The standing
// is answered from memory, and a network's first filing at an api process finds
// it still being read: that filing waits for it, so a network in good standing
// is never told that it may not share. One still unknown at the end is refused.
func awaitNetworkBridgeShareOutbound(ctx context.Context, networkId server.Id, settings *NetworkBridgeShareSettings) error {
	waitCtx, cancel := context.WithTimeout(ctx, settings.StandingWaitTimeout)
	defer cancel()
	for {
		err := checkNetworkBridgeShareOutbound(ctx, networkId)
		if !errors.Is(err, ErrAbuseStandingUnknown) {
			return err
		}
		select {
		case <-waitCtx.Done():
			return err
		case <-time.After(settings.StandingPollInterval):
		}
	}
}

// One share's row.
type NetworkBridgeShare struct {
	ShareId server.Id
	// X: the network whose targets are shared.
	NetworkId server.Id
	// Y, once it accepts; nil before.
	InvitedNetworkId *server.Id
	// X's targets, sealed under K.
	TargetTable        []byte
	TargetTableVersion int64
	// Y's aliases, sealed under K; nil before Y accepts.
	AliasTable        []byte
	AliasTableVersion int64
	// Empty before Y accepts.
	AcceptStatus NetworkBridgeShareAcceptStatus
}

// A sealed table and its version as a side files them.
func checkNetworkBridgeShareTable(table []byte, version int64) error {
	if len(table) == 0 || DefaultNetworkBridgeShareSettings().TableMaxByteCount < len(table) || version < 1 {
		return ErrNetworkBridgeShareInvalid
	}
	return nil
}

// X's invite (ACL-M6-03's POST /acl/invite), in its transaction: the share's row
// with X's sealed targets table at version. A share id that exists is refused.
func CreateNetworkBridgeShareInTx(
	ctx context.Context,
	tx server.PgTx,
	shareId server.Id,
	networkId server.Id,
	targetTable []byte,
	version int64,
) error {
	if !server.SidecarMg6Linked() {
		return ErrNetworkBridgeShareUnavailable
	}
	if err := checkNetworkBridgeShareTable(targetTable, version); err != nil {
		return err
	}
	if err := checkNetworkBridgeShareOutboundInTx(ctx, networkId); err != nil {
		return err
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_bridge_share (
				share_id,
				network_id,
				target_table,
				target_table_version
			)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (share_id) DO NOTHING
		`,
		shareId,
		networkId,
		targetTable,
		version,
	))
	if tag.RowsAffected() != 1 {
		return ErrNetworkBridgeShareInvalid
	}
	return nil
}

// Y's accept (ACL-M6-03's POST /acl/accept-invite), in its transaction: binds
// invitedNetworkId once, with Y's sealed alias table at version and the accept
// status §17.9's preflight reached. A share already accepted, or X accepting its
// own, is refused.
func AcceptNetworkBridgeShareInTx(
	ctx context.Context,
	tx server.PgTx,
	shareId server.Id,
	invitedNetworkId server.Id,
	aliasTable []byte,
	version int64,
	status NetworkBridgeShareAcceptStatus,
) error {
	if !server.SidecarMg6Linked() {
		return ErrNetworkBridgeShareUnavailable
	}
	if err := checkNetworkBridgeShareTable(aliasTable, version); err != nil {
		return err
	}
	if !status.valid() {
		return ErrNetworkBridgeShareInvalid
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_bridge_share
			SET
				invited_network_id = $2,
				alias_table = $3,
				alias_table_version = $4,
				accept_status = $5
			WHERE
				share_id = $1 AND
				invited_network_id IS NULL AND
				network_id <> $2
		`,
		shareId,
		invitedNetworkId,
		aliasTable,
		version,
		string(status),
	))
	if tag.RowsAffected() != 1 {
		return ErrNetworkBridgeShareInvalid
	}
	return nil
}

// The share's row, or ErrNetworkBridgeShareNotFound.
func GetNetworkBridgeShare(ctx context.Context, shareId server.Id) (*NetworkBridgeShare, error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrNetworkBridgeShareUnavailable
	}
	var share *NetworkBridgeShare
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					share_id,
					network_id,
					invited_network_id,
					target_table,
					target_table_version,
					alias_table,
					alias_table_version,
					accept_status
				FROM network_bridge_share
				WHERE share_id = $1
			`,
			shareId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				share = &NetworkBridgeShare{}
				var acceptStatus *string
				server.Raise(result.Scan(
					&share.ShareId,
					&share.NetworkId,
					&share.InvitedNetworkId,
					&share.TargetTable,
					&share.TargetTableVersion,
					&share.AliasTable,
					&share.AliasTableVersion,
					&acceptStatus,
				))
				if acceptStatus != nil {
					share.AcceptStatus = NetworkBridgeShareAcceptStatus(*acceptStatus)
				}
			}
		})
	})
	if share == nil {
		return nil, ErrNetworkBridgeShareNotFound
	}
	return share, nil
}

// Replaces Y's aliases at a version above the stored one, with a new accept
// status or none; X's targets are untouched. X, the sharing side, is refused with
// ErrNetworkBridgeShareTargetsFixed whatever it sends: its targets are what Y
// accepted. A network that is neither side gets ErrNetworkBridgeShareNotFound, so
// the share's existence is not shown to it.
func PutNetworkBridgeShare(
	ctx context.Context,
	shareId server.Id,
	callerNetworkId server.Id,
	table []byte,
	version int64,
	status NetworkBridgeShareAcceptStatus,
) error {
	if !server.SidecarMg6Linked() {
		return ErrNetworkBridgeShareUnavailable
	}
	if err := checkNetworkBridgeShareTable(table, version); err != nil {
		return err
	}
	if status != "" && !status.valid() {
		return ErrNetworkBridgeShareInvalid
	}
	share, err := getNetworkBridgeShareForNetwork(ctx, shareId, callerNetworkId)
	if err != nil {
		return err
	}
	if share.NetworkId == callerNetworkId {
		return ErrNetworkBridgeShareTargetsFixed
	}
	var statusValue *string
	if status != "" {
		value := string(status)
		statusValue = &value
	}
	var replaced bool
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_bridge_share
				SET
					alias_table = $3,
					alias_table_version = $4,
					accept_status = COALESCE($5, accept_status)
				WHERE
					share_id = $1 AND
					invited_network_id = $2 AND
					alias_table_version < $4
			`,
			shareId,
			callerNetworkId,
			table,
			version,
			statusValue,
		))
		replaced = tag.RowsAffected() == 1
	})
	if !replaced {
		return ErrNetworkBridgeShareVersion
	}
	return nil
}

// A share's revocation: removes its row. Reports whether there was one.
func RemoveNetworkBridgeShare(ctx context.Context, shareId server.Id) (removed bool) {
	if !server.SidecarMg6Linked() {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		removed = RemoveNetworkBridgeShareInTx(ctx, tx, shareId)
	})
	return
}

// RemoveNetworkBridgeShare in the caller's transaction, as a revocation's
// handler runs it beside the grant it revokes.
func RemoveNetworkBridgeShareInTx(ctx context.Context, tx server.PgTx, shareId server.Id) bool {
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_bridge_share
			WHERE share_id = $1
		`,
		shareId,
	))
	return tag.RowsAffected() == 1
}

// Whether an active share of sharingNetworkId's binds invitedNetworkId: what the
// contract gate asks of a dial from the invited network where api holds no
// policy of one of the two (§8.10's Community paragraph). A refused accept, an
// invite and a share the other way bind nothing.
func NetworkBridgeShareBinds(ctx context.Context, sharingNetworkId server.Id, invitedNetworkId server.Id) bool {
	if !server.SidecarMg6Linked() {
		return false
	}
	binds := false
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT EXISTS (
					SELECT 1
					FROM network_bridge_share
					WHERE
						network_id = $1 AND
						invited_network_id = $2 AND
						accept_status = $3
				)
			`,
			sharingNetworkId,
			invitedNetworkId,
			string(NetworkBridgeShareAcceptStatusActive),
		).Scan(&binds))
	})
	return binds
}

// Removes every share naming networkId on either side, in the network's
// deletion transaction.
func removeNetworkBridgeSharesInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_bridge_share
			WHERE network_id = $1 OR invited_network_id = $1
		`,
		networkId,
	))
}

// GET and PUT /network/bridge/share/<share_id>'s answer: both tables, base64 in
// JSON, as stored, and what the two networks are called.
type NetworkBridgeShareResult struct {
	ShareId            server.Id                      `json:"share_id"`
	NetworkId          server.Id                      `json:"network_id"`
	NetworkName        string                         `json:"network_name"`
	InvitedNetworkId   *server.Id                     `json:"invited_network_id,omitempty"`
	InvitedNetworkName string                         `json:"invited_network_name,omitempty"`
	TargetTable        []byte                         `json:"target_table"`
	TargetTableVersion int64                          `json:"target_table_version"`
	AliasTable         []byte                         `json:"alias_table,omitempty"`
	AliasTableVersion  int64                          `json:"alias_table_version"`
	AcceptStatus       NetworkBridgeShareAcceptStatus `json:"accept_status,omitempty"`
}

// PUT /network/bridge/share/<share_id>'s body: the invited side's sealed table
// and its version, and a new accept status or none.
type PutNetworkBridgeShareArgs struct {
	Table        []byte                         `json:"table"`
	Version      int64                          `json:"version"`
	AcceptStatus NetworkBridgeShareAcceptStatus `json:"accept_status,omitempty"`
}

// The status and message a share error answers with. A share that is not the
// caller's network's to read answers as one that does not exist.
func networkBridgeShareHttpError(err error) error {
	switch {
	case errors.Is(err, ErrNetworkBridgeShareUnavailable), errors.Is(err, ErrNetworkBridgeShareStateUnavailable):
		return fmt.Errorf("%d %s", http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrNetworkBridgeShareNotFound):
		return fmt.Errorf("%d %s", http.StatusNotFound, err.Error())
	case errors.Is(err, ErrNetworkBridgeShareVersion):
		return fmt.Errorf("%d %s", http.StatusConflict, err.Error())
	case errors.Is(err, ErrNetworkBridgeShareInvalid), errors.Is(err, ErrNetworkBridgeShareTargetsFixed):
		return fmt.Errorf("%d %s", http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrNetworkBridgeShareOutboundRefused):
		return fmt.Errorf("%d %s", http.StatusForbidden, ErrNetworkBridgeShareOutboundRefused.Error())
	case errors.Is(err, ErrNetworkBridgeShareNotAdmin):
		return fmt.Errorf("%d %s", http.StatusForbidden, err.Error())
	default:
		return err
	}
}

// Whether the bearer is a sidecar of its network: an active identity its client
// is bound to (§5.15). §17.16 serves these routes to sidecars alone.
func networkBridgeShareCallerIsSidecar(clientSession *session.ClientSession) bool {
	if clientSession.ByJwt.ClientId == nil {
		return false
	}
	view := GetSidecarIdentityByClient(clientSession.Ctx, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId)
	return view != nil && view.Status == SidecarIdentityStatusActive
}

// The row as a sidecar of networkId may read it: a share its network is a side
// of, else ErrNetworkBridgeShareNotFound.
func getNetworkBridgeShareForNetwork(ctx context.Context, shareId server.Id, networkId server.Id) (*NetworkBridgeShare, error) {
	share, err := GetNetworkBridgeShare(ctx, shareId)
	if err != nil {
		return nil, err
	}
	if share.NetworkId != networkId && (share.InvitedNetworkId == nil || *share.InvitedNetworkId != networkId) {
		return nil, ErrNetworkBridgeShareNotFound
	}
	return share, nil
}

// The share's row as GET, PUT, a claim and a completion answer it to one of its
// two networks.
func (self *NetworkBridgeShare) result(ctx context.Context) *NetworkBridgeShareResult {
	shareResult := &NetworkBridgeShareResult{
		ShareId:            self.ShareId,
		NetworkId:          self.NetworkId,
		InvitedNetworkId:   self.InvitedNetworkId,
		TargetTable:        self.TargetTable,
		TargetTableVersion: self.TargetTableVersion,
		AliasTable:         self.AliasTable,
		AliasTableVersion:  self.AliasTableVersion,
		AcceptStatus:       self.AcceptStatus,
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, network_name
				FROM network
				WHERE network_id = $1 OR network_id = $2
			`,
			self.NetworkId,
			self.InvitedNetworkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				var networkName string
				server.Raise(result.Scan(&networkId, &networkName))
				if networkId == self.NetworkId {
					shareResult.NetworkName = networkName
				} else {
					shareResult.InvitedNetworkName = networkName
				}
			}
		})
	})
	return shareResult
}

// GET /network/bridge/share/<share_id> (§17.16): both tables, to a sidecar of
// either network. Client class, on the strict_exp allowlist.
func GetNetworkBridgeShareForSidecar(shareId server.Id, clientSession *session.ClientSession) (*NetworkBridgeShareResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Bridge shares are a sidecar's.")
	}
	ctx := clientSession.Ctx
	share, err := getNetworkBridgeShareForNetwork(ctx, shareId, clientSession.ByJwt.NetworkId)
	if err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	return share.result(ctx), nil
}

// PUT /network/bridge/share/<share_id> (§17.16): replaces the invited network's
// table at a higher version, a lower or equal one refused with 409 and the sharing
// network with 400, and answers both tables as they now stand. Client class, on
// the strict_exp allowlist.
func PutNetworkBridgeShareForSidecar(
	shareId server.Id,
	put *PutNetworkBridgeShareArgs,
	clientSession *session.ClientSession,
) (*NetworkBridgeShareResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Bridge shares are a sidecar's.")
	}
	if put == nil {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareInvalid)
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	err := PutNetworkBridgeShare(ctx, shareId, networkId, put.Table, put.Version, put.AcceptStatus)
	if err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	share, err := getNetworkBridgeShareForNetwork(ctx, shareId, networkId)
	if err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	return share.result(ctx), nil
}
