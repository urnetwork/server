package model

// The one move of a name from one network to another (sidecar DESIGN-NAMES.md section 2, S6 and S7): an X claim whose
// time ran out or whose holder handed over, and a person's decision, call moveNetworkNameInTx and nothing else does.
//
// In one transaction: the network that has the name takes the name it picked, or a generated one; the claimant's network
// takes the name and lets its own go; the name is tied to what moved it; the history has a row for each; both networks
// have an admin event; and a live public address under the name retires for 90 days, still the displaced network's,
// under a CAA that lets nobody issue for it (dns_alias_model.go). Nothing else of the displaced network changes: its
// label, devices, sign-ins, mail and plan stay.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The name isn't where the caller read it: the caller reads again.
var errNetworkNameMoved = errors.New("network name moved")

// No generated name was free. The next pass draws again.
var errNetworkNameDraws = errors.New("no generated network name is free")

type networkNameMove struct {
	name string
	// who has the name, nil for nobody: anything else fails with errNetworkNameMoved
	fromNetworkId *server.Id
	// who gets it, nil for nobody: a name that a decision takes from its network alone
	toNetworkId *server.Id
	// what the network that has it is called next; "" draws a name
	nextName string
	cause    string
	// nil ties the name to nothing. Without a network to have the name, a binding with a hold time keeps it for one
	binding *NetworkNameBinding
	claimId *server.Id
	caseId  *server.Id
	// who did it, for the admin events; empty is the system
	actorKind string
	actorId   *server.Id
}

// What a committed move still owes: this process's name index, and the certificates of the retired address.
type networkNameMoveDone struct {
	// what each network is called now
	fromName string
	toName   string
	// the end of the 90 days of the address, zero without one
	mailUntil time.Time

	posts   []server.PostFunction
	retired []*networkNameRetiredAlias
}

type networkNameRetiredAlias struct {
	root      string
	networkId server.Id
	label     string
	alias     string
}

// After the commit. A certificate that couldn't be marked is marked by the next pass (RevokeMovedNetworkNameCertificates).
func (self *networkNameMoveDone) post(ctx context.Context) {
	if self == nil {
		return
	}
	server.RunPosts(ctx, self.posts...)
	for _, retired := range self.retired {
		if err := revokeDnsAliasCertificates(ctx, retired.root, retired.networkId, retired.label, retired.alias); err != nil {
			glog.Warningf("[names]a moved name's certificates are marked by the next pass: %v\n", err)
		}
	}
}

func moveNetworkNameInTx(ctx context.Context, tx server.PgTx, move *networkNameMove, now time.Time) (*networkNameMoveDone, error) {
	moved := &networkNameMoveDone{}
	lockNetworkNamesInTx(ctx, tx, move.name, move.nextName)
	// the address first: its locks come before the networks' rows, as every DNS writer takes them
	retired, mailUntil, err := retireNetworkNameAliasInTx(ctx, tx, move.name, move.toNetworkId, now)
	if err != nil {
		return nil, err
	}
	moved.retired = retired
	moved.mailUntil = mailUntil

	networkIds := []server.Id{}
	if move.toNetworkId != nil {
		networkIds = append(networkIds, *move.toNetworkId)
	}
	if move.fromNetworkId != nil {
		networkIds = append(networkIds, *move.fromNetworkId)
	}
	networkNames := map[server.Id]string{}
	result, err := tx.Query(
		ctx,
		`
			SELECT network_id, network_name FROM network
			WHERE network_id = ANY($1) OR network_name = $2
			ORDER BY network_id
			FOR UPDATE
		`,
		networkIds,
		move.name,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			var name string
			server.Raise(result.Scan(&networkId, &name))
			networkNames[networkId] = name
		}
	})
	var holderNetworkId *server.Id
	for networkId, name := range networkNames {
		if name == move.name {
			holderNetworkId = &networkId
		}
	}
	toName, found := "", true
	if move.toNetworkId != nil {
		toName, found = networkNames[*move.toNetworkId]
	}
	switch {
	case !found:
		return nil, fmt.Errorf("%w: the network it goes to is gone", errNetworkNameMoved)
	case (holderNetworkId == nil) != (move.fromNetworkId == nil):
		return nil, errNetworkNameMoved
	case holderNetworkId != nil && *holderNetworkId != *move.fromNetworkId:
		return nil, errNetworkNameMoved
	}

	if move.fromNetworkId != nil && (move.toNetworkId == nil || *move.fromNetworkId != *move.toNetworkId) {
		fromNetworkId := *move.fromNetworkId
		nextName, err := nextNetworkNameInTx(ctx, tx, fromNetworkId, move.nextName, now)
		if err != nil {
			return nil, err
		}
		moved.fromName = nextName
		moved.posts = append(moved.posts, renameMovedNetworkInTx(ctx, tx, fromNetworkId, nextName))
		addNetworkNameHistoryInTx(ctx, tx, &networkNameHistoryRow{
			name: move.name, fromNetworkId: &fromNetworkId, toNetworkId: move.toNetworkId, cause: move.cause, claimId: move.claimId, caseId: move.caseId,
		}, now)
		// after the row of the name that went, so that the free rename is still to come (getNetworkNameMovedInTx reads
		// only what the network let go)
		addNetworkNameHistoryInTx(ctx, tx, &networkNameHistoryRow{
			name: nextName, toNetworkId: &fromNetworkId, cause: NetworkNameCauseDisplaced, claimId: move.claimId, caseId: move.caseId,
		}, now)
		addNetworkNameMoveEventInTx(ctx, tx, fromNetworkId, move, now)
	}
	if move.toNetworkId != nil && toName != move.name {
		toNetworkId := *move.toNetworkId
		letNetworkNameGoInTx(ctx, tx, toNetworkId, toName, NetworkNameCauseRename, DefaultNetworkRenameSettings().ReclaimCooldown, now)
		moved.posts = append(moved.posts, renameMovedNetworkInTx(ctx, tx, toNetworkId, move.name))
		if move.fromNetworkId == nil {
			addNetworkNameHistoryInTx(ctx, tx, &networkNameHistoryRow{
				name: move.name, toNetworkId: &toNetworkId, cause: move.cause, claimId: move.claimId, caseId: move.caseId,
			}, now)
		}
		addNetworkNameMoveEventInTx(ctx, tx, toNetworkId, move, now)
	}
	moved.toName = move.name
	// a network has the name again, or a decision took it: nothing holds it for the network that let it go
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_name_reclaim WHERE old_name = $1`, move.name))
	if move.toNetworkId == nil {
		releaseNetworkNameInTx(ctx, tx, move.name, now.Add(DefaultNetworkNamesSettings().LongHold))
	}
	if move.binding == nil {
		deleteNetworkNameBindingInTx(ctx, tx, move.name)
		return moved, nil
	}
	binding := *move.binding
	binding.NetworkName = move.name
	binding.NetworkId = move.toNetworkId
	if move.toNetworkId != nil {
		binding.HoldTime = nil
	}
	setNetworkNameBindingInTx(ctx, tx, &binding, now)
	return moved, nil
}

func renameMovedNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id, name string) server.PostFunction {
	RaiseNetworkNameWrite(tx.Exec(ctx, `UPDATE network SET network_name = $2 WHERE network_id = $1`, networkId, name))
	return IndexNetworkNameInTx(ctx, tx, networkId, name)
}

func addNetworkNameMoveEventInTx(ctx context.Context, tx server.PgTx, networkId server.Id, move *networkNameMove, now time.Time) {
	addAdminEventInTxAt(ctx, tx, &AdminEvent{
		NetworkId:  networkId,
		ActorKind:  dnsAdminEventActorKind(move.actorKind),
		ActorId:    move.actorId,
		Action:     AdminEventActionNetworkNameMove,
		TargetKind: AdminEventTargetNetwork,
		TargetId:   &networkId,
		Result:     AdminEventResultOk,
	}, now)
}

// What a displaced network is called next: the name it picked, if it is still free for it, else a generated one (S7).
// Picking earns no wait: a pick that somebody else took meanwhile gives a generated name, and the next rename is free.
func nextNetworkNameInTx(ctx context.Context, tx server.PgTx, networkId server.Id, picked string, now time.Time) (string, error) {
	free := func(name string) bool {
		if networkNameHeldInTx(ctx, tx, name) || networkNameKeptInTx(ctx, tx, &networkId, name, now) || defaultNetworkLabelHolder().HoldsNameInTx(ctx, tx, name) {
			return false
		}
		_, releaser, held := networkNameHoldInTx(ctx, tx, name, now)
		return !held || (releaser != nil && *releaser == networkId)
	}
	if picked != "" && free(picked) {
		return picked, nil
	}
	for range DefaultNetworkNamesSettings().NameDrawCount {
		name, err := generateScreenedRandomNetworkName()
		if err != nil {
			return "", err
		}
		if free(name) {
			return name, nil
		}
	}
	return "", errNetworkNameDraws
}

// Checks the name a holder picks, outside any transaction, by every rule a rename has (network_rename_model.go), and
// answers it as it would be stored.
func checkPickedNetworkName(ctx context.Context, networkId server.Id, text string, goingName string, now time.Time) (string, error) {
	name, err := ValidateNetworkName(text)
	if err != nil {
		return "", networkNameRefusal(NetworkNameErrorNameInvalid)
	}
	if name == goingName {
		return "", networkNameRefusal(NetworkNameErrorNameSame)
	}
	if err := screenRenamedNetworkName(name); err != nil || reservedNetworkName(name) {
		return "", networkNameRefusal(NetworkNameErrorNameInvalid)
	}
	if err := screenRenamedNetworkNameForNetwork(ctx, networkId, name); err != nil {
		return "", networkNameRefusal(NetworkNameErrorNameTaken)
	}
	// a name one edit from the one that goes would pass as the claimant's
	taken := networkNameNearAnotherNetwork(ctx, name, &networkId) || slices.Contains([]int{0, 1}, networkNameDistance(name, goingName))
	if !taken {
		server.Db(ctx, func(conn server.PgConn) {
			_, releaser, held := networkNameHoldInTx(ctx, conn, name, now)
			taken = (held && (releaser == nil || *releaser != networkId)) ||
				networkNameKeptInTx(ctx, conn, &networkId, name, now) ||
				defaultNetworkLabelHolder().HoldsNameInTx(ctx, conn, name)
		})
	}
	if taken {
		return "", networkNameRefusal(NetworkNameErrorNameTaken)
	}
	return name, nil
}

// The edit distance of two names, counted no further than 2.
func networkNameDistance(a string, b string) int {
	if len(a) < len(b) {
		a, b = b, a
	}
	if len(b)+1 < len(a) {
		return 2
	}
	i := 0
	for i < len(b) && a[i] == b[i] {
		i += 1
	}
	switch {
	case i == len(a):
		return 0
	case len(a) == len(b) && a[i+1:] == b[i+1:]:
		return 1
	case len(a) == len(b)+1 && a[i+1:] == b[i:]:
		return 1
	}
	return 2
}

// A live address under the name retires, whoever's it is: 90 days in which it still serves its network, and lets nobody
// issue a certificate for it (D-DNS-10). An address of the claimant's own stays. until is the end of the longest one.
func retireNetworkNameAliasInTx(
	ctx context.Context,
	tx server.PgTx,
	name string,
	toNetworkId *server.Id,
	now time.Time,
) (retired []*networkNameRetiredAlias, until time.Time, returnErr error) {
	if !dnsAliasLinked() {
		return nil, time.Time{}, nil
	}
	aliases := getNetworkNameAliasesInTx(ctx, tx, name)
	for _, alias := range aliases {
		if alias.networkId == nil || (toNetworkId != nil && *alias.networkId == *toNetworkId) {
			continue
		}
		switch alias.state {
		case DnsLabelStateRetiring:
			until = laterTime(until, alias.stateTime.Add(DefaultDnsAliasSettings().RetiringWindow))
		case DnsLabelStateLive:
			networkId := *alias.networkId
			lockDnsLabelInTx(ctx, tx, networkId)
			label := getNetworkLabelInTx(ctx, tx, networkId, alias.root)
			lockDnsZoneInTx(ctx, tx, alias.root, networkId)
			result, err := retireDnsAliasInTx(ctx, tx, alias.root, networkId, name, now)
			if errors.Is(err, ErrDnsAliasNotLive) {
				// its network ended it meanwhile, which is the same
				continue
			}
			if err != nil {
				return nil, time.Time{}, err
			}
			touchDnsLabelMapInTx(ctx, tx, alias.root, networkId, result.Serial)
			until = laterTime(until, now.Add(DefaultDnsAliasSettings().RetiringWindow))
			retired = append(retired, &networkNameRetiredAlias{root: alias.root, networkId: networkId, label: label, alias: name})
		}
	}
	return retired, until, nil
}

// Marks the certificates of every address that a move retired in the last two days again: a process that stopped between
// a move's commit and its marks leaves none that names the address. Marking twice does nothing.
func RevokeMovedNetworkNameCertificates(ctx context.Context, now time.Time) error {
	if !server.NetworkNamesLinked() || !dnsAliasLinked() {
		return nil
	}
	retired := []*networkNameRetiredAlias{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT dns_label.root, dns_label.network_id, dns_label.label
				FROM network_name_history
				INNER JOIN dns_label ON
					dns_label.label = network_name_history.network_name AND
					dns_label.network_id = network_name_history.from_network_id
				WHERE network_name_history.cause = ANY($1) AND $2 <= network_name_history.create_time AND
					dns_label.kind = $3 AND dns_label.state = $4
			`,
			networkNameMoveCauses,
			now.Add(-48*time.Hour).UTC(),
			DnsLabelKindAlias,
			DnsLabelStateRetiring,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				alias := &networkNameRetiredAlias{}
				server.Raise(result.Scan(&alias.root, &alias.networkId, &alias.alias))
				retired = append(retired, alias)
			}
		})
	})
	errs := []error{}
	for _, alias := range retired {
		server.Db(ctx, func(conn server.PgConn) {
			alias.label = getNetworkLabelInTx(ctx, conn, alias.networkId, alias.root)
		})
		errs = append(errs, revokeDnsAliasCertificates(ctx, alias.root, alias.networkId, alias.label, alias.alias))
	}
	return errors.Join(errs...)
}
