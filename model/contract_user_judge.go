// What the judge of zero-carry providers (provider_zero_carry.go) asks about a
// contract's user, answered at the close without naming the user.
//
// The judge excludes a provider only on contracts from several client networks
// at least two weeks old, none of them the prober's. A closed contract that no
// longer names its user keeps three facts in its usage answer
// (contract_usage_answer.go): whether the network was old enough or the
// prober's, and a mark that tells networks apart.
//
// The mark is one of only eight values, a keyed hash of the provider and the
// network. Whoever holds the key can compute the mark of a network they know,
// but so many networks share each value that a match says next to nothing; the
// key goes when its day is over (contractUserJudgeKeys), and then nobody can
// compute one at all. Marks of two providers, and of two days, cannot be
// compared.
//
// Different marks are different networks, but different networks can share a
// mark. So the judge counts at most as many networks as there were: a verdict
// may come later or not at all, and none rests on fewer networks than it needs.
package model

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/urnetwork/server"
)

// Where a judgement is in a usage answer, from contractUsageAnswerOtherBit: two
// bits of state, one of the key's day, three of the mark.
const (
	contractUserJudgementDayBit  = 2
	contractUserJudgementMarkBit = 3
	contractUserJudgementMarks   = 8
)

type contractUserJudgementState uint8

const (
	// nothing is known: no key at the close, or a contract the judge never reads
	contractUserNotJudged contractUserJudgementState = 0
	// a network younger than ProviderZeroCarryMinNetworkAge, or with no row
	contractUserYoung contractUserJudgementState = 1
	contractUserAged  contractUserJudgementState = 2
	// a network of the egress prober
	contractUserProber contractUserJudgementState = 3
)

type contractUserJudgement struct {
	state contractUserJudgementState
	// the key's UTC day, even or odd: a window of a day meets two at most
	day  uint8
	mark uint8
}

func (self contractUserJudgement) encode() int64 {
	return int64(self.state) | int64(self.day)<<contractUserJudgementDayBit | int64(self.mark)<<contractUserJudgementMarkBit
}

func decodeContractUserJudgement(value int64) contractUserJudgement {
	return contractUserJudgement{
		state: contractUserJudgementState(value & 3),
		day:   uint8(value >> contractUserJudgementDayBit & 1),
		mark:  uint8(value >> contractUserJudgementMarkBit & (contractUserJudgementMarks - 1)),
	}
}

type contractUserNetworkFacts struct {
	// nil without a row
	createTime *time.Time
	prober     bool
	readTime   time.Time
}

type contractUserNetworksSettings struct {
	// How long what was read of a network is used.
	MaxAge time.Duration
	// How many networks are held; past it, all are forgotten and read again.
	MaxCount int
}

func defaultContractUserNetworksSettings() *contractUserNetworksSettings {
	return &contractUserNetworksSettings{
		MaxAge:   10 * time.Minute,
		MaxCount: 64 * 1024,
	}
}

// What the closes of one process know of the networks they judge. A network's
// creation never changes, and a prober's network is registered before it opens
// a contract, so what was read holds for a while. Safe for concurrent use.
type contractUserNetworks struct {
	settings *contractUserNetworksSettings
	now      func() time.Time

	stateLock      sync.Mutex
	networkIdFacts map[server.Id]*contractUserNetworkFacts
}

func newContractUserNetworks(settings *contractUserNetworksSettings) *contractUserNetworks {
	return &contractUserNetworks{
		settings:       settings,
		now:            time.Now,
		networkIdFacts: map[server.Id]*contractUserNetworkFacts{},
	}
}

var judgedContractUserNetworks = newContractUserNetworks(defaultContractUserNetworksSettings())

func (self *contractUserNetworks) get(ctx context.Context, query server.PgCanQuery, networkId server.Id) *contractUserNetworkFacts {
	now := self.now()
	held := func() *contractUserNetworkFacts {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.networkIdFacts[networkId]
	}()
	if held != nil && now.Sub(held.readTime) < self.settings.MaxAge {
		return held
	}
	facts := &contractUserNetworkFacts{readTime: now}
	result, err := query.Query(ctx, `
		SELECT
			(SELECT create_time FROM network WHERE network_id = $1),
			EXISTS (SELECT 1 FROM prober_shard_run WHERE network_id = $1)
	`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&facts.createTime, &facts.prober))
		}
	})
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.settings.MaxCount <= len(self.networkIdFacts) {
		// each is read again on its next close
		clear(self.networkIdFacts)
	}
	self.networkIdFacts[networkId] = facts
	return facts
}

func (self *contractUserNetworks) forget() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	clear(self.networkIdFacts)
}

// The judgement of a closing contract's user, on the closing transaction. It
// draws no key: a process that holds none judges nothing until it does.
func judgeContractUserInTx(ctx context.Context, tx server.PgTx, origin *contractUsageOrigin) (judgement contractUserJudgement) {
	if origin.judgedClientId == nil || origin.networkId == (server.Id{}) || !contractUserCuts.get(ctx, tx).SideRecords {
		return
	}
	key := contractUserJudgeKeys.heldSealKey()
	if key == nil {
		return
	}
	mark, err := key.mark("judge", *origin.judgedClientId, origin.networkId)
	if err != nil {
		// its day ended meanwhile
		return
	}
	judgement.day = uint8(key.sealStart.Unix() / int64(24*time.Hour/time.Second) & 1)
	judgement.mark = mark[0] % contractUserJudgementMarks
	facts := judgedContractUserNetworks.get(ctx, tx, origin.networkId)
	switch {
	case facts.prober:
		judgement.state = contractUserProber
	case facts.createTime != nil && !server.NowUtc().Add(-ProviderZeroCarryMinNetworkAge).Before(*facts.createTime):
		judgement.state = contractUserAged
	default:
		judgement.state = contractUserYoung
	}
	return
}

// The transfer_contract row aliased alias no longer names its user.
func contractUserNamelessSql(alias string) string {
	return fmt.Sprintf(`%s.source_network_id = '%s'::uuid`, alias, server.Id{})
}

// The state of the judgement of the row aliased alias, contractUserNotJudged
// without an answer.
func contractUserJudgementStateSql(alias string) string {
	return fmt.Sprintf(`COALESCE(%s.usage_answer >> %d & 3, %d)`, alias, contractUsageAnswerOtherBit, contractUserNotJudged)
}

// How many client networks the rows aliased alias that meet condition came
// from, at least: the most that any one way of telling them apart shows, by
// name or by the marks of one key.
func contractUserNetworkCountSql(alias string, condition string) string {
	nameless := contractUserNamelessSql(alias)
	marks := func(day int) string {
		return fmt.Sprintf(`count(DISTINCT %[1]s.usage_answer >> %[2]d & %[3]d) FILTER (WHERE %[4]s AND %[5]s AND %[1]s.usage_answer >> %[6]d & 1 = %[7]d)`,
			alias, contractUsageAnswerOtherBit+contractUserJudgementMarkBit, contractUserJudgementMarks-1, condition, nameless,
			contractUsageAnswerOtherBit+contractUserJudgementDayBit, day)
	}
	return fmt.Sprintf(`GREATEST(
					count(DISTINCT %s.source_network_id) FILTER (WHERE %s AND NOT %s),
					%s,
					%s
				)`, alias, condition, nameless, marks(0), marks(1))
}
