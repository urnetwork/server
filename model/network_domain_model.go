package model

// §7.6's verified domains (R-TEAM-4, R-TEAM-12; §2.8 api-3; TEAM-M6-06): a network
// proves a DNS domain by publishing a TXT record, and POST /auth/sso-discover
// then routes that domain's sign-ins to the team's IdP when it has one.
//
//	add       POST /network/domain-add makes the row and answers the record to
//	          publish: TXT _urnetwork-challenge.<domain>, its value the row's
//	          challenge, 256 random bits. Adding a domain again answers the
//	          same record
//	verify    POST /network/domain-verify looks the record up through the
//	          process's resolver and, when a value is the challenge, marks the
//	          row verified. One network per verified domain: the first to
//	          verify holds it, and another network's proof is refused while it
//	          does. The first verification mints the row's acme_token, fixed
//	          for its life, where certs writes the domain's delegated DNS-01
//	          values (QD-175; DNS-M6-02)
//	recheck   every verified domain is looked up again once a day
//	          (RecheckNetworkDomains). A check that does not find the challenge,
//	          a lookup error included, starts or continues a failing run, a
//	          check that finds it ends the run, and a domain whose run reaches
//	          7 days is dropped: its row goes, and discovery stops routing it.
//	          A removal and a drop take the domain's custom hosts with it
//	          (§12.8; DNS-M6-02)
//	list      GET /network/domains answers the network's own domains, verified
//	          or waiting, each with its record, to exactly whom the three routes
//	          above take. A team's Admins read them in its settings
//	          (network_team_settings_model.go)
//	rule      a team that signs in only through its IdP (network_team_sso_model.go)
//	          reaches it through its verified domains: the last of them is not
//	          removed while the rule stands, Owners and Admins are owed the
//	          authority notice as soon as none is left that its newest check
//	          found, and the drop of the last ends the rule
//	pending   a domain added and never verified goes 7 days after it was added,
//	          so no row outlasts §2.8 api-3's "while verified, dropped after 7
//	          failed days"
//	discover  NetworkSsoIdpOfEmail answers the IdP of the verified domain an
//	          address is in. It reads nothing of the address but its domain and
//	          no user, so it cannot say whether an address exists, and an
//	          unknown domain, an unverified one and a verified one whose team
//	          has no IdP answer alike: nothing
//
// The role gate asks RolePermissionOwner and each route checks the network
// owner or a current Owner membership, on every plan (§48.4). Each
// change writes an admin event in its own transaction (§7.11). A new domain,
// and its verification, owe Owners and Admins the network authority notice
// (§7.8). An admin event names no domain: network_domain has no id, and an
// event holds ids and fixed words only (I-13).
//
// A one-command admin token with the all scope runs each route once (`ur admin
// domains`, TEAM-M6-08), its use spent in the route's transaction and a replay
// answering the first. domain-verify looks the record up between two
// transactions, holding no connection, so it claims the use in its first and
// stores the answer in its last: a replay meanwhile runs nothing and is told the
// command has not answered.
//
// Nothing here reads or writes network_domain unless the binary links MG6
// (server.SidecarMg6Linked); until then each route answers 503 and discovery
// finds nothing.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Tunables of verified domains.
type NetworkDomainSettings struct {
	// Between two checks of one verified domain: a day (§7.6). Non-positive
	// checks every domain on every pass.
	RecheckInterval time.Duration
	// How long a failing run lasts before its domain is dropped, and how long
	// a domain may stay added and unverified: 7 days (§2.8 api-3's ttl).
	DropAfter time.Duration
	// The most domains one network holds, verified or not: 20, a company's
	// brands. Non-positive holds none.
	DomainLimit int
	// DNS name bound, leaving room for the verification label.
	DomainMaxLength int
	// Maximum bytes in a single DNS label.
	LabelMaxLength int
	// The most domains one answer lists: 100, past DomainLimit, so an answer
	// lists every domain a network may hold. Past it the answer sets
	// more_domains. Non-positive lists one.
	DomainReadLimit int
	// The least time between two lookups one row asks for through
	// domain-verify: 10 s, so a caller cannot turn the route into a stream of
	// lookups. Non-positive bounds nothing.
	VerifyInterval time.Duration
	// One TXT lookup's bound: 10 s.
	LookupTimeout time.Duration
	// The most rows one recheck pass examines; the next pass takes the rest
	// from this one's cursor. Non-positive examines one.
	RecheckBatchCount int
}

func DefaultNetworkDomainSettings() *NetworkDomainSettings {
	return &NetworkDomainSettings{
		RecheckInterval:   24 * time.Hour,
		DropAfter:         7 * 24 * time.Hour,
		DomainLimit:       20,
		DomainMaxLength:   253 - len(NetworkDomainChallengeLabel) - 1,
		LabelMaxLength:    63,
		DomainReadLimit:   100,
		VerifyInterval:    10 * time.Second,
		LookupTimeout:     10 * time.Second,
		RecheckBatchCount: 500,
	}
}

// The label a domain's challenge is published under (§7.6).
const NetworkDomainChallengeLabel = "_urnetwork-challenge"

// Looks TXT records up for domain verification. The process's resolver is
// injected (SetNetworkDomainResolver), so tests and a deployment with its own
// validating resolver replace it.
type NetworkDomainResolver interface {
	// The TXT values at name, each record's strings joined. A name with no
	// TXT record is an empty list or an error; both are a check that did not
	// find the challenge.
	LookupTxt(ctx context.Context, name string) ([]string, error)
}

// The system resolver.
type systemNetworkDomainResolver struct {
	resolver *net.Resolver
}

func (self *systemNetworkDomainResolver) LookupTxt(ctx context.Context, name string) ([]string, error) {
	return self.resolver.LookupTXT(ctx, name)
}

var networkDomainResolver atomic.Pointer[NetworkDomainResolver]

// Installs the process's resolver; nil restores the system's.
func SetNetworkDomainResolver(resolver NetworkDomainResolver) {
	if resolver == nil {
		networkDomainResolver.Store(nil)
		return
	}
	networkDomainResolver.Store(&resolver)
}

func currentNetworkDomainResolver() NetworkDomainResolver {
	if resolver := networkDomainResolver.Load(); resolver != nil {
		return *resolver
	}
	return &systemNetworkDomainResolver{resolver: net.DefaultResolver}
}

// What the domain routes depend on apart from the database, so tests can
// replace it.
type networkDomains struct {
	settings *NetworkDomainSettings
	now      func() time.Time
	resolver func() NetworkDomainResolver
}

func newNetworkDomains() *networkDomains {
	return &networkDomains{
		settings: DefaultNetworkDomainSettings(),
		now:      server.NowUtc,
		resolver: currentNetworkDomainResolver,
	}
}

// The domain as network_domain holds it: lowercase ASCII with no trailing dot,
// at least two labels of letters, digits and inner hyphens, and a last label
// that is not a number, so no address passes for one. An internationalized
// domain goes in its xn-- form.
func NormalizeNetworkDomain(domain string) (string, error) {
	return normalizeNetworkDomain(domain, DefaultNetworkDomainSettings())
}

// Checks the full challenge name and each component against the DNS bounds.
func normalizeNetworkDomain(domain string, settings *NetworkDomainSettings) (string, error) {
	invalid := errors.New("The domain is not a DNS domain name.")
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if domain == "" || settings.DomainMaxLength < len(domain) {
		return "", invalid
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return "", invalid
	}
	for _, label := range labels {
		if label == "" || settings.LabelMaxLength < len(label) || label[0] == '-' || label[len(label)-1] == '-' {
			return "", invalid
		}
		for i := 0; i < len(label); i += 1 {
			c := label[i]
			if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-') {
				return "", invalid
			}
		}
	}
	lastLabel := labels[len(labels)-1]
	numeric := true
	for i := 0; i < len(lastLabel); i += 1 {
		if lastLabel[i] < '0' || '9' < lastLabel[i] {
			numeric = false
		}
	}
	if numeric {
		return "", invalid
	}
	return domain, nil
}

// The name a domain's challenge is published at.
func NetworkDomainChallengeName(domain string) string {
	return NetworkDomainChallengeLabel + "." + domain
}

// A domain's acme_token (QD-175; DNS-M6-02): 16 bytes from crypto/rand in lowercase base32 with no
// padding, 26 characters, minted when the domain first verifies and fixed for the row's life. certs writes
// the domain's delegated DNS-01 values at <acme_token>.acme.<root>, which its one-time _acme-challenge
// CNAME names.
func newNetworkDomainAcmeToken() (string, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)), nil
}

// A new challenge: 256 random bits, base64url with no padding, 43 characters.
func newNetworkDomainChallenge() (string, error) {
	b := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// Whether one of a lookup's TXT values is the challenge, compared in constant
// time. Surrounding space is not part of a value.
func networkDomainChallengeFound(txtValues []string, challenge string) bool {
	found := false
	for _, txtValue := range txtValues {
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(txtValue)), []byte(challenge)) == 1 {
			found = true
		}
	}
	return found
}

// A domain as network_domain holds it.
type NetworkDomain struct {
	NetworkId server.Id
	Domain    string
	Challenge string
	// when the network proved it; nil while unverified
	VerifyTime *time.Time
	// the newest lookup
	CheckTime *time.Time
	// the start of the failing run, or of an unverified domain's 7 days
	FailTime *time.Time
}

const networkDomainColumns = `network_id, domain, challenge, verify_time, check_time, fail_time`

func scanNetworkDomain(result server.PgResult) *NetworkDomain {
	domain := &NetworkDomain{}
	server.Raise(result.Scan(
		&domain.NetworkId,
		&domain.Domain,
		&domain.Challenge,
		&domain.VerifyTime,
		&domain.CheckTime,
		&domain.FailTime,
	))
	return domain
}

// The network's row for domain, nil for none.
func getNetworkDomainWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, domain string, forUpdate bool) (networkDomain *NetworkDomain) {
	sql := `SELECT ` + networkDomainColumns + ` FROM network_domain WHERE network_id = $1 AND domain = $2`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	result, err := query.Query(ctx, sql, networkId, domain)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			networkDomain = scanNetworkDomain(result)
		}
	})
	return
}

// The network's row for domain, nil for none or in a binary without MG6.
func GetNetworkDomain(ctx context.Context, networkId server.Id, domain string) (networkDomain *NetworkDomain) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		networkDomain = getNetworkDomainWithQuery(ctx, conn, networkId, domain, false)
	})
	return
}

// The verified domains of the network, in name order. Empty in a binary
// without MG6.
func GetNetworkVerifiedDomains(ctx context.Context, networkId server.Id) []string {
	domains := []string{}
	if !server.SidecarMg6Linked() {
		return domains
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT domain
				FROM network_domain
				WHERE network_id = $1 AND verify_time IS NOT NULL
				ORDER BY domain
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var domain string
				server.Raise(result.Scan(&domain))
				domains = append(domains, domain)
			}
		})
	})
	return domains
}

// Whether the session's caller stands in its network with a role or a right that
// holds permission: a member that is not pending, by the credential's user, which
// every team credential names (TEAM-M6-02). A personal network has no members,
// so its owner is refused: the routes that ask are Team routes.
func teamCallerPermitsWithQuery(ctx context.Context, query server.PgCanQuery, clientSession *session.ClientSession, permission RolePermission) bool {
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil {
		return false
	}
	caller := getNetworkMemberOfUserWithQuery(ctx, query, byJwt.NetworkId, byJwt.UserId)
	return caller != nil && !caller.Pending && caller.Access().Permits(permission)
}

// Domains use owner authority on every plan. Do not extend the personal owner path to team administration.
// A team needs a live Owner membership even when the caller created the network before conversion.
func domainOwnerInTx(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession) bool {
	caller := clientSession.ByJwt
	if caller == nil || caller.ClientId != nil {
		return false
	}
	return personalNetworkOwnerInTx(ctx, tx, clientSession) || teamCallerPermitsWithQuery(ctx, tx, clientSession, RolePermissionOwner)
}

// Whether the session's caller owns its network and the network is no team, whose Owners and Admins are its members.
func personalNetworkOwnerInTx(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession) bool {
	caller := clientSession.ByJwt
	if caller == nil || caller.ClientId != nil {
		return false
	}
	var personalOwner bool
	server.Raise(tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM network
			WHERE network_id = $1 AND admin_user_id = $2
			  AND NOT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)
		)
	`, caller.NetworkId, caller.UserId).Scan(&personalOwner))
	return personalOwner
}

// The actions and target of a domain's admin events. The target carries no id.
const (
	AdminEventActionDomainAdd    = "domain.add"
	AdminEventActionDomainVerify = "domain.verify"
	AdminEventActionDomainRemove = "domain.remove"
	// the daily recheck dropped the domain, by the system
	AdminEventActionDomainDrop = "domain.drop"
	AdminEventTargetDomain     = "domain"
)

// The body of the three domain routes.
type NetworkDomainArgs struct {
	Domain string `json:"domain"`
}

type NetworkDomainError struct {
	Message string `json:"message"`
}

// A domain as its network's Owner sees it.
type NetworkDomainState struct {
	Domain string `json:"domain"`
	// the TXT record to publish
	TxtName  string `json:"txt_name"`
	TxtValue string `json:"txt_value"`
	Verified bool   `json:"verified"`
	// when the network proved the domain
	VerifyTime *time.Time `json:"verify_time,omitempty"`
	// the newest lookup
	CheckTime *time.Time `json:"check_time,omitempty"`
	// a verified domain's failing run began here, and it is dropped 7 days
	// on unless a check finds the record; an unverified domain is dropped 7
	// days after this
	FailTime *time.Time `json:"fail_time,omitempty"`
}

type NetworkDomainResult struct {
	Domain *NetworkDomainState `json:"domain,omitempty"`
	// domain-remove: whether a row went
	Removed bool                `json:"removed,omitempty"`
	Error   *NetworkDomainError `json:"error,omitempty"`
}

func networkDomainStateOf(networkDomain *NetworkDomain) *NetworkDomainState {
	return &NetworkDomainState{
		Domain:     networkDomain.Domain,
		TxtName:    NetworkDomainChallengeName(networkDomain.Domain),
		TxtValue:   networkDomain.Challenge,
		Verified:   networkDomain.VerifyTime != nil,
		VerifyTime: networkDomain.VerifyTime,
		CheckTime:  networkDomain.CheckTime,
		FailTime:   networkDomain.FailTime,
	}
}

const networkDomainsRefusedMessage = "Only network owners may change their domains."

// GET /network/domains to anyone else.
const networkDomainsReadRefusedMessage = "Only network owners may read this list of their domains."

// GET /network/domains' answer.
type GetNetworkDomainsResult struct {
	// in name order, verified or waiting to verify
	Domains []*NetworkDomainState `json:"domains"`
	// domains follow the last one listed
	MoreDomains bool `json:"more_domains,omitempty"`
}

// The network's domains in name order, verified or waiting, at most limit of
// them, and whether more follow.
func networkDomainStatesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, limit int) (domains []*NetworkDomainState, more bool) {
	limit = max(limit, 1)
	domains = []*NetworkDomainState{}
	rows, err := tx.Query(
		ctx,
		`
			SELECT `+networkDomainColumns+`
			FROM network_domain
			WHERE network_id = $1
			ORDER BY domain
			LIMIT $2
		`,
		networkId,
		limit+1,
	)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			networkDomain := scanNetworkDomain(rows)
			if limit <= len(domains) {
				more = true
				continue
			}
			domains = append(domains, networkDomainStateOf(networkDomain))
		}
	})
	return domains, more
}

// GET /network/domains (owner decision 1532): the caller's own network's
// domains, for whom the domain routes take (domainOwnerInTx). It changes nothing;
// a one-command admin token spends its use, and a replay answers the first read.
func GetNetworkDomains(clientSession *session.ClientSession) (*GetNetworkDomainsResult, error) {
	return newNetworkDomains().list(clientSession)
}

func (self *networkDomains) list(clientSession *session.ClientSession) (*GetNetworkDomainsResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requireAdminCommandTeamScope(clientSession); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	adminCommand := clientSession.AdminCommand
	now := self.now().UTC()
	var result *GetNetworkDomainsResult
	var replayErr error
	server.Tx(ctx, func(tx server.PgTx) {
		result, replayErr = nil, nil
		if !domainOwnerInTx(ctx, tx, clientSession) {
			return
		}
		read := &GetNetworkDomainsResult{}
		if adminCommand != nil {
			replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, now, read)
			if errors.Is(err, ErrAdminTokenUseNoResult) {
				replayErr = fmt.Errorf("%d %s", http.StatusConflict, adminTokenUseUnansweredMessage)
				return
			}
			server.Raise(err)
			if replay {
				result = read
				return
			}
		}
		read.Domains, read.MoreDomains = networkDomainStatesInTx(ctx, tx, clientSession.ByJwt.NetworkId, self.settings.DomainReadLimit)
		if adminCommand != nil {
			server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, read))
		}
		result = read
	}, server.TxReadCommitted)
	switch {
	case replayErr != nil:
		return nil, replayErr
	case result == nil:
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkDomainsReadRefusedMessage)
	}
	return result, nil
}

func init() {
	// `ur admin domains` (TEAM-M6-08): a one-command admin token reaches each
	// route, its use spent in the route's transaction
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/domain-add")
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/domain-verify")
	session.RegisterAdminCommandRoute(http.MethodPost, "/network/domain-remove")
	session.RegisterAdminCommandRouteWithBodyCheck(http.MethodGet, "/network/domains", func(body []byte) error {
		if 0 < len(body) {
			return errors.New("The domains' command has no body.")
		}
		return nil
	})
}

// The checks every domain route makes before its own work: MG6, a network
// credential, an admin token's all scope and a domain that
// parses. A nil result and error pass.
func (self *networkDomains) admit(args *NetworkDomainArgs, clientSession *session.ClientSession) (domain string, result *NetworkDomainResult, returnErr error) {
	if !server.SidecarMg6Linked() {
		return "", nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	byJwt := clientSession.ByJwt
	if byJwt == nil || byJwt.ClientId != nil {
		return "", nil, fmt.Errorf("%d %s", http.StatusForbidden, networkDomainsRefusedMessage)
	}
	if err := requireAdminCommandTeamScope(clientSession); err != nil {
		return "", nil, err
	}
	domain, err := normalizeNetworkDomain(args.Domain, self.settings)
	if err != nil {
		return "", &NetworkDomainResult{Error: &NetworkDomainError{Message: err.Error()}}, nil
	}
	return domain, nil, nil
}

// The lock that orders every claim of one domain across networks, held to the
// end of the caller's transaction.
func lockNetworkDomainInTx(ctx context.Context, tx server.PgTx, domain string) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('network_domain:' || $1::text, 0))`,
		domain,
	))
}

// POST /network/domain-add (§7.6): adds the domain to the caller's network,
// unverified, and answers the TXT record that proves it. A domain the network
// already holds answers its record again.
func AddNetworkDomain(args *NetworkDomainArgs, clientSession *session.ClientSession) (*NetworkDomainResult, error) {
	return newNetworkDomains().add(args, clientSession)
}

func (self *networkDomains) add(args *NetworkDomainArgs, clientSession *session.ClientSession) (*NetworkDomainResult, error) {
	domain, result, err := self.admit(args, clientSession)
	if result != nil || err != nil {
		return result, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	challenge, err := newNetworkDomainChallenge()
	if err != nil {
		return nil, err
	}
	now := self.now()
	refused := false
	var answer *NetworkDomainResult
	var replayErr error
	server.Tx(ctx, func(tx server.PgTx) {
		refused, answer, replayErr = false, nil, nil
		if !domainOwnerInTx(ctx, tx, clientSession) {
			refused = true
			return
		}
		if answer, replayErr = self.replayInTx(ctx, tx, clientSession, now); answer != nil || replayErr != nil {
			return
		}
		answer = func() *NetworkDomainResult {
			// the network's rows change one at a time, so the limit holds
			server.RaisePgResult(tx.Exec(
				ctx,
				`SELECT pg_advisory_xact_lock(hashtextextended('network_domain_network:' || $1::uuid::text, 0))`,
				networkId,
			))
			if networkDomain := getNetworkDomainWithQuery(ctx, tx, networkId, domain, false); networkDomain != nil {
				return &NetworkDomainResult{Domain: networkDomainStateOf(networkDomain)}
			}
			var count int
			server.Raise(tx.QueryRow(ctx, `SELECT COUNT(*) FROM network_domain WHERE network_id = $1`, networkId).Scan(&count))
			if self.settings.DomainLimit <= count {
				message := fmt.Sprintf("A network holds at most %d domains.", max(self.settings.DomainLimit, 0))
				return &NetworkDomainResult{Error: &NetworkDomainError{Message: message}}
			}
			// fail_time starts the unverified row's 7 days
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_domain (network_id, domain, challenge, fail_time)
					VALUES ($1, $2, $3, $4)
				`,
				networkId,
				domain,
				challenge,
				now,
			))
			networkDomain := getNetworkDomainWithQuery(ctx, tx, networkId, domain, false)
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionDomainAdd, AdminEventTargetDomain, nil))
			// a new domain owes Owners and Admins a notice (§7.8)
			oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
				ChangeTime: now,
				Action:     SecurityNetworkAuthorityDomain,
				Via:        securityNoticeVia(ctx),
			})
			return &NetworkDomainResult{Domain: networkDomainStateOf(networkDomain)}
		}()
		self.storeInTx(ctx, tx, clientSession, answer)
	}, server.TxReadCommitted)
	switch {
	case refused:
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkDomainsRefusedMessage)
	case replayErr != nil:
		return nil, replayErr
	}
	return answer, nil
}

// The admin token's part of a domain route's transaction, once its caller
// passed: a replay's stored answer, the 409 of a replay that met a first use
// with no answer yet, or nil and nil for a first use and any other credential,
// whose route then runs and stores its answer (storeInTx).
func (self *networkDomains) replayInTx(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession, now time.Time) (*NetworkDomainResult, error) {
	adminCommand := clientSession.AdminCommand
	if adminCommand == nil {
		return nil, nil
	}
	replayed := &NetworkDomainResult{}
	replay, err := ReplayAdminTokenUseInTx(ctx, tx, adminCommand, now, replayed)
	if errors.Is(err, ErrAdminTokenUseNoResult) {
		return nil, fmt.Errorf("%d %s", http.StatusConflict, adminTokenUseUnansweredMessage)
	}
	server.Raise(err)
	if !replay {
		return nil, nil
	}
	return replayed, nil
}

// Stores a first use's answer for its replays; nothing for any other
// credential.
func (self *networkDomains) storeInTx(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession, answer *NetworkDomainResult) {
	if adminCommand := clientSession.AdminCommand; adminCommand != nil {
		server.Raise(StoreAdminTokenUseAnswerInTx(ctx, tx, adminCommand, answer))
	}
}

// What a claim of a verified domain answers when another network holds it. It
// is said only to a caller whose TXT record was found, which controls the
// domain's DNS.
const networkDomainHeldMessage = "Another network has verified this domain."

// POST /network/domain-verify (§7.6): looks the domain's TXT record up and,
// when it holds the challenge, marks the domain verified, unless another
// network holds it. A record not found answers the domain unverified with
// error.
func VerifyNetworkDomain(args *NetworkDomainArgs, clientSession *session.ClientSession) (*NetworkDomainResult, error) {
	return newNetworkDomains().verify(args, clientSession)
}

func (self *networkDomains) verify(args *NetworkDomainArgs, clientSession *session.ClientSession) (*NetworkDomainResult, error) {
	domain, result, err := self.admit(args, clientSession)
	if result != nil || err != nil {
		return result, err
	}
	refusal := func(message string, networkDomain *NetworkDomain) *NetworkDomainResult {
		result := &NetworkDomainResult{Error: &NetworkDomainError{Message: message}}
		if networkDomain != nil {
			result.Domain = networkDomainStateOf(networkDomain)
		}
		return result
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := self.now()

	// the row, and this lookup's turn taken on it, before any lookup; an admin
	// token's use is claimed here and its answer stored in the transaction that
	// decides it
	refused := false
	var answer *NetworkDomainResult
	var replayErr error
	var networkDomain *NetworkDomain
	server.Tx(ctx, func(tx server.PgTx) {
		refused, answer, replayErr, networkDomain = false, nil, nil, nil
		if !domainOwnerInTx(ctx, tx, clientSession) {
			refused = true
			return
		}
		if answer, replayErr = self.replayInTx(ctx, tx, clientSession, now); answer != nil || replayErr != nil {
			return
		}
		networkDomain = getNetworkDomainWithQuery(ctx, tx, networkId, domain, true)
		switch {
		case networkDomain == nil:
			answer = refusal("Add the domain first.", nil)
		case networkDomain.VerifyTime != nil:
			answer = &NetworkDomainResult{Domain: networkDomainStateOf(networkDomain)}
		case networkDomain.CheckTime != nil && now.Sub(*networkDomain.CheckTime) < self.settings.VerifyInterval:
			answer = refusal("The domain was checked a moment ago. Try again shortly.", networkDomain)
		default:
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_domain SET check_time = $3 WHERE network_id = $1 AND domain = $2`,
				networkId,
				domain,
				now,
			))
			networkDomain.CheckTime = &now
			// the answer waits for the lookup
			return
		}
		self.storeInTx(ctx, tx, clientSession, answer)
	}, server.TxReadCommitted)
	switch {
	case refused:
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkDomainsRefusedMessage)
	case replayErr != nil:
		return nil, replayErr
	case answer != nil:
		return answer, nil
	}

	// the lookup, holding no connection
	found := self.lookup(ctx, networkDomain)
	if !found {
		answer = refusal("The TXT record was not found. DNS changes can take a while to appear.", networkDomain)
		if clientSession.AdminCommand != nil {
			server.Tx(ctx, func(tx server.PgTx) {
				self.storeInTx(ctx, tx, clientSession, answer)
			})
		}
		return answer, nil
	}

	acmeToken, err := newNetworkDomainAcmeToken()
	if err != nil {
		return nil, err
	}
	server.Tx(ctx, func(tx server.PgTx) {
		answer = func() *NetworkDomainResult {
			lockNetworkDomainInTx(ctx, tx, domain)
			current := getNetworkDomainWithQuery(ctx, tx, networkId, domain, true)
			if current == nil || current.Challenge != networkDomain.Challenge {
				// removed, or removed and added again, while the lookup ran
				return refusal("Add the domain first.", nil)
			}
			if current.VerifyTime != nil {
				return &NetworkDomainResult{Domain: networkDomainStateOf(current)}
			}
			held := false
			server.Raise(tx.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1 FROM network_domain
						WHERE domain = $1 AND verify_time IS NOT NULL AND network_id <> $2
					)
				`,
				domain,
				networkId,
			).Scan(&held))
			if held {
				return refusal(networkDomainHeldMessage, networkDomain)
			}
			// the first verification mints the row's acme_token, kept for its life (QD-175)
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_domain
					SET verify_time = $3, check_time = $3, fail_time = NULL, acme_token = COALESCE(acme_token, $4)
					WHERE network_id = $1 AND domain = $2
				`,
				networkId,
				domain,
				now,
				acmeToken,
			))
			clearMovedDmarcInTx(ctx, tx, networkId, domain)
			clearDepartedPolicyInTx(ctx, tx, domain)
			pollVerifiedMailDomainInTx(ctx, tx, networkId, domain, now)
			verified := getNetworkDomainWithQuery(ctx, tx, networkId, domain, false)
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionDomainVerify, AdminEventTargetDomain, nil))
			// from here the domain's sign-ins route to the team's IdP (§7.8)
			oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
				ChangeTime: now,
				Action:     SecurityNetworkAuthorityDomainVerified,
				Via:        securityNoticeVia(ctx),
			})
			return &NetworkDomainResult{Domain: networkDomainStateOf(verified)}
		}()
		self.storeInTx(ctx, tx, clientSession, answer)
	}, server.TxReadCommitted)
	return answer, nil
}

// One lookup of the domain's challenge, bounded by LookupTimeout. A lookup
// error is a check that did not find it.
func (self *networkDomains) lookup(ctx context.Context, networkDomain *NetworkDomain) bool {
	lookupCtx, cancel := context.WithTimeout(ctx, self.settings.LookupTimeout)
	defer cancel()
	txtValues, err := self.resolver().LookupTxt(lookupCtx, NetworkDomainChallengeName(networkDomain.Domain))
	if err != nil {
		return false
	}
	return networkDomainChallengeFound(txtValues, networkDomain.Challenge)
}

// POST /network/domain-remove (§7.6): removes the domain from the caller's
// team, verified or not, so discovery stops routing it at once.
func RemoveNetworkDomain(args *NetworkDomainArgs, clientSession *session.ClientSession) (*NetworkDomainResult, error) {
	return newNetworkDomains().remove(args, clientSession)
}

func (self *networkDomains) remove(args *NetworkDomainArgs, clientSession *session.ClientSession) (*NetworkDomainResult, error) {
	domain, result, err := self.admit(args, clientSession)
	if result != nil || err != nil {
		return result, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := self.now()
	refused := false
	var answer *NetworkDomainResult
	var replayErr error
	server.Tx(ctx, func(tx server.PgTx) {
		refused, answer, replayErr = false, nil, nil
		if !domainOwnerInTx(ctx, tx, clientSession) {
			refused = true
			return
		}
		if answer, replayErr = self.replayInTx(ctx, tx, clientSession, now); answer != nil || replayErr != nil {
			return
		}
		lockNetworkDomainInTx(ctx, tx, domain)
		ssoRequired := lockNetworkSsoRuleInTx(ctx, tx, networkId)
		lastRoute := lastVerifiedDomainInTx(ctx, tx, networkId, domain)
		routeFailing := ssoRouteFailingInTx(ctx, tx, networkId)
		if ssoRequired && lastRoute {
			answer = &NetworkDomainResult{Error: &NetworkDomainError{Message: networkDomainSsoRequiredMessage}}
			self.storeInTx(ctx, tx, clientSession, answer)
			return
		}
		keep := retireMailPolicyInTx(ctx, tx, networkId, domain, now)
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM network_domain WHERE network_id = $1 AND domain = $2`,
			networkId,
			domain,
		))
		answer = &NetworkDomainResult{Removed: tag.RowsAffected() != 0}
		if answer.Removed {
			departMailDomainInTx(ctx, tx, networkId, domain, now)
			// no delegated _domainkey zone outlives its domain (§14.6; SMTP-M9-34), written ahead of the custom
			// hosts' map, as a zone write takes its zone's lock before dns_root's
			SmtpWithdrawCustomDomainDelegationInTx(ctx, tx, networkId)
			// Only the already issued one-day withdrawal may remain.
			removeDepartingDomainHostsInTx(ctx, tx, networkId, domain, keep)
			// nor its ACME account row (cert-1; QD-1621)
			removeNetworkDomainTlsAccountInTx(ctx, tx, networkId, domain)
			AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionDomainRemove, AdminEventTargetDomain, nil))
			if lastRoute {
				endNetworkSsoRouteInTx(ctx, tx, networkId, ssoRequired, now)
			}
			if !routeFailing {
				// the domains left may all be failing already, told of by none while this one was found
				oweSsoRouteFailingInTx(ctx, tx, networkId, now)
			}
		}
		self.storeInTx(ctx, tx, clientSession, answer)
	}, server.TxReadCommitted)
	switch {
	case refused:
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, networkDomainsRefusedMessage)
	case replayErr != nil:
		return nil, replayErr
	}
	return answer, nil
}

// The address's domain, normalized as a team's domains are; "" for an address
// or a domain that does not parse.
func NetworkSsoDomainOfEmail(email string) string {
	if at := strings.LastIndexByte(email, '@'); 0 < at {
		if domain, err := NormalizeNetworkDomain(email[at+1:]); err == nil {
			return domain
		}
	}
	return ""
}

// The refusal of a removal that would leave a team that requires its IdP no way
// to reach it.
const networkDomainSsoRequiredMessage = "The team signs in only through its IdP, which people reach through this domain. Verify another domain, or stop requiring the IdP, before you remove it."

// Whether the domain is verified and the only one of its network that is, so
// that nothing would route to the team's IdP without it.
func lastVerifiedDomainInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string) (last bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				COALESCE(bool_or(domain = $2), false) AND NOT COALESCE(bool_or(domain <> $2), false)
			FROM network_domain
			WHERE network_id = $1 AND verify_time IS NOT NULL
		`,
		networkId,
		domain,
	).Scan(&last))
	return
}

// Whether a team that signs in only through its IdP has no verified domain left
// whose newest check found its record.
func ssoRouteFailingInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (failing bool) {
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT
				EXISTS (SELECT 1 FROM network_team WHERE network_id = $1 AND sso_required) AND
				NOT EXISTS (
					SELECT 1 FROM network_domain
					WHERE network_id = $1 AND verify_time IS NOT NULL AND fail_time IS NULL
				)
		`,
		networkId,
	).Scan(&failing))
	return
}

// Owes Owners and Admins the notice that the rule rests on failing domains
// alone, where it does: days before the drop of the last one ends the rule,
// while a record can still be put back.
func oweSsoRouteFailingInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	if !ssoRouteFailingInTx(ctx, tx, networkId) {
		return
	}
	oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: now,
		Action:     SecurityNetworkAuthoritySsoDomainFailing,
		Via:        securityNoticeVia(ctx),
	})
}

// The IdP that sign-ins of the address's domain route to (§7.6): the oldest
// IdP of the team that holds the domain verified. Nil for anything else, with
// nothing to tell the cases apart: an address that does not parse, a domain no
// network added, one added and unverified, one dropped, and a verified one
// whose team has no IdP. Only the domain is read, never a user, so the answer
// says nothing of whether the address exists.
func NetworkSsoIdpOfEmail(ctx context.Context, email string) (idpId *server.Id) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	// a domain that does not parse still asks, so it costs what any other does
	domain := NetworkSsoDomainOfEmail(email)
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_idp.idp_id
				FROM network_domain
				INNER JOIN network_idp ON network_idp.network_id = network_domain.network_id
				WHERE network_domain.domain = $1 AND network_domain.verify_time IS NOT NULL
				ORDER BY network_idp.idp_id
				LIMIT 1
			`,
			domain,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var id server.Id
				server.Raise(result.Scan(&id))
				idpId = &id
			}
		})
	})
	return
}

// Where a recheck pass stopped: the last row it examined.
type NetworkDomainCursor struct {
	NetworkId server.Id `json:"network_id"`
	Domain    string    `json:"domain"`
}

type NetworkDomainRecheckResult struct {
	// verified domains looked up
	CheckedCount int `json:"checked_count"`
	// of those, lookups that did not find the challenge
	FailedCount int `json:"failed_count"`
	// rows dropped: failing runs that reached DropAfter, and unverified
	// domains past it
	DroppedCount int `json:"dropped_count"`
	// set when the pass stopped at its batch bound, for the next pass
	After *NetworkDomainCursor `json:"after,omitempty"`
}

// One pass of the daily recheck at now, from after (nil for the start), over
// at most RecheckBatchCount rows: each verified domain whose newest check is a
// RecheckInterval old is looked up again, and each unverified domain past its
// DropAfter goes. Empty in a binary without MG6.
func RecheckNetworkDomains(ctx context.Context, now time.Time, after *NetworkDomainCursor, settings *NetworkDomainSettings) *NetworkDomainRecheckResult {
	domains := newNetworkDomains()
	domains.settings = settings
	return domains.recheck(ctx, now, after)
}

func (self *networkDomains) recheck(ctx context.Context, now time.Time, after *NetworkDomainCursor) *NetworkDomainRecheckResult {
	recheckResult := &NetworkDomainRecheckResult{}
	if !server.SidecarMg6Linked() {
		return recheckResult
	}
	limit := max(self.settings.RecheckBatchCount, 1)
	var afterNetworkId *server.Id
	afterDomain := ""
	if after != nil {
		afterNetworkId, afterDomain = &after.NetworkId, after.Domain
	}
	dueDomains := []*NetworkDomain{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+networkDomainColumns+`
				FROM network_domain
				WHERE
					($1::uuid IS NULL OR (network_id, domain) > ($1::uuid, $2::varchar)) AND
					(
						(verify_time IS NOT NULL AND (check_time IS NULL OR check_time <= $3)) OR
						(verify_time IS NULL AND (fail_time IS NULL OR fail_time <= $4))
					)
				ORDER BY network_id, domain
				LIMIT $5
			`,
			afterNetworkId,
			afterDomain,
			now.Add(-self.settings.RecheckInterval),
			now.Add(-self.settings.DropAfter),
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				dueDomains = append(dueDomains, scanNetworkDomain(result))
			}
		})
	})
	for _, dueDomain := range dueDomains {
		if ctx.Err() != nil {
			// the pass is ending: what is left is the next pass's, unjudged
			return recheckResult
		}
		cursor := &NetworkDomainCursor{NetworkId: dueDomain.NetworkId, Domain: dueDomain.Domain}
		if dueDomain.VerifyTime == nil {
			if self.settle(ctx, dueDomain, now, false) {
				recheckResult.DroppedCount += 1
			}
			recheckResult.After = cursor
			continue
		}
		found := self.lookup(ctx, dueDomain)
		if ctx.Err() != nil {
			// a lookup the pass's own end cut short judges nothing
			return recheckResult
		}
		recheckResult.CheckedCount += 1
		if !found {
			recheckResult.FailedCount += 1
		}
		if self.settle(ctx, dueDomain, now, found) {
			recheckResult.DroppedCount += 1
		}
		recheckResult.After = cursor
	}
	if len(dueDomains) < limit {
		recheckResult.After = nil
	}
	return recheckResult
}

// Records one check of the row as the pass read it, and answers whether the
// row was dropped. A row that changed since, removed or added again, is left
// as it is.
func (self *networkDomains) settle(ctx context.Context, examined *NetworkDomain, now time.Time, found bool) (dropped bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		dropped = false
		lockNetworkDomainInTx(ctx, tx, examined.Domain)
		current := getNetworkDomainWithQuery(ctx, tx, examined.NetworkId, examined.Domain, true)
		if current == nil || current.Challenge != examined.Challenge || (current.VerifyTime == nil) != (examined.VerifyTime == nil) {
			return
		}
		drop := func() {
			ssoRequired := lockNetworkSsoRuleInTx(ctx, tx, current.NetworkId)
			lastRoute := lastVerifiedDomainInTx(ctx, tx, current.NetworkId, current.Domain)
			keep := retireMailPolicyInTx(ctx, tx, current.NetworkId, current.Domain, now)
			server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM network_domain WHERE network_id = $1 AND domain = $2`,
				current.NetworkId,
				current.Domain,
			))
			if current.VerifyTime != nil {
				departMailDomainInTx(ctx, tx, current.NetworkId, current.Domain, now)
				// no delegated _domainkey zone outlives its domain (§14.6; SMTP-M9-34), ahead of the custom hosts'
				// map, as a zone write takes its zone's lock before dns_root's
				SmtpWithdrawCustomDomainDelegationInTx(ctx, tx, current.NetworkId)
			}
			// Only the already issued one-day withdrawal may remain.
			removeDepartingDomainHostsInTx(ctx, tx, current.NetworkId, current.Domain, keep)
			// nor its ACME account row (cert-1; QD-1621)
			removeNetworkDomainTlsAccountInTx(ctx, tx, current.NetworkId, current.Domain)
			AddAdminEventInTx(ctx, tx, &AdminEvent{
				NetworkId:  current.NetworkId,
				ActorKind:  AdminEventActorSystem,
				Action:     AdminEventActionDomainDrop,
				TargetKind: AdminEventTargetDomain,
				Result:     AdminEventResultOk,
			})
			if lastRoute {
				endNetworkSsoRouteInTx(ctx, tx, current.NetworkId, ssoRequired, now)
			}
			dropped = true
		}
		switch {
		case current.VerifyTime == nil:
			// never proven: gone once its 7 days are
			if current.FailTime == nil || self.settings.DropAfter <= now.Sub(*current.FailTime) {
				drop()
			}
		case found:
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_domain SET check_time = $3, fail_time = NULL WHERE network_id = $1 AND domain = $2`,
				current.NetworkId,
				current.Domain,
				now,
			))
		case current.FailTime != nil && self.settings.DropAfter <= now.Sub(*current.FailTime):
			drop()
		default:
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_domain
					SET check_time = $3, fail_time = COALESCE(fail_time, $3)
					WHERE network_id = $1 AND domain = $2
				`,
				current.NetworkId,
				current.Domain,
				now,
			))
			if current.FailTime == nil {
				// the team's row orders this with the removal of the domain still found and with a rule being set:
				// the later of the two reads what the earlier left, so one of them tells
				lockNetworkSsoRuleInTx(ctx, tx, current.NetworkId)
				oweSsoRouteFailingInTx(ctx, tx, current.NetworkId, now)
			}
		}
	}, server.TxReadCommitted)
	return
}
