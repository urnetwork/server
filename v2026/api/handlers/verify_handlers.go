package handlers

import (
	"crypto/hmac"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// requireVerifyEnabled keeps the public verification surface fail-closed while
// the subnet subsystem is disabled.  The base/main vault deliberately has no
// verify.yml until a subnet release is enabled; reaching the controller in
// that state would use the panic-on-missing required-resource loaders and turn
// an intentional launch gate into a 500.
func requireVerifyEnabled(w http.ResponseWriter) bool {
	if controller.StEnabled() {
		return true
	}
	w.Header().Set("Retry-After", "3600")
	http.Error(w, "Verification subsystem unavailable.", http.StatusServiceUnavailable)
	return false
}

// Verify backs `POST /verify` (sn/VALIDATOR.md §4). No JWT by design
// (PLAN.md D-7): the protocol is self-authenticating — the body carries the
// validator's client_id and an Ed25519 signature under that client's
// registered key — and unknown callers are answered with indistinguishable
// poisoned trails (§9). A storage failure, such as the registered-key lookup's,
// is answered 503 without its text (router.PrivateErrorsWithInput).
func Verify(w http.ResponseWriter, r *http.Request) {
	if !requireVerifyEnabled(w) {
		return
	}
	router.WrapWithInputNoAuth(router.PrivateErrorsWithInput(controller.Verify), w, r)
}

// GetVerifyKeys backs `GET /verify/keys`. Unauthenticated by design: the
// values are the published server Ed25519 public keys, by server_key_id, so
// any third party can verify published trail proofs (VALIDATOR.md §3.5).
func GetVerifyKeys(w http.ResponseWriter, r *http.Request) {
	if !requireVerifyEnabled(w) {
		return
	}
	router.WrapNoAuth(controller.GetVerifyKeys, w, r)
}

func verifyEvidenceArgs(r *http.Request) (*controller.GetVerifyEvidenceArgs, error) {
	args := &controller.GetVerifyEvidenceArgs{}
	var err error
	if raw := r.URL.Query().Get("from"); raw != "" {
		args.From, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, err
		}
	}
	if raw := r.URL.Query().Get("to"); raw != "" {
		args.To, err = time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, err
		}
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		args.Limit, err = strconv.Atoi(raw)
		if err != nil {
			return nil, err
		}
	}
	if raw := r.URL.Query().Get("originals"); raw != "" {
		args.IncludeOriginals, err = strconv.ParseBool(raw)
		if err != nil {
			return nil, err
		}
	}
	return args, nil
}

// Who reads the verification evidence indexes (GET /verify/stats, GET
// /verify/proofs). Their rows name providers' client ids, when each hop was
// confirmed, and keyed hashes of their egress prefixes, so they are not public
// (owner decision, 2026-12-12: "Sign-in only"): the operator's monitor reads
// them with the operator secret of the prober routes (X-UR-Operator-Secret,
// provider_egress.yml ingest_secret), and an admitted SN25 validator with its
// bearer and the validator rate class token the api mints for that client
// (X-UR-Validator-Class, POST /sn/validator-class). Everyone else is answered
// 401. Only the monitor is served the original transitions.
type verifyEvidenceReader int

const (
	verifyEvidenceReaderNone verifyEvidenceReader = iota
	verifyEvidenceReaderOperator
	verifyEvidenceReaderValidator
)

// Verifies the class tokens of validators that read the evidence indexes.
// The lb front keeps its own verifier for the rate class. Replaceable only by
// tests.
var verifyEvidenceValidatorClass = session.NewValidatorClassVerifier(1024, 1024)

// The reader a request is: the operator by its secret, else an admitted
// validator by its verified bearer and a class token naming the bearer's
// client, else none. A bearer that cannot be checked because a dependency is
// down is an error (503), never a refusal.
func verifyEvidenceReaderOf(r *http.Request) (verifyEvidenceReader, error) {
	secret := operatorIngestSecret()
	provided := r.Header.Get(operatorSecretHeader)
	if secret != "" && provided != "" && hmac.Equal([]byte(secret), []byte(provided)) {
		return verifyEvidenceReaderOperator, nil
	}
	token := r.Header.Get(session.ValidatorClassHeader)
	if token == "" {
		return verifyEvidenceReaderNone, nil
	}
	clientSession, err := session.NewClientSessionFromRequest(r)
	if err != nil {
		return verifyEvidenceReaderNone, err
	}
	if err := clientSession.Auth(r); err != nil {
		if errors.Is(err, session.ErrAuthUnavailable) {
			return verifyEvidenceReaderNone, err
		}
		return verifyEvidenceReaderNone, nil
	}
	if clientSession.ByJwt == nil || clientSession.ByJwt.ClientId == nil {
		return verifyEvidenceReaderNone, nil
	}
	if _, ok := verifyEvidenceValidatorClass.Verify(token, *clientSession.ByJwt.ClientId, server.NowUtc()); !ok {
		return verifyEvidenceReaderNone, nil
	}
	return verifyEvidenceReaderValidator, nil
}

// Answers a request no reader made, or whose reader cannot be checked now,
// and reports whether it did.
func refuseVerifyEvidenceReader(w http.ResponseWriter, reader verifyEvidenceReader, err error) bool {
	switch {
	case err != nil:
		router.RaiseHttpError(session.ErrAuthUnavailable, w)
		return true
	case reader == verifyEvidenceReaderNone:
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return true
	}
	return false
}

// GetVerifyStats and GetVerifyProofs are the reproducibility indexes of the
// operator's monitor and of admitted validators (verifyEvidenceReader). They
// expose no secret egress hash key and do not participate in validator Q_n.
func GetVerifyStats(w http.ResponseWriter, r *http.Request) {
	if !requireVerifyEnabled(w) {
		return
	}
	reader, err := verifyEvidenceReaderOf(r)
	if refuseVerifyEvidenceReader(w, reader, err) {
		return
	}
	args, err := verifyEvidenceArgs(r)
	if err != nil {
		http.Error(w, "Bad evidence query.", http.StatusBadRequest)
		return
	}
	router.WrapNoAuth(func(s *session.ClientSession) (*controller.GetVerifyStatsResult, error) {
		return controller.GetVerifyStats(args, s)
	}, w, r)
}

// A corrupt stored proof is answered 503 without its trail id or text. The
// original transitions are the monitor's alone: a validator that asks for
// them is answered 403.
func GetVerifyProofs(w http.ResponseWriter, r *http.Request) {
	if !requireVerifyEnabled(w) {
		return
	}
	reader, err := verifyEvidenceReaderOf(r)
	if refuseVerifyEvidenceReader(w, reader, err) {
		return
	}
	args, err := verifyEvidenceArgs(r)
	if err != nil {
		http.Error(w, "Bad evidence query.", http.StatusBadRequest)
		return
	}
	if args.IncludeOriginals && reader != verifyEvidenceReaderOperator {
		http.Error(w, "The original transitions are served to the operator's monitor only.", http.StatusForbidden)
		return
	}
	router.WrapNoAuth(router.PrivateErrors(func(s *session.ClientSession) (*controller.GetVerifyProofsResult, error) {
		return controller.GetVerifyProofs(args, s)
	}), w, r)
}
