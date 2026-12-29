// The post-quantum half of a client key publication (H6, first step).
//
// A client may publish a post-quantum identity key beside its Ed25519 key
// (`protocol.ClientKey.post_quantum_key`). The platform checks that both keys
// signed the binding statement for this client id, then keeps the key's hash
// with the Ed25519 key it came with (model/network_client_post_quantum_key_model.go),
// and `GET /key/<client_id>` serves the hash while that Ed25519 key is current.
//
// The post-quantum half never changes what happens to the Ed25519 key: a key
// that does not verify, or a store that fails, is counted, and the Ed25519 key
// is kept exactly as before. Until a client publishes the field, nothing here
// changes for anyone, and the counters show how many still publish Ed25519
// alone.
//
// A publication without a post-quantum key removes the one listed before, so a
// client that goes back to an older release is never listed with a key it can
// no longer prove.
package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	// no post-quantum key
	clientPostQuantumKeyLabelNone = "none"
	// a kind this build does not know
	clientPostQuantumKeyLabelOther = "other"

	// a key was published and is listed now
	clientPostQuantumKeyResultStored = "stored"
	// no key was published, and none was listed
	clientPostQuantumKeyResultAbsent = "absent"
	// no key was published, and the one listed before was removed
	clientPostQuantumKeyResultRemoved = "removed"
	// a key was published and did not verify; none is listed now
	clientPostQuantumKeyResultRefused = "refused"
	// the store failed; what is listed is unknown
	clientPostQuantumKeyResultError = "error"

	// the looked-up client has no Ed25519 key either
	clientPostQuantumKeyLookupNoKey = "no_key"
	// a listed key belongs to an Ed25519 key that is no longer current
	clientPostQuantumKeyLookupStale = "stale"
	// the listed key could not be read
	clientPostQuantumKeyLookupError = "error"
)

var clientPostQuantumKeyPublicationsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "urnetwork_client_key_post_quantum_publications_total",
		Help: "Client key publications by the post-quantum key published beside the Ed25519 key (post_quantum: none, ml-dsa-87, other) and result: stored (listed now), absent (none published, none listed), removed (none published, the one listed before removed), refused (published but its binding did not verify; none listed now), error (the store failed). The Ed25519 key is kept as before in every case",
	},
	[]string{"post_quantum", "result"},
)

var clientPostQuantumKeyLookupsCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "urnetwork_client_key_post_quantum_lookups_total",
		Help: "Answers of GET /key/<client_id> by the looked-up client's post-quantum key: ml-dsa-87 (served), none (the client publishes Ed25519 alone), stale (listed with an Ed25519 key that is no longer current; not served), no_key (no Ed25519 key either), error (could not be read; not served)",
	},
	[]string{"post_quantum"},
)

func init() {
	prometheus.MustRegister(clientPostQuantumKeyPublicationsCounter, clientPostQuantumKeyLookupsCounter)
}

// What one publication asks the platform to list.
type clientPostQuantumKeyPublication struct {
	// true when record is to be listed; otherwise any listed key is removed
	store  bool
	record model.ClientPostQuantumKeyRecord
	// none, the kind's name, or other
	label string
	// why a published key was refused, nil when none was
	refusal error
}

// Decides what one ClientKey publication lists, without any store. A key is
// listed only when both of its binding signatures verify for this client id
// and the Ed25519 key published with it.
func newClientPostQuantumKeyPublication(clientId server.Id, clientKey *protocol.ClientKey) clientPostQuantumKeyPublication {
	postQuantumKey := clientKey.GetPostQuantumKey()
	if postQuantumKey == nil {
		return clientPostQuantumKeyPublication{label: clientPostQuantumKeyLabelNone}
	}
	label := protocol.ClientPostQuantumKeyKindName(postQuantumKey.Kind)
	if label == "" {
		label = clientPostQuantumKeyLabelOther
	}
	if len(clientKey.PublicKey) != ed25519.PublicKeySize {
		// a clear, or a malformed Ed25519 key: nothing to bind to
		return clientPostQuantumKeyPublication{label: label, refusal: errors.New("no Ed25519 key to bind the post-quantum key to")}
	}
	if err := protocol.VerifyClientPostQuantumKey([16]byte(clientId), clientKey.PublicKey, postQuantumKey); err != nil {
		return clientPostQuantumKeyPublication{label: label, refusal: err}
	}
	hash, err := protocol.ClientPostQuantumKeyHash(postQuantumKey.Kind, postQuantumKey.PublicKey)
	if err != nil {
		return clientPostQuantumKeyPublication{label: label, refusal: err}
	}
	return clientPostQuantumKeyPublication{
		store: true,
		record: model.ClientPostQuantumKeyRecord{
			Ed25519PublicKey: [32]byte(clientKey.PublicKey),
			Kind:             postQuantumKey.Kind,
			Hash:             hash,
		},
		label: label,
	}
}

// Lists or removes the post-quantum key of a publication whose Ed25519 key the
// platform has already accepted. It never fails the publication: every outcome
// is counted, and a refusal is logged at V(1).
func publishClientPostQuantumKey(ctx context.Context, clientId server.Id, clientKey *protocol.ClientKey) {
	publication := newClientPostQuantumKeyPublication(clientId, clientKey)
	var result string
	if publication.store {
		if err := model.SetClientPostQuantumKey(ctx, clientId, publication.record); err != nil {
			result = clientPostQuantumKeyResultError
		} else {
			result = clientPostQuantumKeyResultStored
		}
	} else {
		removed, err := model.RemoveClientPostQuantumKey(ctx, clientId)
		switch {
		case err != nil:
			result = clientPostQuantumKeyResultError
		case publication.refusal != nil:
			result = clientPostQuantumKeyResultRefused
		case removed:
			result = clientPostQuantumKeyResultRemoved
		default:
			result = clientPostQuantumKeyResultAbsent
		}
	}
	clientPostQuantumKeyPublicationsCounter.WithLabelValues(publication.label, result).Inc()
	if publication.refusal != nil && glog.V(1) {
		glog.Infof("[ckey]%s post-quantum key refused: %s\n", clientId, publication.refusal)
	}
}

// The post-quantum key in a key lookup answer.
type GetClientPostQuantumKeyResult struct {
	// the kind's name, "ml-dsa-87"
	Kind string `json:"kind"`
	// protocol.ClientPostQuantumKeyHash of the key, 32 bytes
	Hash []byte `json:"hash"`
}

// The answer for a record, given the client's current Ed25519 key, and its
// counter label. A record is served only with the Ed25519 key it was published
// with.
func clientPostQuantumKeyAnswer(
	record model.ClientPostQuantumKeyRecord,
	found bool,
	ed25519PublicKey []byte,
) (*GetClientPostQuantumKeyResult, string) {
	if len(ed25519PublicKey) == 0 {
		return nil, clientPostQuantumKeyLookupNoKey
	}
	if !found {
		return nil, clientPostQuantumKeyLabelNone
	}
	name := protocol.ClientPostQuantumKeyKindName(record.Kind)
	if name == "" {
		// the model reads only kinds this build names
		return nil, clientPostQuantumKeyLookupError
	}
	if !bytes.Equal(record.Ed25519PublicKey[:], ed25519PublicKey) {
		return nil, clientPostQuantumKeyLookupStale
	}
	return &GetClientPostQuantumKeyResult{
		Kind: name,
		Hash: bytes.Clone(record.Hash[:]),
	}, name
}

// Reads and counts the post-quantum key for a key lookup answer. A read that
// fails leaves the key out of the answer; the Ed25519 answer stays as it was.
func lookupClientPostQuantumKey(ctx context.Context, clientId server.Id, ed25519PublicKey []byte) *GetClientPostQuantumKeyResult {
	var answer *GetClientPostQuantumKeyResult
	var label string
	if len(ed25519PublicKey) == 0 {
		// nothing can be bound to no key, so there is nothing to read
		answer, label = clientPostQuantumKeyAnswer(model.ClientPostQuantumKeyRecord{}, false, ed25519PublicKey)
	} else if record, found, err := model.GetClientPostQuantumKey(ctx, clientId); err != nil {
		label = clientPostQuantumKeyLookupError
	} else {
		answer, label = clientPostQuantumKeyAnswer(record, found, ed25519PublicKey)
	}
	clientPostQuantumKeyLookupsCounter.WithLabelValues(label).Inc()
	return answer
}
