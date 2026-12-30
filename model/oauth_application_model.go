package model

// The applications a person approved at the consent page (oauth/grant.go), as the network they act for holds them:
// the list behind Account › Connected apps, the end of one, and the end of all of a member's.
//
//	held     oauth_consent, what the person approved, one row a person and application, which names the network of the
//	         last approval alone; oauth_authorization_code, a code waiting its minute; and oauth_refresh_token, the
//	         renewals, each naming its network
//	acts     an access token is checked without the database for an hour (oauth's AccessTokenDuration), and a renewal
//	         reads its row. So an end is rows first, which stop every renewal, and then a mark in Redis, which stops the
//	         tokens already issued
//	ended    by its approver, or by a team's Owner or Admin, one application at a time (oauth/application.go), and by
//	         the end of the approver's membership, or of a role that may approve one, every one (DenyNetworkMemberInTx, and
//	         the config log's MemberRevoke and its change of a role)
//	mark     {oauth_end_<network_id>_<user_id>} for every application of the person in the network, and the same with
//	         _<sha256 of the client id> for one: the second of the end, as Unix time. A token issued in that second or
//	         before it is refused, and one issued after a new approval is taken, since an approval takes a person
//	         longer than the second. The mark goes only forwards, and lives a little longer than the longest token. An
//	         ended membership's is set past its commit and holds that second, since until then an approval and its
//	         exchange can both pass beside the end
//	stands   the second line, for a path that forgets the end or a network that was deleted: an
//	         approval, a code's exchange and a renewal each ask, in their own transaction, whether the approver may
//	         still approve an application for the network (OauthApproverStandsInTx)
//
// A mark that Redis lost is not set again: what it would refuse runs out within the hour, as before there were marks.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The admin event word of an application that somebody other than its approver ended. The target is the approver, as
// the network's member: an event holds no text, so it can't name the application.
const AdminEventActionApplicationEnd = "application.end"

// The rows are ended and the mark is not set: the application's last access token still works. The same call again
// finishes it.
var ErrOauthApplicationUnmarked = errors.New("the application's end is not marked yet")

// Tunables of the ends (QD-702).
type OauthApplicationSettings struct {
	// How long a mark lives past the end it holds: longer than an access token (oauth's AccessTokenDuration) and the
	// clock skew a resource takes (mcp's AccessTokenClockSkew). Positive.
	MarkLifetime time.Duration
	// When a member's end tries its mark again.
	MarkRetryDelay time.Duration
	// How long one read of the marks may take, which every request with an access token waits for, and one write.
	MarkReadTimeout  time.Duration
	MarkWriteTimeout time.Duration
}

// A fresh value each call.
func DefaultOauthApplicationSettings() *OauthApplicationSettings {
	return &OauthApplicationSettings{
		MarkLifetime:     75 * time.Minute,
		MarkRetryDelay:   5 * time.Second,
		MarkReadTimeout:  2 * time.Second,
		MarkWriteTimeout: 5 * time.Second,
	}
}

// Whether the user may have an application act for the network now, read in the caller's transaction: in a team, a
// member whose role or rights may approve one (POST /oauth/authorize's permission, api/route_permission.go), and elsewhere the
// network's own person. False for a network that is gone.
func OauthApproverStandsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id) (stands bool) {
	if server.SidecarMg6Linked() {
		team := false
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)`,
			networkId,
		).Scan(&team))
		if team {
			member := GetNetworkMemberOfUserInTx(ctx, tx, networkId, userId)
			return member != nil && !member.Pending && member.Access().Permits(RolePermissionKeys)
		}
	}
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1 AND admin_user_id = $2)`,
		networkId,
		userId,
	).Scan(&stands))
	return
}

// An application as one approver holds it in one network.
type OauthApplication struct {
	UserId   server.Id
	ClientId string
	Scopes   []string
	// the last approval
	ApproveTime time.Time
	// the last renewal, or the first token of an approval that has not renewed; nil where the application holds no
	// refresh token, so it can't come back without the person
	RenewTime *time.Time
}

// The applications each of the users approved for the network, the last approved first.
func ListOauthApplications(ctx context.Context, networkId server.Id, userIds []server.Id, now time.Time) []*OauthApplication {
	applications := []*OauthApplication{}
	if len(userIds) == 0 {
		return applications
	}
	server.Db(ctx, func(conn server.PgConn) {
		applications = applications[:0]
		type applicationKey struct {
			userId   server.Id
			clientId string
		}
		byKey := map[applicationKey]*OauthApplication{}
		add := func(userId server.Id, clientId string, scope string, approveTime time.Time) *OauthApplication {
			key := applicationKey{userId: userId, clientId: clientId}
			application := byKey[key]
			if application == nil {
				application = &OauthApplication{UserId: userId, ClientId: clientId, Scopes: []string{}}
				byKey[key] = application
				applications = append(applications, application)
			}
			for _, one := range strings.Fields(scope) {
				if !slices.Contains(application.Scopes, one) {
					application.Scopes = append(application.Scopes, one)
				}
			}
			if application.ApproveTime.Before(approveTime) {
				application.ApproveTime = approveTime
			}
			return application
		}
		result, err := conn.Query(
			ctx,
			`
				SELECT user_id, client_id, scope, auth_time, create_time
				FROM oauth_refresh_token
				WHERE
					user_id = ANY($1) AND
					network_id = $2 AND
					rotate_time IS NULL AND
					revoke_time IS NULL AND
					$3 < expire_time
			`,
			userIds,
			networkId,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userId server.Id
				var clientId, scope string
				var approveTime, createTime time.Time
				server.Raise(result.Scan(&userId, &clientId, &scope, &approveTime, &createTime))
				application := add(userId, clientId, scope, approveTime)
				if application.RenewTime == nil || application.RenewTime.Before(createTime) {
					application.RenewTime = &createTime
				}
			}
		})
		// an approval whose refresh token is gone, or that never had one, is still remembered: the application gets
		// back in without asking until it is ended
		result, err = conn.Query(
			ctx,
			`
				SELECT user_id, client_id, scope, update_time
				FROM oauth_consent
				WHERE user_id = ANY($1) AND network_id = $2
			`,
			userIds,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userId server.Id
				var clientId, scope string
				var approveTime time.Time
				server.Raise(result.Scan(&userId, &clientId, &scope, &approveTime))
				add(userId, clientId, scope, approveTime)
			}
		})
	})
	slices.SortFunc(applications, func(a *OauthApplication, b *OauthApplication) int {
		if c := b.ApproveTime.Compare(a.ApproveTime); c != 0 {
			return c
		}
		if c := a.UserId.Cmp(b.UserId); c != 0 {
			return c
		}
		return strings.Compare(a.ClientId, b.ClientId)
	})
	return applications
}

// One end: every application the user approved for the network, or with ClientId that one alone.
type OauthApplicationsEnd struct {
	NetworkId server.Id `json:"network_id"`
	UserId    server.Id `json:"user_id"`
	ClientId  string    `json:"client_id,omitempty"`
	// what was issued at it or before it is refused
	EndTime time.Time `json:"end_time"`
}

// A resource whose tokens the application was issued for the network, and the last of them.
type OauthApplicationResource struct {
	Resource      string
	LastTokenTime time.Time
}

// What an end found.
type EndedOauthApplications struct {
	// what its mark takes
	End *OauthApplicationsEnd
	// the applications whose approval, code or renewal it ended, in order: none where an earlier call ended them all
	ClientIds []string
	// what the approvals it can still read allowed, those an earlier call ended included
	Scopes    []string
	Resources []*OauthApplicationResource
}

// Ends the user's applications for the network in the caller's transaction, one or all (clientId ""): the remembered
// approvals, the codes not exchanged yet, and every refresh token. The caller sets the mark once the transaction has
// committed (SetOauthApplicationsEndMark, or OweOauthApplicationsEndMarkInTx for it).
//
// Nothing issued beside it gets away. A code's exchange locks the code's row and a renewal the token's, each to its
// commit, and each writes its successor in the same transaction. Under read committed an end that waited for one sees
// the successor in its next statement, so it ends tokens until none is left. Under repeatable read the wait fails the
// end's transaction, and server.Tx runs it again. One that waited for the end finds its row deleted or revoked.
//
// The end's time is the latest of now and what the database says was issued, so an instance whose clock runs ahead of
// this one issued nothing after it.
func EndOauthApplicationsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, clientId string, now time.Time) *EndedOauthApplications {
	endTime := now.UTC()
	clientIds := map[string]bool{}
	scopes := []string{}
	resources := map[string]time.Time{}
	issued := func(scope string, resource string, issueTime time.Time) {
		for _, one := range strings.Fields(scope) {
			if !slices.Contains(scopes, one) {
				scopes = append(scopes, one)
			}
		}
		if resource != "" && resources[resource].Before(issueTime) {
			resources[resource] = issueTime
		}
		if endTime.Before(issueTime) {
			endTime = issueTime
		}
	}

	// the codes first: an exchange that got ahead has written its refresh token by the time its code's row is free. A
	// published site's sign-in is no application's, and its code, whose client is the resource it asks, has its own end
	// (endNetworkMemberChargeGrantsInTx)
	result, err := tx.Query(
		ctx,
		`
			DELETE FROM oauth_authorization_code
			WHERE
				user_id = $1 AND network_id = $2 AND ($3::text = '' OR client_id = $3::text) AND redeem_time IS NULL AND
				client_id <> resource
			RETURNING client_id
		`,
		userId,
		networkId,
		clientId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var endedClientId string
			server.Raise(result.Scan(&endedClientId))
			clientIds[endedClientId] = true
		}
	})
	// an approval is remembered once for all of the person's networks, by the last one's name. Ending one application
	// forgets it whatever network it names, since it would let the application back into this one unasked
	result, err = tx.Query(
		ctx,
		`
			DELETE FROM oauth_consent
			WHERE user_id = $1 AND (($3::text = '' AND network_id = $2) OR client_id = $3::text)
			RETURNING client_id, network_id, scope
		`,
		userId,
		networkId,
		clientId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var endedClientId, scope string
			var consentNetworkId server.Id
			server.Raise(result.Scan(&endedClientId, &consentNetworkId, &scope))
			if consentNetworkId == networkId {
				clientIds[endedClientId] = true
				issued(scope, "", time.Time{})
			}
		}
	})
	for {
		endedCount := 0
		result, err = tx.Query(
			ctx,
			`
				UPDATE oauth_refresh_token
				SET revoke_time = $4
				WHERE user_id = $1 AND network_id = $2 AND ($3::text = '' OR client_id = $3::text) AND revoke_time IS NULL
				RETURNING client_id, rotate_time IS NULL AND $4 < expire_time
			`,
			userId,
			networkId,
			clientId,
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var endedClientId string
				var live bool
				server.Raise(result.Scan(&endedClientId, &live))
				endedCount += 1
				if live {
					clientIds[endedClientId] = true
				}
			}
		})
		if endedCount == 0 {
			break
		}
	}

	// what was issued: each refresh token was written right after its access token was signed, by the same clock, and a
	// code's exchange marks the code right after its own
	result, err = tx.Query(
		ctx,
		`
			SELECT scope, resource, create_time
			FROM oauth_refresh_token
			WHERE user_id = $1 AND network_id = $2 AND ($3::text = '' OR client_id = $3::text)
			UNION ALL
			SELECT scope, resource, redeem_time
			FROM oauth_authorization_code
			WHERE user_id = $1 AND network_id = $2 AND ($3::text = '' OR client_id = $3::text) AND redeem_time IS NOT NULL
		`,
		userId,
		networkId,
		clientId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var scope, resource string
			var issueTime time.Time
			server.Raise(result.Scan(&scope, &resource, &issueTime))
			issued(scope, resource, issueTime.UTC())
		}
	})

	ended := &EndedOauthApplications{
		End:       &OauthApplicationsEnd{NetworkId: networkId, UserId: userId, ClientId: clientId, EndTime: endTime},
		ClientIds: []string{},
		Scopes:    scopes,
		Resources: []*OauthApplicationResource{},
	}
	for endedClientId := range clientIds {
		ended.ClientIds = append(ended.ClientIds, endedClientId)
	}
	slices.Sort(ended.ClientIds)
	for resource, lastTokenTime := range resources {
		ended.Resources = append(ended.Resources, &OauthApplicationResource{Resource: resource, LastTokenTime: lastTokenTime})
	}
	slices.SortFunc(ended.Resources, func(a *OauthApplicationResource, b *OauthApplicationResource) int {
		return strings.Compare(a.Resource, b.Resource)
	})
	return ended
}

// Ends every application the member's user approved for the network, in the transaction that ends the membership, and
// owes the mark. Answers how many applications it ended.
func endNetworkMemberApplicationsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, at time.Time) int64 {
	ended := EndOauthApplicationsInTx(ctx, tx, networkId, userId, "", at)
	OweOauthApplicationsEndMarkInTx(ctx, tx, ended.End)
	return int64(len(ended.ClientIds))
}

func oauthApplicationsEndKey(networkId server.Id, userId server.Id) string {
	return fmt.Sprintf("{oauth_end_%s_%s}", networkId, userId)
}

// In the slot of the person's own key, so one read answers both. A client id can be a URL of 1024 characters.
func oauthApplicationEndKey(networkId server.Id, userId server.Id, clientId string) string {
	digest := sha256.Sum256([]byte(clientId))
	return oauthApplicationsEndKey(networkId, userId) + "_" + hex.EncodeToString(digest[:])
}

// Sets the mark unless it holds a later end. ARGV: the end's second, and when the mark goes, in milliseconds.
var oauthApplicationsEndScript = server.NewRedisScript("oauth_applications_end", `
local current = redis.call('GET', KEYS[1])
if current and tonumber(ARGV[1]) <= tonumber(current) then
    return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'PXAT', ARGV[2])
return 1
`)

// Marks the end: from here on every token it ended is refused where the mark is read. Setting it again changes nothing.
// ErrOauthApplicationUnmarked when Redis did not take it.
func SetOauthApplicationsEndMark(ctx context.Context, end *OauthApplicationsEnd) (returnErr error) {
	key := oauthApplicationsEndKey(end.NetworkId, end.UserId)
	if end.ClientId != "" {
		key = oauthApplicationEndKey(end.NetworkId, end.UserId, end.ClientId)
	}
	settings := DefaultOauthApplicationSettings()
	goneTime := end.EndTime.Add(settings.MarkLifetime)
	if !server.NowUtc().Before(goneTime) {
		// nothing it ended is still alive
		return nil
	}
	markCtx, cancel := context.WithTimeout(ctx, settings.MarkWriteTimeout)
	defer cancel()
	server.HandleError(func() {
		server.Redis(markCtx, func(r server.RedisClient) {
			server.Raise(oauthApplicationsEndScript.Run(markCtx, r, []string{key}, end.EndTime.Unix(), goneTime.UnixMilli()).Err())
		})
	}, func(err error) {
		returnErr = fmt.Errorf("%w: %w", ErrOauthApplicationUnmarked, err)
	})
	return
}

// Whether a token issued at issueTime to the application, for the user in the network, was ended since. An error when
// Redis did not answer: whether the token was ended is then unknown.
func OauthApplicationEnded(ctx context.Context, networkId server.Id, userId server.Id, clientId string, issueTime time.Time) (ended bool, returnErr error) {
	markCtx, cancel := context.WithTimeout(ctx, DefaultOauthApplicationSettings().MarkReadTimeout)
	defer cancel()
	server.HandleError(func() {
		server.Redis(markCtx, func(r server.RedisClient) {
			ended = false
			marks, err := r.MGet(markCtx, oauthApplicationsEndKey(networkId, userId), oauthApplicationEndKey(networkId, userId, clientId)).Result()
			server.Raise(err)
			for _, mark := range marks {
				text, ok := mark.(string)
				if !ok {
					continue
				}
				endSecond, err := strconv.ParseInt(text, 10, 64)
				server.Raise(err)
				ended = ended || issueTime.Unix() <= endSecond
			}
		})
	}, func(err error) {
		returnErr = err
	})
	return
}

type MarkOauthApplicationsEndArgs struct {
	End *OauthApplicationsEnd `json:"end"`
}

type MarkOauthApplicationsEndResult struct {
}

// Owes the end's mark in the caller's transaction, for an end that answers nobody who could call again: a task, which
// retries until the mark is set, is scheduled with the transaction, and after the commit this process sets it at once.
func OweOauthApplicationsEndMarkInTx(ctx context.Context, tx server.PgTx, end *OauthApplicationsEnd) {
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	task.ScheduleTaskInTx(
		tx,
		MarkOauthApplicationsEnd,
		&MarkOauthApplicationsEndArgs{End: end},
		owner,
		task.Priority(task.TaskPriorityFastest),
	)
	server.AddTxPostCommit(tx, "oauth_end/"+end.NetworkId.String()+"/"+end.UserId.String(), func() any {
		if Testing_OauthApplicationsEndSkipPostCommit != nil && Testing_OauthApplicationsEndSkipPostCommit() {
			return nil
		}
		markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), server.TxPostCommitTimeout)
		defer cancel()
		// The end is asked before the commit, and until the commit the approver still stands to every other transaction.
		// An approval and its exchange that both began past the end's statements were not waited for, and their token can
		// be of a later second than the end. So the mark holds this one, by the clock the token was signed by
		committed := *end
		if now := server.NowUtc(); committed.EndTime.Before(now) {
			committed.EndTime = now
		}
		// a failure is left to the task, whose mark holds the end's own second
		SetOauthApplicationsEndMark(markCtx, &committed)
		return nil
	})
}

// Whether the mark after the commit is skipped, as a crash between the two would: the task alone then sets it. nil in
// production.
var Testing_OauthApplicationsEndSkipPostCommit func() bool

// Sets the mark an ended membership owes, again after MarkRetryDelay until Redis takes it.
func MarkOauthApplicationsEnd(args *MarkOauthApplicationsEndArgs, clientSession *session.ClientSession) (*MarkOauthApplicationsEndResult, error) {
	if err := SetOauthApplicationsEndMark(clientSession.Ctx, args.End); err != nil {
		return nil, task.WithRetryDelay(err, DefaultOauthApplicationSettings().MarkRetryDelay)
	}
	return &MarkOauthApplicationsEndResult{}, nil
}

func MarkOauthApplicationsEndPost(args *MarkOauthApplicationsEndArgs, result *MarkOauthApplicationsEndResult, clientSession *session.ClientSession, tx server.PgTx) error {
	return nil
}

// The key of one application's mark, for tests that break it.
func Testing_OauthApplicationEndKey(networkId server.Id, userId server.Id, clientId string) string {
	return oauthApplicationEndKey(networkId, userId, clientId)
}
