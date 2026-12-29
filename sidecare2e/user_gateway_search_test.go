//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The paid web search of GATE-2: the search signer's own block, which the
// world's broker reaches over mutual TLS, on the world's stores. Parallel's
// gateway, Base with its two providers and the published sanctions list stand
// in, since they lie outside URnetwork. The signer's tables stand in the test's
// one database, where production gives them their own.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hpke"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"google.golang.org/protobuf/proto"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/searchsignerhost"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Parallel's $0.01 with the compute markup.
	userGateSearchPrice = int64(12_000_000)
	userGateSearchTerms = "Searches made by this network are paid for by URnetwork.\nThis is a synthetic clause for a private test."
	// USDC in the payer's address and the most one search may cost, in its six decimals.
	userGateSearchFloat   = 1_000_000_000
	userGateSearchCeiling = 15_000
	userGateSearchJobs    = 200 * time.Millisecond
)

// What the search cases read: the ledger, the chain and the provider.
type userGateSearch struct {
	t        testing.TB
	world    *directComputeWorld
	db       operator.Db
	base     *computetest.FakeBase
	parallel *computetest.FakeParallel
}

// Starts the signer and gives the world's next broker its client. The policy signed here carries the search line, so a
// case publishes its catalog after this and opens its desk last.
func startUserGateSearch(t testing.TB, ctx context.Context, world *directComputeWorld) *userGateSearch {
	t.Helper()
	search := &userGateSearch{t: t, world: world}
	var err error
	if search.db, err = world.env.Db(); err != nil {
		t.Fatal(err)
	}
	passUserSearchGate(t, ctx, search.db, world.clock.Now())
	if search.base, err = computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: world.clock, Seed: t.Name()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(search.base.Close)
	if search.parallel, err = computetest.NewFakeParallel(&computetest.FakeParallelArgs{Clock: world.clock, Seed: t.Name(), Base: search.base}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(search.parallel.Close)
	payerKey, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	signerKey, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signerBytes, err := signerKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	payer := sidecar.WebSearchAddressOfKey(payerKey.PubKey())
	search.base.Fund(computetest.FakeEvmAddress(payer), big.NewInt(userGateSearchFloat))
	line, err := sidecar.WebSearchPolicyLineJson(&sidecar.WebSearchPolicyLine{
		Network: search.base.Network(), ChainId: search.base.ChainId(),
		Asset: sidecar.WebSearchAddress(search.base.Usdc()), AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer: payer, SignerKey: signerKey.PublicKey(),
		Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: userGateSearchCeiling}},
	})
	if err != nil {
		t.Fatal(err)
	}
	signUserGatePolicy(t, world, func(policy *sidecar.ComputePolicy) { policy.Search = line })

	pki := newUserGateSearchPki(t)
	address := search.startSigner(ctx, pki, fmt.Appendf(nil, "payer_key: %s\nsigner_key: %s\n", hex.EncodeToString(payerKey.Serialize()), hex.EncodeToString(signerBytes)))
	brokerFile := userGateSearchFile([2]string{"url", "https://" + address},
		[2]string{"certificate", pki.brokerCertificate}, [2]string{"key", pki.brokerKey}, [2]string{"ca", pki.root})
	world.settings.Search.ReportPollInterval = userGateSearchJobs
	world.extension.deps = func(deps *computeservice.ComputeEngineDeps) {
		files := deps.SecretFile
		deps.SecretFile = func(name string) ([]byte, error) {
			if name == computeservice.ComputeSearchSignerClientFileName {
				return bytes.Clone(brokerFile), nil
			}
			return files(name)
		}
		deps.AdmissionsRedis = sidecarhost.NewRedis(nil)
		// the run's Redis keeps nothing on disk
		deps.AdmissionsPersistence = func(context.Context) (*computeservice.ComputeRedisPersistence, error) {
			return &computeservice.ComputeRedisPersistence{}, nil
		}
		deps.SearchRecoveryHeld = func(context.Context) bool { return false }
		// as the host reads the binary's markers: without the ledger's group the broker answers no seller, and a device
		// searches only once the broker says that its network's searches are open
		deps.GroupLinked = func(group computeservice.ComputeMigrationGroup) bool {
			return group == computeservice.ComputeMigrationGroupC1 && server.SidecarMgC1Linked()
		}
	}
	world.closes = append(world.closes, handler.InstallComputeTermsPublicationForTest(world.computeLedgerWorld.settings, computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: userGateSearchTerms,
	}))
	return search
}

// Runs the signer's block until the world closes and answers its address once it would sign.
func (self *userGateSearch) startSigner(ctx context.Context, pki *userGateSearchPki, keys []byte) string {
	t := self.t
	t.Helper()
	if err := self.db.Tx(ctx, func(tx operator.DbTx) error {
		for _, migration := range searchsigner.SearchSignerMigrations() {
			if _, err := tx.Exec(ctx, migration.Sql); err != nil {
				return fmt.Errorf("%s: %w", migration.Id, err)
			}
		}
		// the gateway's settlement address, which an operator records
		facilitator := self.parallel.Facilitator()
		_, err := tx.Exec(ctx, `INSERT INTO search_signer_facilitator (address, add_time) VALUES ($1, $2)`, facilitator[:], self.world.clock.Now())
		return err
	}); err != nil {
		t.Fatalf("make the signer's tables: %v", err)
	}
	listed := computetest.NewFakeEvmKey(t.Name(), "a payee the published list names").Address()
	lists := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(writer, `<?xml version="1.0" standalone="yes"?>
<sdnList xmlns="urn:example:sdn-list"><sdnEntry><uid>90001</uid><lastName>EXAMPLE TRADING ONE</lastName><sdnType>Entity</sdnType>
<idList><id><uid>91001</uid><idType>Digital Currency Address - ETH</idType><idNumber>%s</idNumber></id></idList></sdnEntry></sdnList>`, listed.Hex())
	}))
	t.Cleanup(lists.Close)
	settings := searchsignerhost.DefaultHostSettings()
	signer := settings.Engine.Signer
	signer.SettleInterval, signer.WatchInterval = userGateSearchJobs, userGateSearchJobs
	signer.ListSources = []*searchsigner.SearchListSourceSettings{{
		Name: searchsigner.SearchListOfacSdn, Url: lists.URL + "/sdn.xml", Format: searchsigner.SearchListFormatOfacSdnXml,
	}}
	sources := []searchsigner.SearchBaseSource{}
	for _, kind := range []computetest.FakeBaseSourceKind{computetest.FakeBaseCdp, computetest.FakeBaseAlchemy} {
		source, err := searchsigner.NewSearchBaseRpcSource(string(kind), self.base.Source(kind).Url(), self.base.HttpClient(), signer)
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	serverFile := userGateSearchFile([2]string{"certificate", pki.signerCertificate}, [2]string{"key", pki.signerKey}, [2]string{"ca", pki.root})
	listeners := [2]net.Listener{}
	for index := range listeners {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[index] = listener
	}
	policy := self.world.policy.Policy
	hostCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() {
		done <- searchsignerhost.RunHost(hostCtx, settings, &searchsignerhost.HostDeps{
			Db: self.db, Redis: sidecarhost.NewRedis(nil), Policy: func() *sidecar.ComputePolicy { return policy },
			BaseSources: sources, Egress: lists.Client(), Clock: self.world.clock,
			SecretFile: func(name string) ([]byte, error) {
				switch name {
				case searchsignerhost.HostKeysFileName:
					return bytes.Clone(keys), nil
				case searchsignerhost.HostServerFileName:
					return bytes.Clone(serverFile), nil
				}
				return nil, fmt.Errorf("the search signer's fixture holds no %s", name)
			},
			SchemaReady:    func(context.Context) (bool, string, error) { return true, "", nil },
			SigningEnabled: func() bool { return true },
			StatusListener: listeners[0], SignerListener: listeners[1],
		}, listeners[0].Addr().(*net.TCPAddr).Port, listeners[1].Addr().(*net.TCPAddr).Port)
	}()
	self.world.closes = append(self.world.closes, func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stop the search signer: %v", err)
		}
	})
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	userRecoveryWait(ctx, t, "the search signer to be ready with its sanctions list", func() (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listeners[0].Addr().String()+"/status", nil)
		if err != nil {
			return false, err
		}
		response, err := client.Do(request)
		if err != nil {
			return false, err
		}
		defer response.Body.Close()
		var status struct {
			Status string `json:"status"`
		}
		if err := json.NewDecoder(response.Body).Decode(&status); err != nil || !e2eStatusReady(status.Status) {
			return false, fmt.Errorf("the signer's status is %q: %w", status.Status, err)
		}
		listed, err := self.count(ctx, `SELECT count(*) FROM search_signer_screen`)
		return err == nil && 0 < listed, err
	})
	return listeners[1].Addr().String()
}

// Adds one price for a search in every mode to the broker's catalog.
func (self *userGateSearch) list(answer *protocol.InferCatalogAnswer) {
	self.t.Helper()
	section := &protocol.WebSearchCatalogSection{}
	for _, mode := range sidecar.WebSearchModes {
		section.Entries = append(section.Entries, &protocol.WebSearchCatalogEntry{Engine: sidecar.WebSearchEngineParallel, Mode: mode, NanoUsdPerSearch: userGateSearchPrice})
	}
	body, err := proto.Marshal(section)
	if err != nil {
		self.t.Fatal(err)
	}
	answer.Sections = append(answer.Sections, &protocol.InferCatalogSection{Name: computeservice.ComputeSearchCatalogSectionName, Body: body})
}

// Gives the desk's laptop its way out to Parallel. Its policy, prices and broker are the device's own.
func (self *userGateSearch) install(desk *userGateDesk) {
	self.t.Helper()
	if err := desk.laptop.device.Sidecar().InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
		PolicyStore: desk.policy.Store, PolicyGate: desk.policy.Gate, Egress: &userGateSearchEgress{parallel: self.parallel}, RootCAs: self.parallel.RootCAs(),
	}); err != nil {
		self.t.Fatal(err)
	}
}

// Base finalizes what it has, the signer reads it and the broker answers for every payment.
func (self *userGateSearch) settle(ctx context.Context, want int64) {
	self.t.Helper()
	latest, _, _ := self.base.Heads()
	if err := self.base.Finalize(latest); err != nil {
		self.t.Fatal(err)
	}
	userRecoveryWait(ctx, self.t, "the broker to answer for what Base settled", func() (bool, error) {
		settled, err := self.count(ctx, `SELECT count(*) FROM search_signer_nonce WHERE outcome = 1 AND answer <> 0`)
		if err == nil && settled != want {
			err = fmt.Errorf("%d searches settled and answered, want %d", settled, want)
		}
		return err == nil, err
	})
	if issued, err := self.count(ctx, `SELECT count(*) FROM search_signer_nonce`); err != nil || issued != want {
		self.t.Fatalf("the signer issued %d authorizations, want %d: %v", issued, want, err)
	}
}

// The one number that sql selects.
func (self *userGateSearch) count(ctx context.Context, sql string) (value int64, returnErr error) {
	returnErr = self.db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, sql)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return errors.Join(errors.New("the query selects nothing"), rows.Err())
		}
		return rows.Scan(&value)
	})
	return value, returnErr
}

// One exit, which reaches Parallel's gateway alone.
type userGateSearchEgress struct {
	parallel *computetest.FakeParallel
}

// See sidecar.WebSearchDialer.
func (self *userGateSearchEgress) Session(_ context.Context, args *sidecar.WebSearchSessionArgs) (sidecar.WebSearchSession, error) {
	if args.Egress != sidecar.AclComputeEgressAuto {
		return nil, errors.New("a search leaves by an exit alone")
	}
	return self, nil
}

func (self *userGateSearchEgress) Exit() string { return "gate-exit" }

func (self *userGateSearchEgress) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return self.parallel.DialContext(ctx, network, address)
}

func (self *userGateSearchEgress) Close() error { return nil }

// A YAML mapping of literal blocks, as a vault file holds a chain and its key.
func userGateSearchFile(fields ...[2]string) []byte {
	var file bytes.Buffer
	for _, field := range fields {
		value := strings.TrimSpace(field[1])
		if strings.Contains(value, "\n") {
			value = "|\n  " + strings.ReplaceAll(value, "\n", "\n  ")
		}
		fmt.Fprintf(&file, "%s: %s\n", field[0], value)
	}
	return file.Bytes()
}

// The certificates the broker and the signer know each other by.
type userGateSearchPki struct {
	root                         string
	signerCertificate, signerKey string
	brokerCertificate, brokerKey string
}

// A root and a leaf for the search provider's host, which only the case's broker trusts.
func newUserGateSearchPki(t testing.TB) *userGateSearchPki {
	t.Helper()
	now := time.Now()
	rootKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Gate search root"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDer, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(serial int64, name string, usage x509.ExtKeyUsage) (string, string) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, NotBefore: root.NotBefore, NotAfter: root.NotAfter,
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, DNSNames: []string{name}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
		der, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDer, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer}))
	}
	pki := &userGateSearchPki{root: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDer}))}
	pki.signerCertificate, pki.signerKey = issue(2, "searchsigner.example", x509.ExtKeyUsageServerAuth)
	pki.brokerCertificate, pki.brokerKey = issue(3, "compute.example", x509.ExtKeyUsageClientAuth)
	return pki
}
