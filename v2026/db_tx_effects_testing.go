package server

// What a server-owned transaction has registered so far for its commit: its
// post keys, in the order the posts will run, and its commit counts by
// counter. A raw transaction or savepoint registers nothing and returns nil.
// For tests that compare two ways of doing the same work.
func Testing_TxEffects(tx PgTx) (postKeys []string, counts map[*TxCommitCounter]uint64) {
	owner, ok := tx.(*postCommitPgTx)
	if !ok || owner == nil {
		return nil, nil
	}
	postKeys = make([]string, len(owner.posts))
	for key, index := range owner.postKeyIndexes {
		postKeys[index] = key
	}
	counts = map[*TxCommitCounter]uint64{}
	if observations := owner.commitObservations; observations != nil {
		for i := 0; i < observations.length; i++ {
			counts[observations.counts[i].counter] += observations.counts[i].delta
		}
	}
	return postKeys, counts
}
