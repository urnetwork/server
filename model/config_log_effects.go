package model

// §7.10's removal at api, driven from the log (TEAM-M2-16; R-TEAM-11,
// R-TEAM-12, D-TEAM-10, I-15): what api does once a verified statement or tick
// has landed, never because a request asked. A removal's denial is unsigned and
// takes effect only because a statement that verified at its own position
// landed, so a statement refused at its position, or a request that never
// landed, changes nothing here.
//
//	task      one run-once task a network (ApplyConfigLogEffectsTask), which
//	          the sequencer schedules before an append's first PUT, two
//	          minutes on, so a process killed between its append and the rest
//	          still owes the effects, and again after the entry lands, to run
//	          at once (ConfigLogSettings.Effects)
//	read      the run catches this process's verifier up to the store's tip
//	          and walks the retained entries after what it last applied, each
//	          with the verdict the verifier gave it at its own position, and
//	          compares S(n-1) with S(n) for the kinds that can carry an effect
//	effects   per entry, in one transaction:
//	            a sidecar whose row the entry revoked (a SidecarRevoke, a
//	            MemberRevoke's devices, a completed proposal of either, a
//	            tick's reap or its activation of either): its bound clients deactivated through the
//	            deactivation path, which writes their revocation records, so
//	            connect closes their transports at its next authorization
//	            recheck, within the 90 s lease (session/authorization_lease.go),
//	            and owes their rev/ objects; then §7.10's chain on the sidecar,
//	            its identity revoked (model.SetSidecarIdentityRevoked's step)
//	            and its own rev/ object
//	            the sign-in of a device that a person removed: its app's own
//	            client and its session, on the rule of a signed removal at
//	            api (network_client_remove_sign_in.go), and only for an entry
//	            that was appended here and whose effects are owed
//	            (network_log_removal.go): one that a restart or a base
//	            brings back, or that came with a log from another store,
//	            signs nobody out, and after a restore only one from after
//	            the backup does
//	            a member whose row the entry removed: §7.10's chain on the
//	            member, its rev/ object, and its network_member row, where a
//	            team has one, with every auth key the membership's user made in
//	            the network, owing the auth key notice once and an
//	            auth_key.revoke admin event for each key (QD-1211), and every
//	            API key it made there with the auth codes that descend from it,
//	            owing the API key notice once and an api_key.delete admin event
//	            for each key (QD-1214), all named for the entry's signer and
//	            request, so a MemberRevoke no server denial came before ends
//	            the keys as a denial does; a membership the server already
//	            denied has no row left, and a later membership of the same
//	            person, under its own member_id, keeps its keys
//	            a member whose role the entry set (an AdminSet, a MemberAdmit,
//	            or a completed proposal of either), or whose rights by the
//	            team's own roles it changed (a RoleRights, or an entry that
//	            empties a row, such as a compromised signer's revocation):
//	            network_member's role and rights, mirrored together from the log
//	            (TEAM-M6-03), and pending no longer where the role was set
//	            (§7.6)
//	            a subject a Suspend that took effect at the entry names, a
//	            sidecar or a client (§8.6's one switch): its rev/ object, so
//	            its 15-minute tokens end at once (§7.8), and its open
//	            contracts closed
//	            a sidecar the entry parked (a compromise revocation's cascade,
//	            a leaked bundle's DelegationRevoke) or revoked: its open
//	            contracts closed
//	            a new Delegation, a change of the AdminSet's roles or threshold,
//	            or of anybody's rights: the network authority notice to Owners
//	            and Admins
//	            (security_notice_authority.go, §7.8); a forwarding
//	            Delegation is no new way to admit devices or sign people in,
//	            so it owes none (QD-647)
//	            an Owner's own recovery that started in a team: the recovery
//	            code notice to that Owner (security_notice_recovery_code.go)
//	            a role that the entry says follows a group at the team's
//	            sign-in provider, or follows one no longer (a RoleFollow):
//	            the admin event alone. It gives nobody a role and takes none,
//	            but from then on people lose the role by themselves, which
//	            the team's audit list then shows of each
//	          and one admin event naming the entry (§7.11), beside the
//	          auth_key.revoke and api_key.delete events of the keys a removal
//	          ended, and one more for each suspended subject it does not
//	          target, as when a tick activates two Suspends
//	contracts what an entry's subjects still hold open is closed
//	          (CloseAclSubjectContracts) once its transaction commits, and
//	          again ContractCloseAgainDelay later by a task the transaction
//	          schedules (CloseConfigLogSubjectContractsTask): a gate that read
//	          the log's head just before the entry may allow one contract more
//	          until its next read, and a run killed after its commit closed
//	          nothing. A subject the tip has back in use keeps its contracts
//	          either time
//	sponsors  each run that met a SponsorSet or a member's removal, and a
//	          process's first run for a network, sets every tagged client's
//	          network_client_owner.sponsor_user_id to its sidecar's sponsor at
//	          the tip, the member a SponsorSet named or its admitting member,
//	          or NULL once that member is gone and autogroup:admin stands in
//	          (§7.7, owner decision 83)
//	joins     each run drops the joins of invited devices the tip admits
//	          (network_invite_join_model.go), with no admin event
//	windows   each run schedules the activation task (config_log_tick.go) of
//	          every open proposal a recovery window holds that an entry it
//	          walks signed, a process's first run for a network that of every
//	          one: the append's own schedule is lost with its process or its
//	          database, no other signature may ever come, and the person whom
//	          the activation lets back in holds nothing but their recovery
//	          code. Scheduled before the first effect moves the watermark, so
//	          a run that fails later schedules them again
//
// Every effect is idempotent, and an entry's effects run once: its admin
// event carries the entry's own id as its request id
// (configLogEffectRequestId), the run skips an entry whose event exists, and
// the event commits with the effects, so a crash repeats nothing and §19.10's
// restore, which brings back the admin events of the older dump, re-applies
// exactly the entries after it. Each process keeps how far it applied in
// memory only: a fresh process walks the whole retained run again and finds
// each applied entry's event.
//
// Not here, and listed by TEAM-M2-16's draft: an entry whose states this
// process's verifier no longer holds (before its previous base), which is
// logged and passed.
//
// A run holds the network's verifier lock only to read the log and its states,
// never across a Postgres transaction.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// Tunables of the effects task.
type ConfigLogEffectsSettings struct {
	// How long after an append's intent the task runs, when the append's own
	// wake never comes: 2 min, past a slow PUT's outcome, so the run finds the
	// entry the intent was for.
	IntentDelay time.Duration
	// A run's max time.
	MaxTime time.Duration
	// How long a run that could not reach the log or Postgres waits before it
	// tries again.
	RetryDelay time.Duration
	// The most entries one run walks; the next run starts at once after them.
	EntryMaxCount int
	// In a restore's walk alone, the backup's snapshot time (ReapplyRemovalEffects): an entry from then on is new to
	// the restored rows, whatever they say is owed (network_log_removal.go). Zero anywhere else.
	RestoredSince time.Time
	// How long after an entry's effects its subjects' contracts are closed a
	// second time: 10 s, past the 5 s between two reads of the heads at a
	// contract gate (sidecar.AclContractGateSettings.HeadsInterval) and the
	// 4 s the read may take, so the contract a gate allowed on the state before
	// the entry is found too.
	ContractCloseAgainDelay time.Duration
	// The max time of that second close, and how long one that failed waits
	// before it tries again.
	ContractCloseMaxTime    time.Duration
	ContractCloseRetryDelay time.Duration
}

func DefaultConfigLogEffectsSettings() *ConfigLogEffectsSettings {
	return &ConfigLogEffectsSettings{
		IntentDelay:   2 * time.Minute,
		MaxTime:       5 * time.Minute,
		RetryDelay:    30 * time.Second,
		EntryMaxCount: 1024,

		ContractCloseAgainDelay: 10 * time.Second,
		ContractCloseMaxTime:    2 * time.Minute,
		ContractCloseRetryDelay: 5 * time.Second,
	}
}

// The prefix of every admin event action an entry's effects record, the rest
// the entry's kind: "tick", or a statement's type as auth.proto names it,
// lowercase, without SIGNED_.
const AdminEventActionConfigPrefix = "config."

// What one landed entry does at api, from its verdict and the states around
// it.
type configLogEntryEffect struct {
	n      uint64
	chain  [sha256.Size]byte
	timeMs int64
	// the admin event's action
	action string
	// the statement's signer when a sidecar signed it
	signerSidecarId *server.Id
	// sidecars whose rows the entry revoked, and why their rev/ objects say
	revokedSidecarIds []server.Id
	reason            sidecar.RevocationReason
	// sidecars whose rows the entry parked
	parkedSidecarIds []server.Id
	// the subjects of the Suspends that took effect at the entry
	suspendedSubjects []configLogSuspendedSubject
	// the subjects above, suspended, parked or revoked, whose open contracts
	// end: those the tip still holds out of use (endContractsAt)
	contractSubjectIds []server.Id
	// members whose rows the entry removed
	removedMemberIds []server.Id
	// members whose role or rights the entry set, with both as they are then
	memberAccesses map[server.Id]configMemberAccess
	// whether the tip's sponsors may have moved, a SponsorSet's or a removed
	// member's agents'
	sponsorsMoved bool
	// the AdminSet's roles or threshold changed
	adminSetChanged bool
	// what the team's own roles give somebody changed, or what one gave a
	// member the entry removed
	rightsChanged bool
	// which roles follow a group at the sign-in provider changed, which the
	// admin event alone says
	roleFollowsChanged bool
	// how many Delegations the entry declared that owe the notice: every
	// one but a forwarding Delegation (QD-647)
	delegationCount int
	// the Owner's own recovery that the entry started, nil for none
	ownerRecovery *configLogOwnerRecovery
	// the devices whose sign-ins end with the entry, those that the log admits with it, whose own stay, and what the
	// entry is owed as where it was appended here (network_client_remove_sign_in.go, network_log_removal.go)
	signedOutSidecarIds []server.Id
	admittedSidecarIds  []server.Id
	owed                []byte
	// the rows were restored from a backup made before the entry, so it is new to them though nothing says that it is owed
	sinceBackup bool
}

// A member's role and rights as the log leaves them.
type configMemberAccess struct {
	role   bridge.MemberRole
	rights sidecar.MemberRights
	// the entry gave the member their role: a new member's, or another one. A
	// change of rights alone lets nobody in who waits
	roleSet bool
}

// A Suspend's subject: a sidecar, or a client no sidecar row names.
type configLogSuspendedSubject struct {
	kind      sidecar.RevocationKind
	subjectId server.Id
}

// The subject as an admin event's target.
func (self configLogSuspendedSubject) eventTarget() (targetKind string, targetId *server.Id) {
	if self.kind == sidecar.RevocationKindSidecar {
		return AdminEventTargetSidecar, &self.subjectId
	}
	return AdminEventTargetClient, &self.subjectId
}

// Whether the entry does anything here.
func (self *configLogEntryEffect) empty() bool {
	return len(self.revokedSidecarIds) == 0 && len(self.removedMemberIds) == 0 && len(self.memberAccesses) == 0 && !self.sponsorsMoved &&
		!self.adminSetChanged && !self.rightsChanged && !self.roleFollowsChanged && self.delegationCount == 0 && self.ownerRecovery == nil && len(self.parkedSidecarIds) == 0 && len(self.suspendedSubjects) == 0 &&
		len(self.signedOutSidecarIds) == 0
}

// Sets whose open contracts the entry ends: its subjects the tip still holds out
// of use, so one suspended or parked here and in use again since then keeps the
// contracts it made after that. A reap's sidecars are left out, their clients
// having gone, with their contracts, before the tick that names them.
func (self *configLogEntryEffect) endContractsAt(tip *sidecar.ConfigState) {
	subjectIds := slices.Clone(self.parkedSidecarIds)
	for _, subject := range self.suspendedSubjects {
		subjectIds = append(subjectIds, subject.subjectId)
	}
	if self.reason != sidecar.RevocationReasonDeactivated {
		subjectIds = append(subjectIds, self.revokedSidecarIds...)
	}
	slices.SortFunc(subjectIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	self.contractSubjectIds = configLogSubjectsOutOfUse(tip, slices.Compact(subjectIds))
}

// Those of subjectIds state holds out of use: suspended, parked or revoked.
func configLogSubjectsOutOfUse(state *sidecar.ConfigState, subjectIds []server.Id) []server.Id {
	outOfUse := []server.Id{}
	acl, err := state.Acl()
	for _, subjectId := range subjectIds {
		id := sidecar.Id(subjectId)
		row := state.SidecarRow(id)
		// rows that build no acl, which no state holds, let nobody through
		if err != nil || acl.Suspended(id) || row != nil && (row.GetRevokedAt() != 0 || row.GetParkedAt() != 0) {
			outOfUse = append(outOfUse, subjectId)
		}
	}
	return outOfUse
}

// The admin event's request id for an entry's effects: the first 16 bytes of
// SHA-256 over a domain and the entry's (n, A_n), so it names that entry alone
// and a second run finds its event.
func configLogEffectRequestId(networkId server.Id, n uint64, chain [sha256.Size]byte) server.Id {
	h := sha256.New()
	h.Write([]byte("urnetwork config log effect v1"))
	h.Write(networkId.Bytes())
	var position [8]byte
	for i := range 8 {
		position[i] = byte(n >> (56 - 8*i))
	}
	h.Write(position[:])
	h.Write(chain[:])
	var requestId server.Id
	copy(requestId[:], h.Sum(nil))
	return requestId
}

// The statement types whose landing can carry an effect here: a removal, a
// Suspend, a park, a role, an own role's rights, a role that follows a group, a
// sponsor, or a proposal that completes one.
var configLogEffectTypes = map[bridge.SignedType]bool{
	bridge.SignedType_SIGNED_SIDECAR_REVOKE:     true,
	bridge.SignedType_SIGNED_MEMBER_REVOKE:      true,
	bridge.SignedType_SIGNED_ADMIN_SET:          true,
	bridge.SignedType_SIGNED_MEMBER_ADMIT:       true,
	bridge.SignedType_SIGNED_ROLE_RIGHTS:        true,
	bridge.SignedType_SIGNED_ROLE_FOLLOW:        true,
	bridge.SignedType_SIGNED_ROLE_LEAVE:         true,
	bridge.SignedType_SIGNED_SPONSOR_SET:        true,
	bridge.SignedType_SIGNED_DELEGATION:         true,
	bridge.SignedType_SIGNED_DELEGATION_REVOKE:  true,
	bridge.SignedType_SIGNED_SUSPEND:            true,
	bridge.SignedType_SIGNED_AUTHORITY_PROPOSAL: true,
	bridge.SignedType_SIGNED_AUTHORITY_COSIGN:   true,
}

// One run's read of a network's log: the effects of the entries after what this
// process applied, at most limit entries, and where it stands.
type configLogEffectsRead struct {
	effects []*configLogEntryEffect
	// the newest position walked
	through uint64
	// more entries wait past through
	more bool
	// the tip's sponsors, by tagged sidecar, nil for a removed member's
	sponsors map[server.Id]*server.Id
	// whether sponsors should be reconciled this run
	reconcileSponsors bool
	// the sponsors' members, which the tip's rows name, for their users
	sponsorMemberIds []server.Id
	// the open proposals a recovery window holds at the tip that an entry past
	// the watermark signed, and the end of each one's window
	activationProposalIds [][]byte
	activationRunAts      []time.Time
}

// The effects of the entries after this process's watermark, read under the
// network's lock from its verifier, its states and its kept verdicts.
func (self *ConfigLogSequencer) readConfigLogEffects(ctx context.Context, networkId server.Id, limit int) (*configLogEffectsRead, error) {
	side := self.side(networkId)
	side.stateLock.Lock()
	defer side.stateLock.Unlock()
	read := &configLogEffectsRead{}
	err := self.Core().WithNetwork(ctx, sidecar.Id(networkId), func(log *sidecar.ConfigLog) error {
		if log == nil {
			return nil
		}
		return self.readConfigLogEffectsAt(ctx, networkId, log, side.effectsThrough, limit, read)
	})
	if err != nil {
		return nil, configLogCoreReadError(err)
	}
	return read, nil
}

// readConfigLogEffects at log, caught up with the store by the core, under its
// network lock.
func (self *ConfigLogSequencer) readConfigLogEffectsAt(ctx context.Context, networkId server.Id, log *sidecar.ConfigLog, effectsThrough uint64, limit int, read *configLogEffectsRead) error {
	read.through = effectsThrough
	read.reconcileSponsors = effectsThrough == 0
	for _, entryBytes := range log.Retained().Entries {
		entry := &bridge.AuthEntry{}
		if err := proto.Unmarshal(entryBytes, entry); err != nil {
			return err
		}
		if entry.GetN() <= effectsThrough {
			continue
		}
		if limit <= len(read.effects) {
			read.more = true
			break
		}
		effect, err := self.entryEffect(ctx, networkId, log, entry, entryBytes)
		if err != nil {
			return err
		}
		if effect != nil {
			read.effects = append(read.effects, effect)
			if effect.sponsorsMoved {
				read.reconcileSponsors = true
			}
		}
		read.through = entry.GetN()
	}
	for _, effect := range read.effects {
		effect.endContractsAt(log.State())
	}
	// the tip's own proposals, those of entries a longer walk leaves to the next run among them
	read.activationProposalIds, read.activationRunAts = configLogActivationsMoved(log.State(), self.recoveryWindow(), effectsThrough+1, log.Pin().GetVersion())
	if read.reconcileSponsors {
		state := log.State()
		read.sponsors = map[server.Id]*server.Id{}
		for _, sidecarId := range state.SidecarIds() {
			row := state.SidecarRow(sidecarId)
			if row == nil || len(row.GetTagIds()) == 0 {
				continue
			}
			if memberId, ok := state.Sponsor(sidecarId); ok {
				sponsorMemberId := server.Id(memberId)
				read.sponsors[server.Id(sidecarId)] = &sponsorMemberId
				read.sponsorMemberIds = append(read.sponsorMemberIds, sponsorMemberId)
			} else {
				read.sponsors[server.Id(sidecarId)] = nil
			}
		}
	}
	return nil
}

// Raises this process's watermark to through, after a run applied every
// effect up to it.
func (self *ConfigLogSequencer) configLogEffectsApplied(networkId server.Id, through uint64) {
	side := self.side(networkId)
	side.stateLock.Lock()
	defer side.stateLock.Unlock()
	side.effectsThrough = max(side.effectsThrough, through)
}

// One entry's effect, from its kept verdict and the states before and after it,
// nil when it does nothing here: a base, a refused statement, a type that
// carries no effect, or a position whose states this verifier no longer holds.
func (self *ConfigLogSequencer) entryEffect(ctx context.Context, networkId server.Id, log *sidecar.ConfigLog, entry *bridge.AuthEntry, entryBytes []byte) (*configLogEntryEffect, error) {
	effect := &configLogEntryEffect{
		n:      entry.GetN(),
		timeMs: entry.GetTimeMs(),
		reason: sidecar.RevocationReasonRemoved,
	}
	switch entry.GetKind() {
	case bridge.AuthEntryKindStatement:
		signed := &bridge.Signed{}
		if proto.Unmarshal(entry.GetBody(), signed) != nil || !configLogEffectTypes[bridge.SignedType(signed.GetType())] {
			return nil, nil
		}
		if len(signed.GetSignerId()) == len(sidecar.Id{}) && len(signed.GetKeyId()) == 0 {
			signerSidecarId, err := server.IdFromBytes(signed.GetSignerId())
			if err == nil {
				effect.signerSidecarId = &signerSidecarId
			}
		}
		effect.action = AdminEventActionConfigPrefix + configLogSignedTypeWord(bridge.SignedType(signed.GetType()))
	case bridge.AuthEntryKindTick:
		tick := &bridge.ApiTick{}
		if proto.Unmarshal(entry.GetBody(), tick) != nil || len(tick.GetReapedSidecarIds()) == 0 && len(tick.GetActivatedProposalIds()) == 0 {
			return nil, nil
		}
		effect.action = AdminEventActionConfigPrefix + "tick"
		if 0 < len(tick.GetReapedSidecarIds()) {
			// a reap deactivated the clients already; the rest follows it
			effect.reason = sidecar.RevocationReasonDeactivated
		}
		effect.owed, _ = configLogOwedTick(tick)
		// an activation's statement takes effect at the tick (§7.9's
		// Recovery), a removal or a role as its own entry would carry it,
		// read from the states around the tick like any other; api's own
		// activation ticks name no reap
	default:
		return nil, nil
	}

	// the verdict the verifier gave the entry at its own position
	verdict, err := log.Apply(entryBytes, self.rowsSource(ctx))
	if err != nil {
		return nil, err
	}
	if entry.GetKind() == bridge.AuthEntryKindStatement && verdict.SignedType == 0 && verdict.Accepted() {
		// a position before what the verifier keeps: no verdict to go by
		glog.Warningf("[config]%s effects pass entry %d: its verdict is not kept\n", networkId, entry.GetN())
		return nil, nil
	}
	if !verdict.Accepted() {
		return nil, nil
	}
	if entry.GetKind() == bridge.AuthEntryKindStatement {
		effect.owed, _ = configLogOwedStatement(verdict)
	}
	chain, err := bridge.AuthChainDigest(entry.GetN(), entry.GetPrevChain(), entry.GetKind(), entry.GetTimeMs(), entry.GetBody())
	if err != nil {
		return nil, err
	}
	effect.chain = chain
	after, err := log.StateAt(&bridge.AuthPin{Version: entry.GetN(), Chain: chain[:]})
	if err != nil {
		glog.Warningf("[config]%s effects pass entry %d: %v\n", networkId, entry.GetN(), err)
		return nil, nil
	}
	before, err := log.StateAt(&bridge.AuthPin{Version: entry.GetN() - 1, Chain: entry.GetPrevChain()})
	if err != nil {
		glog.Warningf("[config]%s effects pass entry %d: %v\n", networkId, entry.GetN(), err)
		return nil, nil
	}

	for _, sidecarId := range after.SidecarIds() {
		row := after.SidecarRow(sidecarId)
		if row == nil {
			continue
		}
		if row.GetRevokedAt() == entry.GetN() {
			effect.revokedSidecarIds = append(effect.revokedSidecarIds, server.Id(sidecarId))
		} else if row.GetParkedAt() == entry.GetN() {
			effect.parkedSidecarIds = append(effect.parkedSidecarIds, server.Id(sidecarId))
		}
	}
	// a Suspend's row carries the position it took effect at, its own, or the
	// one a proposal of it completed or activated at
	if acl, err := after.Acl(); err != nil {
		glog.Warningf("[config]%s effects pass entry %d's suspensions: %v\n", networkId, entry.GetN(), err)
	} else {
		for _, suspension := range acl.Rows().GetSuspensions() {
			if suspension.GetAt() != entry.GetN() {
				continue
			}
			subjectId, err := server.IdFromBytes(suspension.GetSubject())
			if err != nil {
				continue
			}
			subject := configLogSuspendedSubject{kind: sidecar.RevocationKindClient, subjectId: subjectId}
			if after.SidecarRow(sidecar.Id(subjectId)) != nil {
				subject.kind = sidecar.RevocationKindSidecar
			}
			if !slices.Contains(effect.suspendedSubjects, subject) {
				effect.suspendedSubjects = append(effect.suspendedSubjects, subject)
			}
		}
	}
	effect.memberAccesses = map[server.Id]configMemberAccess{}
	adminSetRole := func(role bridge.MemberRole) bool {
		memberRole, ok := NetworkMemberRoleOfBridge(role)
		return ok && memberRole.AdminSet()
	}
	for _, memberId := range before.MemberIds() {
		if after.Member(memberId) == nil {
			effect.removedMemberIds = append(effect.removedMemberIds, server.Id(memberId))
			effect.sponsorsMoved = true
			if adminSetRole(before.Member(memberId).GetRole()) {
				effect.adminSetChanged = true
			}
			if before.GivenRights(memberId) != 0 {
				effect.rightsChanged = true
			}
		}
	}
	for _, memberId := range after.MemberIds() {
		role := after.Member(memberId).GetRole()
		previous := before.Member(memberId)
		if previous == nil || previous.GetRole() != role {
			effect.memberAccesses[server.Id(memberId)] = configMemberAccess{role: role, rights: after.GivenRights(memberId), roleSet: true}
			if adminSetRole(role) || previous != nil && adminSetRole(previous.GetRole()) {
				effect.adminSetChanged = true
			}
		}
	}
	// a right can go or come while the role stays, so it is asked for by itself
	for _, memberId := range sidecar.ConfigRightsChanged(before, after) {
		effect.rightsChanged = true
		access := effect.memberAccesses[server.Id(memberId)]
		access.role, access.rights = after.Member(memberId).GetRole(), after.GivenRights(memberId)
		effect.memberAccesses[server.Id(memberId)] = access
	}
	effect.roleFollowsChanged = !slices.EqualFunc(before.RoleFollows(), after.RoleFollows(), func(a *bridge.RoleFollowRow, b *bridge.RoleFollowRow) bool {
		return proto.Equal(a, b)
	})
	switch verdict.SignedType {
	case bridge.SignedType_SIGNED_SPONSOR_SET:
		effect.sponsorsMoved = true
	case bridge.SignedType_SIGNED_ADMIN_SET:
		effect.adminSetChanged = true
	}
	// a threshold alone changes no role, and a completed proposal carries
	// another type
	beforeK, beforeN := before.Threshold()
	if afterK, afterN := after.Threshold(); afterK != beforeK || afterN != beforeN {
		effect.adminSetChanged = true
	}
	for _, delegation := range after.Delegations() {
		// a forwarding Delegation admits nothing and signs no one in, and
		// its device's own admission owed the notice already: it owes
		// none (QD-647)
		if before.Delegation(delegation.GetDelegationId()) == nil && !sidecar.ConfigDelegationRowForwards(delegation) {
			effect.delegationCount += 1
		}
	}
	effect.signedOutSidecarIds, effect.admittedSidecarIds = configLogSignIns(before, after, entry.GetN(), effect.removedMemberIds)
	effect.ownerRecovery = configLogOwnerRecoveryStarted(before, after, log.State(), self.recoveryWindow(), self.now())
	if effect.empty() {
		return nil, nil
	}
	return effect, nil
}

// The devices whose sign-ins end with the entry at n, between before and after: one that it removed as lost or as used
// by somebody else, one that was removed before and is now said to have been used so, and those of a member that it
// removed. And the devices of people that after admits, whose own sign-ins stay, none where somebody may have used one
// (network_client_remove_sign_in.go).
func configLogSignIns(before *sidecar.ConfigState, after *sidecar.ConfigState, n uint64, removedMemberIds []server.Id) (signedOutSidecarIds []server.Id, admittedSidecarIds []server.Id) {
	compromised := false
	for _, sidecarId := range after.SidecarIds() {
		row := after.SidecarRow(sidecarId)
		if row == nil || 0 < len(row.GetTagIds()) {
			continue
		}
		removed := row.GetRevokedAt() == n
		switch {
		case row.GetRevokedAt() == 0:
			if row.GetParkedAt() == 0 {
				admittedSidecarIds = append(admittedSidecarIds, server.Id(sidecarId))
			}
			continue
		case row.GetRevokeReason() == bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE:
			// the row keeps where it was first removed
			previous := before.SidecarRow(sidecarId)
			if !removed && (previous == nil || previous.GetRevokeReason() == row.GetRevokeReason()) {
				continue
			}
			compromised = true
		case !removed:
			continue
		case !revokeReasonEndsSignIn(row.GetRevokeReason()):
			memberId, err := server.IdFromBytes(row.GetMemberId())
			if err != nil || !slices.Contains(removedMemberIds, memberId) {
				continue
			}
		}
		signedOutSidecarIds = append(signedOutSidecarIds, server.Id(sidecarId))
	}
	if compromised || len(signedOutSidecarIds) == 0 {
		admittedSidecarIds = nil
	}
	return
}

// A SignedType's word in an admin event action: SIGNED_SIDECAR_REVOKE's is
// sidecar_revoke.
func configLogSignedTypeWord(signedType bridge.SignedType) string {
	name := signedType.String()
	word := []byte{}
	if len(name) < len("SIGNED_") || name[:len("SIGNED_")] != "SIGNED_" {
		return "statement"
	}
	for _, c := range []byte(name[len("SIGNED_"):]) {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		word = append(word, c)
	}
	return string(word)
}

// Whether an earlier run applied the entry's effects: its admin event exists.
func configLogEffectAppliedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, requestId server.Id) bool {
	var applied bool
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT EXISTS (
				SELECT 1
				FROM network_admin_event
				WHERE network_id = $1 AND request_id = $2
			)
		`,
		networkId,
		requestId,
	).Scan(&applied))
	return applied
}

// Ends a sidecar the log revoked, in tx: its bound active clients deactivated
// for reason through the deactivation path, then §7.10's chain on the sidecar
// at the entry's time.
func removeConfigSidecarInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sidecarId server.Id, reason sidecar.RevocationReason, at time.Time) error {
	clientIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
			SELECT sidecar_identity_binding.client_id
			FROM sidecar_identity_binding
			INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
			INNER JOIN network_client ON network_client.client_id = sidecar_identity_binding.client_id
			WHERE
				sidecar_identity_binding.sidecar_id = $1 AND
				sidecar_identity.network_id = $2 AND
				network_client.network_id = $2 AND
				network_client.active
			ORDER BY sidecar_identity_binding.client_id
		`,
		sidecarId,
		networkId,
	)
	if err != nil {
		return err
	}
	for result.Next() {
		var clientId server.Id
		if err := result.Scan(&clientId); err != nil {
			result.Close()
			return err
		}
		clientIds = append(clientIds, clientId)
	}
	result.Close()
	if err := result.Err(); err != nil {
		return err
	}
	if 0 < len(clientIds) {
		if _, err := deactivateNetworkClientsInTx(withRemovalReason(ctx, reason), tx, clientIds, networkId); err != nil {
			return err
		}
	}
	return ApplyRemovalEffectsInTx(ctx, tx, &Removal{
		Subjects: []*RemovalSubject{{NetworkId: networkId, Kind: sidecar.RevocationKindSidecar, SubjectId: sidecarId}},
		Reason:   reason,
		Time:     at,
	})
}

// Ends a member the log removed, in tx: every auth key and API key its
// membership's user made in the network, owed in the name of entryEvent's
// signer and request (endNetworkMemberAuthKeysInTx, QD-1211;
// endNetworkMemberApiKeysInTx, QD-1214), every application it approved and
// every charge it accepted for the network, the hosted proxies it opened,
// §7.10's chain on the member at the entry's time, and its network_member row
// where a team has one, with the invitations its person could still accept. Its
// devices are the entry's revoked sidecars, ended beside it. A membership the
// server denied before has no row left, its keys having ended with the denial,
// and a later membership of the same person has a member_id of its own, so its
// keys stay.
func removeConfigMemberInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, at time.Time, entryEvent *AdminEvent) error {
	// the membership's user and its email, nil where the server holds no such membership
	var userId *server.Id
	var email *string
	if server.SidecarMg6Linked() {
		// its row locked as a denial locks it, so an enrollment's spend or a
		// key's creation, which reads the row first, waits for the removal
		result, err := tx.Query(
			ctx,
			`SELECT user_id, email FROM network_member WHERE network_id = $1 AND member_id = $2 FOR UPDATE`,
			networkId,
			memberId,
		)
		if err != nil {
			return err
		}
		for result.Next() {
			var rowUserId server.Id
			if err := result.Scan(&rowUserId, &email); err != nil {
				result.Close()
				return err
			}
			userId = &rowUserId
		}
		result.Close()
		if err := result.Err(); err != nil {
			return err
		}
		if userId != nil {
			// before the keys go, as a denial does (account_removal_hold.go)
			copyHeldMemberKeysInTx(ctx, tx, &NetworkMember{NetworkId: networkId, MemberId: memberId, UserId: *userId}, server.NowUtc())
			endNetworkMemberAuthKeysInTx(ctx, tx, networkId, *userId, entryEvent, at)
			endNetworkMemberApiKeysInTx(ctx, tx, networkId, *userId, entryEvent, at)
			// by this clock and not the entry's, which its signer's device sets: a later approval outlives the end
			endNetworkMemberApplicationsInTx(ctx, tx, networkId, *userId, server.NowUtc())
			endNetworkMemberChargeGrantsInTx(ctx, tx, networkId, *userId, memberId)
			if server.SidecarMg0Linked() {
				if clientIds := networkMemberClientIdsWithQuery(ctx, tx, networkId, memberId, true); 0 < len(clientIds) {
					if _, err := deactivateNetworkClientsInTx(withRemovalReason(ctx, sidecar.RevocationReasonRemoved), tx, clientIds, networkId); err != nil {
						return err
					}
				}
			}
		}
	}
	if userId != nil {
		EndNetworkInvitesOfUserInTx(ctx, tx, networkId, *userId, email)
	}
	if err := ApplyRemovalEffectsInTx(ctx, tx, &Removal{
		Subjects: []*RemovalSubject{{NetworkId: networkId, Kind: sidecar.RevocationKindMember, SubjectId: memberId}},
		Reason:   sidecar.RevocationReasonRemoved,
		Time:     at,
	}); err != nil {
		return err
	}
	if !server.SidecarMg6Linked() {
		return nil
	}
	if _, err := tx.Exec(
		ctx,
		`DELETE FROM network_member WHERE network_id = $1 AND member_id = $2`,
		networkId,
		memberId,
	); err != nil {
		return err
	}
	if userId != nil {
		// a person left with no network to sign in to is given one (QD-1722)
		keepNetworkOfLeftUserInTx(ctx, tx, *userId, at)
	}
	// the seat it held goes to the join that waits longest (§20.9)
	AdmitWaitingTeamMembersInTx(ctx, tx, networkId, server.NowUtc())
	return nil
}

// Mirrors the roles and rights the log set into network_member (TEAM-M6-03): a
// member whose row a team holds takes the log's role and what the team's own
// roles give them, and one a sign-in through the IdP made pending is pending no
// longer once the log gave them their role, since an admin's device let them in
// (§7.6), unless they wait for a paid seat, which alone ends that wait (§20.9,
// team_seat_model.go), or are suspended (network_member_suspend_model.go); a member the server holds no row for, such as a personal network's
// owner, has nothing to mirror. A member who may approve no application any more
// loses those they approved while they might, as the end of the membership does:
// an API key is held to the role and rights at each request, an application's
// access token only to its end. One who may no longer invite somebody as an
// invite's role loses that invite (network_invite_end.go). Both are asked after
// every change, so a right that goes while the role stays ends them too. Nothing
// else writes a right, and only a team's creation another role.
func mirrorConfigMemberAccessesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberAccesses map[server.Id]configMemberAccess) error {
	if len(memberAccesses) == 0 || !server.SidecarMg6Linked() {
		return nil
	}
	memberIds := make([]server.Id, 0, len(memberAccesses))
	for memberId := range memberAccesses {
		memberIds = append(memberIds, memberId)
	}
	slices.SortFunc(memberIds, func(a server.Id, b server.Id) int {
		return a.Cmp(b)
	})
	for _, memberId := range memberIds {
		memberAccess := memberAccesses[memberId]
		role, ok := NetworkMemberRoleOfBridge(memberAccess.role)
		if !ok {
			// a role this build does not know mirrors nothing, so no route
			// opens on it
			continue
		}
		var userId server.Id
		err := tx.QueryRow(
			ctx,
			`
				UPDATE network_member
				SET
					role = $3,
					rights = $4,
					invited_role = CASE WHEN $5 THEN NULL ELSE invited_role END,
					pending = CASE WHEN $5 THEN seat_wait_time IS NOT NULL OR `+networkMemberSuspendedSql()+` ELSE pending END,
					seat_wait_pending = seat_wait_pending AND NOT $5
				WHERE
					network_id = $1 AND
					member_id = $2 AND
					(
						role <> $3 OR
						rights <> $4 OR
						$5 AND (invited_role IS NOT NULL OR seat_wait_pending OR pending AND seat_wait_time IS NULL AND NOT `+networkMemberSuspendedSql()+`)
					)
				RETURNING user_id
			`,
			networkId,
			memberId,
			string(role),
			int32(memberAccess.rights),
			memberAccess.roleSet,
		).Scan(&userId)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		access := NetworkMemberAccess{Role: role, Rights: memberAccess.rights}
		if !access.Permits(RolePermissionKeys) {
			endNetworkMemberApplicationsInTx(ctx, tx, networkId, userId, server.NowUtc())
		}
		if err := endInviterNetworkInvitesInTx(ctx, tx, networkId, memberId, access); err != nil {
			return err
		}
	}
	// a member made an Auditor or a Billing admin frees its seat
	AdmitWaitingTeamMembersInTx(ctx, tx, networkId, server.NowUtc())
	return nil
}

// Applies one entry's effects in tx and records its admin event, once: an
// entry whose event exists is skipped, but for the sign-ins it ends where it
// is from after the backup of a restore's walk, which end again: the event
// may come from a newer dump than the one that holds the sessions' ends.
// Reports whether this call applied it, and the sign-ins it ended, whose
// sessions are refused once tx committed (removedSignIns.enforce).
func applyConfigLogEntryEffectInTx(ctx context.Context, tx server.PgTx, networkId server.Id, effect *configLogEntryEffect) (bool, *removedSignIns, error) {
	requestId := configLogEffectRequestId(networkId, effect.n, effect.chain)
	applied := configLogEffectAppliedInTx(ctx, tx, networkId, requestId)
	if applied && !effect.sinceBackup {
		return false, nil, nil
	}
	// taken whatever the entry does, so that nothing is owed for it any more
	signIns := &removedSignIns{networkId: networkId}
	if owed := takeNetworkLogRemovalInTx(ctx, tx, networkId, effect.owed); owed || effect.sinceBackup {
		signIns = lockRemovedSignInsInTx(ctx, tx, &signInRemoval{
			networkId:          networkId,
			sidecarIds:         effect.signedOutSidecarIds,
			signerSidecarId:    effect.signerSidecarId,
			admittedSidecarIds: effect.admittedSidecarIds,
		})
	}
	if applied {
		signIns.endInTx(withSessionFreePath(ctx, session.SessionFreePathRemoveClient), tx)
		return false, signIns, nil
	}
	at := time.UnixMilli(effect.timeMs).UTC()
	// the entry's event, recorded last; a removal's auth_key.revoke events
	// name its actor and request
	event := &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  AdminEventActorSystem,
		Action:     effect.action,
		TargetKind: AdminEventTargetNetwork,
		TargetId:   &networkId,
		Result:     AdminEventResultOk,
		RequestId:  &requestId,
	}
	if effect.signerSidecarId != nil {
		signerSidecarId := *effect.signerSidecarId
		event.ActorKind, event.ActorId = AdminEventActorSidecar, &signerSidecarId
	}
	switch {
	case 0 < len(effect.removedMemberIds):
		memberId := effect.removedMemberIds[0]
		event.TargetKind, event.TargetId = AdminEventTargetMember, &memberId
	case 0 < len(effect.revokedSidecarIds):
		sidecarId := effect.revokedSidecarIds[0]
		event.TargetKind, event.TargetId = AdminEventTargetSidecar, &sidecarId
	case 0 < len(effect.signedOutSidecarIds):
		sidecarId := effect.signedOutSidecarIds[0]
		event.TargetKind, event.TargetId = AdminEventTargetSidecar, &sidecarId
	case 0 < len(effect.suspendedSubjects):
		event.TargetKind, event.TargetId = effect.suspendedSubjects[0].eventTarget()
	}
	for _, sidecarId := range effect.revokedSidecarIds {
		if err := removeConfigSidecarInTx(ctx, tx, networkId, sidecarId, effect.reason, at); err != nil {
			return false, nil, err
		}
	}
	signIns.endInTx(withSessionFreePath(ctx, session.SessionFreePathRemoveClient), tx)
	for _, memberId := range effect.removedMemberIds {
		if err := removeConfigMemberInTx(ctx, tx, networkId, memberId, at, event); err != nil {
			return false, nil, err
		}
	}
	for _, subject := range effect.suspendedSubjects {
		WriteAclSuspendRevocationInTx(ctx, tx, networkId, subject.kind, subject.subjectId, at)
	}
	scheduleConfigLogSubjectContractsInTx(ctx, tx, networkId, effect.contractSubjectIds)
	if err := mirrorConfigMemberAccessesInTx(ctx, tx, networkId, effect.memberAccesses); err != nil {
		return false, nil, err
	}
	if 0 < effect.delegationCount {
		oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{ChangeTime: at, Action: SecurityNetworkAuthorityDelegation})
	}
	if effect.adminSetChanged {
		oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{ChangeTime: at, Action: SecurityNetworkAuthorityAdminSet})
	}
	if effect.rightsChanged {
		oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{ChangeTime: at, Action: SecurityNetworkAuthorityRoleRights})
	}
	if effect.ownerRecovery != nil {
		oweSecurityRecoveryCodeNoticeInTx(ctx, tx, networkId, effect.ownerRecovery)
	}
	for _, subject := range effect.suspendedSubjects {
		// an event names one target, and a restore reads from the events whom a
		// Suspend named (RecreateRecentRevocations)
		if targetKind, targetId := subject.eventTarget(); *targetId != *event.TargetId {
			suspended := *event
			suspended.TargetKind, suspended.TargetId = targetKind, targetId
			AddAdminEventInTx(ctx, tx, &suspended)
		}
	}
	AddAdminEventInTx(ctx, tx, event)
	return true, signIns, nil
}

// The users of the members memberIds name in networkId: a team member's row's
// user, and in a network with no team a member_id is its user's id (§7.5). A
// member no row names in a team has none.
func configMemberUserIdsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberIds []server.Id) (map[server.Id]server.Id, error) {
	userIds := map[server.Id]server.Id{}
	if len(memberIds) == 0 {
		return userIds, nil
	}
	team := false
	if server.SidecarMg6Linked() {
		if err := tx.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)`,
			networkId,
		).Scan(&team); err != nil {
			return nil, err
		}
	}
	if !team {
		for _, memberId := range memberIds {
			userIds[memberId] = memberId
		}
		return userIds, nil
	}
	result, err := tx.Query(
		ctx,
		`
			SELECT member_id, user_id
			FROM network_member
			WHERE network_id = $1 AND member_id = ANY($2)
		`,
		networkId,
		memberIds,
	)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	for result.Next() {
		var memberId, userId server.Id
		if err := result.Scan(&memberId, &userId); err != nil {
			return nil, err
		}
		userIds[memberId] = userId
	}
	return userIds, result.Err()
}

// Sets every tagged client of the network's sidecars to its sidecar's sponsor
// at the tip, in tx: sponsors by tagged sidecar, nil where autogroup:admin
// stands in. Only rows that differ are written.
func reconcileConfigSponsorsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, sponsors map[server.Id]*server.Id, sponsorMemberIds []server.Id) error {
	if len(sponsors) == 0 || !server.SidecarMg1Linked() {
		return nil
	}
	userIds, err := configMemberUserIdsInTx(ctx, tx, networkId, sponsorMemberIds)
	if err != nil {
		return err
	}
	sponsoredSidecarIds := []server.Id{}
	sponsorUserIds := []server.Id{}
	unsponsoredSidecarIds := []server.Id{}
	for sidecarId, memberId := range sponsors {
		if memberId == nil {
			unsponsoredSidecarIds = append(unsponsoredSidecarIds, sidecarId)
			continue
		}
		userId, ok := userIds[*memberId]
		if !ok {
			unsponsoredSidecarIds = append(unsponsoredSidecarIds, sidecarId)
			continue
		}
		sponsoredSidecarIds = append(sponsoredSidecarIds, sidecarId)
		sponsorUserIds = append(sponsorUserIds, userId)
	}
	if 0 < len(sponsoredSidecarIds) {
		if _, err := tx.Exec(
			ctx,
			`
				UPDATE network_client_owner
				SET sponsor_user_id = sponsor.sponsor_user_id
				FROM
					unnest($2::uuid[], $3::uuid[]) AS sponsor (sidecar_id, sponsor_user_id),
					sidecar_identity_binding,
					sidecar_identity
				WHERE
					sidecar_identity_binding.sidecar_id = sponsor.sidecar_id AND
					sidecar_identity.sidecar_id = sponsor.sidecar_id AND
					sidecar_identity.network_id = $1 AND
					network_client_owner.client_id = sidecar_identity_binding.client_id AND
					network_client_owner.tagged AND
					network_client_owner.sponsor_user_id IS DISTINCT FROM sponsor.sponsor_user_id
			`,
			networkId,
			sponsoredSidecarIds,
			sponsorUserIds,
		); err != nil {
			return err
		}
	}
	if 0 < len(unsponsoredSidecarIds) {
		if _, err := tx.Exec(
			ctx,
			`
				UPDATE network_client_owner
				SET sponsor_user_id = NULL
				FROM sidecar_identity_binding, sidecar_identity
				WHERE
					sidecar_identity_binding.sidecar_id = ANY($2) AND
					sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id AND
					sidecar_identity.network_id = $1 AND
					network_client_owner.client_id = sidecar_identity_binding.client_id AND
					network_client_owner.tagged AND
					network_client_owner.sponsor_user_id IS NOT NULL
			`,
			networkId,
			unsponsoredSidecarIds,
		); err != nil {
			return err
		}
	}
	return nil
}

// What one run did.
type ConfigLogEffectsResult struct {
	// entries whose effects this run applied
	AppliedCount int `json:"applied_count"`
	// the newest position the run walked
	Through uint64 `json:"through"`
	// more entries wait for the next run
	More bool `json:"more,omitempty"`
}

// One run of the network's effects through sequencer, the process's: the
// activations that the entries past what this process applied may owe
// scheduled, then each entry's effects, then the sponsors where they may have
// moved. An error leaves the watermark where it was, so the next run starts
// again at the entry that failed.
func ApplyConfigLogEffects(ctx context.Context, sequencer *ConfigLogSequencer, networkId server.Id, settings *ConfigLogEffectsSettings) (*ConfigLogEffectsResult, error) {
	result := &ConfigLogEffectsResult{}
	if !server.SidecarMg1Linked() {
		return result, nil
	}
	read, err := sequencer.readConfigLogEffects(ctx, networkId, settings.EntryMaxCount)
	if err != nil {
		return nil, err
	}
	if 0 < len(read.activationProposalIds) {
		if r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				owner := session.NewLocalClientSession(ctx, "", nil)
				defer owner.Cancel()
				for i, proposalId := range read.activationProposalIds {
					scheduleConfigLogActivationInTx(tx, owner, networkId, proposalId, read.activationRunAts[i], DefaultConfigLogTickSettings())
				}
			})
		}); r != nil {
			return nil, fmt.Errorf("activations: %v", r)
		}
	}
	for _, effect := range read.effects {
		effect.sinceBackup = networkLogRemovalSinceBackup(effect.timeMs, settings.RestoredSince)
		var applied bool
		var signIns *removedSignIns
		if r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				var err error
				applied, signIns, err = applyConfigLogEntryEffectInTx(ctx, tx, networkId, effect)
				server.Raise(err)
			})
		}); r != nil {
			return nil, fmt.Errorf("effects of entry %d: %v", effect.n, r)
		}
		if signIns != nil {
			signIns.enforce(ctx)
			for _, clientId := range signIns.deviceClientIds {
				server.HandleError(func() {
					releaseRemovedClientSlot(ctx, networkId, clientId)
				})
			}
		}
		if applied {
			result.AppliedCount += 1
			if err := closeConfigLogSubjectContracts(ctx, networkId, effect.contractSubjectIds); err != nil {
				// the task the transaction scheduled closes them
				glog.Warningf("[config]%s contracts of entry %d's subjects not closed yet: %v\n", networkId, effect.n, err)
			}
		}
		sequencer.configLogEffectsApplied(networkId, effect.n)
	}
	if read.reconcileSponsors {
		if r := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(reconcileConfigSponsorsInTx(ctx, tx, networkId, read.sponsors, read.sponsorMemberIds))
			})
		}); r != nil {
			return nil, fmt.Errorf("sponsors: %v", r)
		}
	}
	sequencer.configLogEffectsApplied(networkId, read.through)
	var joinsErr error
	if r := server.HandleError(func() {
		joinsErr = removeAdmittedNetworkInviteJoins(ctx, sequencer, networkId)
	}); r != nil {
		joinsErr = fmt.Errorf("%v", r)
	}
	if joinsErr != nil {
		return nil, fmt.Errorf("invite joins: %w", joinsErr)
	}
	result.Through, result.More = read.through, read.more
	return result, nil
}

// Closes every subject's open contracts (CloseAclSubjectContracts), each
// whatever became of the others, and answers the first failure.
func closeConfigLogSubjectContracts(ctx context.Context, networkId server.Id, subjectIds []server.Id) (returnErr error) {
	for _, subjectId := range subjectIds {
		if r := server.HandleError(func() {
			_, err := CloseAclSubjectContracts(ctx, networkId, subjectId)
			server.Raise(err)
		}); r != nil && returnErr == nil {
			returnErr = fmt.Errorf("contracts of %s: %v", subjectId, r)
		}
	}
	return
}

type CloseConfigLogSubjectContractsArgs struct {
	NetworkId  server.Id   `json:"network_id"`
	SubjectIds []server.Id `json:"subject_ids"`
}

type CloseConfigLogSubjectContractsResult struct{}

// Owes, in tx, the second close of the subjects' open contracts,
// ContractCloseAgainDelay on (see the file header).
func scheduleConfigLogSubjectContractsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, subjectIds []server.Id) {
	if len(subjectIds) == 0 {
		return
	}
	settings := DefaultConfigLogEffectsSettings()
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	task.ScheduleTaskInTx(
		tx,
		CloseConfigLogSubjectContractsTask,
		&CloseConfigLogSubjectContractsArgs{NetworkId: networkId, SubjectIds: subjectIds},
		owner,
		task.Priority(task.TaskPriorityFastest),
		task.RunAt(server.NowUtc().Add(settings.ContractCloseAgainDelay)),
		task.MaxTime(settings.ContractCloseMaxTime),
	)
}

// The second close of an entry's subjects' open contracts, of those the tip
// through sequencer still holds out of use.
func CloseConfigLogSubjectContracts(ctx context.Context, sequencer *ConfigLogSequencer, networkId server.Id, subjectIds []server.Id) error {
	state, err := sequencer.Core().State(ctx, sidecar.Id(networkId))
	if err != nil {
		return configLogCoreReadError(err)
	}
	if state == nil {
		// no log, so nothing it holds out of use
		return nil
	}
	return closeConfigLogSubjectContracts(ctx, networkId, configLogSubjectsOutOfUse(state, subjectIds))
}

// One second close through this process's worker sequencer
// (CloseConfigLogSubjectContracts), retried until every contract is closed.
func CloseConfigLogSubjectContractsTask(
	closeContracts *CloseConfigLogSubjectContractsArgs,
	clientSession *session.ClientSession,
) (*CloseConfigLogSubjectContractsResult, error) {
	settings := DefaultConfigLogEffectsSettings()
	sequencer, err := CurrentWorkerConfigLogSequencer()
	if err != nil {
		return nil, task.WithRetryDelay(err, settings.RetryDelay)
	}
	if err := CloseConfigLogSubjectContracts(clientSession.Ctx, sequencer, closeContracts.NetworkId, closeContracts.SubjectIds); err != nil {
		return nil, task.WithRetryDelay(err, settings.ContractCloseRetryDelay)
	}
	return &CloseConfigLogSubjectContractsResult{}, nil
}

type ApplyConfigLogEffectsArgs struct {
	NetworkId server.Id `json:"network_id"`
}

type ApplyConfigLogEffectsResult struct {
	ConfigLogEffectsResult
}

// The sequencer's Effects hook: schedules the network's effects task, at once,
// or with intent IntentDelay on. Best effort: a schedule that fails is logged,
// and the next append's, or the next run's, finds what this one was for.
func ScheduleConfigLogEffects(ctx context.Context, networkId server.Id, intent bool) {
	settings := DefaultConfigLogEffectsSettings()
	runAt := server.NowUtc()
	if intent {
		runAt = runAt.Add(settings.IntentDelay)
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			owner := session.NewLocalClientSession(ctx, "", nil)
			defer owner.Cancel()
			scheduleConfigLogEffectsInTx(tx, owner, networkId, runAt, settings)
		})
	}); r != nil {
		glog.Warningf("[config]%s effects task not scheduled: %v\n", networkId, r)
	}
}

func scheduleConfigLogEffectsInTx(tx server.PgTx, owner *session.ClientSession, networkId server.Id, runAt time.Time, settings *ConfigLogEffectsSettings) {
	task.ScheduleTaskInTx(
		tx,
		ApplyConfigLogEffectsTask,
		&ApplyConfigLogEffectsArgs{NetworkId: networkId},
		owner,
		task.RunOnce("config_log_effects", networkId),
		task.RunAt(runAt),
		task.MaxTime(settings.MaxTime),
	)
}

// A restore holds api's routes, and its own walk comes first.
var errConfigLogEffectsRestoreHold = errors.New("a restore is applying the removals since its backup")

// One run of the network's effects through this process's worker sequencer,
// taskworker's, or api's where the process holds none
// (CurrentWorkerConfigLogSequencer). Without either it retries RetryDelay on,
// and so it does while a restore holds api's routes: a walk here would write
// the admin events of the removals since the backup and sign nobody out, for
// only the restore's own walk knows the backup's time (ReapplyRemovalEffects).
func ApplyConfigLogEffectsTask(
	applyConfigLogEffects *ApplyConfigLogEffectsArgs,
	clientSession *session.ClientSession,
) (*ApplyConfigLogEffectsResult, error) {
	settings := DefaultConfigLogEffectsSettings()
	if server.CurrentSidecarConfig().RestoreHold() {
		return nil, task.WithRetryDelay(errConfigLogEffectsRestoreHold, settings.RetryDelay)
	}
	sequencer, err := CurrentWorkerConfigLogSequencer()
	if err != nil {
		return nil, task.WithRetryDelay(err, settings.RetryDelay)
	}
	result, err := ApplyConfigLogEffects(clientSession.Ctx, sequencer, applyConfigLogEffects.NetworkId, settings)
	if err != nil {
		return nil, task.WithRetryDelay(err, settings.RetryDelay)
	}
	if 0 < result.AppliedCount && glog.V(1) {
		glog.Infof("[config]%s applied the effects of %d entries through %d\n", applyConfigLogEffects.NetworkId, result.AppliedCount, result.Through)
	}
	return &ApplyConfigLogEffectsResult{ConfigLogEffectsResult: *result}, nil
}

// Runs again at once when the run left entries behind.
func ApplyConfigLogEffectsTaskPost(
	applyConfigLogEffects *ApplyConfigLogEffectsArgs,
	applyConfigLogEffectsResult *ApplyConfigLogEffectsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	if applyConfigLogEffectsResult.More {
		scheduleConfigLogEffectsInTx(tx, clientSession, applyConfigLogEffects.NetworkId, server.NowUtc(), DefaultConfigLogEffectsSettings())
	}
	return nil
}
