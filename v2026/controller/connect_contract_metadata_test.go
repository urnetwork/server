package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A destination with a published certificate chain, signed by its client key.
func contractMetadataTestDestination(t testing.TB, ctx context.Context) (f contractEndpointReadFixture, leaf []byte, publicKey ed25519.PublicKey) {
	f = newContractEndpointReadFixture(ctx)
	identity := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{61}, ed25519.SeedSize))
	publicKey = identity.Public().(ed25519.PublicKey)
	model.SetClientPublicKey(ctx, f.destinationId, publicKey)
	certificateKey := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{62}, ed25519.SeedSize))
	certificate := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "metadata.example"},
		NotBefore:    time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, certificateKey.Public(), certificateKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	model.SetClientTlsCertificateWithSignature(ctx, f.destinationId, leaf, ed25519.Sign(identity, leaf))
	return
}

// Issues the contract of request and answers its certificate chain and the
// destination client key it carries.
func contractMetadataTestIssue(t testing.TB, ctx context.Context, sourceId server.Id, request *protocol.CreateContract) (chain []byte, publicKey []byte) {
	t.Helper()
	frames, err := CreateContract(ctx, sourceId, proto.Clone(request).(*protocol.CreateContract), connect.DefaultContractManagerSettings())
	defer returnConnectControlFrames(frames)
	if err != nil || len(frames) != 1 {
		t.Fatalf("issue contract: frames=%d err=%v", len(frames), err)
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*protocol.CreateContractResult)
	if !ok || result.Error != nil || result.Contract == nil {
		t.Fatalf("the contract was not issued: %v", message)
	}
	stored := &protocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil {
		t.Fatal(err)
	}
	return bytes.Join(result.Contract.ProvideTlsCertificate, nil), stored.DestinationClientPublicKey
}

func contractMetadataTestFailures(path string, missing string) float64 {
	return testutil.ToFloat64(contractMetadataReadFailureCounter.WithLabelValues(path, missing))
}

// A contract whose destination metadata read fails is still issued, with what
// the read got, and the failure is counted by path and by what the contract
// lacks. Such a contract carries no chain (or no key), so its sender does not
// verify the destination's TLS identity; before, nothing counted it, and the
// read's error was discarded.
func TestContractIssuedAfterAFailedMetadataReadIsCounted(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := model.WithProviderWorkSessionSource(t.Context(), nil)
		f, leaf, publicKey := contractMetadataTestDestination(t, ctx)
		streamVersion := uint32(connect.DefaultStreamVersion)
		forceStream := false
		role := protocol.SequenceRole_SequenceRoleClient
		request := func() *protocol.CreateContract {
			return &protocol.CreateContract{
				DestinationId:     f.destinationId.Bytes(),
				TransferByteCount: uint64(MinContractTransferByteCount),
				StreamVersion:     &streamVersion,
				SenderRole:        &role,
				ForceStream:       &forceStream,
				RequestId:         server.NewId().Bytes(),
			}
		}
		failedRead := func(keep func(*model.ClientContractMetadata)) context.Context {
			return context.WithValue(ctx, contractMetadataReadFaultKey{}, func(metadata model.ClientContractMetadata, err error) (model.ClientContractMetadata, error) {
				failed := model.ClientContractMetadata{}
				keep(&failed)
				if !bytes.Equal(metadata.TLSCertificatePEM, leaf) {
					t.Fatal("the real read did not run first")
				}
				return failed, errors.New("synthetic metadata read failure")
			})
		}
		keepNothing := failedRead(func(*model.ClientContractMetadata) {})
		keepCertificate := failedRead(func(failed *model.ClientContractMetadata) {
			failed.TLSCertificatePEM = leaf
			failed.ClientKeySignedTLSCertificate = []byte("synthetic-signature")
		})

		createNothing := contractMetadataTestFailures(contractMetadataPathCreate, contractMetadataMissingCertificateAndKey)
		createKey := contractMetadataTestFailures(contractMetadataPathCreate, contractMetadataMissingPublicKey)
		repeatNothing := contractMetadataTestFailures(contractMetadataPathRepeat, contractMetadataMissingCertificateAndKey)

		// a read that works counts nothing
		chain, key := contractMetadataTestIssue(t, ctx, f.sourceId, request())
		if !bytes.Equal(chain, leaf) || !bytes.Equal(key, publicKey) {
			t.Fatal("a contract after a good read lacks the destination's chain or key")
		}
		connect.AssertEqual(t, contractMetadataTestFailures(contractMetadataPathCreate, contractMetadataMissingCertificateAndKey), createNothing)

		// a read that got nothing: issued with no chain and no key, counted
		chain, key = contractMetadataTestIssue(t, keepNothing, f.sourceId, request())
		connect.AssertEqual(t, len(chain), 0)
		connect.AssertEqual(t, len(key), 0)
		connect.AssertEqual(t, contractMetadataTestFailures(contractMetadataPathCreate, contractMetadataMissingCertificateAndKey), createNothing+1)

		// a read that kept the chain and lost the key: issued with the chain
		chain, key = contractMetadataTestIssue(t, keepCertificate, f.sourceId, request())
		connect.AssertEqual(t, chain, leaf)
		connect.AssertEqual(t, len(key), 0)
		connect.AssertEqual(t, contractMetadataTestFailures(contractMetadataPathCreate, contractMetadataMissingPublicKey), createKey+1)

		// a request id answered again reads the metadata again, counted as a
		// repeat
		repeated := request()
		contractMetadataTestIssue(t, ctx, f.sourceId, repeated)
		chain, key = contractMetadataTestIssue(t, keepNothing, f.sourceId, repeated)
		connect.AssertEqual(t, len(chain), 0)
		connect.AssertEqual(t, len(key), 0)
		connect.AssertEqual(t, contractMetadataTestFailures(contractMetadataPathRepeat, contractMetadataMissingCertificateAndKey), repeatNothing+1)
	})
}
