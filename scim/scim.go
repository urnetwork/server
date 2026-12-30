// Package scim serves §7.6's SCIM 2.0 (RFC 7643, RFC 7644) for a team's IdP at /scim/v2/<network_id>/ (TEAM-M6-07;
// R-TEAM-4, D-TEAM-25, Q-TEAM-3, I-4, I-15).
//
// The IdP authenticates with the team's SCIM bearer, which the server keeps only hashed; this package compares the
// SHA-256 of the presented bearer with the network's in constant time. The hash is network_team.scim_token_sha256,
// which the team's Owner sets and clears with POST /network/scim-token (QD-828; model.SetNetworkScimToken), and
// NetworkTeamBearerSource reads it, which api's route set installs: a request whose network holds no hash, or another
// one, answers 401. Only a process with no source installed answers 503, and tests install their own.
//
//	users     a SCIM User is a member of the team, id its member_id, userName its email. Unsigned SCIM data adds no
//	          reader (§7.6): POST /Users of a person who is no member queues a user_create for an admin device to
//	          invite, its id the change's, and a member is never made here. The IdP keeps that id for good, so the
//	          person's join takes it as its member_id, whenever it comes. active=false, by PATCH or PUT, or a
//	          DELETE, denies the member at once (model.DenyNetworkMemberInTx: its row, its untagged clients, the
//	          auth keys and API keys its user made in the team, its rev/ object; QD-1211, QD-1214), ends every
//	          invitation the person could still accept, one sent twice or one that a first IdP sign-in waits
//	          for, so that only an invitation made after that lets them in, and queues its MemberRevoke, which is
//	          the removal only once an admin device, or for a member outside the AdminSet the indexer
//	          ServiceSettings.scim_signer names, signs it (D-TEAM-25); until then members still encrypt to its
//	          devices, which the console lists. The deactivated user reads active=false while its queued change
//	          lasts; a deleted one is gone from the DELETE on, as RFC 7644 §3.6 has it: every later request for its
//	          id answers 404 and no list holds it, so an IdP that asks again after a lost answer reads that it is
//	          done, and one that takes the person back provisions them anew. Of a person who has not joined,
//	          active=false or a DELETE withdraws the queued create, ends the invitations that keep its id, and
//	          denies a member who came in under its address otherwise: a first IdP sign-in made theirs before the
//	          IdP provisioned them. The invitations answer for the person's id once the queue has forgotten the
//	          create; lists and their filters read members and the queue alone. A person is whoever joined as an
//	          address the IdP provisioned, signs in with one, verified, or signed in through the team's IdP as one, by
//	          whichever address they were invited: the server ties them to the IdP's id as they join, as they sign in
//	          there and as they are provisioned. Whom nothing ties so is another person here, whom the IdP ends by the
//	          member_id that its list shows
//	waits     the end of an Owner or Admin whose signature a change of the team's admins still needs, of the last
//	          Owner, and of one whose team's log did not read, waits (model.NetworkAdminsLeft.Waits; owner decision
//	          1446). Their access ends at once all the same, as a suspension (model/network_member_suspend_model.go),
//	          and the answer is a deactivation's: active=false, or 204 of a DELETE, and the same again of a repeat.
//	          The Owners and Admins are told why it waits, and the end goes on by itself once it strands the team no
//	          longer. active=true before that brings the person back, unless somebody of the team suspended them too
//	groups    kept as the IdP tells them (model/network_directory_group_model.go), each change with an entry in the
//	          queue and the admin log. A role that follows a group in the team's signed policy ends for who leaves the
//	          group, by a signed statement of an admin device or the scim_signer
//	roles     never sync (§7.6): no attribute here sets one, and nobody gets one by a group before a person of the team
//	          said so by name
//	queue     every change lasts at most 7 days (model.NetworkScimSettings.ChangeRetention), and past the queue's
//	          bound a provisioning or a group change answers 429 with Retry-After. What takes people out of a group is
//	          written all the same, without an entry in the queue: a role may end by it
//
// A response never carries the bearer, and errors carry fixed text. The network must be a team. What gives access, a
// person provisioned or a group changed, needs the team tier; a team whose plan lapsed keeps its members and their
// sign-ins (§20.7's downgrade row), so its IdP still reads its users and still ends one.
package scim

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// RFC 7643's and RFC 7644's schema URNs, and SCIM's media type.
const (
	schemaUser                  = "urn:ietf:params:scim:schemas:core:2.0:User"
	schemaGroup                 = "urn:ietf:params:scim:schemas:core:2.0:Group"
	schemaListResponse          = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	schemaPatchOp               = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	schemaError                 = "urn:ietf:params:scim:api:messages:2.0:Error"
	schemaServiceProviderConfig = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	schemaResourceType          = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	schemaSchema                = "urn:ietf:params:scim:schemas:core:2.0:Schema"
	scimContentType             = "application/scim+json"
	// RFC 7644 §3.12's scimType values this package answers
	scimTypeInvalidFilter = "invalidFilter"
	scimTypeInvalidSyntax = "invalidSyntax"
	scimTypeInvalidValue  = "invalidValue"
	scimTypeUniqueness    = "uniqueness"
	scimTypeTooMany       = "tooMany"
)

// Tunables of the SCIM surface.
type ScimSettings struct {
	// The most resources one list answers, and the count a list without one asks: 100, RFC 7644 §3.4.2.4's count
	// capped where a page stays one response.
	ListMaxCount int
	// The longest request body read: 64 KiB, past a PUT of a group of ListMaxCount members.
	RequestMaxByteCount int64
	// The most operations one PATCH carries: 64.
	PatchMaxOperationCount int
	// The most members one group request names: 1,000.
	GroupMaxMemberCount int
	// When an IdP is asked to try again a change the full queue refused: 1 h, as changes leave the queue by a person's
	// join, by the IdP's own withdrawal of one or by their age.
	QueueFullRetryAfter time.Duration
	// The queue's tunables, its 7-day retention among them.
	Queue *model.NetworkScimSettings
}

func DefaultScimSettings() *ScimSettings {
	return &ScimSettings{
		ListMaxCount:           100,
		RequestMaxByteCount:    64 * 1024,
		PatchMaxOperationCount: 64,
		GroupMaxMemberCount:    1000,
		QueueFullRetryAfter:    time.Hour,
		Queue:                  model.DefaultNetworkScimSettings(),
	}
}

// Where the team's SCIM bearer's hash comes from.
type BearerSource interface {
	// SHA-256 of the network's SCIM bearer, false when the network has none, so SCIM is off for it.
	BearerSha256(ctx context.Context, networkId server.Id) ([]byte, bool)
}

var bearerSource atomic.Pointer[BearerSource]

// Installs the process's bearer source; nil removes it, and every request answers 503.
func SetBearerSource(source BearerSource) {
	if source == nil {
		bearerSource.Store(nil)
		return
	}
	bearerSource.Store(&source)
}

func currentBearerSource() BearerSource {
	source := bearerSource.Load()
	if source == nil {
		return nil
	}
	return *source
}

// The source over network_team.scim_token_sha256 (model.GetNetworkTeamScimTokenSha256), which POST
// /network/scim-token sets and clears (QD-828): what api installs. It reads the primary at each request, so a new
// bearer or a removal holds from its commit on, and holds no state, so installing it again changes nothing.
func NetworkTeamBearerSource() BearerSource {
	return networkTeamBearerSource{}
}

type networkTeamBearerSource struct{}

func (self networkTeamBearerSource) BearerSha256(ctx context.Context, networkId server.Id) ([]byte, bool) {
	return model.GetNetworkTeamScimTokenSha256(ctx, networkId)
}

// What the handlers depend on apart from the database, so tests can replace it.
type service struct {
	settings    *ScimSettings
	now         func() time.Time
	requireTier func(ctx context.Context, networkId server.Id) error
	// the signatures a change of the team's admins takes
	adminSignatures func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error)
}

var defaultService atomic.Pointer[service]

func init() {
	defaultService.Store(&service{
		settings:        DefaultScimSettings(),
		now:             server.NowUtc,
		requireTier:     model.RequireTeamTier,
		adminSignatures: model.GetNetworkAdminSignatures,
	})
}

// Replaces the handlers' service for a test, until the returned restore.
func testingSetService(settings *ScimSettings, now func() time.Time, requireTier func(ctx context.Context, networkId server.Id) error) func() {
	previous := defaultService.Swap(&service{settings: settings, now: now, requireTier: requireTier, adminSignatures: model.GetNetworkAdminSignatures})
	return func() {
		defaultService.Store(previous)
	}
}

// Replaces what the handlers' service reads of the team's log for a test, until the returned restore.
func testingSetAdminSignatures(adminSignatures func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error)) func() {
	previous := defaultService.Load()
	changed := *previous
	changed.adminSignatures = adminSignatures
	defaultService.Store(&changed)
	return func() {
		defaultService.Store(previous)
	}
}

// The SCIM routes, which api serves (route_authz.go classifies each as public: the SCIM bearer is a credential of
// its own kind).
func Routes() []*router.Route {
	return []*router.Route{
		router.NewRoute("GET", "/scim/v2/([^/]+)/ServiceProviderConfig", ServiceProviderConfigHandler),
		router.NewRoute("GET", "/scim/v2/([^/]+)/ResourceTypes", ResourceTypesHandler),
		router.NewRoute("GET", "/scim/v2/([^/]+)/Schemas", SchemasHandler),
		router.NewRoute("GET", "/scim/v2/([^/]+)/Users", UsersHandler),
		router.NewRoute("POST", "/scim/v2/([^/]+)/Users", UsersHandler),
		router.NewRoute("GET", "/scim/v2/([^/]+)/Users/([^/]+)", UserHandler),
		router.NewRoute("PUT", "/scim/v2/([^/]+)/Users/([^/]+)", UserHandler),
		router.NewRoute("PATCH", "/scim/v2/([^/]+)/Users/([^/]+)", UserHandler),
		router.NewRoute("DELETE", "/scim/v2/([^/]+)/Users/([^/]+)", UserHandler),
		router.NewRoute("GET", "/scim/v2/([^/]+)/Groups", GroupsHandler),
		router.NewRoute("POST", "/scim/v2/([^/]+)/Groups", GroupsHandler),
		router.NewRoute("GET", "/scim/v2/([^/]+)/Groups/([^/]+)", GroupHandler),
		router.NewRoute("PUT", "/scim/v2/([^/]+)/Groups/([^/]+)", GroupHandler),
		router.NewRoute("PATCH", "/scim/v2/([^/]+)/Groups/([^/]+)", GroupHandler),
		router.NewRoute("DELETE", "/scim/v2/([^/]+)/Groups/([^/]+)", GroupHandler),
	}
}

// RFC 7644 §3.12's error.
type scimError struct {
	Schemas  []string `json:"schemas"`
	Status   string   `json:"status"`
	ScimType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

func writeScim(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", scimContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if value != nil {
		json.NewEncoder(w).Encode(value)
	}
}

func writeScimError(w http.ResponseWriter, status int, scimType string, detail string) {
	writeScim(w, status, &scimError{Schemas: []string{schemaError}, Status: strconv.Itoa(status), ScimType: scimType, Detail: detail})
}

// One authorized request: its network and session.
type scimRequest struct {
	service       *service
	networkId     server.Id
	clientSession *session.ClientSession
	r             *http.Request
}

// Authorizes the request: a network id in the path, a bearer source installed, the network's bearer presented, and a
// team. False after writing the refusal. The caller cancels the session.
func authorize(w http.ResponseWriter, r *http.Request) (*scimRequest, bool) {
	self := defaultService.Load()
	pathValues := router.GetPathValues(r)
	if len(pathValues) < 1 {
		writeScimError(w, http.StatusNotFound, "", "Not found.")
		return nil, false
	}
	networkId, err := server.ParseId(pathValues[0])
	if err != nil {
		writeScimError(w, http.StatusNotFound, "", "Not found.")
		return nil, false
	}
	if !server.SidecarMg6Linked() {
		writeScimError(w, http.StatusServiceUnavailable, "", "SCIM is not available.")
		return nil, false
	}
	source := currentBearerSource()
	if source == nil {
		writeScimError(w, http.StatusServiceUnavailable, "", "SCIM is not available.")
		return nil, false
	}
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		writeScimError(w, http.StatusInternalServerError, "", "Please try again.")
		return nil, false
	}
	refuse := func(status int, detail string) (*scimRequest, bool) {
		clientSession.Cancel()
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
		}
		writeScimError(w, status, "", detail)
		return nil, false
	}
	authorization := r.Header.Get("Authorization")
	if len(authorization) <= len("bearer ") || !strings.EqualFold(authorization[:len("bearer ")], "bearer ") {
		return refuse(http.StatusUnauthorized, "A SCIM bearer is required.")
	}
	presented := sha256.Sum256([]byte(authorization[len("bearer "):]))
	stored, ok := source.BearerSha256(clientSession.Ctx, networkId)
	if !ok || len(stored) != sha256.Size || subtle.ConstantTimeCompare(stored, presented[:]) != 1 {
		return refuse(http.StatusUnauthorized, "The SCIM bearer is not valid.")
	}
	if !model.NetworkIsTeam(clientSession.Ctx, networkId) {
		return refuse(http.StatusForbidden, "The network is not a team.")
	}
	return &scimRequest{service: self, networkId: networkId, clientSession: clientSession, r: r}, true
}

// Whether the team may provision people and change groups: the team tier. False after writing the refusal.
func (self *scimRequest) admitProvisioning(w http.ResponseWriter) bool {
	if self.service.requireTier(self.clientSession.Ctx, self.networkId) != nil {
		writeScimError(w, http.StatusForbidden, "", "The team's plan takes no new people or groups from its IdP. An Owner renews it; people are still removed.")
		return false
	}
	return true
}

// The request's body, decoded strictly enough to refuse what is not JSON, within the bound. False after writing the
// refusal.
func (self *scimRequest) decode(w http.ResponseWriter, value any) bool {
	body, err := io.ReadAll(io.LimitReader(self.r.Body, self.service.settings.RequestMaxByteCount+1))
	if err != nil || self.service.settings.RequestMaxByteCount < int64(len(body)) {
		writeScimError(w, http.StatusRequestEntityTooLarge, scimTypeTooMany, "The request is too large.")
		return false
	}
	if err := json.Unmarshal(body, value); err != nil {
		writeScimError(w, http.StatusBadRequest, scimTypeInvalidSyntax, "The request is not valid JSON.")
		return false
	}
	return true
}

// The resource's location under the api's origin, or its path where the origin is unknown.
func (self *scimRequest) location(resourceType string, id string) string {
	path := fmt.Sprintf("/scim/v2/%s/%s/%s", self.networkId, resourceType, id)
	if origin, err := session.DpopApiOrigin(); err == nil {
		return origin + path
	}
	return path
}

// The oldest create_time a queued change may have and still be read.
func (self *scimRequest) minCreateTime() time.Time {
	return self.service.now().Add(-self.service.settings.Queue.ChangeRetention)
}

// The event of an action the IdP made through SCIM.
func (self *scimRequest) adminEvent(action string, targetKind string, targetId *server.Id) *model.AdminEvent {
	event := &model.AdminEvent{
		NetworkId:  self.networkId,
		ActorKind:  model.AdminEventActorScim,
		Action:     action,
		TargetKind: targetKind,
		TargetId:   targetId,
		Result:     model.AdminEventResultOk,
	}
	if requestId, ok := session.RequestIdFromContext(self.clientSession.Ctx); ok {
		event.RequestId = &requestId
	}
	return event
}

// RFC 7643 §8.7.2's service provider configuration.
func ServiceProviderConfigHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	supported := func(value bool) map[string]bool {
		return map[string]bool{"supported": value}
	}
	writeScim(w, http.StatusOK, map[string]any{
		"schemas":        []string{schemaServiceProviderConfig},
		"patch":          supported(true),
		"bulk":           map[string]any{"supported": false, "maxOperations": 0, "maxPayloadSize": 0},
		"filter":         map[string]any{"supported": true, "maxResults": request.service.settings.ListMaxCount},
		"changePassword": supported(false),
		"sort":           supported(false),
		"etag":           supported(false),
		"authenticationSchemes": []map[string]any{{
			"type":        "oauthbearertoken",
			"name":        "Bearer",
			"description": "The team's SCIM bearer.",
			"primary":     true,
		}},
		"meta": map[string]string{"resourceType": "ServiceProviderConfig", "location": request.location("ServiceProviderConfig", "")},
	})
}

// RFC 7643 §6's resource types: User and Group.
func ResourceTypesHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	resourceTypes := []map[string]any{
		{"schemas": []string{schemaResourceType}, "id": "User", "name": "User", "endpoint": "/Users", "schema": schemaUser},
		{"schemas": []string{schemaResourceType}, "id": "Group", "name": "Group", "endpoint": "/Groups", "schema": schemaGroup},
	}
	writeScim(w, http.StatusOK, map[string]any{
		"schemas":      []string{schemaListResponse},
		"totalResults": len(resourceTypes),
		"itemsPerPage": len(resourceTypes),
		"startIndex":   1,
		"Resources":    resourceTypes,
	})
}

// RFC 7643 §7's schemas, the attributes this server keeps.
func SchemasHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	attribute := func(name string, kind string, required bool, mutability string) map[string]any {
		return map[string]any{"name": name, "type": kind, "multiValued": false, "required": required, "mutability": mutability, "returned": "default", "uniqueness": "none"}
	}
	schemas := []map[string]any{
		{
			"schemas": []string{schemaSchema}, "id": schemaUser, "name": "User",
			"attributes": []map[string]any{
				attribute("userName", "string", true, "readWrite"),
				attribute("displayName", "string", false, "readWrite"),
				attribute("externalId", "string", false, "readWrite"),
				attribute("active", "boolean", false, "readWrite"),
				{"name": "emails", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite", "returned": "default"},
			},
		},
		{
			"schemas": []string{schemaSchema}, "id": schemaGroup, "name": "Group",
			"attributes": []map[string]any{
				attribute("displayName", "string", true, "readWrite"),
				{"name": "members", "type": "complex", "multiValued": true, "required": false, "mutability": "readWrite", "returned": "default"},
			},
		},
	}
	writeScim(w, http.StatusOK, map[string]any{
		"schemas":      []string{schemaListResponse},
		"totalResults": len(schemas),
		"itemsPerPage": len(schemas),
		"startIndex":   1,
		"Resources":    schemas,
	})
}

// An email in a User.
type scimEmail struct {
	Value   string `json:"value"`
	Primary bool   `json:"primary,omitempty"`
	Type    string `json:"type,omitempty"`
}

type scimMeta struct {
	ResourceType string     `json:"resourceType"`
	Location     string     `json:"location,omitempty"`
	Created      *time.Time `json:"created,omitempty"`
}

// A User as this server answers it.
type scimUser struct {
	Schemas     []string    `json:"schemas"`
	Id          string      `json:"id"`
	ExternalId  string      `json:"externalId,omitempty"`
	UserName    string      `json:"userName"`
	DisplayName string      `json:"displayName,omitempty"`
	Emails      []scimEmail `json:"emails,omitempty"`
	Active      bool        `json:"active"`
	Meta        scimMeta    `json:"meta"`
}

// A User as an IdP sends it. active is raw: some IdPs send it as a string.
type scimUserInput struct {
	UserName    string          `json:"userName"`
	ExternalId  string          `json:"externalId"`
	DisplayName string          `json:"displayName"`
	Emails      []scimEmail     `json:"emails"`
	Active      json.RawMessage `json:"active"`
}

// A boolean as IdPs write one: true or false, or a string of either in any case. False for anything else.
func parseScimBool(raw json.RawMessage) (value bool, ok bool) {
	if len(raw) == 0 {
		return false, false
	}
	if json.Unmarshal(raw, &value) == nil {
		return value, true
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "true":
			return true, true
		case "false":
			return false, true
		}
	}
	return false, false
}

// An email as members store and match one: trimmed and lowercase.
func normalizeScimEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// The User of a member. Active is the IdP's own word: false while the end it made waits, and true of somebody whom the
// team suspended by itself, so the IdP does not set again what it never changed.
func (self *scimRequest) memberUser(member *model.NetworkMember, removalWaits bool) *scimUser {
	user := &scimUser{
		Schemas:  []string{schemaUser},
		Id:       member.MemberId.String(),
		UserName: member.MemberId.String(),
		Active:   !removalWaits,
		Meta:     scimMeta{ResourceType: "User", Location: self.location("Users", member.MemberId.String())},
	}
	if member.Email != nil {
		user.UserName = *member.Email
		user.Emails = []scimEmail{{Value: *member.Email, Primary: true}}
	}
	return user
}

// The User of a deactivated member while its queued member_revoke lasts: active false.
func (self *scimRequest) deactivatedUser(change *model.NetworkScimChange) *scimUser {
	user := &scimUser{
		Schemas:  []string{schemaUser},
		Id:       change.MemberId.String(),
		UserName: change.MemberId.String(),
		Active:   false,
		Meta:     scimMeta{ResourceType: "User", Location: self.location("Users", change.MemberId.String())},
	}
	detail := &model.NetworkScimMemberRevokeDetail{}
	if json.Unmarshal(change.Detail, detail) == nil && detail.Email != nil {
		user.UserName = *detail.Email
		user.Emails = []scimEmail{{Value: *detail.Email, Primary: true}}
	}
	return user
}

// The User of a queued create: id the change's, active true.
func (self *scimRequest) createdUser(change *model.NetworkScimChange) *scimUser {
	detail := &model.NetworkScimUserCreateDetail{}
	json.Unmarshal(change.Detail, detail)
	created := change.CreateTime
	user := &scimUser{
		Schemas:     []string{schemaUser},
		Id:          change.ChangeId.String(),
		ExternalId:  detail.ExternalId,
		UserName:    detail.UserName,
		DisplayName: detail.DisplayName,
		Active:      true,
		Meta:        scimMeta{ResourceType: "User", Location: self.location("Users", change.ChangeId.String()), Created: &created},
	}
	for i, email := range detail.Emails {
		user.Emails = append(user.Emails, scimEmail{Value: email, Primary: i == 0})
	}
	return user
}

// The User of a person whose invitations alone still name them: id the provisioning's, userName the newest one's email,
// active true. What else the IdP sent of them left with the queue.
func (self *scimRequest) invitedUser(id server.Id, invites []*model.NetworkScimUserInvite) *scimUser {
	user := &scimUser{
		Schemas:  []string{schemaUser},
		Id:       id.String(),
		UserName: invites[0].Email,
		Active:   true,
		Meta:     scimMeta{ResourceType: "User", Location: self.location("Users", id.String())},
	}
	for _, invite := range invites {
		if !slices.ContainsFunc(user.Emails, func(email scimEmail) bool { return email.Value == invite.Email }) {
			user.Emails = append(user.Emails, scimEmail{Value: invite.Email, Primary: len(user.Emails) == 0})
		}
	}
	return user
}

// What a User id names: a member, a deactivated member's queued revoke, a queued create, the invitations of a person
// whose create the queue holds no longer, or nothing.
type scimUserTarget struct {
	// as the IdP holds it: of a member whose membership was there before their provisioning another than the member_id
	id     server.Id
	member *model.NetworkMember
	// the end of the member's membership waits
	removalWaits bool
	deactivated  *model.NetworkScimChange
	created      *model.NetworkScimChange
	invites      []*model.NetworkScimUserInvite
}

// The queued removals of the people the IdP switched off, in tx, those it deleted left out: they are no users any more
// (the package header), and their changes wait for a signature all the same.
func (self *scimRequest) deactivatedInTx(ctx context.Context, tx server.PgTx) []*model.NetworkScimChange {
	changes := model.GetNetworkScimChangesInTx(ctx, tx, self.networkId, self.minCreateTime(), model.NetworkScimChangeKindMemberRevoke)
	return slices.DeleteFunc(changes, func(change *model.NetworkScimChange) bool {
		detail := &model.NetworkScimMemberRevokeDetail{}
		return json.Unmarshal(change.Detail, detail) == nil && detail.Deleted
	})
}

func (self *scimRequest) userTargetInTx(ctx context.Context, tx server.PgTx, id server.Id) *scimUserTarget {
	if member := model.GetNetworkMemberInTx(ctx, tx, id); member != nil && member.NetworkId == self.networkId {
		return self.memberTargetInTx(ctx, tx, member)
	}
	if change := model.GetNetworkScimChangeInTx(ctx, tx, self.networkId, id, self.minCreateTime()); change != nil && change.Kind == model.NetworkScimChangeKindUserCreate {
		return &scimUserTarget{id: id, created: change}
	}
	for _, change := range self.deactivatedInTx(ctx, tx) {
		if change.MemberId != nil && *change.MemberId == id {
			return &scimUserTarget{id: id, deactivated: change}
		}
	}
	if member := model.GetNetworkMemberOfScimUserInTx(ctx, tx, self.networkId, id); member != nil {
		target := self.memberTargetInTx(ctx, tx, member)
		target.id = id
		return target
	}
	if invites := model.GetNetworkScimUserInvitesInTx(ctx, tx, self.networkId, id, self.service.now()); 0 < len(invites) {
		return &scimUserTarget{id: id, invites: invites}
	}
	return nil
}

// The User under the id the IdP holds, which its answers name whoever the membership is.
func (self *scimRequest) userNamed(user *scimUser, id server.Id) *scimUser {
	user.Id, user.Meta.Location = id.String(), self.location("Users", id.String())
	return user
}

func (self *scimRequest) targetUser(target *scimUserTarget) *scimUser {
	switch {
	case target.member != nil:
		return self.userNamed(self.memberUser(target.member, target.removalWaits), target.id)
	case target.deactivated != nil:
		return self.deactivatedUser(target.deactivated)
	case target.created != nil:
		return self.createdUser(target.created)
	default:
		return self.invitedUser(target.id, target.invites)
	}
}

// The target of a member of the team.
func (self *scimRequest) memberTargetInTx(ctx context.Context, tx server.PgTx, member *model.NetworkMember) *scimUserTarget {
	return &scimUserTarget{
		id: member.MemberId, member: member,
		removalWaits: model.GetNetworkMemberSuspensionsInTx(ctx, tx, self.networkId)[member.MemberId].RemovalWaits,
	}
}

// The addresses the IdP provisioned a person under who has not joined under its id: the queued create's, and those of
// the invitations that keep the id.
func (self *scimUserTarget) provisionedEmails(invites []*model.NetworkScimUserInvite) []string {
	emails := []string{}
	if self.created != nil {
		detail := &model.NetworkScimUserCreateDetail{}
		server.Raise(json.Unmarshal(self.created.Detail, detail))
		emails = append(emails, detail.UserName)
		emails = append(emails, detail.Emails...)
	}
	for _, invite := range invites {
		emails = append(emails, invite.Email)
	}
	return emails
}

// The code of an end that waits since the team's log did not read, beside the model's NetworkMemberEnd*.
const scimEndLogUnread = "log_unread"

// Which signatures a change of the team's admins still asks, read before the transaction that ends members, over
// connections of its own. signatures is nil, and err says so, where no end asked for them.
type scimAdminSignatures struct {
	signatures *model.NetworkAdminSignatures
	err        error
}

// Reads them where switching the user id off ends an Owner or Admin: the member it names, or one who is the person of a
// provisioning that no join took.
func (self *scimRequest) readAdminSignatures(ctx context.Context, id server.Id) *scimAdminSignatures {
	signs := false
	server.Tx(ctx, func(tx server.PgTx) {
		signs = false
		target := self.userTargetInTx(ctx, tx, id)
		switch {
		case target == nil || target.deactivated != nil:
		case target.member != nil:
			signs = target.member.Role.SignsForAdmins()
		default:
			invites := model.GetNetworkScimUserInvitesInTx(ctx, tx, self.networkId, id, self.service.now())
			for _, member := range model.GetNetworkMembersOfScimPersonInTx(ctx, tx, self.networkId, id, target.provisionedEmails(invites)) {
				signs = signs || member.Role.SignsForAdmins()
			}
		}
	})
	read := &scimAdminSignatures{err: errors.New("the team's log was not read")}
	if signs {
		read.signatures, read.err = self.service.adminSignatures(ctx, self.networkId)
	}
	return read
}

// Why the end of target's membership waits, "" where it goes on at once, in tx. Somebody who is no Owner or Admin takes
// no signature from the team.
func (self *scimRequest) endWaitsInTx(ctx context.Context, tx server.PgTx, member *model.NetworkMember, read *scimAdminSignatures) string {
	if !member.Role.SignsForAdmins() {
		return ""
	}
	left := model.NetworkAdminsLeftInTx(ctx, tx, member, read.signatures)
	code := left.Waits(member, read.signatures)
	if code == "" && left.Role != "" && read.err != nil {
		code = scimEndLogUnread
	}
	if code != model.NetworkMemberEndLastOwner && !server.SidecarMemberSuspensionLinked() {
		// with no suspension the access ends by the membership's end alone
		return ""
	}
	return code
}

// Ends a member's access at once, in tx: their membership with its MemberRevoke queued, marked as the IdP's deletion
// where the request is a DELETE, and the invitations the person could still accept with it, or, where code says that its
// end waits, the access alone. Answers the User as deactivated. The denial records the deactivation's admin event, after
// the auth_key.revoke or api_key.delete event of each key it ends, which name SCIM as their actor.
func (self *scimRequest) deactivateInTx(ctx context.Context, tx server.PgTx, target *scimUserTarget, code string) (*scimUser, error) {
	now := self.service.now().UTC().Truncate(time.Microsecond)
	memberId := target.member.MemberId
	if code == "" {
		change, err := model.RemoveProvidedNetworkMemberInTx(ctx, tx, self.networkId, memberId,
			self.adminEvent(model.AdminEventActionScimDeactivate, model.AdminEventTargetMember, &memberId), self.r.Method == http.MethodDelete, now)
		if err != nil {
			return nil, err
		}
		return self.userNamed(self.deactivatedUser(change), target.id), nil
	}
	if !target.removalWaits {
		member, err := model.SuspendNetworkMemberInTx(ctx, tx, &model.NetworkMemberSuspend{
			NetworkId:    self.networkId,
			MemberId:     memberId,
			Time:         now,
			RemovalWaits: true,
			Event:        self.adminEvent(model.AdminEventActionMemberSuspend, model.AdminEventTargetMember, &memberId),
		})
		if err != nil {
			return nil, err
		}
		model.OweNetworkMemberSuspensionNoticeInTx(ctx, tx, self.networkId, member.Access(), true, code, now)
	}
	return self.userNamed(self.memberUser(target.member, true), target.id), nil
}

// Ends what the provisioning of a person who has not joined under its id left, in tx: the queued create, where the queue
// holds it still, the invitations that keep its id and those to the person's other addresses, which would let them in after
// the IdP ended them, and the access of whoever is a member and that person, as deactivateInTx ends it: the IdP names each
// by the provisioning's id, and by no other. A join that knew the person as it was made took the id, and is its member.
// false, with nothing ended, where one of them is the last Owner and this binary has no suspension.
func (self *scimRequest) withdrawInTx(ctx context.Context, tx server.PgTx, target *scimUserTarget, signatures *scimAdminSignatures) bool {
	canWait := server.SidecarMemberSuspensionLinked()
	if !canWait {
		invites := model.GetNetworkScimUserInvitesInTx(ctx, tx, self.networkId, target.id, self.service.now())
		for _, member := range model.GetNetworkMembersOfScimPersonInTx(ctx, tx, self.networkId, target.id, target.provisionedEmails(invites)) {
			if self.endWaitsInTx(ctx, tx, member, signatures) != "" {
				return false
			}
		}
	}
	if target.created != nil && model.RemoveNetworkScimChangeInTx(ctx, tx, self.networkId, target.id) {
		changeId := target.id
		model.AddAdminEventInTx(ctx, tx, self.adminEvent(model.AdminEventActionScimUserWithdraw, model.AdminEventTargetScimChange, &changeId))
	}
	invites := model.EndNetworkScimUserInvitesInTx(ctx, tx, self.networkId, target.id)
	emails := target.provisionedEmails(invites)
	for _, invite := range append(invites, model.EndNetworkInvitesOfScimPersonInTx(ctx, tx, self.networkId, emails)...) {
		model.AddAdminEventInTx(ctx, tx, self.adminEvent(model.AdminEventActionScimUserWithdraw, model.AdminEventTargetMemberInvite, &invite.InviteId))
	}
	for _, member := range model.GetNetworkMembersOfScimPersonInTx(ctx, tx, self.networkId, target.id, emails) {
		// each by the team as the ends before it left it
		code := self.endWaitsInTx(ctx, tx, member, signatures)
		if code != "" && !canWait {
			continue
		}
		_, err := self.deactivateInTx(ctx, tx, self.memberTargetInTx(ctx, tx, member), code)
		server.Raise(err)
	}
	return true
}

// RFC 7644 §3.4.2.2's filters this server answers: attribute eq "value" on userName, emails (emails.value or
// emails[value eq "..."]), externalId, id and displayName, case-insensitive on the attribute and the operator.
var scimFilterPattern = regexp.MustCompile(`(?i)^\s*(userName|externalId|id|displayName|emails\.value|emails\[\s*value\s+eq\s+"([^"]*)"\s*\])\s*(eq\s+"([^"]*)")?\s*$`)

// A group PATCH's path naming one member to remove: members[value eq "<id>"].
var scimGroupMemberPathPattern = regexp.MustCompile(`(?i)^members\[\s*value\s+eq\s+"([^"]+)"\s*\]$`)

type scimFilter struct {
	attribute string
	value     string
}

// The filter, nil for none; an error for one this server does not answer.
func parseScimFilter(text string) (*scimFilter, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	match := scimFilterPattern.FindStringSubmatch(text)
	if match == nil {
		return nil, errors.New("unsupported filter")
	}
	attribute := strings.ToLower(match[1])
	if strings.HasPrefix(attribute, "emails[") {
		if match[3] != "" {
			return nil, errors.New("unsupported filter")
		}
		return &scimFilter{attribute: "emails", value: match[2]}, nil
	}
	if match[3] == "" {
		return nil, errors.New("unsupported filter")
	}
	if attribute == "emails.value" {
		attribute = "emails"
	}
	return &scimFilter{attribute: attribute, value: match[4]}, nil
}

// RFC 7644 §3.4.2.4's startIndex and count, within the settings' bound.
func (self *scimRequest) page() (startIndex int, count int) {
	query := self.r.URL.Query()
	startIndex, _ = strconv.Atoi(query.Get("startIndex"))
	startIndex = max(startIndex, 1)
	count = self.service.settings.ListMaxCount
	if value, err := strconv.Atoi(query.Get("count")); err == nil {
		count = min(max(value, 0), self.service.settings.ListMaxCount)
	}
	return
}

func writeScimList[T any](w http.ResponseWriter, totalResults int, startIndex int, resources []T) {
	writeScim(w, http.StatusOK, map[string]any{
		"schemas":      []string{schemaListResponse},
		"totalResults": totalResults,
		"itemsPerPage": len(resources),
		"startIndex":   startIndex,
		"Resources":    resources,
	})
}

// /Users: GET lists, POST provisions.
func UsersHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	switch r.Method {
	case http.MethodGet:
		request.listUsers(w)
	case http.MethodPost:
		request.createUser(w)
	default:
		writeScimError(w, http.StatusMethodNotAllowed, "", "Not allowed.")
	}
}

// GET /Users: members, then deactivated members the IdP has not deleted while their queued revoke lasts, then queued
// creates, a page at a time, or those a filter names.
func (self *scimRequest) listUsers(w http.ResponseWriter) {
	filter, err := parseScimFilter(self.r.URL.Query().Get("filter"))
	if err != nil {
		writeScimError(w, http.StatusBadRequest, scimTypeInvalidFilter, "The filter is not one this server answers.")
		return
	}
	startIndex, count := self.page()
	ctx := self.clientSession.Ctx
	users := []*scimUser{}
	totalResults := 0
	server.Tx(ctx, func(tx server.PgTx) {
		users, totalResults = []*scimUser{}, 0
		deactivated := self.deactivatedInTx(ctx, tx)
		created := model.GetNetworkScimChangesInTx(ctx, tx, self.networkId, self.minCreateTime(), model.NetworkScimChangeKindUserCreate)
		suspensions := model.GetNetworkMemberSuspensionsInTx(ctx, tx, self.networkId)
		if filter != nil {
			matches := []*scimUser{}
			candidates := []*scimUser{}
			switch filter.attribute {
			case "username", "emails":
				for _, member := range model.GetNetworkMembersByEmailInTx(ctx, tx, self.networkId, normalizeScimEmail(filter.value)) {
					candidates = append(candidates, self.memberUser(member, suspensions[member.MemberId].RemovalWaits))
				}
			case "id":
				if id, err := server.ParseId(filter.value); err == nil {
					if target := self.userTargetInTx(ctx, tx, id); target != nil {
						candidates = append(candidates, self.targetUser(target))
					}
				}
			}
			for _, change := range deactivated {
				candidates = append(candidates, self.deactivatedUser(change))
			}
			for _, change := range created {
				candidates = append(candidates, self.createdUser(change))
			}
			seen := map[string]bool{}
			for _, user := range candidates {
				if seen[user.Id] || !scimUserMatches(user, filter) {
					continue
				}
				seen[user.Id] = true
				matches = append(matches, user)
			}
			totalResults = len(matches)
			if startIndex-1 < len(matches) {
				users = matches[startIndex-1 : min(len(matches), startIndex-1+count)]
			}
			return
		}
		memberCount := model.CountNetworkMembersInTx(ctx, tx, self.networkId)
		totalResults = memberCount + len(deactivated) + len(created)
		offset := startIndex - 1
		if offset < memberCount {
			for _, member := range model.GetNetworkMembersPageInTx(ctx, tx, self.networkId, offset, count) {
				users = append(users, self.memberUser(member, suspensions[member.MemberId].RemovalWaits))
			}
		}
		rest := []*scimUser{}
		for _, change := range deactivated {
			rest = append(rest, self.deactivatedUser(change))
		}
		for _, change := range created {
			rest = append(rest, self.createdUser(change))
		}
		restOffset := max(offset-memberCount, 0)
		for i := restOffset; i < len(rest) && len(users) < count; i += 1 {
			users = append(users, rest[i])
		}
	})
	writeScimList(w, totalResults, startIndex, users)
}

// Whether a User matches an eq filter: userName and emails case-insensitively, the rest exactly.
func scimUserMatches(user *scimUser, filter *scimFilter) bool {
	switch filter.attribute {
	case "username":
		return strings.EqualFold(user.UserName, filter.value)
	case "emails":
		return slices.ContainsFunc(user.Emails, func(email scimEmail) bool { return strings.EqualFold(email.Value, filter.value) })
	case "externalid":
		return user.ExternalId != "" && user.ExternalId == filter.value
	case "id":
		return user.Id == filter.value
	case "displayname":
		return user.DisplayName != "" && user.DisplayName == filter.value
	}
	return false
}

// POST /Users: a person who is a member already is a conflict; anyone else is queued for an admin device's invite,
// since unsigned SCIM data makes no member (the package header).
func (self *scimRequest) createUser(w http.ResponseWriter) {
	if !self.admitProvisioning(w) {
		return
	}
	input := &scimUserInput{}
	if !self.decode(w, input) {
		return
	}
	userName := normalizeScimEmail(input.UserName)
	if userName == "" {
		writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "userName is required.")
		return
	}
	if active, ok := parseScimBool(input.Active); ok && !active {
		writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "A user is provisioned active.")
		return
	}
	emails := []string{}
	for _, email := range input.Emails {
		if normalized := normalizeScimEmail(email.Value); normalized != "" && !slices.Contains(emails, normalized) {
			emails = append(emails, normalized)
		}
	}
	ctx := self.clientSession.Ctx
	var created *model.NetworkScimChange
	conflict, full := false, false
	server.Tx(ctx, func(tx server.PgTx) {
		created, conflict, full = nil, false, false
		for _, email := range append([]string{userName}, emails...) {
			if 0 < len(model.GetNetworkMembersByEmailInTx(ctx, tx, self.networkId, email)) {
				conflict = true
				return
			}
		}
		for _, change := range model.GetNetworkScimChangesInTx(ctx, tx, self.networkId, self.minCreateTime(), model.NetworkScimChangeKindUserCreate) {
			detail := &model.NetworkScimUserCreateDetail{}
			if json.Unmarshal(change.Detail, detail) == nil && strings.EqualFold(detail.UserName, userName) {
				conflict = true
				return
			}
		}
		if !model.NetworkScimQueueHasRoomInTx(ctx, tx, self.networkId, self.minCreateTime(), self.service.settings.Queue) {
			full = true
			return
		}
		change, err := model.AddNetworkScimChangeInTx(ctx, tx, self.networkId, nil, model.NetworkScimChangeKindUserCreate, &model.NetworkScimUserCreateDetail{
			UserName:    userName,
			Emails:      emails,
			ExternalId:  input.ExternalId,
			DisplayName: input.DisplayName,
		}, self.service.now())
		server.Raise(err)
		changeId := change.ChangeId
		model.RememberNetworkScimUserInTx(ctx, tx, self.networkId, changeId, append([]string{userName}, emails...))
		model.AddAdminEventInTx(ctx, tx, self.adminEvent(model.AdminEventActionScimUserCreate, model.AdminEventTargetScimChange, &changeId))
		created = change
	})
	if conflict {
		writeScimError(w, http.StatusConflict, scimTypeUniqueness, "The user exists.")
		return
	}
	if full {
		self.writeQueueFull(w)
		return
	}
	writeScim(w, http.StatusCreated, self.createdUser(created))
}

// RFC 7644 §3.5.2's PATCH request.
type scimPatchRequest struct {
	Schemas    []string             `json:"schemas"`
	Operations []scimPatchOperation `json:"Operations"`
}

type scimPatchOperation struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

// The active value a User PATCH sets, nil for none: a replace or add of path active, or of no path with an object
// holding active. Other attributes are not kept here and are ignored. An error for a malformed request.
func scimPatchActive(request *scimPatchRequest, maxOperationCount int) (*bool, error) {
	if len(request.Operations) == 0 || maxOperationCount < len(request.Operations) {
		return nil, errors.New("a PATCH of 1 to the bound's operations")
	}
	var active *bool
	for _, operation := range request.Operations {
		op := strings.ToLower(operation.Op)
		if op != "replace" && op != "add" && op != "remove" {
			return nil, errors.New("an unknown operation")
		}
		if op == "remove" {
			continue
		}
		switch strings.ToLower(scimPatchPath(operation.Path, schemaUser)) {
		case "active":
			value, ok := parseScimBool(operation.Value)
			if !ok {
				return nil, errors.New("active is not a boolean")
			}
			active = &value
		case "":
			fields := map[string]json.RawMessage{}
			if json.Unmarshal(operation.Value, &fields) != nil {
				return nil, errors.New("a value with no path is not an object")
			}
			for name, raw := range fields {
				if strings.EqualFold(scimPatchPath(name, schemaUser), "active") {
					value, ok := parseScimBool(raw)
					if !ok {
						return nil, errors.New("active is not a boolean")
					}
					active = &value
				}
			}
		}
	}
	return active, nil
}

// /Users/<id>: GET reads, PUT and PATCH set active, DELETE deactivates.
func UserHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	id, err := server.ParseId(router.GetPathValues(r)[1])
	if err != nil {
		writeScimError(w, http.StatusNotFound, "", "Not found.")
		return
	}
	var active *bool
	switch r.Method {
	case http.MethodGet, http.MethodDelete:
	case http.MethodPut:
		input := &scimUserInput{}
		if !request.decode(w, input) {
			return
		}
		if len(input.Active) != 0 {
			value, ok := parseScimBool(input.Active)
			if !ok {
				writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "active is not a boolean.")
				return
			}
			active = &value
		}
	case http.MethodPatch:
		patch := &scimPatchRequest{}
		if !request.decode(w, patch) {
			return
		}
		active, err = scimPatchActive(patch, request.service.settings.PatchMaxOperationCount)
		if err != nil {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidSyntax, "The PATCH is not one this server answers.")
			return
		}
	default:
		writeScimError(w, http.StatusMethodNotAllowed, "", "Not allowed.")
		return
	}
	if r.Method == http.MethodDelete {
		deactivate := false
		active = &deactivate
	}
	request.actOnUser(w, id, active)
}

// Reads a User, or sets its active: false denies a member and queues its MemberRevoke, or withdraws the provisioning of a
// person who has not joined, their invitations with it, denying whoever is a member under its address; a DELETE does the
// same and leaves the id to nobody, also of a person switched off before;
// true changes nothing, and is refused for a membership that ended, which only a new invite makes again. The team's last
// Owner isn't denied, as POST /network/member-remove refuses it too: only an Owner's signature makes another one, so
// nobody could manage the team's money or its Owners any more.
func (self *scimRequest) actOnUser(w http.ResponseWriter, id server.Id, active *bool) {
	ctx := self.clientSession.Ctx
	var user *scimUser
	found := true
	ended := false
	lastOwner := false
	var signatures *scimAdminSignatures
	if active != nil && !*active {
		signatures = self.readAdminSignatures(ctx, id)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		user, found, ended, lastOwner = nil, true, false, false
		target := self.userTargetInTx(ctx, tx, id)
		if target == nil {
			found = false
			return
		}
		switch {
		case active != nil && *active && target.removalWaits:
			memberId := target.member.MemberId
			restored, err := model.RestoreNetworkMemberInTx(ctx, tx, self.networkId, memberId, true,
				self.adminEvent(model.AdminEventActionMemberRestore, model.AdminEventTargetMember, &memberId))
			server.Raise(err)
			if restored {
				model.OweNetworkMemberSuspensionNoticeInTx(ctx, tx, self.networkId, target.member.Access(), false, "", self.service.now())
			}
			target.removalWaits = false
			user = self.targetUser(target)
		case active == nil || *active && target.deactivated == nil:
			user = self.targetUser(target)
		case *active:
			ended = true
		case target.member != nil:
			code := self.endWaitsInTx(ctx, tx, target.member, signatures)
			if code != "" && !server.SidecarMemberSuspensionLinked() {
				lastOwner = true
				return
			}
			var err error
			user, err = self.deactivateInTx(ctx, tx, target, code)
			if errors.Is(err, model.ErrNetworkMemberNotFound) {
				found = false
				return
			}
			server.Raise(err)
		case target.created != nil || 0 < len(target.invites):
			if lastOwner = !self.withdrawInTx(ctx, tx, target, signatures); lastOwner {
				return
			}
			user = self.targetUser(target)
			user.Active = false
		default:
			if self.r.Method == http.MethodDelete {
				model.SetNetworkScimMemberDeletedInTx(ctx, tx, self.networkId, id)
			}
			user = self.targetUser(target)
		}
	})
	switch {
	case !found:
		writeScimError(w, http.StatusNotFound, "", "Not found.")
	case ended:
		writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "The membership ended: the person joins again by invite.")
	case lastOwner:
		// a binary that doesn't link the suspension's migration group
		writeScimError(w, http.StatusConflict, "", "This person is the team's last Owner. Make another member an Owner first.")
	case self.r.Method == http.MethodDelete:
		writeScim(w, http.StatusNoContent, nil)
	default:
		writeScim(w, http.StatusOK, user)
	}
	if found && bool(glog.V(2)) {
		glog.Infof("[scim][%s]%s user %s\n", self.networkId, self.r.Method, id)
	}
}

// A group member as SCIM names it.
type scimGroupMember struct {
	Value   string `json:"value"`
	Display string `json:"display,omitempty"`
}

// A Group as this server answers it, from its queued changes.
type scimGroup struct {
	Schemas     []string          `json:"schemas"`
	Id          string            `json:"id"`
	ExternalId  string            `json:"externalId,omitempty"`
	DisplayName string            `json:"displayName"`
	Members     []scimGroupMember `json:"members"`
	Meta        scimMeta          `json:"meta"`
}

// A Group as an IdP sends it.
type scimGroupInput struct {
	ExternalId  string            `json:"externalId"`
	DisplayName string            `json:"displayName"`
	Members     []scimGroupMember `json:"members"`
}

// The member ids a request names, each a SCIM user id; an error for one that is not, or past the bound.
func (self *scimRequest) groupMemberIds(members []scimGroupMember) ([]server.Id, error) {
	if self.service.settings.GroupMaxMemberCount < len(members) {
		return nil, errors.New("too many members")
	}
	memberIds := []server.Id{}
	for _, member := range members {
		memberId, err := server.ParseId(strings.TrimSpace(member.Value))
		if err != nil {
			return nil, err
		}
		if !slices.Contains(memberIds, memberId) {
			memberIds = append(memberIds, memberId)
		}
	}
	return memberIds, nil
}

// The groups that the team's IdP told of, by group id (model/network_directory_group_model.go).
func (self *scimRequest) groupsInTx(ctx context.Context, tx server.PgTx, groupId *server.Id) []*scimGroup {
	groups := []*scimGroup{}
	for _, kept := range model.GetSyncedNetworkDirectoryGroupsInTx(ctx, tx, self.networkId, groupId) {
		group := &scimGroup{
			Schemas:     []string{schemaGroup},
			Id:          kept.GroupId.String(),
			ExternalId:  kept.ExternalId,
			DisplayName: kept.Name,
			Members:     []scimGroupMember{},
			Meta:        scimMeta{ResourceType: "Group", Location: self.location("Groups", kept.GroupId.String())},
		}
		for _, userId := range kept.UserIds {
			group.Members = append(group.Members, scimGroupMember{Value: userId.String()})
		}
		groups = append(groups, group)
	}
	return groups
}

// The group, nil for none.
func (self *scimRequest) groupInTx(ctx context.Context, tx server.PgTx, groupId server.Id) *scimGroup {
	if groups := self.groupsInTx(ctx, tx, &groupId); len(groups) == 1 {
		return groups[0]
	}
	return nil
}

// Refuses a change past the queue's bound: an IdP tries a 429 again once Retry-After passed (RFC 6585 §4).
func (self *scimRequest) writeQueueFull(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(max(int(self.service.settings.QueueFullRetryAfter/time.Second), 1)))
	// a group's change stays its days, as nobody has to apply it
	days := max(int(self.service.settings.Queue.ChangeRetention/(24*time.Hour)), 1)
	writeScimError(w, http.StatusTooManyRequests, "", fmt.Sprintf("Too many changes wait for an admin of the team. "+
		"A person's leaves as they join, and each one after %d days. Have the people who wait invited, then try again.", days))
}

func (self *scimRequest) queueHasRoomInTx(ctx context.Context, tx server.PgTx) bool {
	return model.NetworkScimQueueHasRoomInTx(ctx, tx, self.networkId, self.minCreateTime(), self.service.settings.Queue)
}

// Whether the change may take people out of the group.
func scimGroupChangeTakes(detail *model.NetworkScimGroupDetail) bool {
	return detail.Op == model.NetworkScimGroupOpReplace || len(detail.RemoveMemberIds) != 0
}

// Writes a group change in tx, and queues it with its admin event; false where the queue has no room for it and it
// takes nobody out, which writes nothing.
func (self *scimRequest) changeGroupInTx(ctx context.Context, tx server.PgTx, detail *model.NetworkScimGroupDetail) bool {
	hasRoom := self.queueHasRoomInTx(ctx, tx)
	if !hasRoom && !scimGroupChangeTakes(detail) {
		return false
	}
	now := self.service.now()
	if detail.Op == model.NetworkScimGroupOpDelete {
		model.RemoveSyncedNetworkDirectoryGroupInTx(ctx, tx, self.networkId, detail.GroupId)
	} else {
		if !model.SetSyncedNetworkDirectoryGroupInTx(ctx, tx, self.networkId, detail.GroupId, detail.ExternalId, detail.DisplayName, now) {
			return true
		}
		whole, add := detail.Op != model.NetworkScimGroupOpPatch, detail.AddMemberIds
		if whole {
			add = detail.MemberIds
		}
		model.ChangeNetworkDirectoryGroupPeopleInTx(ctx, tx, self.networkId, detail.GroupId, append([]server.Id{}, add...), append([]server.Id{}, detail.RemoveMemberIds...), whole, now)
	}
	if !hasRoom {
		model.AddAdminEventInTx(ctx, tx, self.adminEvent(model.AdminEventActionScimGroup, model.AdminEventTargetScimChange, nil))
		return true
	}
	change, err := model.AddNetworkScimChangeInTx(ctx, tx, self.networkId, nil, model.NetworkScimChangeKindGroup, detail, self.service.now())
	server.Raise(err)
	changeId := change.ChangeId
	model.AddAdminEventInTx(ctx, tx, self.adminEvent(model.AdminEventActionScimGroup, model.AdminEventTargetScimChange, &changeId))
	return true
}

// /Groups: GET lists the queue's groups, POST queues a new group.
func GroupsHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	ctx := request.clientSession.Ctx
	switch r.Method {
	case http.MethodGet:
		filter, err := parseScimFilter(r.URL.Query().Get("filter"))
		if err != nil || filter != nil && filter.attribute != "displayname" && filter.attribute != "id" {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidFilter, "The filter is not one this server answers.")
			return
		}
		startIndex, count := request.page()
		matches := []*scimGroup{}
		server.Tx(ctx, func(tx server.PgTx) {
			matches = []*scimGroup{}
			for _, group := range request.groupsInTx(ctx, tx, nil) {
				if filter != nil && (filter.attribute == "displayname" && group.DisplayName != filter.value || filter.attribute == "id" && group.Id != filter.value) {
					continue
				}
				matches = append(matches, group)
			}
		})
		page := []*scimGroup{}
		if startIndex-1 < len(matches) {
			page = matches[startIndex-1 : min(len(matches), startIndex-1+count)]
		}
		writeScimList(w, len(matches), startIndex, page)
	case http.MethodPost:
		if !request.admitProvisioning(w) {
			return
		}
		input := &scimGroupInput{}
		if !request.decode(w, input) {
			return
		}
		if strings.TrimSpace(input.DisplayName) == "" {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "displayName is required.")
			return
		}
		memberIds, err := request.groupMemberIds(input.Members)
		if err != nil {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "A member is not a user of this team.")
			return
		}
		displayName := strings.TrimSpace(input.DisplayName)
		if !validScimGroupNames(&displayName, &input.ExternalId) {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "The group's name is too long.")
			return
		}
		var group *scimGroup
		var refusal error
		queued := false
		server.Tx(ctx, func(tx server.PgTx) {
			var groupId server.Id
			group, refusal = nil, nil
			if queued = request.queueHasRoomInTx(ctx, tx); !queued {
				return
			}
			if groupId, refusal = model.AddSyncedNetworkDirectoryGroupInTx(ctx, tx, request.networkId, input.ExternalId, displayName, request.service.now()); refusal != nil {
				return
			}
			request.changeGroupInTx(ctx, tx, &model.NetworkScimGroupDetail{Op: model.NetworkScimGroupOpCreate, GroupId: groupId, ExternalId: &input.ExternalId, DisplayName: &displayName, MemberIds: memberIds})
			group = request.groupInTx(ctx, tx, groupId)
		})
		switch {
		case !queued:
			request.writeQueueFull(w)
		case errors.Is(refusal, model.ErrNetworkDirectoryGroupExists):
			writeScimError(w, http.StatusConflict, scimTypeUniqueness, "The group exists.")
		case refusal != nil:
			writeScimError(w, http.StatusBadRequest, scimTypeTooMany, "The team has too many groups.")
		default:
			writeScim(w, http.StatusCreated, group)
		}
	default:
		writeScimError(w, http.StatusMethodNotAllowed, "", "Not allowed.")
	}
}

// The path without the schema's URN, which RFC 7644 §3.10 lets an IdP write before an attribute's name.
func scimPatchPath(path string, schema string) string {
	path = strings.TrimSpace(path)
	if prefix := schema + ":"; len(prefix) < len(path) && strings.EqualFold(path[:len(prefix)], prefix) {
		return path[len(prefix):]
	}
	return path
}

// The members a group PATCH adds and removes, the displayName it sets, and the members it replaces, from its
// operations in their order, as RFC 7644 §3.5.2 applies them: the last one that names a member decides, so nobody whom
// the IdP took out stays in for an earlier add, or for a replace. An error for a malformed one, and for one that names
// an attribute this server does not keep, which must not look done.
func (self *scimRequest) scimGroupPatch(request *scimPatchRequest, groupId server.Id) (*model.NetworkScimGroupDetail, error) {
	if len(request.Operations) == 0 || self.service.settings.PatchMaxOperationCount < len(request.Operations) {
		return nil, errors.New("a PATCH of 1 to the bound's operations")
	}
	detail := &model.NetworkScimGroupDetail{Op: model.NetworkScimGroupOpPatch, GroupId: groupId}
	// the members a replace set, nil before one: from there on the operations change this list alone
	var replaced []server.Id
	without := func(memberIds []server.Id, removedIds []server.Id) []server.Id {
		return slices.DeleteFunc(memberIds, func(memberId server.Id) bool { return slices.Contains(removedIds, memberId) })
	}
	add := func(memberIds []server.Id) {
		if replaced != nil {
			replaced = append(without(replaced, memberIds), memberIds...)
			return
		}
		detail.RemoveMemberIds = without(detail.RemoveMemberIds, memberIds)
		detail.AddMemberIds = append(without(detail.AddMemberIds, memberIds), memberIds...)
	}
	remove := func(memberIds []server.Id) {
		if replaced != nil {
			replaced = without(replaced, memberIds)
			return
		}
		detail.AddMemberIds = without(detail.AddMemberIds, memberIds)
		detail.RemoveMemberIds = append(without(detail.RemoveMemberIds, memberIds), memberIds...)
	}
	replace := func(memberIds []server.Id) {
		replaced = memberIds
		detail.AddMemberIds, detail.RemoveMemberIds = nil, nil
	}
	readMembers := func(raw json.RawMessage) ([]server.Id, error) {
		members := []scimGroupMember{}
		if err := json.Unmarshal(raw, &members); err != nil {
			return nil, err
		}
		return self.groupMemberIds(members)
	}
	// an attribute written null has no value (RFC 7643 §2.5)
	noValue := func(raw json.RawMessage) bool {
		return len(raw) == 0 || string(raw) == "null"
	}
	readDisplayName := func(raw json.RawMessage) (*string, error) {
		var displayName string
		if err := json.Unmarshal(raw, &displayName); err != nil {
			return nil, errors.New("displayName is not a name")
		}
		displayName = strings.TrimSpace(displayName)
		return &displayName, nil
	}
	for _, operation := range request.Operations {
		op := strings.ToLower(operation.Op)
		path := scimPatchPath(operation.Path, schemaGroup)
		switch {
		case (op == "add" || op == "replace") && strings.EqualFold(path, "members"):
			memberIds, err := readMembers(operation.Value)
			if err != nil {
				return nil, err
			}
			if op == "replace" {
				replace(memberIds)
			} else {
				add(memberIds)
			}
		case op == "remove" && strings.EqualFold(path, "members"):
			if noValue(operation.Value) {
				replace([]server.Id{})
				continue
			}
			memberIds, err := readMembers(operation.Value)
			if err != nil {
				return nil, err
			}
			remove(memberIds)
		case op == "remove" && scimGroupMemberPathPattern.MatchString(path):
			memberId, err := server.ParseId(scimGroupMemberPathPattern.FindStringSubmatch(path)[1])
			if err != nil {
				return nil, err
			}
			remove([]server.Id{memberId})
		case (op == "add" || op == "replace") && strings.EqualFold(path, "displayName"):
			// an add to an attribute of one value replaces it (RFC 7644 §3.5.2.1)
			displayName, err := readDisplayName(operation.Value)
			if err != nil {
				return nil, err
			}
			if *displayName == "" {
				return nil, errors.New("displayName is not a name")
			}
			detail.DisplayName = displayName
		case (op == "add" || op == "replace") && strings.EqualFold(path, "externalId"):
			var externalId string
			if err := json.Unmarshal(operation.Value, &externalId); err != nil {
				return nil, err
			}
			detail.ExternalId = &externalId
		case (op == "add" || op == "replace") && path == "":
			// the value holds the attributes themselves, its members among them where it names any, each under its name
			// or its name behind the schema's URN. Members written null are no members, as an empty list is: a replace
			// takes everybody out, and an add adds nobody
			fields := map[string]json.RawMessage{}
			if err := json.Unmarshal(operation.Value, &fields); err != nil {
				return nil, err
			}
			for name, raw := range fields {
				switch strings.ToLower(scimPatchPath(name, schemaGroup)) {
				case "displayname":
					if noValue(raw) {
						// a group has a name always, so the one it has stays
						continue
					}
					displayName, err := readDisplayName(raw)
					if err != nil {
						return nil, err
					}
					if *displayName != "" {
						detail.DisplayName = displayName
					}
				case "externalid":
					var externalId string
					if noValue(raw) {
						continue
					}
					if err := json.Unmarshal(raw, &externalId); err != nil {
						return nil, err
					}
					if externalId != "" {
						detail.ExternalId = &externalId
					}
				case "members":
					memberIds, err := readMembers(raw)
					if err != nil {
						return nil, err
					}
					if op == "replace" {
						replace(memberIds)
					} else {
						add(memberIds)
					}
				}
			}
		default:
			return nil, errors.New("an operation this server does not answer")
		}
	}
	if replaced != nil {
		// a replace of the members makes the change a replace, with what came after it
		detail.Op = model.NetworkScimGroupOpReplace
		detail.MemberIds = replaced
	}
	return detail, nil
}

// Whether a group's name and its IdP's id of it are within what is kept.
func validScimGroupNames(names ...*string) bool {
	bound := model.DefaultNetworkDirectoryGroupSettings().NameMaxLength
	return !slices.ContainsFunc(names, func(name *string) bool {
		return name != nil && (bound < len(*name) || strings.ContainsRune(*name, 0))
	})
}

// /Groups/<id>: GET reads the group; PUT, PATCH and DELETE change it, and tell the admins. A group that the IdP never
// told of, or deleted, isn't found.
func GroupHandler(w http.ResponseWriter, r *http.Request) {
	request, ok := authorize(w, r)
	if !ok {
		return
	}
	defer request.clientSession.Cancel()
	ctx := request.clientSession.Ctx
	groupId, err := server.ParseId(router.GetPathValues(r)[1])
	if err != nil {
		writeScimError(w, http.StatusNotFound, "", "Not found.")
		return
	}
	if r.Method != http.MethodGet && !request.admitProvisioning(w) {
		return
	}
	var detail *model.NetworkScimGroupDetail
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		input := &scimGroupInput{}
		if !request.decode(w, input) {
			return
		}
		memberIds, err := request.groupMemberIds(input.Members)
		if err != nil || strings.TrimSpace(input.DisplayName) == "" {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "The group is not valid.")
			return
		}
		displayName := strings.TrimSpace(input.DisplayName)
		detail = &model.NetworkScimGroupDetail{Op: model.NetworkScimGroupOpReplace, GroupId: groupId, ExternalId: &input.ExternalId, DisplayName: &displayName, MemberIds: memberIds}
	case http.MethodPatch:
		patch := &scimPatchRequest{}
		if !request.decode(w, patch) {
			return
		}
		detail, err = request.scimGroupPatch(patch, groupId)
		if err != nil {
			writeScimError(w, http.StatusBadRequest, scimTypeInvalidSyntax, "The PATCH is not one this server answers.")
			return
		}
	case http.MethodDelete:
		detail = &model.NetworkScimGroupDetail{Op: model.NetworkScimGroupOpDelete, GroupId: groupId}
	default:
		writeScimError(w, http.StatusMethodNotAllowed, "", "Not allowed.")
		return
	}
	if detail != nil && !validScimGroupNames(detail.DisplayName, detail.ExternalId) {
		writeScimError(w, http.StatusBadRequest, scimTypeInvalidValue, "The group's name is too long.")
		return
	}
	var group *scimGroup
	queued := false
	server.Tx(ctx, func(tx server.PgTx) {
		queued = true
		if group = request.groupInTx(ctx, tx, groupId); group != nil && detail != nil {
			if queued = request.changeGroupInTx(ctx, tx, detail); queued && r.Method != http.MethodDelete {
				group = request.groupInTx(ctx, tx, groupId)
			}
		}
	})
	switch {
	case !queued:
		request.writeQueueFull(w)
	case group == nil:
		writeScimError(w, http.StatusNotFound, "", "Not found.")
	case r.Method == http.MethodDelete, r.Method == http.MethodPatch:
		writeScim(w, http.StatusNoContent, nil)
	default:
		writeScim(w, http.StatusOK, group)
	}
}
