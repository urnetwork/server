package model

// §15.15's route projection (MAIL-M7-22; D-MAIL-1, I-13, I-14, QD-480): Redis
// {mxr_<net>}, what mxedge's router routes an SNI by, so a connection never
// queries Postgres (I-12), and the writes of POST /mail/enable, POST
// /mail/disable and POST /mail/enable-again.
//
//   - <net> is the SNI's routable part (MailRouteName): a network's label or
//     its alias, which mx.<net>.<root> names, or a Team scope's <scope>.<net>,
//     which mx.<scope>.<net>.<root> names. A strict-mode MX host at the
//     customer's own domain (§12.8) is keyed by its full name.
//   - A strict-mode MX host routes to the network's own receivers while its
//     network_dns_custom_host row is active and the network's mx is not
//     withheld. The customer's DNS points it at the routers whatever the
//     network's own mx names, so a direct MX leaves it as it is. The mapping's
//     route (AddDnsCustomHost) projects it at once; an unmapped host's key is
//     renewed by nothing and expires.
//   - A Team scope's names (MAIL-M8-09; owner decisions 40, 58) route to host
//     mx.<scope>, its receivers smtp/25/mx.<scope>'s alone, for each scope the
//     network's signed projection lists (DnsScopeLabelSource, the one source
//     POST /dns/key-record holds a scope to), under the label and each live
//     alias, once a receiver's key for mx.<scope> is published: §7.9's
//     team_mail: member scopes is sealed in the config, so its server-side
//     trace is a scope receiver's post, which only the scope member's
//     consented devices make (POST /dns/key-record's gate) and only under
//     member scopes. A scope with no published key, one the projection no
//     longer lists, and every scope while the process reads no scope labels,
//     route nothing, their keys deleted where mail_host_key still names their
//     host. A direct MX repoints only the network's own mx, so it leaves scope
//     routes as they are; a suspension or a withheld mx.<scope> takes them.
//   - The value is one JSON MailRoute, mxedgeservice.MailRoute's bytes: the
//     network, its live label, which the router's stream target names even
//     for an alias, the host its receivers listen at (mx), flags, and the
//     receivers whose key for that host is published, newest first, at most
//     64 (plan-MAIL-hints #2), which the router hints on a miss. A network
//     with no live label routes nothing, since its receivers listen on it.
//   - A name routes while its network has a mail_network row, the name is the
//     network's live label or a live alias, neither the zone nor mx under the
//     name is withheld (§12.9's SuspendZone and SuspendHost), and no direct MX
//     of the network is verified or failing (§15.4: §12.8 then points mx at
//     the receiver itself). Every other name of the network has its key
//     deleted, so a suspended, direct-MX, tombstoned or mail-off network
//     closes in the handshake.
//   - ProjectMailRoutes writes one network's keys: after POST /mail/enable,
//     POST /mail/enable-again, POST /mail/disable, a host key's change and a direct MX's change, by their callers. The
//     pass (ProjectMailRoutesPass, work.MailRouteProjection) follows the label
//     map's changes (DnsLabelMapSince), which every suspension, alias change
//     and network deletion moves, and rewrites every mail network's keys a
//     page a run, so a lost Redis is whole again within one round. Each key
//     expires RouteTtl after its last write, which a round renews: a name
//     Postgres no longer lists, or a projection that stopped, routes nothing
//     past it.
//
// Nothing durable lives in a key (§19.7). Nothing here runs unless the binary
// links MG2, MG5 and MG7: a read answers no route and a write ErrMailUnlinked.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/mxedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// MailRoute.Flags' bits.
const (
	// The name is the network's alias, not its label.
	MailRouteFlagAlias uint32 = 1 << iota
	// The name is a Team scope's: Host is mx.<scope>.
	MailRouteFlagScope
	// The name is a strict-mode custom MX host's full name.
	MailRouteFlagCustomHost
)

// The host every network's receivers listen at (§15.5), mail_host_key.host's
// and smtp/25/'s.
const mailRouteHost = "mx"

// One {mxr_<net>} value, which mxedgeservice.ParseMailRoute reads.
type MailRoute struct {
	NetworkId server.Id `json:"network_id"`
	// The network's live label, which the router's stream target
	// <label>:smtp/25/<host> names even when the key is an alias.
	Label string `json:"label"`
	// mx, or mx.<scope>: the router Finds <network_id>:smtp/25/<host>.
	Host  string `json:"host"`
	Flags uint32 `json:"flags"`
	// The receivers whose key for Host is published, newest first.
	ReceiverSidecarIds []server.Id `json:"receiver_sidecar_ids"`
}

// Tunables of the projection.
type MailRouteSettings struct {
	// A key expires this long after its last write. The pass renews every key
	// each round, so this bounds how long a route outlives a projection that
	// stopped. Non-positive keeps keys until they are deleted.
	RouteTtl time.Duration
	// The most receivers a value lists (plan-MAIL-hints #2: 64).
	ReceiverMaxCount int
	// Mail networks one run of the pass rewrites, and how often a round of
	// them starts again from the first.
	PageNetworkCount int
	// One Redis call's bound.
	CallTimeout time.Duration
	// Bounds what follows a committed change (followMailChange), whose request
	// may have ended.
	ChangeTimeout time.Duration
}

// An hour's expiry over a pass that renews within minutes.
func DefaultMailRouteSettings() *MailRouteSettings {
	return &MailRouteSettings{
		RouteTtl:         time.Hour,
		ReceiverMaxCount: 64,
		PageNetworkCount: 500,
		CallTimeout:      5 * time.Second,
		ChangeTimeout:    30 * time.Second,
	}
}

// The Redis key of name's route: the router's own (mxedgeservice.MailRouteKey).
func MailRouteKey(name string) string {
	return mxedgeservice.MailRouteKey(name)
}

// The key the pass sets at the end of a run: while it stands, Redis has not
// been lost since the pass last wrote, and a run that finds it gone starts a
// round at once.
const mailRouteStandingKey = "{mxr_}standing"

// The routable part of an SNI under root: the router's own
// (mxedgeservice.MailRouteName), so the keys written here are the keys it
// reads. <net> of mx.<net>.<root>, which is a label or an alias, or
// <scope>.<net> of a scope's mx.<scope>.<net>.<root>; any other name is a
// custom MX host and routes by its full name. Lowercase, with no final dot.
// "" for an empty name.
func MailRouteName(root string, sni string) string {
	return mxedgeservice.MailRouteName(root, sni)
}

func mailRouteLinked() bool {
	return server.SidecarMg2Linked() && server.SidecarMg5Linked() && server.SidecarMg7Linked()
}

// Runs callback on Redis within settings' bound, a failure returned.
func mailRouteRedis(ctx context.Context, settings *MailRouteSettings, callback func(client server.RedisClient) error) error {
	callCtx, cancel := context.WithTimeout(ctx, settings.CallTimeout)
	defer cancel()
	return server.RedisWithDeadline(callCtx, callback)
}

// The route name stands at, nil when it routes nothing: the router's read,
// behind its in-process cache (MAIL-M7-19).
func GetMailRoute(ctx context.Context, name string) (*MailRoute, error) {
	if name == "" {
		return nil, nil
	}
	var route *MailRoute
	err := mailRouteRedis(ctx, DefaultMailRouteSettings(), func(client server.RedisClient) error {
		value, err := client.Get(ctx, MailRouteKey(name)).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		if err != nil {
			return err
		}
		decoded := &MailRoute{}
		if err := json.Unmarshal(value, decoded); err != nil || decoded.NetworkId == (server.Id{}) || decoded.Host == "" {
			// not a value this writes: no route, and the next projection rewrites it
			return nil
		}
		route = decoded
		return nil
	})
	return route, err
}

// What one network's projection asks of Redis.
type mailRouteChange struct {
	// name to its route
	routes map[string]*MailRoute
	// the network's names that route nothing
	removed []string
}

// One network's routes as Postgres has them now, in one read-only snapshot, and
// its Team scopes' as the process's scope source lists them (see the file
// header), read from memory before the snapshot.
func readMailRouteChange(ctx context.Context, networkId server.Id, root string, settings *MailRouteSettings) *mailRouteChange {
	scopeLabels, scopesKnown := dnsNetworkScopeLabels(ctx, networkId)
	change := &mailRouteChange{routes: map[string]*MailRoute{}}
	server.Tx(ctx, func(tx server.PgTx) {
		change.routes = map[string]*MailRoute{}
		change.removed = nil

		type labelRow struct {
			label string
			kind  string
			state string
			// another network received mail at the alias first (network_name_alias_model.go)
			noMail bool
		}
		labels := []*labelRow{}
		result, err := tx.Query(
			ctx,
			`SELECT label, kind, state FROM dns_label WHERE network_id = $1 AND root = $2 ORDER BY label`,
			networkId,
			root,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &labelRow{}
				server.Raise(result.Scan(&row.label, &row.kind, &row.state))
				labels = append(labels, row)
			}
		})

		for _, row := range labels {
			row.noMail = row.kind == DnsLabelKindAlias && networkNameNoMailInTx(ctx, tx, root, row.label, networkId)
		}

		// each scope host's published receivers, newest first, and every scope a key names in any state, so a
		// scope that stops routing has its names deleted
		scopeReceiverIds := map[string][]server.Id{}
		scopes := []string{}
		result, err = tx.Query(
			ctx,
			`
				SELECT host, receiver_sidecar_id, state FROM mail_host_key
				WHERE network_id = $1 AND host <> $2
				ORDER BY publish_time DESC, receiver_sidecar_id, spki_sha256
			`,
			networkId,
			mailRouteHost,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var host string
				var receiverSidecarId server.Id
				var state string
				server.Raise(result.Scan(&host, &receiverSidecarId, &state))
				scope, found := strings.CutPrefix(host, mailRouteHost+".")
				if !found || !isDnsCtLabel(scope) {
					continue
				}
				if !slices.Contains(scopes, scope) {
					scopes = append(scopes, scope)
				}
				receivers := scopeReceiverIds[scope]
				if state == string(MailHostKeyStatePublished) && !slices.Contains(receivers, receiverSidecarId) && len(receivers) < settings.ReceiverMaxCount {
					scopeReceiverIds[scope] = append(receivers, receiverSidecarId)
				}
			}
		})
		if scopesKnown {
			for _, scope := range scopeLabels {
				if isDnsCtLabel(scope) && !slices.Contains(scopes, scope) {
					scopes = append(scopes, scope)
				}
			}
		}
		slices.Sort(scopes)

		// the network's strict-mode MX hosts under the root
		customHosts := []string{}
		if dnsCustomHostLinked() {
			for _, row := range getNetworkDnsCustomHostsInTx(ctx, tx, networkId) {
				if row.Root == root && row.StrictMx() && row.State == sidecar.DnsCustomHostStateActive {
					customHosts = append(customHosts, row.Host)
				}
			}
		}

		// what routes nothing: every name the network's labels and scopes name
		for _, row := range labels {
			change.removed = append(change.removed, row.label)
			for _, scope := range scopes {
				change.removed = append(change.removed, scope+"."+row.label)
			}
		}
		change.removed = append(change.removed, customHosts...)
		if getMailNetworkInQuerier(ctx, tx, networkId) == nil {
			return
		}
		// suspended while the reason is set, a passed until included, as a write
		// to the zone is refused until the lift (getDnsZoneSuspendedInTx)
		if getDnsZoneSuspendedInTx(ctx, tx, root, networkId) {
			return
		}

		directMx := false
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM mail_direct_mx WHERE network_id = $1 AND state IN ($2, $3))`,
			networkId,
			string(MailDirectMxStateVerified),
			string(MailDirectMxStateFailing),
		).Scan(&directMx))

		withheld := []string{}
		result, err = tx.Query(
			ctx,
			`SELECT owner FROM network_dns_record WHERE network_id = $1 AND root = $2 AND kind = $3`,
			networkId,
			root,
			string(dnsservice.DnsRecordKindWithheld),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var owner string
				server.Raise(result.Scan(&owner))
				withheld = append(withheld, owner)
			}
		})

		receiverSidecarIds := []server.Id{}
		result, err = tx.Query(
			ctx,
			`
				SELECT receiver_sidecar_id FROM mail_host_key
				WHERE network_id = $1 AND host = $2 AND state = $3
				ORDER BY publish_time DESC, receiver_sidecar_id, spki_sha256
			`,
			networkId,
			mailRouteHost,
			string(MailHostKeyStatePublished),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var receiverSidecarId server.Id
				server.Raise(result.Scan(&receiverSidecarId))
				if !slices.Contains(receiverSidecarIds, receiverSidecarId) && len(receiverSidecarIds) < settings.ReceiverMaxCount {
					receiverSidecarIds = append(receiverSidecarIds, receiverSidecarId)
				}
			}
		})

		// the network's live label, which every route's stream target names
		networkLabel := ""
		for _, row := range labels {
			if row.kind == DnsLabelKindLabel && row.state == DnsLabelStateLive {
				networkLabel = row.label
			}
		}
		// whether a name's mail host routes: its label live, the network's label known, and nothing withholding it
		hostRoutes := func(row *labelRow, mailHost string) bool {
			return row.state == DnsLabelStateLive && !row.noMail && networkLabel != "" &&
				!slices.ContainsFunc(withheld, func(owner string) bool { return dnsOwnerAtOrBelow(mailHost, owner) })
		}

		change.removed = nil
		for _, row := range labels {
			// a direct MX points the network's own mx at its receivers (§12.8), so the routers carry none of it
			if directMx || !hostRoutes(row, mailRouteHost+"."+row.label+"."+root) {
				change.removed = append(change.removed, row.label)
				continue
			}
			route := &MailRoute{NetworkId: networkId, Label: networkLabel, Host: mailRouteHost, ReceiverSidecarIds: receiverSidecarIds}
			if row.kind == DnsLabelKindAlias {
				route.Flags |= MailRouteFlagAlias
			}
			change.routes[row.label] = route
		}
		for _, scope := range scopes {
			receivers := scopeReceiverIds[scope]
			listed := scopesKnown && slices.Contains(scopeLabels, scope)
			for _, row := range labels {
				name := scope + "." + row.label
				if !listed || len(receivers) == 0 || !hostRoutes(row, mailRouteHost+"."+name+"."+root) {
					change.removed = append(change.removed, name)
					continue
				}
				route := &MailRoute{
					NetworkId:          networkId,
					Label:              networkLabel,
					Host:               mailRouteHost + "." + scope,
					Flags:              MailRouteFlagScope,
					ReceiverSidecarIds: receivers,
				}
				if row.kind == DnsLabelKindAlias {
					route.Flags |= MailRouteFlagAlias
				}
				change.routes[name] = route
			}
		}
		for _, host := range customHosts {
			if networkLabel == "" || slices.ContainsFunc(withheld, func(owner string) bool {
				return dnsOwnerAtOrBelow(mailRouteHost+"."+networkLabel+"."+root, owner)
			}) {
				change.removed = append(change.removed, host)
				continue
			}
			change.routes[host] = &MailRoute{
				NetworkId:          networkId,
				Label:              networkLabel,
				Host:               mailRouteHost,
				Flags:              MailRouteFlagCustomHost,
				ReceiverSidecarIds: receiverSidecarIds,
			}
		}
	}, pgx.ReadOnly, pgx.RepeatableRead)
	return change
}

// Applies one network's change in one pipeline: each route set, each other
// name deleted. The keys sit in different slots, so the pipeline is no
// transaction: a failure leaves some written, and the next projection writes
// them all again.
func writeMailRouteChange(ctx context.Context, change *mailRouteChange, settings *MailRouteSettings) error {
	if len(change.routes) == 0 && len(change.removed) == 0 {
		return nil
	}
	values := map[string][]byte{}
	for name, route := range change.routes {
		value, err := json.Marshal(route)
		if err != nil {
			return err
		}
		values[name] = value
	}
	return mailRouteRedis(ctx, settings, func(client server.RedisClient) error {
		pipe := client.Pipeline()
		for name, value := range values {
			pipe.Set(ctx, MailRouteKey(name), value, max(settings.RouteTtl, 0))
		}
		for _, name := range change.removed {
			pipe.Del(ctx, MailRouteKey(name))
		}
		_, err := pipe.Exec(ctx)
		return err
	})
}

// What one network's projection did.
type MailRouteProjection struct {
	// The names that route, and the network's names whose key was deleted.
	Routed  []string
	Removed []string
}

// Writes networkId's routes under root as Postgres has them now (see the file
// header): called after every change that moves one, never inside the change's
// transaction, since Redis cannot join it. A failure leaves the keys as they
// were or partly written, and the pass rewrites them within its round, so a
// caller logs it and goes on.
func ProjectMailRoutes(ctx context.Context, networkId server.Id, root string) (*MailRouteProjection, error) {
	return projectMailRoutes(ctx, networkId, root, DefaultMailRouteSettings())
}

func projectMailRoutes(ctx context.Context, networkId server.Id, root string, settings *MailRouteSettings) (*MailRouteProjection, error) {
	if !mailRouteLinked() {
		return nil, ErrMailUnlinked
	}
	if root == "" {
		return nil, ErrDnsUnlinked
	}
	root = dnsLabelRoot(root)
	change := readMailRouteChange(ctx, networkId, root, settings)
	if err := writeMailRouteChange(ctx, change, settings); err != nil {
		return nil, err
	}
	projection := &MailRouteProjection{Routed: []string{}, Removed: change.removed}
	for name := range change.routes {
		projection.Routed = append(projection.Routed, name)
	}
	slices.Sort(projection.Routed)
	return projection, nil
}

// What follows a change of networkId's mail that has committed: its routes, and
// with edgeRecords §12.7's edge records before them. The change stands whether
// or not its caller still waits, so this ends with ChangeTimeout and not with
// ctx, and a failure, a read's panic among them, is logged as waits and is
// never the change's answer: the passes catch up.
func followMailChange(ctx context.Context, networkId server.Id, root string, edgeRecords bool, waits string) {
	settings := DefaultMailRouteSettings()
	followCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settings.ChangeTimeout)
	defer cancel()
	if edgeRecords {
		SyncDnsEdgeRecordsInProcess(followCtx, networkId, root)
	}
	var err error
	if server.HandleError(func() { _, err = projectMailRoutes(followCtx, networkId, root, settings) }) != nil {
		err = errors.New("their rows could not be read")
	}
	if err != nil {
		glog.Warningf("[mail]%s: %v\n", waits, err)
	}
}

// Where the pass stands between runs: carried in its task's arguments.
type MailRouteCursor struct {
	// The label map's serial the pass followed through, and the root's restore
	// serial it last saw (DnsLabelMap).
	Serial        uint64 `json:"serial"`
	RestoreSerial uint64 `json:"restore_serial"`
	// The last mail network this round rewrote; nil at a round's start.
	After *server.Id `json:"after,omitempty"`
	// Whether a cursor was ever taken: false reads the label map from its
	// start.
	Started bool `json:"started"`
}

// What one run of the pass did.
type MailRoutePass struct {
	// Where the next run starts.
	Cursor *MailRouteCursor `json:"cursor"`
	// Networks projected for a label map change, and for the round's page.
	ChangedNetworkCount int `json:"changed_network_count"`
	PageNetworkCount    int `json:"page_network_count"`
	// The round reached its end with this run.
	RoundDone bool `json:"round_done"`
	// Redis held no standing mark, so the round started again from the first
	// network.
	Rebuilt bool `json:"rebuilt"`
}

// One run of the pass under root (see the file header): the networks whose
// label map entry changed since cursor, then one page of the round over every
// mail network. The cursor moves only past what Redis took, so a failed run
// repeats its work. cursor nil starts from nothing.
func ProjectMailRoutesPass(ctx context.Context, root string, cursor *MailRouteCursor) (*MailRoutePass, error) {
	return projectMailRoutesPass(ctx, root, cursor, DefaultMailRouteSettings())
}

func projectMailRoutesPass(ctx context.Context, root string, cursor *MailRouteCursor, settings *MailRouteSettings) (*MailRoutePass, error) {
	if !mailRouteLinked() {
		return nil, ErrMailUnlinked
	}
	if root == "" {
		return nil, ErrDnsUnlinked
	}
	root = dnsLabelRoot(root)
	next := &MailRouteCursor{}
	if cursor != nil {
		*next = *cursor
	}
	pass := &MailRoutePass{Cursor: next}

	standing := false
	err := mailRouteRedis(ctx, settings, func(client server.RedisClient) error {
		count, err := client.Exists(ctx, mailRouteStandingKey).Result()
		standing = 0 < count
		return err
	})
	if err != nil {
		return pass, err
	}
	if !standing && next.After != nil {
		// Redis lost what the round wrote: start it again
		next.After = nil
		pass.Rebuilt = true
	}

	// the label map's changes: suspensions, aliases, tombstones, deletions
	var labelMap *DnsLabelMap
	if next.Started {
		labelMap, err = DnsLabelMapSince(ctx, root, next.Serial)
	} else {
		labelMap, err = DnsLabelMapSnapshot(ctx, root)
	}
	if err != nil {
		return pass, err
	}
	if next.Started && labelMap.RestoreSerial != next.RestoreSerial {
		// a restore can leave the cursor above every restored row's serial
		// (DnsLabelMap): read the map whole
		labelMap, err = DnsLabelMapSnapshot(ctx, root)
		if err != nil {
			return pass, err
		}
	}
	changedNetworkIds := []server.Id{}
	for _, entry := range labelMap.Entries {
		if entry.NetworkId != nil && !slices.Contains(changedNetworkIds, *entry.NetworkId) {
			changedNetworkIds = append(changedNetworkIds, *entry.NetworkId)
		}
		if entry.NetworkId == nil {
			// a restore's ownerless name routes nothing (§12.5)
			if err := writeMailRouteChange(ctx, &mailRouteChange{removed: []string{entry.Label}}, settings); err != nil {
				return pass, err
			}
		}
	}
	for _, networkId := range changedNetworkIds {
		if _, err := projectMailRoutes(ctx, networkId, root, settings); err != nil {
			return pass, err
		}
		pass.ChangedNetworkCount += 1
	}
	next.Serial = labelMap.Serial
	next.RestoreSerial = labelMap.RestoreSerial
	next.Started = true

	// the round's page
	pageNetworkIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		pageNetworkIds = []server.Id{}
		args := []any{max(settings.PageNetworkCount, 1)}
		after := ``
		if next.After != nil {
			args = append(args, *next.After)
			after = ` WHERE $2 < network_id`
		}
		result, err := conn.Query(
			ctx,
			`SELECT network_id FROM mail_network`+after+` ORDER BY network_id LIMIT $1`,
			args...,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				pageNetworkIds = append(pageNetworkIds, networkId)
			}
		})
	})
	for _, networkId := range pageNetworkIds {
		if _, err := projectMailRoutes(ctx, networkId, root, settings); err != nil {
			return pass, err
		}
		pass.PageNetworkCount += 1
		next.After = &networkId
	}
	if len(pageNetworkIds) < max(settings.PageNetworkCount, 1) {
		next.After = nil
		pass.RoundDone = true
	}
	err = mailRouteRedis(ctx, settings, func(client server.RedisClient) error {
		return client.Set(ctx, mailRouteStandingKey, "1", 0).Err()
	})
	return pass, err
}

// POST /mail/enable's write (§15.15; R-MAIL-11, D-MAIL-1): the network's
// mail_network row and §12's mail records in one transaction, so mail is never
// on in one and off in the other, then its routes. network_verified is not
// asked: only MTA-STS and internet mail need it. Enabling again keeps the row
// and its create_time and writes no record. A restoring root answers
// dnsservice.ErrDnsRestoring and a suspended zone ErrDnsZoneSuspended, with
// nothing written; a binary without MG2, MG5 and MG7 answers ErrMailUnlinked.
// While an Owner's or Admin's off stands it answers ErrMailTurnedOff, and their
// own act, EnableMailAgain, is what turns mail on (owner decision 1257).
// The M8 MTA-STS publish is in this transaction (MAIL-M8-08): the row §13.9's
// ValidateListen asks before a receiver serves the policy, and §12.7's
// _mta-sts among the mail records, the id of the policy the receivers serve.
// Once it commits, §12.7's edge records follow (SyncDnsEdgeRecordsInProcess,
// best effort): the system publish's * stands on the mail_network row this
// wrote, so mta-sts.<net>.<root> answers at once rather than at the hourly pass.
func EnableMail(ctx context.Context, networkId server.Id, root string) (*MailNetwork, error) {
	if !mailRouteLinked() {
		return nil, ErrMailUnlinked
	}
	if root == "" {
		return nil, ErrDnsUnlinked
	}
	var mailNetwork *MailNetwork
	err := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			enabled, _, err := EnableMailInTx(ctx, tx, networkId)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			if _, err := DnsSetMailRecordsInTx(ctx, tx, networkId, root, true, nil); err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			mailNetwork = enabled
			// read committed, which the refusal rests on: EnableMailInTx's insert waits for a disable that runs meanwhile, and
			// only a read that takes its commit sees the off it left
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, err
	}
	// the system publish's * reads the row just committed; a sync that fails waits for the hourly pass, and the routes
	// for theirs
	followMailChange(ctx, networkId, root, true, "routes of a network enabled just now wait for the pass")
	return mailNetwork, nil
}

// The actions of the admin events that a network's mail turned off, and on again by an Owner or Admin, add (§7.11).
const (
	AdminEventActionMailDisable = "mail.disable"
	AdminEventActionMailEnable  = "mail.enable"
)

func init() {
	// the one command (§7.8) of ur admin mail disable and enable, whose use mailAdminAct spends in its transaction
	session.RegisterAdminCommandRoute(http.MethodPost, "/mail/disable")
	session.RegisterAdminCommandRoute(http.MethodPost, "/mail/enable-again")
}

// The caller may not turn mail off for the whole network, nor on again after that.
var ErrMailAdminRefused = errors.New("mail: not the network's owner or an admin")

// POST /mail/disable's write (§15.15; owner decision 1166): the way back from EnableMail, for the whole network, in one
// transaction, so mail is never off in one table and on in the other. Answers whether this call turned it off; mail that
// is off already, or was never on, changes nothing and records nothing.
//
//	goes   the mail_network row, so a send to the internet is refused from then on and a later enable starts §14.7's
//	       24 h again; §12's mail records in the network's zone and its Team scopes, whose MX becomes RFC 7505's null
//	       MX; every direct-MX row; and, once it commits, the {mxr_} routes and the system publish's *
//	stays  each receiver's published key with its TLSA, and each sender's DKIM selectors. A device publishes its key
//	       once and a retired selector is never published again, so taking them here would leave a network that turns
//	       mail on again with no receiver and no signature, and would fail mail that is still on its way. A device's
//	       removal takes them in either state (I-15). SPF's -all and _dmarc stay too, and so does all stored mail,
//	       which this server can't read
//	new    the mail_network_off row, who and when: until an Owner's or Admin's own act takes it back (EnableMailAgain),
//	       no device turns mail on (owner decision 1257)
//
// Its caller, a repeat of its command and its refusals are mailAdminAct's.
func DisableMail(clientSession *session.ClientSession, root string) (disabled bool, err error) {
	return mailAdminAct(clientSession, root, func(ctx context.Context, tx server.PgTx, networkId server.Id) (disabled bool, changed bool, err error) {
		disabled, err = disableMailInTx(ctx, tx, networkId, clientSession.ByJwt.UserId, root)
		if err != nil {
			return false, false, err
		}
		if disabled {
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionMailDisable, AdminEventTargetNetwork, &networkId))
		}
		return disabled, disabled, nil
	})
}

// POST /mail/enable-again's write (§15.15; owner decision 1257): turns mail on for the whole network as EnableMail does,
// and takes back the off that keeps the network's devices from it. The same person's act as DisableMail, its caller, a
// repeat of its command and its refusals mailAdminAct's. Mail that is on already keeps its row and its create_time.
func EnableMailAgain(clientSession *session.ClientSession, root string) (*MailNetwork, error) {
	return mailAdminAct(clientSession, root, func(ctx context.Context, tx server.PgTx, networkId server.Id) (*MailNetwork, bool, error) {
		mailNetwork, created := enableMailByAdminInTx(ctx, tx, networkId)
		if _, err := DnsSetMailRecordsInTx(ctx, tx, networkId, root, true, nil); err != nil {
			return nil, false, err
		}
		if created {
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionMailEnable, AdminEventTargetNetwork, &networkId))
		}
		return mailNetwork, true, nil
	})
}

// Runs act, which turns the whole network's mail off or on, in one transaction, and answers what it answered. The mail
// routes and the system publish follow once it commits, where act says that it changed something.
//
// It asks for a person: the owner's or a Team admin's own sign-in, or the one-command admin token they approved (§7.8).
// An API key, a connected app and a device's or agent's token are refused with ErrMailAdminRefused, whatever their
// scopes. A repeat of an admin token's command answers its first use, so it never undoes what was done since. A
// restoring root answers dnsservice.ErrDnsRestoring and a suspended zone ErrDnsZoneSuspended, with nothing written; a
// binary without MG2, MG5 and MG7 answers ErrMailUnlinked.
func mailAdminAct[T any](clientSession *session.ClientSession, root string, act func(ctx context.Context, tx server.PgTx, networkId server.Id) (answer T, changed bool, err error)) (T, error) {
	var none, answer T
	if !mailRouteLinked() {
		return none, ErrMailUnlinked
	}
	if root == "" {
		return none, ErrDnsUnlinked
	}
	if !mailIsAPersonsAct(clientSession) {
		return none, ErrMailAdminRefused
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	changed := false
	err := dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			refuse := func(err error) {
				panic(dnsWriteRefusal{err: err})
			}
			// a rerun starts over
			answer, changed = none, false
			if !personalNetworkOwnerInTx(ctx, tx, clientSession) && !teamCallerPermitsWithQuery(ctx, tx, clientSession, RolePermissionAdmin) {
				refuse(ErrMailAdminRefused)
			}
			adminCommand := clientSession.AdminCommand
			if adminCommand != nil {
				replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, server.NowUtc(), &answer)
				if err != nil {
					refuse(err)
				}
				if replay {
					return
				}
			}
			var err error
			if answer, changed, err = act(ctx, tx, networkId); err != nil {
				refuse(err)
			}
			if adminCommand != nil {
				if err := StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer); err != nil {
					refuse(err)
				}
			}
		}, server.TxReadCommitted)
	})
	if err != nil {
		return none, err
	}
	if changed {
		// the system publish's * reads the row this wrote or deleted; a sync that fails waits for the hourly pass, and the
		// routes for theirs, within its round: the zone's write moved the network in the label map
		followMailChange(ctx, networkId, root, true, "routes of a network whose mail was turned on or off just now wait for the pass")
	}
	return answer, nil
}

// Whether the credential is a person's own: a sign-in, or an admin token approved for this one command.
func mailIsAPersonsAct(clientSession *session.ClientSession) bool {
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil || byJwt.ApiKeyId != nil || byJwt.GuestMode || byJwt.LagGuest || clientSession.ApiKeyAuthenticated || clientSession.OauthClient != nil {
		return false
	}
	if clientSession.AdminCommand != nil {
		return requireAdminCommandTeamScope(clientSession) == nil
	}
	return !clientSession.UnsignedIdentity
}

// Takes the network's mail off in tx, false when it is off already. The mail_network row's lock comes first, as an
// enable's insert and a direct MX's naming take it, then the label's and the zone's with the records. userId is who did.
func disableMailInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, root string) (disabled bool, err error) {
	tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM mail_network WHERE network_id = $1`, networkId))
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO mail_network_off (network_id, user_id, off_time)
		VALUES ($1, $2, $3)
		ON CONFLICT (network_id) DO UPDATE SET user_id = excluded.user_id, off_time = excluded.off_time
		`,
		networkId,
		userId,
		server.NowUtc(),
	))
	if _, err := RemoveMailDirectMxInTx(ctx, tx, networkId); err != nil {
		return false, err
	}
	if _, err := DnsSetMailRecordsInTx(ctx, tx, networkId, root, false, nil); err != nil {
		return false, err
	}
	return true, nil
}

// GET /mail/status's body (QD-478): what a receiver reads at most every 30 s
// for RCPT's 452 4.2.2, what a device that missed a receiver_needed hint
// reads direct_mx from, and what a sending sidecar reads the network's strict
// custom domains from (QD-1129).
type MailStatus struct {
	// The network has a mail_network row.
	Enabled bool `json:"enabled"`
	// When an Owner or Admin turned mail off for the network, in Unix milliseconds; absent while it is on and where
	// nobody turned it off. Until their own act takes it back POST /mail/enable is refused (owner decision 1257). Not
	// who: a Team's admin events say that to its admins.
	TurnedOffTime int64 `json:"turned_off_time,omitempty"`
	// The network is at or past its storage limit (§20.7), or in a downgrade's grace its hosted mail repos take no
	// deposit: a chosen downgrade's at all, a lapse's past the storage limit the network had while paying (D-MAIL-20,
	// D-MAIL-21), so a receiver that still serves them answers RCPT 452 4.2.2. A Community receiver whose mail repos
	// are in its own store reads that store's cap instead (the sidecar's mail_grace.go).
	StorageFull bool `json:"storage_full"`
	// The network is spent (§20.6).
	Spent bool `json:"spent"`
	// The network names a direct MX, in any state (§15.4).
	DirectMx bool `json:"direct_mx"`
	// Only the active caller's assigned addresses, including pending probes. Other receivers' addresses stay private.
	DirectMxAddresses []string `json:"direct_mx_addresses"`
	// Customer domains whose ownership this network has verified. Receivers still resolve each alias through signed mailcfg.
	VerifiedDomains []string `json:"verified_domains"`
	// The sender may currently use a verified domain as its header From under the same entitlement as smtpedge.
	MaySendFromCustomDomains bool `json:"may_send_from_custom_domains"`
	// The network's verified custom domains in strict mode (QD-1129): each at
	// or above an active strict-mode MX host the network maps (§12.8 step 4),
	// whose mail's envelope is b.<domain>. The set smtpedge's gate derives
	// envelope_domain from (GetSmtpGateFacts), read through the same function
	// under the same settings, so the edge and the sender's bounce address
	// agree. Lowercase with no final dot, never null.
	StrictDomains []string `json:"strict_domains"`
}

// The network's mail status. A binary that does not link MG7 answers a status
// with mail off, and the strict domains as the gate's facts carry them.
func GetMailStatus(ctx context.Context, networkId server.Id) (*MailStatus, error) {
	return GetMailStatusWithSettings(ctx, networkId, DefaultSmtpCustomDomainSettings())
}

// GetMailStatus with the custom domains' settings, which must be the ones the
// gate's facts are read under (GetSmtpGateFactsWithSettings).
func GetMailStatusWithSettings(ctx context.Context, networkId server.Id, settings *SmtpCustomDomainSettings) (*MailStatus, error) {
	return GetMailReceiverStatus(ctx, networkId, server.Id{}, settings)
}

// The network status for one authenticated receiver. An unbound client has no direct listener to start.
func GetMailReceiverStatus(ctx context.Context, networkId server.Id, receiverId server.Id, settings *SmtpCustomDomainSettings) (*MailStatus, error) {
	verified, strict := smtpCustomDomainSets(ctx, networkId, settings)
	status := &MailStatus{
		StrictDomains:            strict,
		VerifiedDomains:          verified,
		MaySendFromCustomDomains: len(verified) != 0 && smtpMaySendFromCustomDomains(ctx, networkId, server.NowUtc(), settings),
		DirectMxAddresses:        []string{},
	}
	if !server.SidecarMg7Linked() {
		return status, nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		// one statement, so an off or on meanwhile is read wholly or not at all
		var offTime *time.Time
		server.Raise(conn.QueryRow(
			ctx,
			`
			SELECT
				EXISTS (SELECT 1 FROM mail_network WHERE network_id = $1),
				(SELECT off_time FROM mail_network_off WHERE network_id = $1)
			`,
			networkId,
		).Scan(&status.Enabled, &offTime))
		if offTime != nil {
			status.TurnedOffTime = offTime.UnixMilli()
		}
	})
	rows := ListMailDirectMx(ctx, networkId)
	status.DirectMx = len(rows) != 0
	for _, row := range rows {
		if receiverId != (server.Id{}) && row.ReceiverSidecarId == receiverId {
			status.DirectMxAddresses = append(status.DirectMxAddresses, row.Address.String())
		}
	}
	if server.SidecarMg2Linked() {
		state, err := GetNetworkQuotaState(ctx, networkId)
		if err != nil {
			return nil, err
		}
		if state != nil {
			status.StorageFull = state.StorageOver
			status.Spent = state.SpentTime != nil
		}
		status.StorageFull = status.StorageFull || mailGraceRefusesDeposits(ctx, networkId)
	}
	return status, nil
}

// Whether the network's downgrade grace refuses its hosted mail repos' deposits now (D-MAIL-20, D-MAIL-21), as evs's
// over-limit list does (networkDowngradeGraceOverLimit's MailRefusal): a chosen downgrade's always, a lapse's once
// the hosted count reaches the storage limit it fell from. False outside a grace. Read from the process's snapshot,
// with no Postgres read while it is warm (R-QUOTA-5).
func mailGraceRefusesDeposits(ctx context.Context, networkId server.Id) bool {
	grace := NetworkDowngradeGraceOf(ctx, networkId)
	if grace == nil {
		return false
	}
	return networkDowngradeGraceOverLimit(grace, networkHostedStoredByteCountOf(ctx, networkId)).MailRefusal != nil
}

// The name the mail host key effect registers under.
const RemovalEffectMailHostKey = "mail_host_key"

// The removal effect (I-15): each removed sidecar's published host keys retire
// in the deactivation's transaction, so no key of a removed receiver stays
// published. A direct MX that names it goes with MAIL-M7-23's effect, which
// also takes back §12.8's address record. Their TLSA goes in the same
// transaction by §12's effect (RemovalEffectDnsTlsa), whichever of the two
// runs first; §19.10 applying a removal again retires nothing. The network's
// routes follow at the pass, since Redis cannot join the transaction and the
// pass rewrites every mail network's keys each round. A binary that does not
// link MG7 has no rows and does nothing.
func applyMailHostKeyRemovalEffectInTx(ctx context.Context, tx server.PgTx, removal *Removal) error {
	if !server.SidecarMg7Linked() {
		return nil
	}
	subjects, err := removedSidecarsInTx(ctx, tx, removal)
	if err != nil {
		return err
	}
	for _, subject := range subjects {
		if _, err := RetireMailHostKeysInTx(ctx, tx, subject.NetworkId, subject.SubjectId); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	RegisterRemovalEffect(RemovalEffectMailHostKey, applyMailHostKeyRemovalEffectInTx)
}
