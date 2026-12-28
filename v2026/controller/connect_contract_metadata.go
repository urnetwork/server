package controller

// The destination metadata a contract carries: the destination's published TLS
// certificate chain, the chain's signature by the destination's client key, and
// that public client key (model.GetClientContractMetadata). The sender arms
// its per-peer TLS verification with them (connect SendSequence.setContract).
//
// A read that fails does not refuse the contract. It is issued with what was
// read, which can be no chain or no public key, and on such a contract the
// sender cannot verify the destination's TLS identity: connect skips the check
// while a session has seen no chain, and drops a chain whose signing key it does
// not hold. Refusing instead would make every contract depend on a Postgres
// read that contract admission does not otherwise need, so a database stall
// would stop new traffic fleet-wide, and each refusal costs the sender a retry
// of at least a second (connect SendBufferSettings.CreateContractRetryInterval).
// A session keeps the chains and key of earlier contracts, so the gap reaches
// only sessions whose contracts so far all came from failed reads. Each failure
// is counted, by what the contract lacks, and reported at warning at most once
// a minute.

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	contractMetadataPathCreate = "create"
	contractMetadataPathRepeat = "repeat"

	contractMetadataMissingCertificateAndKey = "certificate_and_key"
	contractMetadataMissingCertificate       = "certificate"
	contractMetadataMissingPublicKey         = "public_key"
	contractMetadataMissingNone              = "none"
)

var contractMetadataReadFailureCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Name: "urnetwork_contract_metadata_read_failures_total",
		Help: "Contracts issued after the destination's TLS certificate chain and client key could not be read, by path (create, a new contract; repeat, a request id's contract answered again) and what the contract lacks (certificate_and_key, certificate, public_key, none). A contract without them is not TLS-verified by its sender.",
	},
	[]string{"path", "missing"},
)

func init() {
	for _, path := range []string{contractMetadataPathCreate, contractMetadataPathRepeat} {
		for _, missing := range []string{
			contractMetadataMissingCertificateAndKey,
			contractMetadataMissingCertificate,
			contractMetadataMissingPublicKey,
			contractMetadataMissingNone,
		} {
			contractMetadataReadFailureCounter.WithLabelValues(path, missing)
		}
	}
	prometheus.MustRegister(contractMetadataReadFailureCounter)
}

var contractMetadataReadFailureReports = newBoundedReport(time.Minute)

// A test fault: when ctx carries a
// func(model.ClientContractMetadata, error) (model.ClientContractMetadata, error),
// the read's result passes through it.
type contractMetadataReadFaultKey struct{}

var errContractMetadataReadPanic = errors.New("contract metadata read raised")

// The destination's contract metadata. A failed read answers what it read and
// is counted and reported; a read the caller's ctx ended is not, since its
// contract is not issued.
func readContractMetadata(ctx context.Context, destinationId server.Id, path string) (metadata model.ClientContractMetadata) {
	var readErr error
	server.HandleError(func() {
		metadata, readErr = model.GetClientContractMetadata(ctx, destinationId)
	}, func(err error) {
		metadata = model.ClientContractMetadata{}
		readErr = errors.Join(errContractMetadataReadPanic, err)
	})
	if fault, ok := ctx.Value(contractMetadataReadFaultKey{}).(func(model.ClientContractMetadata, error) (model.ClientContractMetadata, error)); ok {
		metadata, readErr = fault(metadata, readErr)
	}
	if readErr == nil || ctx.Err() != nil {
		return
	}
	missing := contractMetadataMissingNone
	switch certificate, publicKey := 0 < len(metadata.TLSCertificatePEM), 0 < len(metadata.PublicKey); {
	case !certificate && !publicKey:
		missing = contractMetadataMissingCertificateAndKey
	case !certificate:
		missing = contractMetadataMissingCertificate
	case !publicKey:
		missing = contractMetadataMissingPublicKey
	}
	contractMetadataReadFailureCounter.WithLabelValues(path, missing).Inc()
	if suppressedCount, ok := contractMetadataReadFailureReports.Allow(time.Now()); ok {
		glog.Warningf(
			"[contract]destination %s metadata read failed (%s); the contract is issued lacking %s, unverified by its sender: %s; %d more since the last report\n",
			destinationId,
			path,
			missing,
			readErr,
			suppressedCount,
		)
	}
	return
}
