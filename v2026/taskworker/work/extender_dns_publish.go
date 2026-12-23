package work

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/route53"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// The geo dns half of the extender publish tick (connect/EXTENDER.md C5).
//
// Route 53 answers `extender.<host>` by geolocation: one A and one AAAA set
// per continent, plus a default set per family for every location no continent
// set covers. Each set holds up to sample_count addresses drawn at random from
// the active addresses of that family in that continent, filled from the
// global pool of the family when the continent is short. A continent with no
// addresses of a family at all is not published; its set is deleted instead,
// so the record never answers with a continent's worth of dead addresses.
//
// The sample is keyed, not random (connect/EXTENDER.md R2): each location is
// a vantage of the dns channel, placed by the operator's directory secret in
// one partition of the open tier of each family, and each epoch deals that
// partition in a keyed order of which the set is the head. A poller at one
// location therefore sees its partition and no more however long it polls,
// and the set changes only when the epoch turns, so most ticks upsert what
// is already there. Only the open tier is sampled: a gated extender is in no
// dns set, and a canary is pinned in its own region's sets alone (R1, R4).
// The keyed order is of the stable extenders alone: one whose identity is new
// or was revoked within a day, or whose address failed its latest uptime
// probe, is answered only where the stable ones cannot fill a set
// (sampleExtenderDnsRecordSets).
//
// One set is one change request. Route 53 refuses a whole request when its
// values add up to more than 32,000 characters, counting each character of an
// UPSERT twice, and from 2026-10-28 18:12Z the single batch of every set did
// exactly that on every tick, so nothing landed for two weeks
// (factury/research/extender-health-2026-11-11.md §1.4). Set by set, a TXT set
// Route 53 will not take costs that set alone, and the A and AAAA sets, which
// are what a client is answered with, still land. The upserts go first and the
// deletes after, and a set of a type is deleted only once every upsert of that
// type landed, so a location never loses its set while the set that would
// answer it instead -- the default -- failed to land.
//
// Each location's TXT set is held to what Route 53 takes in one request and
// to what a released client reads in one DoH answer (extenderDnsTxtBudget). A
// location whose records do not all fit keeps the head of its sample and
// answers only the addresses of the records it kept: a released client dials
// only an address a record vouched for, so an address without its record would
// be a slot no client can use.
//
// China is answered by sets of its own (extenderDnsCnSet, owner, 2026-11-12).
// The resolvers the sdk gives a client in China do not deliver a continent's
// TXT set: on 11-12 Alidns served 3 of the Asia set's 13 records, trimmed
// without being marked truncated, and DNSPod answered it truncated and empty,
// so a client there learned three extenders from dns, or none. China's TXT set
// holds as many whole records as Alidns delivers, about three, each of which
// DNSPod also delivers alone: DNSPod trims a larger answer at record
// boundaries, so its clients get one whole record of the set (owner,
// 2026-11-12: "let's do the best thing for users"). The set rotates: each tick
// answers the window one place further along the extenders China's own vantage
// is dealt, canaries first, so a day of lookups covers that vantage's
// partition and never more (R2). Its A and AAAA sets answer exactly the
// addresses of the extenders its records vouch for. The sets of every other
// location are drawn as if China's did not exist.
//
// Deletion is narrowed to sets this publisher owns -- the record name, an A,
// AAAA or TXT type and a set identifier under the extender prefix. A record an
// operator put at the same name by hand is not a set this tick "no longer
// wants"; deleting it would be a destructive surprise that no later tick could
// undo.
//
// Nothing here fails the tick. The caller logs and continues, because the
// record drip and the dns sets are independent publishers of the same
// directory and one being unreachable must not cost the other its turn.
//
// The zone the batch goes to is configured by name as well as by id, and a
// name is resolved to an id once per process (resolveExtenderDnsHostedZoneId).

const (
	// Addresses per set when the configuration does not say: the open
	// tier's answer size (connect/EXTENDER.md R2), small because the set is
	// one epoch's draw from the location's partition and the partition is
	// the bound.
	ExtenderDnsDefaultSampleCount = connect.ExtenderOpenSampleCount

	// Seconds a resolver may cache a set when the configuration does not say.
	// Short on purpose: the set is a rotating sample, and a long ttl would
	// hold a client on addresses the next tick has already replaced.
	ExtenderDnsDefaultTtl = 60

	// The most signed records in China's set when the configuration does not
	// say: as many as Alidns delivers whole, which its ceiling
	// (extenderDnsCnAlidnsMaxMessageBytes) decides before this does. It holds
	// four of the shortest records Main signed on 2026-11-12 (264
	// characters), three of the usual ones and two of the longest (368).
	ExtenderDnsDefaultCnRecordCount = 4

	// Route 53 is a global service reached through one endpoint; the region
	// only has to be a real one when the configuration leaves it out.
	ExtenderDnsDefaultAwsRegion = "us-east-1"

	// Set identifiers are `extender-<continent>-<type>`,
	// `extender-default-<type>` and, for a country answered by sets of its
	// own, `extender-country-<country>-<type>`. The prefix is also what marks
	// a set as ours when the zone is read back.
	extenderDnsSetIdentifierPrefix = "extender-"
	extenderDnsDefaultSetLabel     = "default"
	extenderDnsCountrySetLabel     = "country-"

	// Route 53's quota on one ChangeResourceRecordSets request (developer
	// guide, "Quotas", "Maximums on API requests"): the characters of every
	// Value element, spaces included, each counted twice in an UPSERT.
	extenderDnsRoute53MaxRequestCharacters = 32_000

	// The most characters one TXT set's values may add up to: an upsert of
	// the set alone, counted twice, is then within the request quota.
	extenderDnsTxtMaxValueCharacters = extenderDnsRoute53MaxRequestCharacters / 2

	// The most bytes one TXT set's records may take in a DNS answer.
	//
	// The released reader (connect v2026.10.27, net_http_doh.go) reads at most
	// 16 KiB of a DoH answer (maxDohResponseBytes), keeps the TXT records it
	// parsed before the cut (parseDohWire), and asks the system resolver only
	// when DoH yielded nothing (net_extender_network.go resolveDnsTxt). An
	// answer past 16 KiB is therefore read in part, by whichever records the
	// resolver happened to put first. 15,000 bytes of records leave 1,384 of
	// the 16,384 for the header, the question, the resolver's OPT record with
	// the RFC 8467 padding a DoH answer is given (up to 467 bytes), and an
	// authority section.
	extenderDnsTxtMaxAnswerBytes = 15_000
)

// The largest TXT answers China's resolvers delivered on 2026-11-12, asked from
// outside China with read-only lookups of public names of known size hosted on
// Route 53, as the extender name is, by DoH as a client asks (id 0, an OPT
// record of 1,232 bytes) and by plain DNS. Each is the whole DNS message:
// header, question, records and OPT record.
//
// DNSPod (DoH at 1.12.12.12 and 120.53.53.53, plain at 119.29.29.29) delivered
// a 481-byte answer whole, one record of 410 characters. It trimmed every
// answer of 948 to 2,297 bytes at record boundaries without marking it
// truncated: each of its ten trimmed answers parsed, every value in it was a
// whole record of the name's set, and it kept a run of them in 433 to 462
// bytes, never a partial record and never none. It answered one of 4.5 KB
// truncated and empty, as it answers the continents' extender sets. The EDNS
// size asked made no difference (none, 1,232 or 4,096). Its TCP answered whole
// once and empty once, and a client's resolver never retries over TCP an
// answer it got unmarked. A record whose answer alone fits the largest
// trimmed answer, 462 bytes, therefore survives DNSPod's trim of China's set
// as its first record.
//
// Alidns (DoH at 223.5.5.5 and 223.6.6.6, plain at 223.5.5.5) delivered every
// answer of up to 1,144 bytes whole and trimmed every larger one, unmarked, to
// between 1,151 and 1,204 bytes, over DoH, UDP and TCP alike. A trimmed answer
// is cut to what fits its ceiling, so an answer within the largest it gave is
// not cut.
const (
	extenderDnsCnDnspodMaxMessageBytes = 462
	extenderDnsCnAlidnsMaxMessageBytes = 1_204
)

// The families a set can be published for, in the order a tick sends them.
var extenderDnsIpVersions = []int{4, 6}

// The settings of what one network may hold of a sample the operator draws for
// clients: the dns sets and the seed cohort (model.ExtenderSampleSettings). A
// variable for the reason probeExtenderAddress is one.
var newExtenderSampleSettings = model.DefaultExtenderSampleSettings

// One geolocation set: the addresses one continent, or the default, is
// answered with for one family.
type extenderDnsRecordSet struct {
	// the empty code is the default set, which answers every location no
	// continent set covers
	continentCode string
	// set for a country answered by sets of its own (extenderDnsCnSet), which
	// answer it in place of its continent's; continentCode is then the
	// continent the country is on, whose canaries and addresses the sets are
	// drawn from first
	countryCode string
	// 4 or 6 for an address set; 0 for the TXT set of the same location
	ipVersion int
	ips       []string
	// records is the TXT set's values: one base64 signed gossip message per
	// extender whose address the location's A or AAAA set answers with (C5).
	// A client that resolved the name gets, beside the addresses, the
	// operator's signature over each of them, so its bootstrap lands verified
	// instead of waiting on gossip to vouch for what dns already said.
	records []string
}

// What Route 53 tells two sets of the same name and type apart by.
func (self *extenderDnsRecordSet) setIdentifier() string {
	label := self.continentCode
	switch {
	case self.countryCode != "":
		label = extenderDnsCountrySetLabel + self.countryCode
	case label == "":
		label = extenderDnsDefaultSetLabel
	}
	return fmt.Sprintf("%s%s-%s", extenderDnsSetIdentifierPrefix, label, self.recordType())
}

// The record type the set is published as.
func (self *extenderDnsRecordSet) recordType() string {
	switch self.ipVersion {
	case 6:
		return route53.RRTypeAaaa
	case 4:
		return route53.RRTypeA
	default:
		return route53.RRTypeTxt
	}
}

// extenderDnsRecordSigner produces the TXT value of one extender: the base64
// of its freshly signed gossip message. false when the extender has nothing to
// sign for, which drops it from the TXT set without dropping its addresses.
type extenderDnsRecordSigner func(extenderId server.Id) (string, bool)

// The record types this publisher owns under the record name.
var extenderDnsRecordTypes = []string{route53.RRTypeA, route53.RRTypeAaaa, route53.RRTypeTxt}

// One set change of an apply: the upsert of a desired set, or the delete of a
// set of ours the tick no longer wants.
type extenderDnsChange struct {
	recordType    string
	setIdentifier string
	// the set an upsert writes; nil for a delete
	desiredSet *extenderDnsRecordSet
	// why the change did not land -- Route 53's refusal, a request that
	// failed, or the failure that kept it from being sent; nil when it landed
	err error
}

// Applies one tick's desired state to the record.
//
// An implementation reads what the zone already holds under the name, upserts
// every desired set and deletes every set of its own that is no longer desired
// (applyExtenderDnsChanges), and reports every change the tick wanted, sent or
// not. The error joins the errors of the changes that did not land.
type extenderDnsPublisher interface {
	publish(
		ctx context.Context,
		recordName string,
		ttl int,
		desiredSets []*extenderDnsRecordSet,
	) ([]*extenderDnsChange, error)
}

// newExtenderDnsPublisher builds the publisher one tick writes through.
//
// It is a variable so a test can substitute a fake that records the applies
// rather than reaching aws. Production never replaces it.
var newExtenderDnsPublisher = func(
	config *controller.ExtenderConfig,
) (extenderDnsPublisher, error) {
	publisher, err := newRoute53ExtenderDnsPublisher(config)
	if err != nil {
		return nil, err
	}
	return publisher, nil
}

// applyExtenderDnsChanges makes one tick's changes, each through its own call,
// and reports every one of them.
//
// Every desired set is upserted, in the order the sample drew them. Then every
// set of ours the zone holds that the tick no longer wants is deleted -- unless
// an upsert of the same type failed this tick. A continent's set is deleted so
// that the default set answers the continent instead, and it goes only once
// every set of its type, the default among them, has landed.
//
// Shared by every publisher, so the fake and Route 53 cannot disagree about
// what a tick sends.
func applyExtenderDnsChanges(
	existingSetIdentifiers []string,
	existingRecordTypes map[string]string,
	desiredSets []*extenderDnsRecordSet,
	upsert func(desiredSet *extenderDnsRecordSet) error,
	remove func(setIdentifier string) error,
) ([]*extenderDnsChange, error) {
	changes := []*extenderDnsChange{}
	errs := []error{}
	failedRecordTypes := map[string]bool{}
	for _, desiredSet := range desiredSets {
		change := &extenderDnsChange{
			recordType:    desiredSet.recordType(),
			setIdentifier: desiredSet.setIdentifier(),
			desiredSet:    desiredSet,
		}
		if err := upsert(desiredSet); err != nil {
			change.err = err
			failedRecordTypes[change.recordType] = true
			errs = append(errs, fmt.Errorf("upsert %s: %w", change.setIdentifier, err))
		}
		changes = append(changes, change)
	}
	for _, setIdentifier := range extenderDnsDeletedSetIdentifiers(existingSetIdentifiers, desiredSets) {
		change := &extenderDnsChange{
			recordType:    existingRecordTypes[setIdentifier],
			setIdentifier: setIdentifier,
		}
		if failedRecordTypes[change.recordType] {
			change.err = fmt.Errorf("held while a %s upsert of this tick failed", change.recordType)
		} else if err := remove(setIdentifier); err != nil {
			change.err = err
			errs = append(errs, fmt.Errorf("delete %s: %w", change.setIdentifier, err))
		}
		changes = append(changes, change)
	}
	if len(errs) == 0 {
		return changes, nil
	}
	return changes, extenderDnsChangeErrors(errs)
}

// The failed changes of one apply. One line, since the tick logs it as one
// (Route 53's errors carry their status on a second line), and each error
// still unwraps.
type extenderDnsChangeErrors []error

func (self extenderDnsChangeErrors) Error() string {
	messages := []string{}
	for _, err := range self {
		messages = append(messages, strings.Join(strings.Fields(err.Error()), " "))
	}
	return strings.Join(messages, "; ")
}

func (self extenderDnsChangeErrors) Unwrap() []error {
	return self
}

// The changes of an apply that failed before it could send any: the upsert of
// every desired set, each failed by err. The deletes are unknown, since the
// zone was never read.
func unsentExtenderDnsChanges(
	desiredSets []*extenderDnsRecordSet,
	err error,
) ([]*extenderDnsChange, error) {
	changes := []*extenderDnsChange{}
	for _, desiredSet := range desiredSets {
		changes = append(changes, &extenderDnsChange{
			recordType:    desiredSet.recordType(),
			setIdentifier: desiredSet.setIdentifier(),
			desiredSet:    desiredSet,
			err:           err,
		})
	}
	return changes, err
}

// publishExtenderDns refreshes the geolocation sets for this tick (C5).
//
// A deployment with no dns block, or with it disabled, leaves dns untouched
// and says so by doing nothing: the drip is the half of the tick that always
// runs, and an operator that publishes records without publishing dns is a
// supported configuration rather than a misconfiguration.
//
// What the tick reports (extender_dns_metrics.go) is what Route 53 accepted:
// every change counted by its outcome, and the gauges drawn from the sets that
// landed. From 10-28 the gauges were drawn from the desired sets before the
// batch was sent, and read 62 extenders in dns while none of it landed.
func publishExtenderDns(ctx context.Context, config *controller.ExtenderConfig) error {
	if config == nil || !config.Dns.Enabled {
		return nil
	}
	recordName := strings.TrimSpace(config.Dns.RecordName)
	if recordName == "" {
		// the name is configured, never derived: the sdk's default is
		// `extender.<host>` under the env prefix rule, and which name this
		// operator serves is an operations decision. Nothing was drawn, so
		// nothing landed
		observeExtenderDnsSets(nil, nil)
		return fmt.Errorf("the extender dns has no record name")
	}

	// the secret every location's partition is keyed by (R2). An operator
	// with no root key has no secret and no TXT sets either; its address
	// sets are keyed under an empty secret, which still bounds a location to
	// one partition, just a predictable one, and the tick says so once
	secret, err := config.DirectorySecret()
	if err != nil {
		glog.Errorf("[extenderpublish]no root key, the dns partitions are unkeyed: %s\n", err)
		secret = nil
	}
	now := server.NowUtc()
	addresses := model.GetActiveNetworkExtenderDnsAddresses(ctx, newExtenderSampleSettings().StableBefore(now))
	func() {
		// how much of the open pool the sets draw from first
		openExtenderIds := map[server.Id]bool{}
		stableExtenderIds := map[server.Id]bool{}
		for _, address := range addresses {
			if address.DirectoryTier != connect.ExtenderDirectoryTierOpen || address.CanaryChannel != "" {
				continue
			}
			openExtenderIds[address.ExtenderId] = true
			if !address.Unstable {
				stableExtenderIds[address.ExtenderId] = true
			}
		}
		glog.Infof(
			"[extenderpublish]dns pool: %d of %d open extenders stable\n",
			len(stableExtenderIds),
			len(openExtenderIds),
		)
	}()
	desiredSets := sampleExtenderDnsRecordSets(
		addresses,
		extenderDnsSampleCount(config),
		secret,
		connect.ExtenderEpoch(now, connect.ExtenderOpenEpochTimeout),
		newExtenderDnsRecordSigner(ctx, config),
		extenderDnsCountrySample{
			extenderDnsCountrySet: extenderDnsCnSet,
			recordCount:           extenderDnsCnRecordCount(config),
			rotation:              extenderDnsRotation(now),
			recordName:            recordName,
		},
	)

	var changes []*extenderDnsChange
	publisher, err := newExtenderDnsPublisher(config)
	if err != nil {
		changes, err = unsentExtenderDnsChanges(desiredSets, err)
	} else {
		changes, err = publisher.publish(ctx, recordName, extenderDnsTtl(config), desiredSets)
	}

	// what landed is the only record of what is in dns: the sets are
	// recomputed every tick and never stored
	acceptedSets := []*extenderDnsRecordSet{}
	for _, change := range changes {
		if change.err == nil && change.desiredSet != nil {
			acceptedSets = append(acceptedSets, change.desiredSet)
		}
	}
	observeExtenderDnsChanges(changes)
	observeExtenderDnsSets(acceptedSets, addresses)
	return err
}

// newExtenderDnsRecordSigner signs a fresh record per extender for the TXT
// sets, with the same root key and the same record shape as the drip, so a
// record fetched from dns is indistinguishable from one fetched from gossip.
//
// Without a root key there are no TXT sets and the tick says so once; the
// address sets are still published, since an operator that cannot sign is
// exactly as it was before TXT existed rather than worse.
func newExtenderDnsRecordSigner(
	ctx context.Context,
	config *controller.ExtenderConfig,
) extenderDnsRecordSigner {
	rootPrivateKey, err := config.RootPrivateKey()
	if err != nil {
		glog.Errorf("[extenderpublish]no root key, dns txt records are not published: %s\n", err)
		return func(server.Id) (string, bool) { return "", false }
	}
	return func(extenderId server.Id) (string, bool) {
		extender, addresses := model.GetActiveNetworkExtenderForRecord(ctx, extenderId)
		if extender == nil {
			return "", false
		}
		// no post-quantum proof: a TXT set's size is bounded (G8)
		_, message, err := controller.SignExtenderRecordWithoutPostQuantumProof(
			config,
			rootPrivateKey,
			extender,
			addresses,
			server.NowUtc(),
		)
		if err != nil {
			glog.Errorf("[extenderpublish]dns txt record for %s not signed: %s\n", extenderId, err)
			return "", false
		}
		return base64.StdEncoding.EncodeToString(message), true
	}
}

// Addresses per set, with the default for an unset or nonsense value.
func extenderDnsSampleCount(config *controller.ExtenderConfig) int {
	if config.Dns.SampleCount <= 0 {
		return ExtenderDnsDefaultSampleCount
	}
	return config.Dns.SampleCount
}

// Seconds a set may be cached, with the default for an unset or nonsense
// value.
func extenderDnsTtl(config *controller.ExtenderConfig) int {
	if config.Dns.Ttl <= 0 {
		return ExtenderDnsDefaultTtl
	}
	return config.Dns.Ttl
}

// Records in China's TXT set, with the default for an unset or nonsense value.
func extenderDnsCnRecordCount(config *controller.ExtenderConfig) int {
	if config.Dns.CnRecordCount <= 0 {
		return ExtenderDnsDefaultCnRecordCount
	}
	return config.Dns.CnRecordCount
}

// A country answered by sets of its own (C5): one whose resolvers do not
// deliver a continent's TXT set whole, so its clients would learn a few of the
// records or none. Its sets are a location of their own, drawn from its own
// vantage of the dns channel, its continent's canaries first, then its
// continent's addresses and the fill (R2, R4), and its TXT set holds only what
// every resolver of the country delivers whole.
type extenderDnsCountrySet struct {
	// as Route 53 takes it, upper case
	countryCode string
	// the largest answer every resolver of the country delivers whole when it
	// holds one record, and when it holds the whole set
	maxRecordMessageBytes int
	maxMessageBytes       int
}

// China (owner, 2026-11-12). A client there resolves through the resolvers
// the sdk gives cn (connect net_http_doh_regional.go): Alidns and DNSPod, by
// DoH and then by plain DNS. Alidns delivers about three records whole; DNSPod
// trims the set at record boundaries to one whole record, whichever it caches
// first, so each record must fit its trimmed answer alone.
var extenderDnsCnSet = extenderDnsCountrySet{
	countryCode:           "CN",
	maxRecordMessageBytes: extenderDnsCnDnspodMaxMessageBytes,
	maxMessageBytes:       extenderDnsCnAlidnsMaxMessageBytes,
}

// One tick's draw of a country's sets.
type extenderDnsCountrySample struct {
	extenderDnsCountrySet
	// the most signed records its TXT set holds
	recordCount int
	// which window of its ranked extenders the tick answers
	// (extenderDnsRotation)
	rotation uint64
	// the name the sets answer, which every answer repeats in its question
	recordName string
}

// The window of a country's ranked extenders a tick answers: the index of the
// tick's ten minutes since the Unix epoch, so each tick answers the window
// after the last one's, and two taskworkers that run a tick in the same ten
// minutes answer the same window.
func extenderDnsRotation(now time.Time) uint64 {
	return uint64(now.Unix()) / uint64(ExtenderPublishTimeout/time.Second)
}

// The vantage of a country's sets on the dns channel. A continent's is its
// code and the default's extenderDnsDefaultVantage, so a country's is marked
// apart from both.
const extenderDnsCountryVantagePrefix = "country:"

// One pool of candidate addresses: a family, narrowed to a continent when the
// code is set. The empty code is the global pool of the family.
type extenderDnsPool struct {
	continentCode string
	ipVersion     int
}

// What each network holds of one location's sets, counted once per extender
// whichever of the location's families answer it. The location's TXT set
// carries one record per extender behind its A and AAAA sets, so a network's
// share of what a client there is vouched for is its count of extenders, not
// of addresses. A network holds at most the quota of one set
// (model.ExtenderSampleSettings) while other networks can fill the sets; none
// when the settings take no account of networks. Not safe for concurrent use.
type extenderDnsLocationNetworks struct {
	// non-positive is no quota
	networkQuota       int
	networkExtenderIds map[server.Id]map[server.Id]bool
}

// The networks of one location whose sets hold sampleCount addresses each.
func newExtenderDnsLocationNetworks(sampleSettings *model.ExtenderSampleSettings, sampleCount int) *extenderDnsLocationNetworks {
	networkQuota := 0
	if 0 < sampleSettings.MaxNetworkShare {
		networkQuota = sampleSettings.NetworkQuota(sampleCount)
	}
	return &extenderDnsLocationNetworks{
		networkQuota:       networkQuota,
		networkExtenderIds: map[server.Id]map[server.Id]bool{},
	}
}

// Whether a set of the location may take an address of the extender under its
// network's quota: the extender is already in one of the location's sets, or
// its network holds fewer of the location's extenders than its quota.
func (self *extenderDnsLocationNetworks) admits(networkId server.Id, extenderId server.Id) bool {
	if self.networkQuota <= 0 {
		return true
	}
	extenderIds := self.networkExtenderIds[networkId]
	return extenderIds[extenderId] || len(extenderIds) < self.networkQuota
}

// Takes an address of the extender into one of the location's sets, which the
// location admitted, or which is pinned or fills a set short of other
// networks whatever its network holds.
func (self *extenderDnsLocationNetworks) take(networkId server.Id, extenderId server.Id) {
	extenderIds, ok := self.networkExtenderIds[networkId]
	if !ok {
		extenderIds = map[server.Id]bool{}
		self.networkExtenderIds[networkId] = extenderIds
	}
	extenderIds[extenderId] = true
}

// The vantage of the default sets on the dns channel, which no continent
// code can be.
const extenderDnsDefaultVantage = "default"

// The key one address is partitioned by: its extender's identity key, hex,
// or the extender id where a row carries no key, so a key-less row still has
// one stable place.
func extenderDnsAddressKeyHex(address *model.NetworkExtenderDnsAddress) string {
	if 0 < len(address.PublicKey) {
		return hex.EncodeToString(address.PublicKey)
	}
	return address.ExtenderId.String()
}

// sampleExtenderDnsRecordSets draws the sets one tick wants (C5, R2).
//
// Each location -- a continent, or the default -- is a vantage of the dns
// channel. Its set for a family is, in order: the location's own dns
// canaries of the family, pinned (R4); then the epoch's keyed order of the
// location's partition of its own addresses, so a client is answered local
// addresses whenever local addresses exist; then, when short, the location's
// partition of the family's global pool, and then the partitions after it
// around the ring, so a short continent is bound to few partitions rather
// than filled from the whole pool. No address appears twice in a set.
//
// Only the open tier is drawn from (R1): a gated address is in no set, and a
// canary is in its own region's sets alone, never in another location's fill
// and never in the default sets unless the default is its region. A family
// with no open address anywhere produces no sets at all, not even a default
// one -- an empty set is a record that resolves to nothing, which is worse
// than no record, since a client that gets NXDOMAIN for AAAA falls straight
// through to A. A continent with no open address of a family is not desired
// either; its set is deleted.
//
// The order above is of the stable addresses alone
// (model.NetworkExtenderDnsAddress.Unstable): an address whose extender's
// identity is new or was revoked within the stable timeout, or that failed its
// latest uptime probe, is in no partition. Only when the ring runs out with the
// set short are the unstable addresses taken, the location's own and then the
// family's, each oldest identity first. On 2026-12-10 one provider network
// made a new identity every minute or so, each living about 70 minutes, and
// three of the ten records a location answered were its, all of them gone
// before a client that cached them could use them. The partitions are cut
// from the stable pool, so the churn of new identities moves no placement.
//
// No network holds more of a set than its quota while other networks can fill
// it (model.ExtenderSampleSettings): the set is walked in the order above, an
// address whose extender's network holds its quota is passed over, and the
// walk goes on around the ring only as far as the set needs. When the ring
// runs out with the set short, the addresses passed over fill it, in the same
// order, so a set is never smaller than it was without the quota; the stable
// addresses passed over fill it before any unstable address is taken. A
// pinned canary is taken whatever its network holds, and counts toward it.
//
// The quota is of a location's extenders, not of one set's addresses: a
// location's TXT set carries one record per extender behind its A and AAAA
// sets, so a network may hold its quota of extenders across both families,
// and an extender already in one family's set takes its address in the other
// without counting again (extenderDnsLocationNetworks). Before, each family's
// set held a network to its quota alone, so a network whose A and AAAA sets
// were answered by different extenders held twice its quota of the records.
//
// Each country sample adds the sets of a country answered by sets of its own
// (extenderDnsCountryRecordSets), after every location's, and changes none of
// theirs. A country's sets carry signed records, so with no signer there are
// none, and the country is answered by its continent's address sets.
func sampleExtenderDnsRecordSets(
	addresses []*model.NetworkExtenderDnsAddress,
	sampleCount int,
	secret []byte,
	epoch uint64,
	signRecord extenderDnsRecordSigner,
	countrySamples ...extenderDnsCountrySample,
) []*extenderDnsRecordSet {
	if sampleCount <= 0 {
		sampleCount = ExtenderDnsDefaultSampleCount
	}
	sampleSettings := newExtenderSampleSettings()
	// the open pool's stable keys per family and continent, each key once,
	// and the address of each key per family
	poolKeyHexes := map[extenderDnsPool][]string{}
	keyIps := map[extenderDnsPool]map[string]string{}
	// the open pool's unstable addresses per family and continent, oldest
	// identity first
	unstableIps := map[extenderDnsPool][]string{}
	// the pinned canary addresses per family and region
	canaryIps := map[extenderDnsPool][]string{}
	// which extender an address belongs to, for the TXT set of its location.
	// Where extenders share an address, a stable one's claim wins over an
	// unstable one's, so a set that took the address for a stable extender
	// vouches for that extender
	ipExtenderIds := map[string]server.Id{}
	ipUnstable := map[string]bool{}
	// the network of each extender, which a set holds a quota of
	extenderNetworkIds := map[server.Id]server.Id{}
	// the address of each family of every extender a set can answer, and
	// which of them are dns canaries, for a country's sets
	extenderIps := map[server.Id]map[int]string{}
	canaryExtenderIds := map[server.Id]bool{}
	addExtenderIp := func(extenderId server.Id, ipVersion int, ip string) {
		if _, ok := extenderIps[extenderId]; !ok {
			extenderIps[extenderId] = map[int]string{}
		}
		if _, ok := extenderIps[extenderId][ipVersion]; !ok {
			extenderIps[extenderId][ipVersion] = ip
		}
	}
	addPool := func(pool extenderDnsPool, keyHex string, ip string) {
		if _, ok := keyIps[pool]; !ok {
			keyIps[pool] = map[string]string{}
		}
		if _, ok := keyIps[pool][keyHex]; ok {
			return
		}
		keyIps[pool][keyHex] = ip
		poolKeyHexes[pool] = append(poolKeyHexes[pool], keyHex)
	}
	unstableAddresses := []*model.NetworkExtenderDnsAddress{}
	for _, address := range addresses {
		if address.DirectoryTier != connect.ExtenderDirectoryTierOpen {
			// the gated tier is in no open channel (R1), a gated canary
			// included: its place is its gated partition
			continue
		}
		ip := address.Ip.String()
		if _, claimed := ipExtenderIds[ip]; !claimed || !address.Unstable || ipUnstable[ip] {
			ipExtenderIds[ip] = address.ExtenderId
			ipUnstable[ip] = address.Unstable
		}
		extenderNetworkIds[address.ExtenderId] = address.NetworkId
		keyHex := extenderDnsAddressKeyHex(address)
		// an extender whose country has no continent -- unset, or a code the
		// table does not carry -- is in the global pool only, rather than
		// being guessed into a continent it may be nowhere near
		continentCode := model.ContinentCodeForCountry(address.CountryCode)
		if address.CanaryChannel != "" {
			if address.CanaryChannel == connect.ExtenderChannelDns {
				regionPool := extenderDnsPool{continentCode: continentCode, ipVersion: address.IpVersion}
				if !slices.Contains(canaryIps[regionPool], ip) {
					canaryIps[regionPool] = append(canaryIps[regionPool], ip)
				}
				addExtenderIp(address.ExtenderId, address.IpVersion, ip)
				canaryExtenderIds[address.ExtenderId] = true
			}
			continue
		}
		addExtenderIp(address.ExtenderId, address.IpVersion, ip)
		if address.Unstable {
			unstableAddresses = append(unstableAddresses, address)
			continue
		}
		addPool(extenderDnsPool{ipVersion: address.IpVersion}, keyHex, ip)
		if continentCode != "" {
			addPool(extenderDnsPool{continentCode: continentCode, ipVersion: address.IpVersion}, keyHex, ip)
		}
	}
	for pool := range poolKeyHexes {
		slices.Sort(poolKeyHexes[pool])
	}
	slices.SortStableFunc(unstableAddresses, func(a *model.NetworkExtenderDnsAddress, b *model.NetworkExtenderDnsAddress) int {
		if c := a.CreateTime.Compare(b.CreateTime); c != 0 {
			return c
		}
		return strings.Compare(extenderDnsAddressKeyHex(a), extenderDnsAddressKeyHex(b))
	})
	for _, address := range unstableAddresses {
		ip := address.Ip.String()
		globalPool := extenderDnsPool{ipVersion: address.IpVersion}
		unstableIps[globalPool] = append(unstableIps[globalPool], ip)
		if continentCode := model.ContinentCodeForCountry(address.CountryCode); continentCode != "" {
			continentPool := extenderDnsPool{continentCode: continentCode, ipVersion: address.IpVersion}
			unstableIps[continentPool] = append(unstableIps[continentPool], ip)
		}
	}
	// whether a pool has an address a set could hold at all
	hasAddresses := func(pool extenderDnsPool, canaryPool extenderDnsPool) bool {
		return 0 < len(poolKeyHexes[pool]) || 0 < len(unstableIps[pool]) || 0 < len(canaryIps[canaryPool])
	}

	// what each network holds of each location's sets, by vantage
	locationNetworks := map[string]*extenderDnsLocationNetworks{}
	locationNetworksOf := func(vantage []byte) *extenderDnsLocationNetworks {
		networks, ok := locationNetworks[string(vantage)]
		if !ok {
			networks = newExtenderDnsLocationNetworks(sampleSettings, sampleCount)
			locationNetworks[string(vantage)] = networks
		}
		return networks
	}

	// the set of one location and family
	sample := func(vantage []byte, localPool extenderDnsPool, globalPool extenderDnsPool, canaryPool extenderDnsPool) []string {
		ips := []string{}
		sampler := sampleSettings.NewNetworkSampler(sampleCount)
		networks := locationNetworksOf(vantage)
		// every address offered once, in the order offered, and those passed
		// over for their network's quota, in that order
		offered := map[string]bool{}
		passedIps := []string{}
		takeIp := func(ip string) {
			extenderId := ipExtenderIds[ip]
			networks.take(extenderNetworkIds[extenderId], extenderId)
			ips = append(ips, ip)
		}
		take := func(ip string, pinned bool) {
			if sampler.Full() || offered[ip] {
				return
			}
			offered[ip] = true
			extenderId := ipExtenderIds[ip]
			networkId := extenderNetworkIds[extenderId]
			if !pinned && !(sampler.Admits(networkId) && networks.admits(networkId, extenderId)) {
				passedIps = append(passedIps, ip)
				return
			}
			sampler.Take(networkId)
			takeIp(ip)
		}
		// the addresses passed over, in their order, once a walk is done with
		// the set short
		fill := func() {
			for _, ip := range passedIps {
				if !sampler.TakeOver(extenderNetworkIds[ipExtenderIds[ip]]) {
					break
				}
				takeIp(ip)
			}
			passedIps = []string{}
		}
		for _, ip := range canaryIps[canaryPool] {
			take(ip, true)
		}
		// the stable addresses: the location's own partition first, then the
		// location's partition of the global pool, and the ring after it, each
		// in the epoch's order
		func() {
			if localKeyHexes := poolKeyHexes[localPool]; 0 < len(localKeyHexes) {
				members, _, _ := connect.ExtenderPartitionMembers(secret, connect.ExtenderChannelDns, vantage, localKeyHexes)
				for _, keyHex := range connect.ExtenderPartitionOrder(secret, connect.ExtenderChannelDns, vantage, epoch, members) {
					take(keyIps[localPool][keyHex], false)
				}
			}
			globalKeyHexes := poolKeyHexes[globalPool]
			if sampler.Full() || len(globalKeyHexes) == 0 {
				return
			}
			_, partition, partitionCount := connect.ExtenderPartitionMembers(secret, connect.ExtenderChannelDns, vantage, globalKeyHexes)
			partitionKeyHexes := map[int][]string{}
			for _, keyHex := range globalKeyHexes {
				p := connect.ExtenderRecordPartition(secret, connect.ExtenderChannelDns, keyHex, partitionCount)
				partitionKeyHexes[p] = append(partitionKeyHexes[p], keyHex)
			}
			for offset := range partitionCount {
				if sampler.Full() {
					break
				}
				members := partitionKeyHexes[(partition+offset)%partitionCount]
				for _, keyHex := range connect.ExtenderPartitionOrder(secret, connect.ExtenderChannelDns, vantage, epoch, members) {
					take(keyIps[globalPool][keyHex], false)
				}
			}
		}()
		fill()
		// then, only while the set is short, the unstable addresses: the
		// location's own and then the family's, oldest identity first
		for _, ip := range unstableIps[localPool] {
			take(ip, false)
		}
		for _, ip := range unstableIps[globalPool] {
			take(ip, false)
		}
		fill()
		return ips
	}

	desiredSets := []*extenderDnsRecordSet{}
	for _, ipVersion := range extenderDnsIpVersions {
		globalPool := extenderDnsPool{ipVersion: ipVersion}
		for _, continentCode := range model.ContinentCodes {
			continentPool := extenderDnsPool{continentCode: continentCode, ipVersion: ipVersion}
			if !hasAddresses(continentPool, continentPool) {
				// no open address on this continent at all; the set is not
				// desired and an existing one is deleted
				continue
			}
			desiredSets = append(desiredSets, &extenderDnsRecordSet{
				continentCode: continentCode,
				ipVersion:     ipVersion,
				ips:           sample([]byte(continentCode), continentPool, globalPool, continentPool),
			})
		}
		if !hasAddresses(globalPool, globalPool) {
			continue
		}
		desiredSets = append(desiredSets, &extenderDnsRecordSet{
			ipVersion: ipVersion,
			ips:       sample([]byte(extenderDnsDefaultVantage), globalPool, globalPool, globalPool),
		})
	}

	// One TXT set per location the address sets answer for, carrying the
	// signed record of every extender behind those addresses. Built from the
	// sampled sets rather than the pools so a client is vouched for exactly
	// the addresses it was answered with, and each extender once however many
	// of its addresses were drawn.
	if signRecord != nil {
		locationAddressSets := map[string][]*extenderDnsRecordSet{}
		locationOrder := []string{}
		for _, desiredSet := range desiredSets {
			location := desiredSet.continentCode
			if _, ok := locationAddressSets[location]; !ok {
				locationOrder = append(locationOrder, location)
			}
			locationAddressSets[location] = append(locationAddressSets[location], desiredSet)
		}
		// sign each extender once, however many locations answer with it;
		// a refusal is remembered too, so an extender the signer has nothing
		// for costs one lookup per tick rather than one per location
		type signedRecord struct {
			record string
			ok     bool
		}
		signed := map[server.Id]signedRecord{}
		sign := func(extenderId server.Id) (string, bool) {
			entry, seen := signed[extenderId]
			if !seen {
				entry.record, entry.ok = signRecord(extenderId)
				signed[extenderId] = entry
			}
			return entry.record, entry.ok
		}
		txtSets := []*extenderDnsRecordSet{}
		for _, location := range locationOrder {
			budget := &extenderDnsTxtBudget{}
			records := []string{}
			heldBack := map[server.Id]bool{}
			for _, extenderId := range extenderDnsLocationExtenderIds(locationAddressSets[location], ipExtenderIds) {
				record, ok := sign(extenderId)
				if !ok {
					continue
				}
				if !budget.take(record) {
					heldBack[extenderId] = true
					continue
				}
				records = append(records, record)
			}
			if 0 < len(heldBack) {
				// a released client dials only an address a record vouched
				// for, so an address whose record did not fit goes with it
				for _, addressSet := range locationAddressSets[location] {
					addressSet.ips = slices.DeleteFunc(addressSet.ips, func(ip string) bool {
						extenderId, ok := ipExtenderIds[ip]
						return ok && heldBack[extenderId]
					})
				}
				glog.Errorf(
					"[extenderpublish]dns location %q holds %d records; %d more extenders did not fit its txt budget and are left out of its sets\n",
					location,
					len(records),
					len(heldBack),
				)
			}
			if len(records) == 0 {
				continue
			}
			txtSets = append(txtSets, &extenderDnsRecordSet{
				continentCode: location,
				records:       records,
			})
		}
		// an address set the budget emptied resolves to nothing, which is
		// worse than no set: it is not desired, and the default answers in its
		// place
		desiredSets = slices.DeleteFunc(desiredSets, func(desiredSet *extenderDnsRecordSet) bool {
			return len(desiredSet.ips) == 0
		})
		desiredSets = append(desiredSets, txtSets...)

		// a country's sets, after every location's: drawn as a location of
		// their own, from the country's vantage, its continent's canaries and
		// addresses first and then the global fill, as a continent's are
		for _, countrySample := range countrySamples {
			continentCode := model.ContinentCodeForCountry(countrySample.countryCode)
			vantage := []byte(extenderDnsCountryVantagePrefix + countrySample.countryCode)
			rankedSets := []*extenderDnsRecordSet{}
			for _, ipVersion := range extenderDnsIpVersions {
				globalPool := extenderDnsPool{ipVersion: ipVersion}
				continentPool := extenderDnsPool{continentCode: continentCode, ipVersion: ipVersion}
				if !hasAddresses(globalPool, continentPool) {
					continue
				}
				rankedSets = append(rankedSets, &extenderDnsRecordSet{
					ipVersion: ipVersion,
					ips:       sample(vantage, continentPool, globalPool, continentPool),
				})
			}
			desiredSets = append(desiredSets, extenderDnsCountryRecordSets(
				countrySample,
				continentCode,
				extenderDnsLocationExtenderIds(rankedSets, ipExtenderIds),
				canaryExtenderIds,
				extenderIps,
				extenderNetworkIds,
				sampleSettings,
				sign,
			)...)
		}
	}
	return desiredSets
}

// extenderDnsCountryRecordSets is a country's sets for one tick: its A and
// AAAA sets, each only when it holds an address, then its TXT set; none when
// no record could be signed.
//
// ranked is the extenders the country's vantage was dealt this epoch, best
// first (extenderDnsLocationExtenderIds): its continent's dns canaries, then
// the epoch's order of its partition, then the fill. The TXT set takes the
// tick's window of them, which starts one place further along each tick, so
// every extender of the ranking heads a window once a cycle -- the record a
// resolver that keeps only the first may hand on -- however many records of
// a window fit, and a day's lookups cover the whole of the ranking, while a
// poller in the country still sees only what its vantage is dealt (R2) at the
// pace of one new extender a tick. The canaries keep their place at the head
// (R4) while a slot is left to rotate; with one record a canary takes its
// turn at the head of the rotation instead, or the set would answer the canary
// alone forever. A record the signer has nothing for, or that the country's
// resolvers would not deliver whole (extenderDnsCountryTxtBudget), gives its
// slot to the next in the window.
//
// No network holds more of the TXT set than its quota of recordCount while
// other networks can fill it (model.ExtenderSampleSettings): a record whose
// extender's network holds its quota gives its slot to the next in the window,
// and the records passed over fill the slots left once the window runs out. A
// pinned canary is taken whatever its network holds, and counts toward it.
//
// The address sets answer each family's address of exactly the extenders the
// TXT set vouches for -- every address a record names, and no other -- since a
// released client dials only an address a record vouched for. A family none
// of them has is not answered here, and the country's question for it falls
// to its continent's set, whose addresses no record of the country's set
// vouches for, so a client never dials them.
func extenderDnsCountryRecordSets(
	countrySample extenderDnsCountrySample,
	continentCode string,
	ranked []server.Id,
	canaryExtenderIds map[server.Id]bool,
	extenderIps map[server.Id]map[int]string,
	extenderNetworkIds map[server.Id]server.Id,
	sampleSettings *model.ExtenderSampleSettings,
	sign func(extenderId server.Id) (string, bool),
) []*extenderDnsRecordSet {
	recordCount := max(1, countrySample.recordCount)
	pinned := []server.Id{}
	rotating := []server.Id{}
	for _, extenderId := range ranked {
		if canaryExtenderIds[extenderId] && len(pinned) < recordCount-1 {
			pinned = append(pinned, extenderId)
		} else {
			rotating = append(rotating, extenderId)
		}
	}
	candidates := slices.Clone(pinned)
	if 0 < len(rotating) {
		start := int(countrySample.rotation % uint64(len(rotating)))
		for i := range rotating {
			candidates = append(candidates, rotating[(start+i)%len(rotating)])
		}
	}

	budget := newExtenderDnsCountryTxtBudget(countrySample)
	sampler := sampleSettings.NewNetworkSampler(recordCount)
	records := []string{}
	vouched := []server.Id{}
	// the candidates passed over for their network's quota, in window order
	passedExtenderIds := []server.Id{}
	for i, extenderId := range candidates {
		if sampler.Full() {
			break
		}
		networkId := extenderNetworkIds[extenderId]
		if pinnedCanary := i < len(pinned); !pinnedCanary && !sampler.Admits(networkId) {
			passedExtenderIds = append(passedExtenderIds, extenderId)
			continue
		}
		record, ok := sign(extenderId)
		if !ok || !budget.take(record) {
			continue
		}
		sampler.Take(networkId)
		records = append(records, record)
		vouched = append(vouched, extenderId)
	}
	for _, extenderId := range passedExtenderIds {
		if sampler.Full() {
			break
		}
		record, ok := sign(extenderId)
		if !ok || !budget.take(record) {
			continue
		}
		sampler.TakeOver(extenderNetworkIds[extenderId])
		records = append(records, record)
		vouched = append(vouched, extenderId)
	}
	if len(records) == 0 {
		if 0 < len(ranked) {
			glog.Errorf(
				"[extenderpublish]dns country %q has no set: none of its %d ranked extenders has a signed record that fits what its resolvers deliver whole, so its continent's sets answer it\n",
				countrySample.countryCode,
				len(ranked),
			)
		}
		return nil
	}

	countrySets := []*extenderDnsRecordSet{}
	for _, ipVersion := range extenderDnsIpVersions {
		ips := []string{}
		for _, extenderId := range vouched {
			if ip, ok := extenderIps[extenderId][ipVersion]; ok {
				ips = append(ips, ip)
			}
		}
		if len(ips) == 0 {
			continue
		}
		countrySets = append(countrySets, &extenderDnsRecordSet{
			continentCode: continentCode,
			countryCode:   countrySample.countryCode,
			ipVersion:     ipVersion,
			ips:           ips,
		})
	}
	return append(countrySets, &extenderDnsRecordSet{
		continentCode: continentCode,
		countryCode:   countrySample.countryCode,
		records:       records,
	})
}

// The extenders a location's address sets answer with, best first: rank by
// rank across the sets, the A set's before the AAAA set's of the same rank,
// each extender once, at its best rank. Every set is drawn as the location's
// canaries (R4), then its own partition in the epoch's keyed order, then the
// fill (R2), so the head is the operator's own ranking of what the location
// should be answered with. Every record of a tick is signed in that tick, so
// freshness does not tell them apart.
func extenderDnsLocationExtenderIds(
	addressSets []*extenderDnsRecordSet,
	ipExtenderIds map[string]server.Id,
) []server.Id {
	extenderIds := []server.Id{}
	for rank := 0; ; rank += 1 {
		ranked := false
		for _, addressSet := range addressSets {
			if len(addressSet.ips) <= rank {
				continue
			}
			ranked = true
			extenderId, ok := ipExtenderIds[addressSet.ips[rank]]
			if !ok || slices.Contains(extenderIds, extenderId) {
				continue
			}
			extenderIds = append(extenderIds, extenderId)
		}
		if !ranked {
			return extenderIds
		}
	}
}

// What one location's TXT set has taken of the two limits it must fit
// (extenderDnsTxtMaxValueCharacters, extenderDnsTxtMaxAnswerBytes).
type extenderDnsTxtBudget struct {
	valueCharacters int
	answerBytes     int
}

// Takes one more record when it fits both limits; false, and nothing taken,
// when it does not.
func (self *extenderDnsTxtBudget) take(record string) bool {
	valueCharacters := self.valueCharacters + len(extenderDnsTxtValue(record))
	answerBytes := self.answerBytes + extenderDnsTxtAnswerBytes(record)
	if extenderDnsTxtMaxValueCharacters < valueCharacters || extenderDnsTxtMaxAnswerBytes < answerBytes {
		return false
	}
	self.valueCharacters = valueCharacters
	self.answerBytes = answerBytes
	return true
}

// The bytes one TXT record takes in a DNS answer: its owner name, compressed
// to a pointer (2), the type, class, ttl and data length (10), and its data,
// a length byte before each string of at most 255 characters (RFC 1035
// §3.3.14, §4.1.3, §4.1.4).
func extenderDnsTxtAnswerBytes(record string) int {
	strs := max(1, (len(record)+extenderDnsTxtMaxStringLength-1)/extenderDnsTxtMaxStringLength)
	return 2 + 10 + strs + len(record)
}

// The bytes of a TXT answer besides its records: the header (12), the question
// (the name, then its type and class), and the OPT record (11) with the client
// subnet a forwarding resolver echoes to a question that carried one, an IPv4
// /24 (11), as the §28.2 monitor's questions do (RFC 1035 §4.1, RFC 6891 §6.1.2,
// RFC 7871 §6). With extenderDnsTxtAnswerBytes it gives the size of Alidns's
// answers of 2026-11-12 to the byte: 1,200 for three records of 1,096
// characters with a client subnet, 1,053 for three of 960 without one.
func extenderDnsTxtMessageOverheadBytes(recordName string) int {
	return 12 + len(extenderDnsFqdn(recordName)) + 1 + 4 + 11 + 11
}

// What a country's TXT set has taken of what the country's resolvers deliver
// whole (extenderDnsCountrySet): each record alone an answer within
// maxRecordMessageBytes, and all of them together one within maxMessageBytes,
// beside the limits every TXT set fits (extenderDnsTxtBudget). The number of
// records is the caller's.
type extenderDnsCountryTxtBudget struct {
	extenderDnsTxtBudget
	maxRecordMessageBytes int
	maxMessageBytes       int
	// the answer's bytes besides its records, and its records' so far
	overheadBytes int
	recordsBytes  int
}

func newExtenderDnsCountryTxtBudget(countrySample extenderDnsCountrySample) *extenderDnsCountryTxtBudget {
	return &extenderDnsCountryTxtBudget{
		maxRecordMessageBytes: countrySample.maxRecordMessageBytes,
		maxMessageBytes:       countrySample.maxMessageBytes,
		overheadBytes:         extenderDnsTxtMessageOverheadBytes(countrySample.recordName),
	}
}

// Takes one more record when it fits every limit; false, and nothing taken,
// when it does not.
func (self *extenderDnsCountryTxtBudget) take(record string) bool {
	recordBytes := extenderDnsTxtAnswerBytes(record)
	if self.maxRecordMessageBytes < self.overheadBytes+recordBytes {
		return false
	}
	if self.maxMessageBytes < self.overheadBytes+self.recordsBytes+recordBytes {
		return false
	}
	if !self.extenderDnsTxtBudget.take(record) {
		return false
	}
	self.recordsBytes += recordBytes
	return true
}

// extenderDnsDeletedSetIdentifiers is the set identifiers an apply must
// remove: everything the zone already holds under the record name that this
// tick no longer wants.
//
// Shared by every publisher so the fake and Route 53 cannot disagree about
// what a tick leaves behind.
func extenderDnsDeletedSetIdentifiers(
	existingSetIdentifiers []string,
	desiredSets []*extenderDnsRecordSet,
) []string {
	desiredSetIdentifiers := []string{}
	for _, desiredSet := range desiredSets {
		desiredSetIdentifiers = append(desiredSetIdentifiers, desiredSet.setIdentifier())
	}
	deletedSetIdentifiers := []string{}
	for _, setIdentifier := range existingSetIdentifiers {
		if slices.Contains(desiredSetIdentifiers, setIdentifier) {
			continue
		}
		if slices.Contains(deletedSetIdentifiers, setIdentifier) {
			continue
		}
		deletedSetIdentifiers = append(deletedSetIdentifiers, setIdentifier)
	}
	return deletedSetIdentifiers
}

// The name as Route 53 holds it: fully qualified and lower case, which is the
// form a listing comes back in and the form a comparison has to be made on.
func extenderDnsFqdn(recordName string) string {
	recordName = strings.ToLower(strings.TrimSpace(recordName))
	if !strings.HasSuffix(recordName, ".") {
		recordName += "."
	}
	return recordName
}

// The Route 53 calls the publisher makes, which is the seam a test drives the
// real batch builder through.
type route53Api interface {
	ListHostedZonesByNameWithContext(
		ctx aws.Context,
		input *route53.ListHostedZonesByNameInput,
		opts ...request.Option,
	) (*route53.ListHostedZonesByNameOutput, error)
	ListResourceRecordSetsPagesWithContext(
		ctx aws.Context,
		input *route53.ListResourceRecordSetsInput,
		fn func(*route53.ListResourceRecordSetsOutput, bool) bool,
		opts ...request.Option,
	) error
	ChangeResourceRecordSetsWithContext(
		ctx aws.Context,
		input *route53.ChangeResourceRecordSetsInput,
		opts ...request.Option,
	) (*route53.ChangeResourceRecordSetsOutput, error)
}

// newExtenderRoute53Api builds the aws session of the dns block.
//
// Static credentials are used only when both halves are configured; anything
// else falls back to the default chain, which is what an instance role or the
// environment provides. A half-configured pair is a typo rather than an
// intent, and using it would fail every call with a signature error instead of
// the working default.
func newExtenderRoute53Api(
	awsRegion string,
	awsAccessKeyId string,
	awsSecretAccessKey string,
) (route53Api, error) {
	awsRegion = strings.TrimSpace(awsRegion)
	if awsRegion == "" {
		awsRegion = ExtenderDnsDefaultAwsRegion
	}
	awsConfig := &aws.Config{
		Region: aws.String(awsRegion),
	}
	awsAccessKeyId = strings.TrimSpace(awsAccessKeyId)
	awsSecretAccessKey = strings.TrimSpace(awsSecretAccessKey)
	if awsAccessKeyId != "" && awsSecretAccessKey != "" {
		awsConfig.Credentials = credentials.NewStaticCredentials(
			awsAccessKeyId,
			awsSecretAccessKey,
			"",
		)
	}

	awsSession, err := session.NewSession(awsConfig)
	if err != nil {
		return nil, err
	}
	return route53.New(awsSession), nil
}

// The zone ids already resolved from a name, remembered for the process and
// guarded by extenderDnsHostedZoneIdsStateLock.
//
// One resolution per name per process is the point: the zone of a name does not
// change while the process runs, and a lookup on every tick would spend an api
// call to learn the same id every ten minutes. Only a success is remembered --
// a zone that is missing now may be created later, and caching that failure
// would need a restart to clear.
var extenderDnsHostedZoneIdsStateLock sync.Mutex
var extenderDnsHostedZoneIds = map[string]string{}

// Testing_ResetExtenderDnsHostedZoneIds drops the resolved zone ids so a test
// starts from an unresolved process. Call it from the test goroutine only.
func Testing_ResetExtenderDnsHostedZoneIds() {
	extenderDnsHostedZoneIdsStateLock.Lock()
	defer extenderDnsHostedZoneIdsStateLock.Unlock()
	clear(extenderDnsHostedZoneIds)
}

// resolveExtenderDnsHostedZoneId is the zone a tick writes to.
//
// A configured id wins outright and costs no call at all, which is both the
// escape hatch for an operator with two zones of one name and what keeps a
// deployment that already names its zone by id working unchanged. Otherwise
// the name is resolved through the api and remembered for the process.
//
// The listing is positioned at the name, and Route 53 orders zones by name, so
// every zone of that name is at the head of the answer. Exactly one match is
// required: no match is a zone that does not exist in this account, and more
// than one is a public and a private zone of the same name, where guessing
// which one the operator meant would publish the record where nobody resolves
// it.
func resolveExtenderDnsHostedZoneId(
	ctx context.Context,
	api route53Api,
	hostedZoneId string,
	hostedZoneName string,
) (string, error) {
	if hostedZoneId = strings.TrimSpace(hostedZoneId); hostedZoneId != "" {
		return hostedZoneId, nil
	}
	name := extenderDnsFqdn(hostedZoneName)
	if name == "." {
		return "", fmt.Errorf("the extender dns has no hosted zone")
	}

	cachedHostedZoneId := func() string {
		extenderDnsHostedZoneIdsStateLock.Lock()
		defer extenderDnsHostedZoneIdsStateLock.Unlock()
		return extenderDnsHostedZoneIds[name]
	}()
	if cachedHostedZoneId != "" {
		return cachedHostedZoneId, nil
	}

	output, err := api.ListHostedZonesByNameWithContext(
		ctx,
		&route53.ListHostedZonesByNameInput{
			DNSName: aws.String(name),
		},
	)
	if err != nil {
		return "", err
	}
	matchedHostedZoneIds := []string{}
	for _, hostedZone := range output.HostedZones {
		if extenderDnsFqdn(aws.StringValue(hostedZone.Name)) != name {
			continue
		}
		// the id comes back as `/hostedzone/<id>`; every call takes the bare id
		matchedHostedZoneIds = append(
			matchedHostedZoneIds,
			strings.TrimPrefix(aws.StringValue(hostedZone.Id), "/hostedzone/"),
		)
	}
	switch len(matchedHostedZoneIds) {
	case 0:
		return "", fmt.Errorf("there is no hosted zone named %s", name)
	case 1:
	default:
		return "", fmt.Errorf(
			"there are %d hosted zones named %s; configure hosted_zone_id",
			len(matchedHostedZoneIds),
			name,
		)
	}

	func() {
		extenderDnsHostedZoneIdsStateLock.Lock()
		defer extenderDnsHostedZoneIdsStateLock.Unlock()
		extenderDnsHostedZoneIds[name] = matchedHostedZoneIds[0]
	}()
	return matchedHostedZoneIds[0], nil
}

// The publisher an operator runs (C5).
//
// The zone is held as it was configured rather than as an id: an id is
// resolved from a name on the first apply, so a publisher built before aws is
// reachable is still a usable publisher.
type route53ExtenderDnsPublisher struct {
	api            route53Api
	hostedZoneId   string
	hostedZoneName string
}

// newRoute53ExtenderDnsPublisher builds the aws session from the dns block.
func newRoute53ExtenderDnsPublisher(
	config *controller.ExtenderConfig,
) (*route53ExtenderDnsPublisher, error) {
	hostedZoneId := strings.TrimSpace(config.Dns.HostedZoneId)
	hostedZoneName := strings.TrimSpace(config.Dns.HostedZoneName)
	if hostedZoneId == "" && hostedZoneName == "" {
		return nil, fmt.Errorf("the extender dns has no hosted zone")
	}

	api, err := newExtenderRoute53Api(
		config.Dns.AwsRegion,
		config.Dns.AwsAccessKeyId,
		config.Dns.AwsSecretAccessKey,
	)
	if err != nil {
		return nil, err
	}
	return &route53ExtenderDnsPublisher{
		api:            api,
		hostedZoneId:   hostedZoneId,
		hostedZoneName: hostedZoneName,
	}, nil
}

// publish writes the desired state one set per change request
// (applyExtenderDnsChanges). A tick with no active address anywhere and
// nothing of ours in the zone sends nothing.
func (self *route53ExtenderDnsPublisher) publish(
	ctx context.Context,
	recordName string,
	ttl int,
	desiredSets []*extenderDnsRecordSet,
) ([]*extenderDnsChange, error) {
	name := extenderDnsFqdn(recordName)

	hostedZoneId, err := resolveExtenderDnsHostedZoneId(
		ctx,
		self.api,
		self.hostedZoneId,
		self.hostedZoneName,
	)
	if err != nil {
		return unsentExtenderDnsChanges(desiredSets, err)
	}

	existingSetIdentifiers, existingRecordSets, err := self.listRecordSets(ctx, hostedZoneId, name)
	if err != nil {
		return unsentExtenderDnsChanges(desiredSets, err)
	}
	existingRecordTypes := map[string]string{}
	for setIdentifier, recordSet := range existingRecordSets {
		existingRecordTypes[setIdentifier] = aws.StringValue(recordSet.Type)
	}

	return applyExtenderDnsChanges(
		existingSetIdentifiers,
		existingRecordTypes,
		desiredSets,
		func(desiredSet *extenderDnsRecordSet) error {
			return self.change(
				ctx,
				hostedZoneId,
				route53.ChangeActionUpsert,
				extenderDnsResourceRecordSet(name, ttl, desiredSet),
			)
		},
		func(setIdentifier string) error {
			// a delete must carry the set exactly as it exists, which is why
			// the listing is kept rather than rebuilt from the identifier
			return self.change(
				ctx,
				hostedZoneId,
				route53.ChangeActionDelete,
				existingRecordSets[setIdentifier],
			)
		},
	)
}

// change sends one change as a request of its own, so Route 53's per-request
// quotas apply to one set and its refusal costs that set alone.
func (self *route53ExtenderDnsPublisher) change(
	ctx context.Context,
	hostedZoneId string,
	action string,
	recordSet *route53.ResourceRecordSet,
) error {
	_, err := self.api.ChangeResourceRecordSetsWithContext(
		ctx,
		&route53.ChangeResourceRecordSetsInput{
			HostedZoneId: aws.String(hostedZoneId),
			ChangeBatch: &route53.ChangeBatch{
				Changes: []*route53.Change{
					{
						Action:            aws.String(action),
						ResourceRecordSet: recordSet,
					},
				},
			},
		},
	)
	return err
}

// listRecordSets reads the sets of this publisher already in the zone, in the
// order the zone returns them.
//
// The listing starts at the record name, and the zone is ordered by name, so
// the first set of another name is the end of ours -- there is no reason to
// page through the rest of a zone that may hold thousands of unrelated
// records.
func (self *route53ExtenderDnsPublisher) listRecordSets(
	ctx context.Context,
	hostedZoneId string,
	name string,
) ([]string, map[string]*route53.ResourceRecordSet, error) {
	setIdentifiers := []string{}
	recordSets := map[string]*route53.ResourceRecordSet{}

	err := self.api.ListResourceRecordSetsPagesWithContext(
		ctx,
		&route53.ListResourceRecordSetsInput{
			HostedZoneId:    aws.String(hostedZoneId),
			StartRecordName: aws.String(name),
		},
		func(output *route53.ListResourceRecordSetsOutput, _ bool) bool {
			for _, recordSet := range output.ResourceRecordSets {
				if extenderDnsFqdn(aws.StringValue(recordSet.Name)) != name {
					return false
				}
				recordType := aws.StringValue(recordSet.Type)
				if !slices.Contains(extenderDnsRecordTypes, recordType) {
					continue
				}
				setIdentifier := aws.StringValue(recordSet.SetIdentifier)
				if !strings.HasPrefix(setIdentifier, extenderDnsSetIdentifierPrefix) {
					// someone else's record at our name; upserting our sets
					// beside it is the api's business, deleting it is not ours
					continue
				}
				if _, ok := recordSets[setIdentifier]; ok {
					continue
				}
				setIdentifiers = append(setIdentifiers, setIdentifier)
				recordSets[setIdentifier] = recordSet
			}
			return true
		},
	)
	if err != nil {
		return nil, nil, err
	}
	return setIdentifiers, recordSets, nil
}

// The wire form of one desired set: geolocation routing by country, by
// continent, or the `*` country that Route 53 reads as the default location,
// and no health check -- an address is in the set because the uptime probes
// say it answers, and a second opinion from Route 53 would only remove
// addresses this operator still believes in. Route 53 answers a question from
// the smallest location that has a set of its type, so a country's set answers
// the country in place of its continent's.
func extenderDnsResourceRecordSet(
	name string,
	ttl int,
	desiredSet *extenderDnsRecordSet,
) *route53.ResourceRecordSet {
	geoLocation := &route53.GeoLocation{
		CountryCode: aws.String("*"),
	}
	switch {
	case desiredSet.countryCode != "":
		geoLocation = &route53.GeoLocation{
			CountryCode: aws.String(desiredSet.countryCode),
		}
	case desiredSet.continentCode != "":
		geoLocation = &route53.GeoLocation{
			ContinentCode: aws.String(desiredSet.continentCode),
		}
	}
	resourceRecords := []*route53.ResourceRecord{}
	for _, ip := range desiredSet.ips {
		resourceRecords = append(resourceRecords, &route53.ResourceRecord{
			Value: aws.String(ip),
		})
	}
	for _, record := range desiredSet.records {
		resourceRecords = append(resourceRecords, &route53.ResourceRecord{
			Value: aws.String(extenderDnsTxtValue(record)),
		})
	}
	return &route53.ResourceRecordSet{
		Name:            aws.String(name),
		Type:            aws.String(desiredSet.recordType()),
		TTL:             aws.Int64(int64(ttl)),
		SetIdentifier:   aws.String(desiredSet.setIdentifier()),
		GeoLocation:     geoLocation,
		ResourceRecords: resourceRecords,
	}
}

// extenderDnsTxtMaxStringLength is the longest character string one TXT
// record may carry (RFC 1035); a longer value is several strings, which a
// resolver joins.
const extenderDnsTxtMaxStringLength = 255

// extenderDnsTxtValue is the Route 53 form of one TXT value: quoted, split into
// strings no longer than the wire allows. A signed record is base64, which
// contains neither a quote nor a backslash, so no escaping is needed and none
// is done -- a value that needed it would be a bug upstream, not a case to
// handle here.
func extenderDnsTxtValue(value string) string {
	strs := []string{}
	for len(value) > extenderDnsTxtMaxStringLength {
		strs = append(strs, fmt.Sprintf("%q", value[:extenderDnsTxtMaxStringLength]))
		value = value[extenderDnsTxtMaxStringLength:]
	}
	strs = append(strs, fmt.Sprintf("%q", value))
	return strings.Join(strs, " ")
}
