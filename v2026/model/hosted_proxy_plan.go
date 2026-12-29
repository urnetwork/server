package model

import (
	"context"
	"sync"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

// Hosted proxies as a part of Pro (pro.yml community_hosted_proxies).
//
// From the launch time on, a hosted proxy needs Pro or an Embed allowance. A
// network that existed by then and had an email address or phone number
// (networkAddressTimeSql) keeps the free plan's hosted proxy for
// CommunityHostedProxyGrace, and may replace it under the free plan's cap.
// Without a launch time nothing here refuses or reports anything, but for the
// new networks' time.
//
// The new networks' time (new_networks_time) can come before the launch. A
// network created from then on needs Pro or an Embed allowance for a hosted
// proxy, and gets no 30 days at the launch either. For every older network
// nothing changes until the launch: no end time, no other limit, no other text.
//
// hostedProxiesAt and hostedProxiesPlanAt are the one place the rule is written.
// Everything that enforces or reports it asks one of its readers:
//   - creating: HostedProxyAdmission and hostedProxyReissueRefusalInTx
//   - using: ProxyFeatureAllowed and ProxyHostedAllowed
//   - reporting: NetworkHostedProxies (GET /network/proxies), and a new hosted
//     proxy's answer in the 30 days (AuthNetworkClientResult.Plan)
//
// An Embed plan is for running many proxies, so with its allowance come, from
// the launch time on, Pro's rate of proxy creates and Pro's SOCKS and WireGuard
// (embedIncludesProxyFeature). OpenVPN, unique exits and residential exits stay
// Pro's.
//
// The rule is never a proxy cap of 0: a cap of 0 is unlimited
// (network_client_proxy_limit.go). It deletes nothing, and the proxies list
// keeps every proxy it refuses, so a network that gets Pro later uses the proxy
// it had, unless the idle reap took it as it takes any unused one. The list
// matters: a published browser extension whose proxy stopped answering makes a
// new one only when the list no longer has its proxy.

// The states of a network's hosted proxies, as GET /network/proxies names
// them. Before the launch there is none, the empty string, but for a new network
// that needs Pro.
const (
	HostedProxiesIncluded    = "included"
	HostedProxiesGrace       = "grace"
	HostedProxiesProRequired = "pro_required"
)

// ReasonProxyProRequired is the auth-client refusal's reason
// (AuthNetworkClientError.Reason) for a hosted proxy that needs Pro.
const ReasonProxyProRequired = "proxy_pro_required"

// HostedProxySpecialNeedsMessage ends what a network without hosted proxies in
// its plan is told, a person's client and an agent alike. It is plain text, with
// no link in it, and ends with the address: what is written after it starts on
// a new line.
const HostedProxySpecialNeedsMessage = "Special proxy needs? Tell us about your use case: support@ur.io"

// HostedProxyProRequiredMessage is what a person's client is told: the create's
// refusal, and the proxy's api listener's, which our extension and apps call. It
// names both ways on: Pro, and us for special needs. The published browser
// extensions show it as it is, to people who never read "hosted proxy" there, so
// it names the extension and where Pro is.
const HostedProxyProRequiredMessage = "Hosted proxies and the browser extension come with UR Pro, together with 10 TiB a month. Get UR Pro at ur.io. " + HostedProxySpecialNeedsMessage

// HostedProxyAgentMessage is what an agent is told in its place: agents buy
// Teams, not Pro (owner 2026-12-18), so it names no plan to buy. Where x402
// sells the Team month, which has Pro's hosted proxies (GrantTeamX402MonthInTx),
// the answer adds it (controller AnswerAgentRefusal, mcp proRequiredAnswer). A
// refused CONNECT says it too: a program reads that one, a person's or an
// agent's, and the proxy reads nothing to tell them apart.
const HostedProxyAgentMessage = "Hosted proxies need a plan that this network doesn't have. A person can add a plan at " + agentPlanUrl + ". " + HostedProxySpecialNeedsMessage

// CommunityHostedProxyGrace is how long after the launch a network that
// existed by then, and had an address, keeps its hosted proxy without Pro.
const CommunityHostedProxyGrace = 30 * 24 * time.Hour

// HostedProxies is what a network's plan says of hosted proxies at one time.
type HostedProxies struct {
	// one of the states, or empty before the launch and for a network whose
	// create time is not known
	State string
	// when a grace ends, in UTC; zero in every other state
	EndTime time.Time
}

// Allowed reports whether the network may create and use hosted proxies.
func (self HostedProxies) Allowed() bool {
	return self.State != HostedProxiesProRequired
}

// HostedProxiesPlan is HostedProxies as a new hosted proxy's answer writes it,
// in the names GET /network/proxies uses (NetworkProxiesPlan).
type HostedProxiesPlan struct {
	// HostedProxiesGrace, the only state a new proxy's answer reports
	HostedProxies string `json:"hosted_proxies"`
	// when the grace ends, in UTC
	HostedProxiesEndTime time.Time `json:"hosted_proxies_end_time"`
}

// The plan beside a new hosted proxy: nil unless the proxy stops at a known
// time, so a program that creates proxies learns of the end before it comes.
func (self HostedProxies) newProxyPlan() *HostedProxiesPlan {
	if self.State != HostedProxiesGrace {
		return nil
	}
	return &HostedProxiesPlan{
		HostedProxies:        self.State,
		HostedProxiesEndTime: self.EndTime,
	}
}

// The rule with both times of pro.yml. included is Pro or an Embed allowance. A
// network that could not be read, one with a zero createTime, is not refused for
// it.
func hostedProxiesAt(c *ProConfig, included bool, network hostedProxyNetwork, now time.Time) HostedProxies {
	newNetworksTime := c.CommunityHostedProxiesNewNetworksTime
	if !included &&
		hostedProxiesLaunched(newNetworksTime, now) &&
		!network.createTime.IsZero() &&
		!network.createTime.Before(newNetworksTime) {
		return HostedProxies{State: HostedProxiesProRequired}
	}
	return hostedProxiesPlanAt(c.CommunityHostedProxiesLaunchTime, included, network, now)
}

// The rule of the launch time alone (hostedProxiesAt).
func hostedProxiesPlanAt(launchTime time.Time, included bool, network hostedProxyNetwork, now time.Time) HostedProxies {
	if !hostedProxiesLaunched(launchTime, now) {
		return HostedProxies{}
	}
	endTime := launchTime.Add(CommunityHostedProxyGrace)
	switch {
	case included:
		return HostedProxies{State: HostedProxiesIncluded}
	case !now.Before(endTime):
		return HostedProxies{State: HostedProxiesProRequired}
	case network.createTime.IsZero():
		return HostedProxies{}
	case network.hasGrace(launchTime):
		return HostedProxies{State: HostedProxiesGrace, EndTime: endTime.UTC()}
	default:
		return HostedProxies{State: HostedProxiesProRequired}
	}
}

// What the rule reads of a network that has neither Pro nor an Embed allowance.
// One statement reads both times, so either both are known or neither is.
type hostedProxyNetwork struct {
	// zero when the network could not be read: nothing is then held against it
	createTime time.Time
	// when the network got its first address (networkAddressTimeSql), zero when
	// it has none
	addressTime time.Time
}

// Whether the network existed at the launch and had an address by then. One it
// got later changes nothing.
func (self hostedProxyNetwork) hasGrace(launchTime time.Time) bool {
	return self.createTime.Before(launchTime) &&
		!self.addressTime.IsZero() &&
		self.addressTime.Before(launchTime)
}

// Whether a later read can find a grace that this one did not: an address that
// was added by the launch may be confirmed after it.
func (self hostedProxyNetwork) mayGetGrace(launchTime time.Time, now time.Time) bool {
	return !self.createTime.IsZero() &&
		self.createTime.Before(launchTime) &&
		!self.hasGrace(launchTime) &&
		now.Before(launchTime.Add(CommunityHostedProxyGrace))
}

// networkAddressTimeSql is when a network got its first address, NULL when it
// has none, in a statement that reads the table network. An address is an email
// or phone sign-in that a code confirmed, an Apple, Google, Microsoft or X
// sign-in with an email, or a confirmed product-updates email. A seed phrase, a
// wallet and a guest are none.
//
// network_user.user_auth is the address an account was created with, for an
// account from before the sign-in tables maybe the only record of it. An email
// sign-up that nobody confirmed has it too, so it counts only when it was
// confirmed there or came from a provider.
//
// An address counts from when it was added, also when it was confirmed later: the
// sign-in tables keep only that time, and a product-updates email's is its
// consent time. Each part reads the few rows of one user or network by an index.
const networkAddressTimeSql = `LEAST(
	(
		SELECT MIN(password_auth.create_time)
		FROM network_user_auth_password AS password_auth
		WHERE password_auth.user_id = network.admin_user_id AND password_auth.verified
	),
	(
		SELECT MIN(sso_auth.create_time)
		FROM network_user_auth_sso AS sso_auth
		WHERE sso_auth.user_id = network.admin_user_id AND sso_auth.user_auth LIKE '%@%'
	),
	(
		SELECT network.create_time
		FROM network_user AS admin_user
		WHERE
			admin_user.user_id = network.admin_user_id AND
			(
				(admin_user.verified AND admin_user.user_auth <> '') OR
				(
					admin_user.auth_type IN ('apple', 'google', 'microsoft', 'x') AND
					admin_user.user_auth LIKE '%@%'
				)
			)
	),
	(
		SELECT MIN(updates_email.consent_time)
		FROM network_product_updates_email AS updates_email
		WHERE updates_email.network_id = network.network_id AND updates_email.confirm_time IS NOT NULL
	)
) AS network_address_time`

// Whether the launch time has come. A pro.yml may name a time ahead, so that
// every service starts at the same instant whenever each read its config.
func hostedProxiesLaunched(launchTime time.Time, now time.Time) bool {
	return !launchTime.IsZero() && !now.Before(launchTime)
}

// Whether any network may need Pro for a hosted proxy at now: the launch time or
// the new networks' time has come. Until then no gate reads anything.
func hostedProxiesLimited(c *ProConfig, now time.Time) bool {
	return hostedProxiesLaunched(c.CommunityHostedProxiesLaunchTime, now) ||
		hostedProxiesLaunched(c.CommunityHostedProxiesNewNetworksTime, now)
}

// NetworkHostedProxies is the network's hosted proxies at now. Pro is read
// live. While no network needs Pro for one it reads nothing.
func NetworkHostedProxies(ctx context.Context, networkId server.Id, now time.Time) HostedProxies {
	return networkHostedProxies(ctx, networkId, now, func() bool {
		return IsProNetwork(ctx, networkId)
	})
}

// NetworkHostedProxiesWithoutPro is NetworkHostedProxies once the network has no
// Pro, whatever it has at now: what a mail about the end of a plan says.
func NetworkHostedProxiesWithoutPro(ctx context.Context, networkId server.Id, now time.Time) HostedProxies {
	return networkHostedProxies(ctx, networkId, now, func() bool {
		return false
	})
}

func networkHostedProxies(ctx context.Context, networkId server.Id, now time.Time, isPro func() bool) HostedProxies {
	c := Pro()
	if !hostedProxiesLimited(c, now) {
		return HostedProxies{}
	}
	included := isPro()
	if !included {
		_, included = networkClientLimitOverride(ctx, networkId)
	}
	var network hostedProxyNetwork
	if !included {
		network = readHostedProxyNetwork(ctx, networkId)
	}
	return hostedProxiesAt(c, included, network, now)
}

// Zero for a network that does not exist. A read that fails raises: a caller
// that could not ask is not told that it needs Pro.
func readHostedProxyNetwork(ctx context.Context, networkId server.Id) (network hostedProxyNetwork) {
	server.Db(ctx, func(conn server.PgConn) {
		network = hostedProxyNetwork{}
		result, err := conn.Query(
			ctx,
			`SELECT network.create_time, `+networkAddressTimeSql+` FROM network WHERE network.network_id = $1`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var addressTime *time.Time
				server.Raise(result.Scan(&network.createTime, &addressTime))
				network.addressTime = knownTime(addressTime)
			}
		})
	})
	return
}

// HostedProxiesPartOfPro reports whether hosted proxies are a part of Pro at now:
// the launch time has come, and the rule applies to every network.
func HostedProxiesPartOfPro(now time.Time) bool {
	return hostedProxiesLaunched(Pro().CommunityHostedProxiesLaunchTime, now)
}

// HostedProxiesNeedProForNewNetworks reports whether a network created now needs
// Pro or an Embed allowance for a hosted proxy: what an agent is told that pays
// before it has a network.
func HostedProxiesNeedProForNewNetworks(now time.Time) bool {
	return hostedProxiesLimited(Pro(), now)
}

// HostedProxyAdmission is what a network that asks for a hosted proxy at now is
// answered: its hosted proxies, and the refusal when it may not have one, nil
// when it may. A network that just bought Pro can still have its old plan in a
// cache, so Pro is read again before a refusal.
func HostedProxyAdmission(ctx context.Context, networkId server.Id, now time.Time) (HostedProxies, *AuthNetworkClientError) {
	hostedProxies := NetworkHostedProxies(ctx, networkId, now)
	if hostedProxies.Allowed() {
		return hostedProxies, nil
	}
	if IsProFresh(ctx, &networkId) {
		return HostedProxies{State: HostedProxiesIncluded}, nil
	}
	return hostedProxies, hostedProxyProRequiredRefusal()
}

// Whether an Embed allowance has a proxy feature at now that is otherwise
// Pro's: SOCKS and WireGuard, once hosted proxies are a part of Pro. False for a
// feature every plan has, or none.
func embedIncludesProxyFeature(c *ProConfig, feature string, now time.Time) bool {
	switch feature {
	case FeatureSocksProxy, FeatureWireguardProxy:
		return hostedProxiesLaunched(c.CommunityHostedProxiesLaunchTime, now) && c.ProOnlyFeature(feature)
	default:
		return false
	}
}

// The refusal of a new token for a hosted proxy's own client, or nil. A client
// that is no hosted proxy is never refused here. The caller holds the client's
// row, and read included before the transaction.
func hostedProxyReissueRefusalInTx(ctx context.Context, tx server.PgTx, clientId server.Id, included bool, now time.Time) *AuthNetworkClientError {
	c := Pro()
	if included || !hostedProxiesLimited(c, now) {
		return nil
	}
	hosted := false
	var createTime, addressTime *time.Time
	result, err := tx.Query(
		ctx,
		`
			SELECT network.create_time, `+networkAddressTimeSql+`
			FROM network_client
			LEFT JOIN network ON
				network.network_id = network_client.network_id
			WHERE
				network_client.client_id = $1 AND
				(
					EXISTS (
						SELECT 1 FROM proxy_client
						WHERE proxy_client.client_id = network_client.client_id
					) OR
					EXISTS (
						SELECT 1 FROM proxy_device_config
						WHERE proxy_device_config.client_id = network_client.client_id
					)
				)
		`,
		clientId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&createTime, &addressTime))
			hosted = true
		}
	})
	network := hostedProxyNetwork{createTime: knownTime(createTime), addressTime: knownTime(addressTime)}
	if !hosted || hostedProxiesAt(c, false, network, now).Allowed() {
		return nil
	}
	return hostedProxyProRequiredRefusal()
}

// The refusal of a hosted proxy that needs Pro, the same from every gate that
// creates one.
//
// ClientLimitExceeded stays false, as in the other refusals of a Pro feature.
// The published browser extensions answer that flag by removing their hosted
// proxy and asking again for its slot, so a person who only changed the
// location would lose the proxy that Pro turns back on.
//
// Reason tells it from a cap: an upgrade it leads to is the person's own
// choice, never an automatic purchase (controller gammaSeatDemandRefusal).
func hostedProxyProRequiredRefusal() *AuthNetworkClientError {
	return &AuthNetworkClientError{
		UpgradeRequired: true,
		Reason:          ReasonProxyProRequired,
		Message:         HostedProxyProRequiredMessage,
		agentMessage:    HostedProxyAgentMessage,
	}
}

// Testing_HostedProxyProRequiredRefusal is the refusal as auth-client answers it,
// with its text for an agent.
func Testing_HostedProxyProRequiredRefusal() *AuthNetworkClientError {
	return hostedProxyProRequiredRefusal()
}

// A time read from a row that may be missing: zero when it is.
func knownTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// How long a process keeps the set of networks with an Embed allowance, and
// how soon it reads the set again after a read failed.
const (
	embedAllowanceSetTtl          = 30 * time.Second
	embedAllowanceSetRetryTimeout = 5 * time.Second
)

// embedAllowanceSet is every network with an Embed allowance row, for the
// proxy's gate on each connection. The gate asks it of every network without
// Pro, far more networks than networkClientLimitLocal holds, while ops sets the
// rows and there are few. So one caller per ttl reads the whole set, and the
// others go on with the set they have.
type embedAllowanceSet struct {
	stateLock sync.Mutex
	// nil until the first read
	networkIds  map[server.Id]bool
	refreshTime time.Time
	refreshing  bool
	// counts the resets, so a read that a reset overtook is not kept
	generation int
}

var embedAllowances = &embedAllowanceSet{}

// Contains reports whether the network has an Embed allowance. ok is false
// while no read has succeeded in this process.
func (self *embedAllowanceSet) Contains(ctx context.Context, networkId server.Id, now time.Time) (contains bool, ok bool) {
	return self.contains(networkId, now, func() map[server.Id]bool {
		return readEmbedAllowanceNetworkIds(ctx)
	})
}

func (self *embedAllowanceSet) contains(networkId server.Id, now time.Time, read func() map[server.Id]bool) (contains bool, ok bool) {
	self.stateLock.Lock()
	refresh := !self.refreshing && !now.Before(self.refreshTime)
	generation := self.generation
	if refresh {
		self.refreshing = true
	}
	self.stateLock.Unlock()

	if refresh {
		var networkIds map[server.Id]bool
		err := server.HandleError(func() {
			networkIds = read()
		})
		self.stateLock.Lock()
		if generation == self.generation {
			self.refreshing = false
			if err == nil {
				self.networkIds = networkIds
				self.refreshTime = now.Add(embedAllowanceSetTtl)
			} else {
				self.refreshTime = now.Add(embedAllowanceSetRetryTimeout)
			}
		}
		self.stateLock.Unlock()
		if err != nil {
			glog.Infof("[pro]embed allowances unread, the last read stands: %v\n", err)
		}
	}

	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.networkIds[networkId], self.networkIds != nil
}

// Reset makes the next caller read the set.
func (self *embedAllowanceSet) Reset() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkIds = nil
	self.refreshTime = time.Time{}
	self.refreshing = false
	self.generation += 1
}

func readEmbedAllowanceNetworkIds(ctx context.Context) (networkIds map[server.Id]bool) {
	server.Db(ctx, func(conn server.PgConn) {
		networkIds = map[server.Id]bool{}
		result, err := conn.Query(ctx, `SELECT network_id FROM network_top_level_client_limit`)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds[networkId] = true
			}
		})
	})
	return
}

// The rule for the network behind a proxy, on the proxy's own path: the network
// and what the rule reads of it come from the proxy's cache entry, and the Embed
// allowances from this process's set, so a warm connection reads nothing. A set
// that was never read is not held against the network.
func proxyHostedProxiesAllowed(ctx context.Context, owner proxyNetwork, isPro bool, now time.Time) bool {
	c := Pro()
	if hostedProxiesAt(c, isPro, owner.network, now).Allowed() {
		return true
	}
	embed, ok := embedAllowances.Contains(ctx, owner.networkId, now)
	return !ok || hostedProxiesAt(c, embed, owner.network, now).Allowed()
}

// ProxyHostedAllowed reports whether the network behind a proxy may use it at
// all: the rule alone, for a path that opens the proxy's device and is not one
// of the plan's proxy features (/warmup, /device-rpc, a flow trace, the
// prewarm). ProxyFeatureAllowed answers it for the features. While no network
// needs Pro for a hosted proxy it is true and reads nothing, and it fails open
// as ProxyFeatureAllowed does.
func ProxyHostedAllowed(ctx context.Context, proxyId server.Id) bool {
	now := server.NowUtc()
	if !hostedProxiesLimited(Pro(), now) {
		return true
	}
	owner, ok := networkForProxy(ctx, proxyId)
	if !ok {
		return true
	}
	return proxyHostedProxiesAllowed(ctx, owner, IsProNetwork(ctx, owner.networkId), now)
}
