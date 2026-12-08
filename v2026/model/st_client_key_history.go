// Signed client-key transitions are committed before Redis projection or
// public publication. The current head and every exact signed generation
// survive process crashes, policy changes and client reaping. Each policy has
// its own contiguous generations. Functions are safe concurrently.
package model

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/jackc/pgx/v5"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/startifact"
)

const (
	MaxStClientKeyHistoryRegistrations = uint64(1024)
	MaxStClientKeyHistoryBytes         = uint64(8 * 1024 * 1024)
)

// The refusals of a registration its callers count apart (the controller's
// client-key failure classes). Each is wrapped with the refusal's detail.
var (
	// The client is not active: removed, or retired, before its registration
	// committed. A removed client has nothing to register. Raised with the
	// missing row (pgx.ErrNoRows) it was read as before.
	ErrStClientKeyClientInactive = errors.New("client-key registration names no active client")
	// The stored history cannot be extended by this registration.
	ErrStClientKeyHistoryConflict = errors.New("client-key registration conflicts with its stored history")
	// The registration's operator boundary precedes the current head's: its
	// authority read lagged the one that registered the head.
	ErrStClientKeyBoundaryRollback = errors.New("client-key registration rolls back its effective boundary")
	// The client has registered its lifetime's generations.
	ErrStClientKeyHistoryBound = errors.New("client-key generation history has reached its finite lifetime bound")
)

// Both canonical layers are retained before any public write. The outer hash
// names the existing evidence endpoint; the inner hash names key continuity.
type StClientKeyHistoryRecord struct {
	Registration      protocol.ClientKeyRegistration
	RegistrationBytes []byte
	EvidenceHash      string
	EvidenceBytes     []byte
}

// Typed mutation inputs come only from authenticated client control and the
// controller's real pinned operator observation. Signers are local owners.
type StClientKeyRegistrationInput struct {
	Domain       protocol.ClientKeyHistoryDomain
	DeploymentID string
	ClientID     server.Id
	PublicKey    []byte
	Boundary     protocol.ClientKeyEffectiveBoundary
	RootKey      *ecdsa.PrivateKey
	ArtifactKey  *ecdsa.PrivateKey
	CreatedAt    time.Time
}

// Private key ownership is copied before the first DB callback. A malformed
// or mismatched public half must fail rather than being silently reconstructed.
func ownStClientKeySigner(key *ecdsa.PrivateKey) (*ecdsa.PrivateKey, error) {
	if key == nil || key.D == nil || key.Curve != crypto.S256() || key.X == nil || key.Y == nil || key.D.Sign() <= 0 || key.D.Cmp(crypto.S256().Params().N) >= 0 || !crypto.S256().IsOnCurve(key.X, key.Y) {
		return nil, errors.New("client-key private signing owner is malformed")
	}
	owned, err := crypto.ToECDSA(crypto.FromECDSA(key))
	if err != nil || owned.X.Cmp(key.X) != 0 || owned.Y.Cmp(key.Y) != 0 {
		return nil, errors.Join(errors.New("client-key private and public signing identities differ"), err)
	}
	return owned, nil
}

// Refuses row tamper and mismatched wrappers before returning a usable record.
// The signed registration bytes are the evidence wrapper's exact payload, so a
// row's registration_hash names them and readers never need a second copy.
// A row whose exact bytes decoded before answers from the checked records
// (st_client_key_record_cache.go) with the same record.
func decodeStClientKeyHistoryRecord(registrationHash, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error) {
	return stClientKeyRecords.decodeRecord(registrationHash, evidenceBytes, evidenceHash)
}

// The full decode of decodeStClientKeyHistoryRecord, a pure function of its
// inputs.
func decodeStClientKeyHistoryRecordBytes(registrationHash, evidenceBytes []byte, evidenceHash string) (StClientKeyHistoryRecord, error) {
	if len(evidenceBytes) == 0 || len(evidenceBytes) > startifact.MaxClientKeyEvidenceBytes {
		return StClientKeyHistoryRecord{}, errors.New("stored client-key registration byte identity differs")
	}
	var envelope startifact.EvidenceEnvelope
	if err := json.Unmarshal(evidenceBytes, &envelope); err != nil {
		return StClientKeyHistoryRecord{}, err
	}
	registrationBytes := []byte(envelope.Payload)
	registration, err := protocol.DecodeClientKeyRegistration(registrationBytes)
	if err != nil {
		return StClientKeyHistoryRecord{}, err
	}
	contentHash := sha256.Sum256(registrationBytes)
	if !bytes.Equal(contentHash[:], registrationHash) {
		return StClientKeyHistoryRecord{}, errors.New("stored client-key registration byte identity differs")
	}
	canonical, err := startifact.EvidenceBytes(&envelope)
	if err != nil || !bytes.Equal(canonical, evidenceBytes) || envelope.Kind != startifact.ClientKeyRegistrationEvidenceKind || envelope.ContentHash != evidenceHash || envelope.RunID != "" || envelope.ChainID != registration.Domain.ChainID || envelope.Netuid != registration.Domain.Netuid || envelope.GenesisHash != fmt.Sprintf("0x%x", registration.Domain.GenesisHash) || sha256.Sum256([]byte(envelope.DeploymentID)) != registration.Domain.DeploymentIDHash {
		return StClientKeyHistoryRecord{}, errors.Join(errors.New("stored client-key evidence wrapper differs from its signed registration"), err)
	}
	return StClientKeyHistoryRecord{Registration: registration, RegistrationBytes: bytes.Clone(registrationBytes), EvidenceHash: evidenceHash, EvidenceBytes: bytes.Clone(evidenceBytes)}, nil
}

// Fixed per-record control storage counted by LoadStClientKeyHistory.
func stClientKeyHistoryControlBytes() int64 {
	return int64(reflect.TypeFor[StClientKeyHistoryRecord]().Size() + reflect.TypeFor[startifact.EvidenceEnvelope]().Size() + reflect.TypeFor[protocol.ClientKeyRegistration]().Size() + 256)
}

// The allowance LoadStClientKeyHistory admits for one decoded generation: row
// bytes, decoded/canonical copies, owned return buffers and fixed control
// storage, including the registration copy its evidence payload carries.
func stClientKeyHistoryRecordAllowanceBytes(record *StClientKeyHistoryRecord, registrationHash []byte, controlBytes int64) int64 {
	return 6*int64(len(record.RegistrationBytes)) + 6*int64(len(record.EvidenceBytes)) + 2*int64(len(record.EvidenceHash)) + int64(len(registrationHash)) + controlBytes
}

// Exact retries reuse the original signed record, including creation metadata.
// Only pure encoding/signing happens inside the DB transaction; external blob
// callbacks and Redis projection cannot retain a row lock through their exit.
func StoreStClientKeyRegistration(ctx context.Context, input StClientKeyRegistrationInput) (*StClientKeyHistoryRecord, error) {
	result, _, err := StoreStClientKeyRegistrationReportingRetry(ctx, input)
	return result, err
}

// StoreStClientKeyRegistration, also reporting an exact retry: unchanged is
// true when the client's current generation already registered this key and
// was returned as it is. That generation's evidence went to public storage
// when it was created, so it is almost always stored already.
func StoreStClientKeyRegistrationReportingRetry(ctx context.Context, input StClientKeyRegistrationInput) (result *StClientKeyHistoryRecord, unchanged bool, resultErr error) {
	if ctx == nil || input.ClientID == (server.Id{}) || len(input.PublicKey) != 0 && len(input.PublicKey) != 32 || input.CreatedAt.IsZero() || input.RootKey == nil || input.ArtifactKey == nil {
		return nil, false, errors.New("client-key registration mutation owner is incomplete")
	}
	if err := errors.Join(ctx.Err(), input.Domain.Validate(), input.Boundary.Validate()); err != nil {
		return nil, false, err
	}
	if sha256.Sum256([]byte(input.DeploymentID)) != input.Domain.DeploymentIDHash {
		return nil, false, errors.New("client-key registration deployment differs from its namespace")
	}
	input.PublicKey = bytes.Clone(input.PublicKey)
	rootKey, err := ownStClientKeySigner(input.RootKey)
	if err != nil {
		return nil, false, err
	}
	artifactKey, err := ownStClientKeySigner(input.ArtifactKey)
	if err != nil {
		return nil, false, err
	}
	domainHash, err := input.Domain.Digest()
	if err != nil {
		return nil, false, err
	}
	var publicKey [32]byte
	copy(publicKey[:], input.PublicKey)
	if len(input.PublicKey) != 0 && publicKey == ([32]byte{}) {
		return nil, false, errors.New("client-key registration cannot publish the zero key")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok {
				resultErr = errors.Join(resultErr, err)
			} else {
				panic(recovered)
			}
		}
		resultErr = errors.Join(resultErr, ctx.Err())
		if resultErr != nil {
			result, unchanged = nil, false
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		result, unchanged = nil, false
		// The client's custody lock serializes first insertion, rotations and
		// work owner retention. The client row's lock only keeps the client
		// active until commit: deactivation and the DELETE whose trigger
		// retires this head take FOR UPDATE and wait, while contract creations
		// sharing the row do not.
		lockClientKeyCustodyInTx(ctx, tx, [16]byte(input.ClientID))
		var networkID server.Id
		clientErr := tx.QueryRow(ctx, `SELECT network_id FROM network_client WHERE client_id = $1 AND active = true FOR KEY SHARE`, input.ClientID).Scan(&networkID)
		if errors.Is(clientErr, pgx.ErrNoRows) {
			// still the missing row its callers have read it as
			server.Raise(fmt.Errorf("%w: %w", ErrStClientKeyClientInactive, clientErr))
		}
		server.Raise(clientErr)
		var priorRegistration *protocol.ClientKeyRegistration
		var storedDomain, registrationHash, evidenceBytes []byte
		var storedNetworkID server.Id
		var generation int64
		var retired bool
		var evidenceHash string
		err := tx.QueryRow(ctx, `
			SELECT h.domain_hash, h.network_id, h.generation, h.retired,
				r.registration_hash, r.evidence, r.evidence_hash
			FROM st_client_key_head h
			JOIN st_client_key_history r ON r.client_id = h.client_id AND r.domain_hash = h.domain_hash AND r.generation = h.generation
			WHERE h.client_id = $1 AND h.is_current FOR UPDATE OF h
		`, input.ClientID).Scan(&storedDomain, &storedNetworkID, &generation, &retired, &registrationHash, &evidenceBytes, &evidenceHash)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			server.Raise(err)
		}
		if err == nil {
			if retired || storedNetworkID != networkID || generation <= 0 {
				server.Raise(fmt.Errorf("%w: it cannot replace a retired or different-network head", ErrStClientKeyHistoryConflict))
			}
			prior, err := decodeStClientKeyHistoryRecord(registrationHash, evidenceBytes, evidenceHash)
			server.Raise(err)
			priorDomainHash, err := prior.Registration.Domain.Digest()
			server.Raise(err)
			if !bytes.Equal(storedDomain, priorDomainHash[:]) || prior.Registration.ClientID != [16]byte(input.ClientID) || prior.Registration.NetworkID != [16]byte(networkID) || prior.Registration.Generation != uint64(generation) {
				server.Raise(fmt.Errorf("%w: its head differs from its signed row", ErrStClientKeyHistoryConflict))
			}
			if prior.Registration.Domain == input.Domain {
				if prior.Registration.Present == (len(input.PublicKey) != 0) && prior.Registration.PublicKey == publicKey {
					result, unchanged = &prior, true
					return
				}
				priorRegistration = &prior.Registration
			} else {
				// Policy is the only mutable namespace component. The controller
				// already authenticated that policy at this finalized boundary.
				previousDomain := prior.Registration.Domain
				previousDomain.PolicyHash = input.Domain.PolicyHash
				if previousDomain != input.Domain || input.Boundary.Block <= prior.Registration.EffectiveBoundary.Block || input.Boundary.Epoch < prior.Registration.EffectiveBoundary.Epoch {
					server.Raise(fmt.Errorf("%w: its policy transition changes deployment identity or does not advance its boundary", ErrStClientKeyHistoryConflict))
				}
				var seenDomain bool
				server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM st_client_key_head WHERE client_id = $1 AND domain_hash = $2)`, input.ClientID, domainHash[:]).Scan(&seenDomain))
				if seenDomain {
					server.Raise(fmt.Errorf("%w: its policy transition cannot reactivate an archived domain", ErrStClientKeyHistoryConflict))
				}
				server.RaisePgResult(tx.Exec(ctx, `UPDATE st_client_key_head SET is_current = false WHERE client_id = $1 AND is_current`, input.ClientID))
				generation = 0
			}
		}
		var lifetimeCount int64
		server.Raise(tx.QueryRow(ctx, `SELECT COUNT(*) FROM st_client_key_history WHERE client_id = $1`, input.ClientID).Scan(&lifetimeCount))
		if generation == 0 && errors.Is(err, pgx.ErrNoRows) && lifetimeCount != 0 {
			server.Raise(fmt.Errorf("%w: it has archived history but no current head", ErrStClientKeyHistoryConflict))
		}
		if lifetimeCount >= int64(MaxStClientKeyHistoryRegistrations) || generation >= int64(MaxStClientKeyHistoryRegistrations) || generation == math.MaxInt64 {
			server.Raise(ErrStClientKeyHistoryBound)
		}
		if priorRegistration != nil {
			// Follows' boundary rule, read first so a lagging authority read is
			// told apart from the other refusals it makes
			priorBoundary := priorRegistration.EffectiveBoundary
			if input.Boundary.Epoch < priorBoundary.Epoch || input.Boundary.Block < priorBoundary.Block || input.Boundary.Block == priorBoundary.Block && input.Boundary != priorBoundary {
				server.Raise(ErrStClientKeyBoundaryRollback)
			}
		}
		registration := protocol.ClientKeyRegistration{Domain: input.Domain, ClientID: [16]byte(input.ClientID), NetworkID: [16]byte(networkID), Generation: uint64(generation + 1), Present: len(input.PublicKey) != 0, PublicKey: publicKey, EffectiveBoundary: input.Boundary}
		if priorRegistration != nil {
			registration.PreviousHash, err = priorRegistration.ContentHash()
			server.Raise(err)
		}
		server.Raise(protocol.SignClientKeyRegistration(&registration, rootKey))
		if err := registration.Follows(priorRegistration); err != nil {
			server.Raise(fmt.Errorf("%w: %w", ErrStClientKeyHistoryConflict, err))
		}
		registrationBytes, err := registration.Bytes()
		server.Raise(err)
		contentHash := sha256.Sum256(registrationBytes)
		evidenceBytes, evidenceHash, err = startifact.SealClientKeyRegistrationEvidence(input.DeploymentID, registration, artifactKey, input.CreatedAt)
		server.Raise(err)
		// The registration is the evidence's exact payload and readers derive
		// it from there, so the row keeps only its hash, not a second copy.
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO st_client_key_history (client_id, generation, domain_hash, registration_hash, evidence_hash, evidence)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, input.ClientID, generation+1, domainHash[:], contentHash[:], evidenceHash, evidenceBytes))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO st_client_key_head (client_id, domain_hash, network_id, generation, retired)
			VALUES ($1, $2, $3, $4, false)
			ON CONFLICT (client_id, domain_hash) DO UPDATE SET generation = EXCLUDED.generation
		`, input.ClientID, domainHash[:], networkID, generation+1))
		result = &StClientKeyHistoryRecord{Registration: registration, RegistrationBytes: registrationBytes, EvidenceHash: evidenceHash, EvidenceBytes: evidenceBytes}
	}, server.TxReadCommitted)
	if result == nil {
		return nil, false, errors.New("client-key registration transaction lost its completion result")
	}
	return result, unchanged, ctx.Err()
}

// Reads the exact requested policy segment from one repeatable-read snapshot.
// Archived segments remain readable while the client is active; count/byte
// admission never truncates an overlong or missing signed generation sequence.
func LoadStClientKeyHistory(ctx context.Context, domain protocol.ClientKeyHistoryDomain, clientID server.Id, maximumRegistrations, maximumBytes uint64) (result []StClientKeyHistoryRecord, resultErr error) {
	if ctx == nil || clientID == (server.Id{}) || maximumRegistrations == 0 || maximumRegistrations > MaxStClientKeyHistoryRegistrations || maximumBytes == 0 || maximumBytes > MaxStClientKeyHistoryBytes {
		return nil, errors.New("client-key history lookup or finite bounds are invalid")
	}
	domainHash, err := domain.Digest()
	if err != nil {
		return nil, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok {
				resultErr = errors.Join(resultErr, err)
			} else {
				panic(recovered)
			}
		}
		resultErr = errors.Join(resultErr, ctx.Err())
		if resultErr != nil {
			result = nil
		}
	}()
	server.Tx(ctx, func(tx server.PgTx) {
		var generation int64
		var retired bool
		var networkID server.Id
		var storedDomain []byte
		server.Raise(tx.QueryRow(ctx, `
			SELECT h.generation, h.retired, h.domain_hash, h.network_id
			FROM st_client_key_head h JOIN network_client n ON n.client_id = h.client_id AND n.network_id = h.network_id AND n.active = true
			WHERE h.client_id = $1 AND h.domain_hash = $2
		`, clientID, domainHash[:]).Scan(&generation, &retired, &storedDomain, &networkID))
		if retired || generation <= 0 || uint64(generation) > maximumRegistrations || !bytes.Equal(storedDomain, domainHash[:]) {
			server.Raise(errors.New("client-key history head is retired, wrong-domain or exceeds its finite census"))
		}
		var count, first, last, storedBytes int64
		// Cover row bytes, decoded/canonical copies, owned return buffers and
		// per-record fixed control storage before the proportional SELECT. The
		// registration copy each evidence payload carries is known only once it
		// decodes, so the census is a lower bound and every decoded row then
		// counts against the exact allowance.
		controlBytes := stClientKeyHistoryControlBytes()
		server.Raise(tx.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(MIN(generation), 0), COALESCE(MAX(generation), 0),
				COALESCE(SUM(6 * octet_length(evidence) + 2 * octet_length(evidence_hash) + octet_length(registration_hash) + $2), 0)::bigint
			FROM st_client_key_history WHERE client_id = $1 AND domain_hash = $3
		`, clientID, controlBytes, domainHash[:]).Scan(&count, &first, &last, &storedBytes))
		if count != generation || first != 1 || last != generation || storedBytes <= 0 || uint64(storedBytes) > maximumBytes {
			server.Raise(errors.New("client-key history census, continuity or bytes exceed the independent allowance"))
		}
		rows, err := tx.Query(ctx, `
			SELECT generation, domain_hash, registration_hash, evidence_hash, evidence
			FROM st_client_key_history WHERE client_id = $1 AND domain_hash = $3 ORDER BY generation ASC LIMIT $2
		`, clientID, generation+1, domainHash[:])
		server.Raise(err)
		defer rows.Close()
		result = make([]StClientKeyHistoryRecord, 0, int(generation))
		var prior *protocol.ClientKeyRegistration
		var allowanceBytes int64
		for rows.Next() {
			if int64(len(result)) >= generation {
				server.Raise(errors.New("client-key history returned extra generations"))
			}
			var rowGeneration int64
			var registrationHash, evidenceBytes, rowDomain []byte
			var evidenceHash string
			server.Raise(rows.Scan(&rowGeneration, &rowDomain, &registrationHash, &evidenceHash, &evidenceBytes))
			record, err := decodeStClientKeyHistoryRecord(registrationHash, evidenceBytes, evidenceHash)
			server.Raise(err)
			allowanceBytes += stClientKeyHistoryRecordAllowanceBytes(&record, registrationHash, controlBytes)
			if uint64(allowanceBytes) > maximumBytes {
				server.Raise(errors.New("client-key history census, continuity or bytes exceed the independent allowance"))
			}
			if rowGeneration != int64(len(result))+1 || !bytes.Equal(rowDomain, domainHash[:]) || record.Registration.Generation != uint64(rowGeneration) || record.Registration.Domain != domain || record.Registration.ClientID != [16]byte(clientID) || record.Registration.NetworkID != [16]byte(networkID) {
				server.Raise(errors.New("client-key history row differs from its exact signed census"))
			}
			server.Raise(record.Registration.Follows(prior))
			result = append(result, record)
			prior = &result[len(result)-1].Registration
		}
		server.Raise(rows.Err())
		if int64(len(result)) != generation {
			server.Raise(errors.New("client-key history returned an incomplete generation census"))
		}
	}, pgx.ReadOnly)
	if len(result) == 0 {
		return nil, errors.New("client-key history lookup lost its complete result")
	}
	return result, ctx.Err()
}

// Current unsigned API callers may use Redis only for clients with no signed
// history. A retired/tombstoned history is authoritative absence, not fallback.
type stClientKeyCurrentProjection struct {
	found, retired, clientExists bool
	networkID                    server.Id
	generation                   int64
	registrationHash             []byte
	evidenceBytes                []byte
	domainHash                   []byte
	evidenceHash                 string
}

// Verification uses owned Scan results after the database connection has been
// released. Neither signature verification nor a legacy Redis lookup needs to
// retain a scarce PostgreSQL connection.
func (p *stClientKeyCurrentProjection) publicKey(clientID server.Id) ([]byte, error) {
	if !p.found || p.retired || !p.clientExists {
		return nil, nil
	}
	record, err := decodeStClientKeyHistoryRecord(p.registrationHash, p.evidenceBytes, p.evidenceHash)
	if err != nil {
		return nil, err
	}
	wantedDomain, err := record.Registration.Domain.Digest()
	if err != nil {
		return nil, err
	}
	if record.Registration.ClientID != [16]byte(clientID) || record.Registration.NetworkID != [16]byte(p.networkID) || p.generation <= 0 || record.Registration.Generation != uint64(p.generation) || !bytes.Equal(p.domainHash, wantedDomain[:]) {
		return nil, errors.New("client-key current projection differs from the signed head")
	}
	if record.Registration.Present {
		return bytes.Clone(record.Registration.PublicKey[:]), nil
	}
	return nil, nil
}

func stClientKeyCurrent(ctx context.Context, clientID server.Id) (publicKey []byte, found bool, resultErr error) {
	if ctx == nil || clientID == (server.Id{}) {
		return nil, false, errors.New("client-key current lookup identity is invalid")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok {
				resultErr = errors.Join(resultErr, err)
			} else {
				panic(recovered)
			}
		}
		resultErr = errors.Join(resultErr, ctx.Err())
		if resultErr != nil {
			publicKey, found = nil, false
		}
	}()
	var projection stClientKeyCurrentProjection
	server.Db(ctx, func(conn server.PgConn) {
		err := conn.QueryRow(ctx, `
			SELECT h.retired, EXISTS (SELECT 1 FROM network_client n WHERE n.client_id = h.client_id AND n.network_id = h.network_id AND n.active = true),
				h.network_id, h.generation, h.domain_hash, r.registration_hash, r.evidence, r.evidence_hash
			FROM st_client_key_head h JOIN st_client_key_history r ON r.client_id = h.client_id AND r.domain_hash = h.domain_hash AND r.generation = h.generation
			WHERE h.client_id = $1 AND h.is_current
		`, clientID).Scan(&projection.retired, &projection.clientExists, &projection.networkID, &projection.generation, &projection.domainHash, &projection.registrationHash, &projection.evidenceBytes, &projection.evidenceHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		projection.found = true
	})
	publicKey, resultErr = projection.publicKey(clientID)
	return publicKey, projection.found, resultErr
}

// Non-authenticated deletion paths retire current access without inventing a
// signed historical tombstone. The immutable positive statements remain intact.
func retireStClientKeyHistory(ctx context.Context, clientID server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE st_client_key_head SET retired = true WHERE client_id = $1`, clientID))
	}, server.TxReadCommitted)
}

// Epoch-close's existing batched Redis reader must not keep using stale keys
// after a signed rotation or reaping. Bounded SQL batches override only known
// history clients; a tombstone deletes the legacy projection from the result.
func overlayStClientKeyCurrent(ctx context.Context, clientIDs []server.Id, publicKeyKVs map[server.Id][32]byte) {
	for chunk := range slices.Chunk(clientIDs, 100) {
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, `
				SELECT h.client_id, h.retired,
					EXISTS (SELECT 1 FROM network_client n WHERE n.client_id = h.client_id AND n.network_id = h.network_id AND n.active = true),
					h.network_id, h.generation, h.domain_hash, r.registration_hash, r.evidence, r.evidence_hash
				FROM st_client_key_head h JOIN st_client_key_history r ON r.client_id = h.client_id AND r.domain_hash = h.domain_hash AND r.generation = h.generation
				WHERE h.client_id = ANY($1::uuid[]) AND h.is_current LIMIT 101
			`, idStrings(chunk))
			server.Raise(err)
			defer rows.Close()
			wanted := make(map[server.Id]bool, len(chunk))
			for _, clientID := range chunk {
				wanted[clientID] = true
			}
			seen := map[server.Id]bool{}
			for rows.Next() {
				var clientID, networkID server.Id
				var retired, clientExists bool
				var generation int64
				var domainHash, registrationHash, evidenceBytes []byte
				var evidenceHash string
				server.Raise(rows.Scan(&clientID, &retired, &clientExists, &networkID, &generation, &domainHash, &registrationHash, &evidenceBytes, &evidenceHash))
				if !wanted[clientID] || seen[clientID] || len(seen) >= 100 {
					server.Raise(errors.New("client-key current batch returned a duplicate or outside client"))
				}
				seen[clientID] = true
				delete(publicKeyKVs, clientID)
				if retired || !clientExists {
					continue
				}
				record, err := decodeStClientKeyHistoryRecord(registrationHash, evidenceBytes, evidenceHash)
				server.Raise(err)
				wantedDomain, err := record.Registration.Domain.Digest()
				server.Raise(err)
				if record.Registration.ClientID != [16]byte(clientID) || record.Registration.NetworkID != [16]byte(networkID) || generation <= 0 || record.Registration.Generation != uint64(generation) || !bytes.Equal(domainHash, wantedDomain[:]) {
					server.Raise(errors.New("client-key current batch differs from its signed head"))
				}
				if record.Registration.Present {
					publicKeyKVs[clientID] = record.Registration.PublicKey
				}
			}
			server.Raise(rows.Err())
		})
	}
}
