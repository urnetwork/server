// What the weekly SN25 settlement asks about a contract's user, answered at
// the close and stored without naming the user (transfer_contract.usage_answer,
// server contract_usage_answer_schema.go).
//
// The epoch reader needs three things of a contract beside its usage snapshot
// (st_extender_pool.go, st_extender_relay.go): which of the snapshot's shares
// are on the usage origin's own network, whether a balance funded the contract
// and whether its payer is a declared measurement or test network, and which
// payer it counts among an epoch's distinct ones. Until now it read them from
// the names in the row, up to 16 days after the close. All three are known at
// the close.
//
// One integer holds them: the funding, whether the payer is the origin's own
// network, and one bit for each of the snapshot's providers, in its order,
// that is on the origin's network. The payer of a contract with such a share is
// then the network of that share, which the snapshot names anyway as its
// provider's, so distinct payers are counted without another name.
//
// The answer stands beside the usage snapshot, not in it: the snapshot is
// published for small epochs and read by validators and by older releases that
// refuse a field they do not know.
//
// While a row names its user, the epoch reader classifies it by the names, as
// before, and checks the answer against them (stContractOriginOf). A row whose
// names were removed is classified by its answer. A row without an answer is an
// older release's, or one the answer cannot hold; it keeps its names.
package model

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

// Who paid for a contract, as the extender pool counts it.
type contractUsageFunding int64

const (
	// no balance funded it
	contractUsageUnfunded contractUsageFunding = 1
	// a balance funded it, free or paid
	contractUsageFunded contractUsageFunding = 2
	// a declared measurement or test network paid
	contractUsageMeasurement contractUsageFunding = 3
)

// The stored integer's layout: the funding in the lowest two bits, the payer
// bit, six bits for answers about the user that the epoch reader does not ask,
// then one bit a provider. The sign bit stays clear. The reader passes the six
// by, so a release that sets them and one that does not read the same epoch.
const (
	contractUsageAnswerFundingMask  = 3
	contractUsageAnswerPayerBit     = 2
	contractUsageAnswerOtherBit     = 3
	contractUsageAnswerSharesBit    = server.ContractUsageAnswerSharesBit
	contractUsageAnswerMaxProviders = 54
)

type contractUsageAnswer struct {
	funding contractUsageFunding
	// the payer is the usage origin's network; false for an unfunded contract
	payerIsOrigin bool
	// bit i is set when the snapshot's provider i is on the origin's network
	ownShares uint64
	// for the judge of zero-carry providers (contract_user_judge.go)
	judgement contractUserJudgement
}

// The names a close answers from, held only in the closing process: the usage
// origin's network, and the payer as the contract row stores it. The settlement
// owner may resolve a payer the row lacks (resolveContractSettlementOwnerInTx);
// the epoch reader reads the row, so the answer does too.
type contractUsageOrigin struct {
	networkId      server.Id
	payerNetworkId *server.Id
	// the provider of an ordinary contract, which the judge of zero-carry
	// providers reads by its destination; nil for a return contract
	judgedClientId *server.Id
}

// The answer for a snapshot's providers, or nil when there is none to give: no
// usage origin (a legacy direction), a name already removed, or more providers
// than the answer holds. An open contract in a database restored from a backup has
// neither its user nor its payer (server backup_contract_user_schema.go): it is
// settled as it stands and counts as unfunded, with no share of its user's own.
// Without that answer it would hold its whole week back. Pure.
func newContractUsageAnswer(origin *contractUsageOrigin, providers []contractProviderUsage, measurementNetworkIds map[server.Id]bool) *contractUsageAnswer {
	if origin == nil || contractUsageAnswerMaxProviders < len(providers) {
		return nil
	}
	answer := &contractUsageAnswer{funding: contractUsageUnfunded}
	if origin.networkId == (server.Id{}) {
		if origin.payerNetworkId != nil {
			return nil
		}
		return answer
	}
	if payerNetworkId := origin.payerNetworkId; payerNetworkId != nil {
		if *payerNetworkId == (server.Id{}) {
			return nil
		}
		answer.funding = contractUsageFunded
		if measurementNetworkIds[*payerNetworkId] {
			answer.funding = contractUsageMeasurement
		}
		answer.payerIsOrigin = *payerNetworkId == origin.networkId
	}
	for i, provider := range providers {
		if contractShareIsIntraNetwork(provider.NetworkId, origin.networkId) {
			answer.ownShares |= 1 << i
		}
	}
	return answer
}

func (self *contractUsageAnswer) encode() int64 {
	value := int64(self.funding) | self.judgement.encode()<<contractUsageAnswerOtherBit | int64(self.ownShares)<<contractUsageAnswerSharesBit
	if self.payerIsOrigin {
		value |= 1 << contractUsageAnswerPayerBit
	}
	return value
}

// The answer a row stores for a snapshot of providerCount providers. It refuses
// a value newContractUsageAnswer never gives, so a damaged one is never taken
// for an answer. Pure.
func decodeContractUsageAnswer(value int64, providerCount int) (*contractUsageAnswer, error) {
	answer := &contractUsageAnswer{
		funding:       contractUsageFunding(value & contractUsageAnswerFundingMask),
		payerIsOrigin: value&(1<<contractUsageAnswerPayerBit) != 0,
		judgement:     decodeContractUserJudgement(value >> contractUsageAnswerOtherBit),
	}
	if value < 0 || answer.funding == 0 ||
		(answer.payerIsOrigin && answer.funding == contractUsageUnfunded) ||
		contractUsageAnswerMaxProviders < providerCount {
		return nil, fmt.Errorf("invalid contract usage answer")
	}
	answer.ownShares = uint64(value) >> contractUsageAnswerSharesBit
	if answer.ownShares>>providerCount != 0 {
		return nil, fmt.Errorf("a contract usage answer names more shares than its snapshot has")
	}
	return answer, nil
}

// A usage value of an outcome write that is not a snapshot of its own: the
// exact bytes a contract already retained, with what the close answers from.
type contractRetainedUsage struct {
	raw json.RawMessage
	// nil when the bytes do not decode
	snapshot *contractUsageSnapshot
	origin   *contractUsageOrigin
}

// The arguments of an outcome write for usage: the snapshot it stores, the
// answer, NULL when there is none, and what the write takes out of the row.
func contractUsageArgsInTx(ctx context.Context, tx server.PgTx, usage any) (snapshot any, answer any, unlink contractUnlink) {
	origin := (*contractUsageOrigin)(nil)
	providers := []contractProviderUsage(nil)
	switch value := usage.(type) {
	case nil:
	case *contractUsageSnapshot:
		// nil for a legacy direction, which has no usage origin
		if value != nil {
			origin, providers = value.origin, value.Providers
		}
	case *contractRetainedUsage:
		usage = value.raw
		if value.snapshot == nil {
			// what it says is not known, so nothing is taken from the row
			return usage, nil, contractUnlink{}
		}
		origin, providers = value.origin, value.snapshot.Providers
	default:
		return usage, nil, contractUnlink{}
	}
	var given *contractUsageAnswer
	if origin != nil {
		// while none was published, nothing says which payers measure: no
		// answer rather than a wrong one
		if measurement := contractMeasurementNetworks.get(ctx, tx); measurement.published {
			given = newContractUsageAnswer(origin, providers, measurement.networkIds)
		}
	}
	unlink = contractUnlinkInTx(ctx, tx, providers, given)
	if given == nil {
		return usage, nil, unlink
	}
	given.judgement = judgeContractUserInTx(ctx, tx, origin)
	return usage, given.encode(), unlink
}

// What the epoch reader takes from a contract beside its snapshot, from its
// names or from its answer.
type stContractOrigin struct {
	funding contractUsageFunding
	// whether the snapshot's provider i is on the origin's network
	ownShares []bool
	// the network an epoch counts as the contract's payer, nil when it is not
	// known; only a funded contract with pooled shares needs it
	payerNetworkId *server.Id
}

// How the answers of an epoch's rows compare with their names.
const (
	// the answer says what the names say
	stUsageAnswerSame = "same"
	// it does not; the names decide
	stUsageAnswerDiffers = "differs"
	// the row has names and no answer
	stUsageAnswerAbsent = "absent"
	// the row's names are gone and the answer decided
	stUsageAnswerUsed = "used"
)

var stUsageAnswerCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_st_epoch_usage_answer_contracts_total",
	Help: "Contracts with bytes the amended epoch reader read, by how the answer stored at the close compares with the row's names: same, differs (the names decided), absent (an older release closed it), used (the names are gone and the answer decided). A read that is repeated counts again.",
}, []string{"result"})

func init() {
	prometheus.MustRegister(stUsageAnswerCounter)
}

// Whether the row still names its usage origin and its payer: neither is the
// zero id that replaces a removed name.
func (self *stEpochUsageRow) named() bool {
	return self.originNetworkId != nil && *self.originNetworkId != (server.Id{}) &&
		(self.payerNetworkId == nil || *self.payerNetworkId != (server.Id{}))
}

// The contract's origin by its names. Pure.
func (self *stEpochUsageRow) namedOrigin(snapshot *contractUsageSnapshot, measurementNetworkIds map[server.Id]bool) *stContractOrigin {
	origin := &stContractOrigin{
		funding:        contractUsageUnfunded,
		ownShares:      make([]bool, len(snapshot.Providers)),
		payerNetworkId: self.payerNetworkId,
	}
	if self.payerNetworkId != nil {
		origin.funding = contractUsageFunded
		if measurementNetworkIds[*self.payerNetworkId] {
			origin.funding = contractUsageMeasurement
		}
	}
	for i, provider := range snapshot.Providers {
		origin.ownShares[i] = contractShareIsIntraNetwork(provider.NetworkId, *self.originNetworkId)
	}
	return origin
}

// The contract's origin by its answer, or nil when the row has none. The payer
// is the network of an own share when the payer is the origin; a payer the row
// still names counts too. Pure.
func (self *stEpochUsageRow) answeredOrigin(snapshot *contractUsageSnapshot) (*stContractOrigin, error) {
	if self.answer == nil {
		return nil, nil
	}
	answer, err := decodeContractUsageAnswer(*self.answer, len(snapshot.Providers))
	if err != nil {
		return nil, err
	}
	origin := &stContractOrigin{funding: answer.funding, ownShares: make([]bool, len(snapshot.Providers))}
	for i, provider := range snapshot.Providers {
		if answer.ownShares&(1<<i) == 0 {
			continue
		}
		origin.ownShares[i] = true
		if answer.payerIsOrigin {
			networkId := provider.NetworkId
			origin.payerNetworkId = &networkId
		}
	}
	if origin.payerNetworkId == nil && answer.funding != contractUsageUnfunded && self.payerNetworkId != nil && *self.payerNetworkId != (server.Id{}) {
		origin.payerNetworkId = self.payerNetworkId
	}
	return origin, nil
}

// Whether an answer says of a contract what its names say. A payer the answer
// does not know differs only where the reader would count it: on a funded
// contract with an own share. Pure.
func (self *stContractOrigin) same(named *stContractOrigin) bool {
	if self.funding != named.funding || len(self.ownShares) != len(named.ownShares) {
		return false
	}
	own := false
	for i := range self.ownShares {
		if self.ownShares[i] != named.ownShares[i] {
			return false
		}
		own = own || self.ownShares[i]
	}
	if !own || self.funding != contractUsageFunded {
		return true
	}
	return self.payerNetworkId != nil && named.payerNetworkId != nil && *self.payerNetworkId == *named.payerNetworkId
}

// The origin the epoch reader classifies a contract with bytes by, and how the
// answer compared (stUsageAnswerSame and the others). The names decide while
// the row has them. A row without names and without a usable answer is refused,
// as it always was: its shares cannot be classified. Pure.
func stContractOriginOf(row *stEpochUsageRow, snapshot *contractUsageSnapshot, measurementNetworkIds map[server.Id]bool) (origin *stContractOrigin, compared string, returnErr error) {
	answered, answerErr := row.answeredOrigin(snapshot)
	if row.named() {
		named := row.namedOrigin(snapshot, measurementNetworkIds)
		switch {
		case answerErr != nil:
			return named, stUsageAnswerDiffers, nil
		case answered == nil:
			return named, stUsageAnswerAbsent, nil
		case answered.same(named):
			return named, stUsageAnswerSame, nil
		default:
			return named, stUsageAnswerDiffers, nil
		}
	}
	if answerErr != nil {
		return nil, "", fmt.Errorf("subnet contract %s: %w", row.contractId, answerErr)
	}
	if answered == nil {
		if row.originNetworkId == nil {
			return nil, "", fmt.Errorf("subnet contract %s has usage shares but no usage origin", row.contractId)
		}
		return nil, "", stEpochUnlinkedOriginError(row)
	}
	return answered, stUsageAnswerUsed, nil
}

// The declared measurement and test payers (st_measurement_networks, which the
// epoch reader's owner publishes).
type contractMeasurementNetworkSet struct {
	networkIds map[server.Id]bool
	// false while none was ever published: then nothing says who measures
	published bool
}

// A payer declared while a closing process uses an older set is answered as an
// ordinary one until it reads again; the epoch reader's own list decides while
// the contract keeps its names.
var contractMeasurementNetworks = newContractTxCache(defaultContractTxCacheSettings(), readStMeasurementNetworks)

// Forgets what this process read, for a test that changes the database.
func Testing_ForgetContractMeasurementNetworks() {
	contractMeasurementNetworks.forget()
}

func readStMeasurementNetworks(ctx context.Context, query server.PgCanQuery) *contractMeasurementNetworkSet {
	set := &contractMeasurementNetworkSet{networkIds: map[server.Id]bool{}}
	result, err := query.Query(ctx, `SELECT network_ids FROM st_measurement_networks WHERE singleton_id = 1`)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var networkIds []server.Id
			server.Raise(result.Scan(&networkIds))
			set.published = true
			for _, networkId := range networkIds {
				set.networkIds[networkId] = true
			}
		}
	})
	return set
}

// Publishes the payer networks the epoch reader leaves out of the pool, for the
// closes to answer from. The one row changes only when the set does. The
// caller holds no connection.
func PublishStMeasurementNetworks(ctx context.Context, measurementNetworkIds map[server.Id]bool) {
	networkIds := make([]server.Id, 0, len(measurementNetworkIds))
	for networkId, measures := range measurementNetworkIds {
		if measures {
			networkIds = append(networkIds, networkId)
		}
	}
	slices.SortFunc(networkIds, func(a, b server.Id) int { return a.Cmp(b) })
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO st_measurement_networks (singleton_id, network_ids, update_time)
			VALUES (1, $1, now() AT TIME ZONE 'UTC')
			ON CONFLICT (singleton_id) DO UPDATE
			SET network_ids = EXCLUDED.network_ids, update_time = EXCLUDED.update_time
			WHERE st_measurement_networks.network_ids IS DISTINCT FROM EXCLUDED.network_ids
		`, networkIds))
	})
}
