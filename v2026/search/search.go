package search

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	// "unicode"

	"maps"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

type SearchType string

const (
	SearchTypeFull      SearchType = "full"
	SearchTypePrefix    SearchType = "prefix"
	SearchTypeSubstring SearchType = "substring"
	// todo
	// tokenize the value as words and match the query as a single word
	// SearchTypePrefixWords SearchType = "prefix-words"
	// SearchTypeSubstringWords SearchType = "substring-words"
)

type SearchResult struct {
	Value         string
	ValueVariant  int
	Alias         int
	AliasValue    string
	ValueId       server.Id
	ValueDistance int
}

type SearchProjection struct {
	dims map[rune]int
	dord int
	vlen int
}

func computeProjection(value string) *SearchProjection {
	dims := map[rune]int{}
	for _, dim := range value {
		dims[dim] += 1
	}
	dord := len(dims)
	vlen := len(value)

	return &SearchProjection{
		dims: dims,
		dord: dord,
		vlen: vlen,
	}
}

type SearchStats struct {
	CandidateCount int
}

func OptStats() *SearchStats {
	return &SearchStats{}
}

type SearchLimit struct {
	MostLikely int
}

func OptMostLikley(limit int) *SearchLimit {
	return &SearchLimit{
		MostLikely: limit,
	}
}

type SearchValue struct {
	Value        string
	ValueId      server.Id
	ValueVariant int
}

type SearchValueUpdate struct {
	UpdateId int64
	Remove   bool
	SearchValue
}

// A reader's position in a realm's update log. Each record carries the
// transaction that wrote it (search_value_update.xid), and records are read in
// (xid, update id) order, each only once its transaction has finished. Update
// ids are taken at insert, not at commit, so ordering by them alone let a
// record that committed after a later record had been read go unread.
// Everything at or before the position has been read except the records of
// the transactions in inProgressXids, which were still in progress below the
// position when it was read: their records are read once they finish, and a
// rolled-back one leaves none. The zero position is the start of the log.
type SearchUpdatePosition struct {
	xid            uint64
	updateId       int64
	inProgressXids []uint64
}

type Search interface {
	Realm() string
	SearchType() SearchType
	MinAliasLength() int

	AnyAround(ctx context.Context, query string, distance int) bool
	Around(ctx context.Context, query string, distance int, options ...any) []*SearchResult
	AroundRaw(ctx context.Context, query string, distance int, options ...any) []*SearchResult
	AroundIds(ctx context.Context, query string, distance int, options ...any) map[server.Id]*SearchResult
	AroundIdsRaw(ctx context.Context, query string, distance int, options ...any) map[server.Id]*SearchResult
	Add(ctx context.Context, value string, valueId server.Id, valueVariant int)
	AddRaw(ctx context.Context, value string, valueId server.Id, valueVariant int)
	AddInTx(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx)
	AddRawInTx(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx)
	Remove(ctx context.Context, valueId server.Id)
	RemoveInTx(ctx context.Context, valueId server.Id, tx server.PgTx)

	// returns the records after the position, in (xid, update id) order, and
	// the next position (see SearchUpdatePosition)
	OrderedSearchRecordsAfter(ctx context.Context, position SearchUpdatePosition, limit int) ([]*SearchValueUpdate, SearchUpdatePosition)
	// the position to read the update log from after a load of the values that
	// starts once this returns
	CurrentSearchUpdatePosition(ctx context.Context) SearchUpdatePosition
	// returns the values of the value ids after the start, in value id order:
	// about limit of them, and always every variant of a value id
	OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) []*SearchValue
}

type SearchDb struct {
	realm          string
	searchType     SearchType
	minAliasLength int
}

func NewSearchDb(realm string, searchType SearchType) *SearchDb {
	return NewSearchDbWithMinAliasLength(realm, searchType, 1)
}

func NewSearchDbWithMinAliasLength(realm string, searchType SearchType, minAliasLength int) *SearchDb {
	return &SearchDb{
		realm:          realm,
		searchType:     searchType,
		minAliasLength: minAliasLength,
	}
}

func (self *SearchDb) Realm() string {
	return self.realm
}

func (self *SearchDb) SearchType() SearchType {
	return self.searchType
}

func (self *SearchDb) MinAliasLength() int {
	return self.minAliasLength
}

func (self *SearchDb) AnyAround(ctx context.Context, query string, distance int) bool {
	results := self.Around(ctx, query, distance)
	return 0 < len(results)
}

func (self *SearchDb) Around(ctx context.Context, query string, distance int, options ...any) []*SearchResult {
	results := self.AroundIds(ctx, query, distance, options...)
	return slices.Collect(maps.Values(results))
}

func (self *SearchDb) AroundRaw(ctx context.Context, query string, distance int, options ...any) []*SearchResult {
	results := self.AroundIdsRaw(ctx, query, distance, options...)
	return slices.Collect(maps.Values(results))
}

func (self *SearchDb) AroundIds(ctx context.Context, query string, distance int, options ...any) map[server.Id]*SearchResult {
	return self.AroundIdsRaw(ctx, NormalizeForSearch(query), distance, options)
}

func (self *SearchDb) AroundIdsRaw(ctx context.Context, query string, distance int, options ...any) map[server.Id]*SearchResult {
	stats := &SearchStats{}
	limit := &SearchLimit{}
	for _, option := range options {
		switch v := option.(type) {
		case *SearchStats:
			stats = v
		case *SearchLimit:
			limit = v
		}
	}

	sqlParts := []string{}
	// https://github.com/jackc/pgx/issues/387
	sqlArgs := server.PgNamedArgs{}

	maps.Copy(sqlArgs, map[string]any{
		"realm":    self.realm,
		"vlen":     len(query),
		"distance": distance,
	})

	// the logic in the dim filter requires at least one matching character between the strings
	// in the case of `len(query) <= distance` it may be the case that there are no matching characters
	// join in the set of values that could match with no matching characters,
	// which have len [0, vlen]
	if len(query) <= distance {
		sqlParts = append(
			sqlParts,
			`
			SELECT
				search_value.value_id,
				search_value.value_variant,
				search_value.alias,
				search_value.value,
				search_value_original.value
			FROM search_value
			INNER JOIN search_value search_value_original ON 
		        	search_value_original.realm = search_value.realm AND 
		        	search_value_original.value_id = search_value.value_id AND
		        	search_value_original.value_variant = search_value.value_variant AND
		        	search_value_original.alias = 0
			WHERE
				search_value.realm = @realm AND
				search_value.vlen BETWEEN 0 AND @vlen
			`,
		)
	}

	if 0 < len(query) {
		if 0 < len(sqlParts) {
			sqlParts = append(sqlParts, "\nUNION ALL\n")
		}

		projection := computeProjection(query)

		simMin := max(0, projection.vlen-distance)
		simMax := projection.vlen + distance

		maps.Copy(sqlArgs, map[string]any{
			"simMin": simMin,
			"simMax": simMax,
		})

		sqlParts = append(
			sqlParts,
			`
				SELECT
					search_sim_possible.value_id,
					search_sim_possible.value_variant,
					search_sim_possible.alias,
					search_value_alias.value AS alias_value,
					search_value_original.value
				FROM
				(
					SELECT
						value_id,
						value_variant,
						alias,
						SUM(sim) AS sim 
					FROM
					(
			`,
		)

		i := 0
		for dim, dlen := range projection.dims {
			id := func(name string) string {
				return fmt.Sprintf("dim_%d_%s", dim, name)
			}

			elenMin := max(0, projection.vlen+projection.dord+dlen-2*distance)
			elenMax := projection.vlen + projection.dord + dlen + 2*distance
			dordMin := max(0, projection.dord-distance)
			dordMax := projection.dord + distance
			vlenMin := max(0, projection.vlen-distance)
			vlenMax := projection.vlen + distance
			dlenMin := max(0, dlen-distance)
			dlenMax := dlen + distance

			if 0 < i {
				sqlParts = append(sqlParts, "\nUNION ALL\n")
			}
			sqlParts = append(
				sqlParts,
				`
					SELECT
						value_id,
						value_variant,
						alias,
						LEAST(dlen, @`+id("dlen")+`) AS sim
					FROM search_projection
					WHERE
						realm = @realm AND
						dim = @`+id("dim")+` AND
						elen BETWEEN @`+id("elenMin")+` AND @`+id("elenMax")+` AND
						dord BETWEEN @`+id("dordMin")+` AND @`+id("dordMax")+` AND
						vlen BETWEEN @`+id("vlenMin")+` AND @`+id("vlenMax")+` AND 
						dlen BETWEEN @`+id("dlenMin")+` AND @`+id("dlenMax"),
			)
			maps.Copy(sqlArgs, map[string]any{
				id("dlen"):    dlen,
				id("dim"):     dim,
				id("elenMin"): elenMin,
				id("elenMax"): elenMax,
				id("dordMin"): dordMin,
				id("dordMax"): dordMax,
				id("vlenMin"): vlenMin,
				id("vlenMax"): vlenMax,
				id("dlenMin"): dlenMin,
				id("dlenMax"): dlenMax,
			})
			i += 1
		}

		sqlParts = append(
			sqlParts,
			`
		    		) search_sim
		    		GROUP BY value_id, value_variant, alias
		    		HAVING SUM(sim) BETWEEN @simMin AND @simMax
		        ) search_sim_possible
		        INNER JOIN search_value search_value_alias ON
		        	search_value_alias.realm = @realm AND 
		        	search_value_alias.value_id = search_sim_possible.value_id AND
		        	search_value_alias.value_variant = search_sim_possible.value_variant AND
		        	search_value_alias.alias = search_sim_possible.alias AND
		        	ABS(LENGTH(search_value_alias.value) - search_sim_possible.sim) <= @distance
		        INNER JOIN search_value search_value_original ON 
		        	search_value_original.realm = @realm AND 
		        	search_value_original.value_id = search_sim_possible.value_id AND
		        	search_value_original.value_variant = search_sim_possible.value_variant AND
		        	search_value_original.alias = 0
	        `,
		)
	}

	matches := map[server.Id]*SearchResult{}

	server.Db(ctx, func(conn server.PgConn) {
		sql := strings.Join(sqlParts, " ")

		candidateCount := 0

		result, err := conn.Query(ctx, sql, sqlArgs)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				searchResult := &SearchResult{}

				server.Raise(result.Scan(
					&searchResult.ValueId,
					&searchResult.ValueVariant,
					&searchResult.Alias,
					&searchResult.AliasValue,
					&searchResult.Value,
				))

				// fmt.Printf("SEARCH FOUND: %s - %s\n", searchResult.Value, searchResult.AliasValue)

				minSearchResult, ok := matches[searchResult.ValueId]
				if ok && minSearchResult.ValueDistance == 0 {
					// already have a perfect match, no need to compute any more
					continue
				}

				candidateCount += 1

				searchResult.ValueDistance = EditDistance(query, searchResult.AliasValue)
				// fmt.Printf("SEARCH FOUND SET VALUE DISTANCE: %s - %s = %d\n", searchResult.Value, searchResult.AliasValue, searchResult.ValueDistance)

				if searchResult.ValueDistance <= distance {
					if !ok || searchResult.ValueDistance < minSearchResult.ValueDistance {
						matches[searchResult.ValueId] = searchResult
					}
				}
			}
		})

		stats.CandidateCount = candidateCount
	})

	if 0 < limit.MostLikely {
		matches = mostLikely(query, matches, limit.MostLikely)
	}

	return matches
}

func (self *SearchDb) Add(ctx context.Context, value string, valueId server.Id, valueVariant int) {
	server.Tx(ctx, func(tx server.PgTx) {
		self.AddInTx(ctx, value, valueId, valueVariant, tx)
	})
}

func (self *SearchDb) AddRaw(ctx context.Context, value string, valueId server.Id, valueVariant int) {
	server.Tx(ctx, func(tx server.PgTx) {
		self.AddRawInTx(ctx, value, valueId, valueVariant, tx)
	})
}

func (self *SearchDb) AddInTx(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx) {
	self.AddRawInTx(ctx, NormalizeForSearch(value), valueId, valueVariant, tx)
}

func (self *SearchDb) AddRawInTx(ctx context.Context, value string, valueId server.Id, valueVariant int, tx server.PgTx) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
    		DELETE FROM search_projection
    		WHERE
    			realm = $1 AND
    			value_id = $2 AND
    			value_variant = $3
		`,
		self.realm,
		valueId,
		valueVariant,
	))

	server.RaisePgResult(tx.Exec(
		ctx,
		`
    		DELETE FROM search_value
    		WHERE
    			realm = $1 AND
				value_id = $2 AND
				value_variant = $3
		`,
		self.realm,
		valueId,
		valueVariant,
	))

	server.BatchInTx(ctx, tx, func(batch server.PgBatch) {
		insertOne := func(value string, alias int) {
			batch.Queue(
				`
		    		INSERT INTO search_value
		    		(realm, value_id, value_variant, value, alias)
		    		VALUES
		    		($1, $2, $3, $4, $5)
	    		`,
				self.realm,
				valueId,
				valueVariant,
				value,
				alias,
			)

			projection := computeProjection(value)
			for dim, dlen := range projection.dims {
				elen := projection.vlen + projection.dord + dlen
				batch.Queue(
					`
			    		INSERT INTO search_projection
			    		(realm, dim, elen, dord, dlen, vlen, value_id, value_variant, alias)
			    		VALUES
			    		($1, $2, $3, $4, $5, $6, $7, $8, $9)
		    		`,
					self.realm,
					dim,
					elen,
					projection.dord,
					dlen,
					projection.vlen,
					valueId,
					valueVariant,
					alias,
				)
			}
		}

		for _, searchAlias := range GenerateAliases(value, self.searchType, self.minAliasLength) {
			insertOne(searchAlias.Value, searchAlias.Alias)
		}
	})

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM search_value_update
		WHERE
			realm = $1 AND
			value_id = $2 AND
			value_variant = $3
		`,
		self.realm,
		valueId,
		valueVariant,
	))

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO search_value_update
		(realm, value_id, value, value_variant)
		VALUES ($1, $2, $3, $4)
		`,
		self.realm,
		valueId,
		value,
		valueVariant,
	))
}

func (self *SearchDb) Remove(ctx context.Context, valueId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		self.RemoveInTx(ctx, valueId, tx)
	})
}

func (self *SearchDb) RemoveInTx(ctx context.Context, valueId server.Id, tx server.PgTx) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM search_projection
			WHERE
				realm = $1 AND
				value_id = $2
		`,
		self.realm,
		valueId,
	))

	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM search_value
			WHERE
				realm = $1 AND
				value_id = $2
		`,
		self.realm,
		valueId,
	))

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		DELETE FROM search_value_update
		WHERE
			realm = $1 AND
			value_id = $2
		`,
		self.realm,
		valueId,
	))

	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO search_value_update
		(realm, value_id, remove)
		VALUES ($1, $2, true)
		`,
		self.realm,
		valueId,
	))
}

// StoredSearchValuesInTx reads all stored `search_value` rows for the realm of `s`,
// as value id -> value variant -> alias -> alias value.
// Use with `SearchValuesUpToDate` to skip re-indexing values that have not changed,
// which avoids rewriting the `search_value` and `search_projection` rows for every value on every re-index.
func StoredSearchValuesInTx(ctx context.Context, s Search, tx server.PgTx) map[server.Id]map[int]map[int]string {
	storedValues := map[server.Id]map[int]map[int]string{}

	result, err := tx.Query(
		ctx,
		`
		SELECT
			value_id,
			value_variant,
			alias,
			value
		FROM search_value
		WHERE
			realm = $1
		`,
		s.Realm(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var valueId server.Id
			var valueVariant int
			var alias int
			var value string
			server.Raise(result.Scan(
				&valueId,
				&valueVariant,
				&alias,
				&value,
			))
			variantAliasValues, ok := storedValues[valueId]
			if !ok {
				variantAliasValues = map[int]map[int]string{}
				storedValues[valueId] = variantAliasValues
			}
			aliasValues, ok := variantAliasValues[valueVariant]
			if !ok {
				aliasValues = map[int]string{}
				variantAliasValues[valueVariant] = aliasValues
			}
			aliasValues[alias] = value
		}
	})

	return storedValues
}

// SearchValuesUpToDate returns whether the stored rows for a single value id exactly equal
// the rows that `AddInTx` would write for `values` (value variant -> value),
// with no missing or extra variants or aliases.
// `storedVariantAliasValues` is one entry of the result of `StoredSearchValuesInTx`.
// Alias generation is deterministic for the same value and search settings,
// and the `search_projection` rows are a pure function of the `search_value` rows,
// so equality of the stored (variant, alias, value) tuples means a remove and re-add
// would write back identical rows.
// Any difference compares as not up to date,
// including a changed alias set from changed search settings (e.g. min alias length).
func SearchValuesUpToDate(s Search, storedVariantAliasValues map[int]map[int]string, values map[int]string) bool {
	if len(storedVariantAliasValues) != len(values) {
		return false
	}
	for valueVariant, value := range values {
		aliasValues, ok := storedVariantAliasValues[valueVariant]
		if !ok {
			return false
		}
		searchAliases := GenerateAliases(NormalizeForSearch(value), s.SearchType(), s.MinAliasLength())
		// aliases are unique per variant, so equal counts plus per-alias equality is set equality
		if len(aliasValues) != len(searchAliases) {
			return false
		}
		for _, searchAlias := range searchAliases {
			if storedValue, ok := aliasValues[searchAlias.Alias]; !ok || storedValue != searchAlias.Value {
				return false
			}
		}
	}
	return true
}

// Reads, with one snapshot (a repeatable read transaction), the records of the
// position's in-progress transactions that have since finished, then up to
// limit records after the position, in (xid, update id) order, and returns
// them with the next position. A record is visible only once its transaction
// has committed, so every record returned is final. A transaction still in
// progress is never waited on: the next position lists it when it is below
// that position, and a later read takes its records once it finishes.
func (self *SearchDb) OrderedSearchRecordsAfter(ctx context.Context, position SearchUpdatePosition, limit int) (updates []*SearchValueUpdate, nextPosition SearchUpdatePosition) {
	server.Tx(ctx, func(tx server.PgTx) {
		updates = []*SearchValueUpdate{}
		nextPosition = SearchUpdatePosition{
			xid:      position.xid,
			updateId: position.updateId,
		}

		// the transactions in progress at the snapshot the reads below share
		var inProgressXidTexts []string
		server.Raise(tx.QueryRow(
			ctx,
			`SELECT ARRAY(SELECT pg_snapshot_xip(pg_current_snapshot())::text)`,
		).Scan(&inProgressXidTexts))

		// reads the records of the query in order; records after the position
		// advance it
		read := func(advance bool, sql string, args ...any) {
			result, err := tx.Query(ctx, sql, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var updateId int64
					var xidText string
					var valueId server.Id
					var valueVariant *int
					var value *string
					var remove bool
					server.Raise(result.Scan(
						&updateId,
						&xidText,
						&valueId,
						&valueVariant,
						&value,
						&remove,
					))
					xid, err := strconv.ParseUint(xidText, 10, 64)
					server.Raise(err)
					if advance {
						nextPosition.xid = xid
						nextPosition.updateId = updateId
					}

					if remove {
						update := &SearchValueUpdate{
							UpdateId: updateId,
							Remove:   true,
							SearchValue: SearchValue{
								ValueId: valueId,
							},
						}
						updates = append(updates, update)
					} else if valueVariant != nil && value != nil {
						update := &SearchValueUpdate{
							UpdateId: updateId,
							SearchValue: SearchValue{
								ValueId:      valueId,
								ValueVariant: *valueVariant,
								Value:        *value,
							},
						}
						updates = append(updates, update)
					} else {
						glog.Infof("[s][%s]update[%d] must have value variant and value. Malformed record, will skip.", valueId, updateId)
					}
				}
			})
		}

		if 0 < len(position.inProgressXids) {
			// a finished transaction's records are all visible at once, so
			// these are read whole, without the limit
			pendingXidTexts := []string{}
			for _, xid := range position.inProgressXids {
				pendingXidTexts = append(pendingXidTexts, strconv.FormatUint(xid, 10))
			}
			read(
				false,
				`
				SELECT
					update_id,
					xid::text,
					value_id,
					value_variant,
					value,
					remove
				FROM search_value_update
				WHERE
					realm = $1 AND
					xid = ANY($2::text[]::xid8[])
				ORDER BY xid, update_id
				`,
				self.realm,
				pendingXidTexts,
			)
		}

		read(
			true,
			`
			SELECT
				update_id,
				xid::text,
				value_id,
				value_variant,
				value,
				remove
			FROM search_value_update
			WHERE
				realm = $1 AND
				(xid, update_id) > ($2::text::xid8, $3)
			ORDER BY xid, update_id
			LIMIT $4
			`,
			self.realm,
			strconv.FormatUint(position.xid, 10),
			position.updateId,
			limit,
		)

		// a transaction in progress below the next position would commit
		// records behind it; the next read takes them once it finishes. One
		// listed before that has finished had its records read above.
		for _, xidText := range inProgressXidTexts {
			xid, err := strconv.ParseUint(xidText, 10, 64)
			server.Raise(err)
			if xid < nextPosition.xid {
				nextPosition.inProgressXids = append(nextPosition.inProgressXids, xid)
			}
		}
		slices.Sort(nextPosition.inProgressXids)
	})
	return
}

// Every transaction below the snapshot's xmin has finished, so a read that
// starts later sees all it wrote. The records of the others have their
// transaction's id, which is xmin or above, so they are after the position.
func (self *SearchDb) CurrentSearchUpdatePosition(ctx context.Context) (position SearchUpdatePosition) {
	server.Db(ctx, func(conn server.PgConn) {
		var xidText string
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT pg_snapshot_xmin(pg_current_snapshot())::text`,
		).Scan(&xidText))
		xid, err := strconv.ParseUint(xidText, 10, 64)
		server.Raise(err)
		position = SearchUpdatePosition{xid: xid}
	})
	return
}

func (self *SearchDb) OrderedSearchValues(ctx context.Context, startValueId server.Id, limit int) (values []*SearchValue) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT
				value_id,
		        value_variant,
		        value
			FROM search_value
			WHERE
				realm = $1 AND
				alias = 0 AND
				$2 < value_id
			ORDER BY value_id
			FETCH FIRST ($3::bigint) ROWS WITH TIES
			`,
			self.realm,
			startValueId,
			limit,
		)

		values = []*SearchValue{}

		server.WithPgResult(result, err, func() {
			for result.Next() {
				var value SearchValue
				server.Raise(result.Scan(
					&value.ValueId,
					&value.ValueVariant,
					&value.Value,
				))
				values = append(values, &value)
			}
		})
	})

	return
}

func mostLikely(query string, results map[server.Id]*SearchResult, n int) map[server.Id]*SearchResult {
	// most likely:
	// - distance
	// - number of consecutive letters that match from first
	// all exact matches are included regardless of n

	if len(results) <= n {
		return results
	}

	consec := func(s string) int {
		i := 0
		n := min(len(s), len(query))
		for i < n && query[i] == s[i] {
			i += 1
		}
		return i
	}

	orderedResults := slices.Collect(maps.Values(results))
	slices.SortFunc(orderedResults, func(a *SearchResult, b *SearchResult) int {
		if d := a.ValueDistance - b.ValueDistance; d != 0 {
			return d
		}
		if d := consec(a.AliasValue) - consec(b.AliasValue); d != 0 {
			return d
		}
		return a.ValueId.Cmp(b.ValueId)
	})

	i := 0
	for _, r := range orderedResults {
		if 0 < r.ValueDistance {
			break
		}
		if consec(r.AliasValue) < len(query) {
			break
		}
		i += 1
	}
	n = max(n, i)

	mostLikelyResults := map[server.Id]*SearchResult{}
	for _, r := range orderedResults[:n] {
		mostLikelyResults[r.ValueId] = r
	}

	return mostLikelyResults
}
