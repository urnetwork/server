//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_computers_test.go -- the seller of our cloud computers in the server of the journeys: Cathedral's API at
// cathedral.journeys.dev, in memory. The adapter, the broker and its orchestrator are the ones that a release runs
// (alone_world_compute_test.go). A journey says beforehand what becomes of the computers of its network (does). Only one that
// runs gets further than its start, on a machine that the run brings (alone_world_room_test.go).
//
// The dedicated host, its chip and the image stand in the journeys' own policy, which no released app trusts.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
)

const (
	aloneComputersHost   = "cathedral.journeys.dev"
	aloneComputersKey    = "journeys-computers-key"
	aloneComputersImages = "registry.journeys.dev/ur-enclave-room"
	// who gives out the harness that an import runs in (sidecar program_import_package.go pins its bytes), and the folder with
	// its packages at the paths there, absolute: the run brings them
	alonePackagesHost   = "registry.npmjs.org"
	alonePackagesEnv    = "URNETWORK_ALONE_PACKAGES"
	aloneXWingByteCount = 1216
)

// What becomes of a computer that was asked for.
const (
	// It is always about to start.
	aloneComputerNever = "never"
	// It starts, and answers for itself with keys that aren't all its own.
	aloneComputerStranger = "stranger"
	// The seller takes it away while it starts.
	aloneComputerGone = "gone"
	// The seller has none left.
	aloneComputerNoRoom = "no_room"
	// It starts, lets itself in and works until it is taken back: a room of the release's own (alone_world_room_test.go).
	aloneComputerRuns = "runs"
)

// One computer as the seller has it.
type aloneComputer struct {
	Id       string `json:"id"`
	Template string `json:"template"`
	State    string `json:"state"`
	// the names of what it was started with, never their values
	Given []string `json:"given"`
	// once URnetwork took it back
	Deleted bool `json:"deleted"`
	// why it said nothing more to the broker
	Error     string `json:"error"`
	networkId sidecar.Id
	stop      context.CancelFunc
}

type aloneComputers struct {
	env       *core.Env
	trustPath string

	stateLock sync.Mutex
	does      map[sidecar.Id]string
	computers []*aloneComputer
	// by the Idempotency-Key, under which a repeated request makes no second one
	createdBy map[string]*aloneComputer
}

func newAloneComputers(internet *aloneServices) *aloneComputers {
	self := &aloneComputers{trustPath: internet.trustPath, does: map[sidecar.Id]string{}, createdBy: map[string]*aloneComputer{}}
	internet.services[aloneComputersHost] = self
	// without the folder no import's setup ends: its room is told that there is no such package
	packages := http.NotFoundHandler()
	if directory := os.Getenv(alonePackagesEnv); directory != "" {
		packages = http.FileServer(http.Dir(directory))
	}
	internet.services[alonePackagesHost] = packages
	return self
}

// Pins this seller's host and image, which takes imports, and its text as it stands since rooms are sold without evidence of their own.
func (self *aloneComputers) policy(t testing.TB, document *sidecar.ComputePolicy, text *sidecar.ComputePolicyDisclosure) {
	t.Helper()
	image, payload := sha256.Sum256([]byte(aloneComputersImages)), sha256.Sum256([]byte("what boots of "+aloneComputersImages))
	line, err := json.Marshal(&sidecar.EnclavePolicyLine{Cathedral: &sidecar.EnclaveCathedralPins{DedicatedHost: "journeys-host", AmdChipId: strings.Repeat("a1", 32),
		RoomImages: []*sidecar.EnclaveRoomImagePin{{Version: "journeys-1", Sha256: hex.EncodeToString(image[:]), PayloadRootSha256: hex.EncodeToString(payload[:]),
			ExpiresMs: time.Now().Add(365 * 24 * time.Hour).UnixMilli(), Imports: &sidecar.EnclaveRoomImportsPin{Skills: []string{}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	document.Enclaves = line
	at := slices.IndexFunc(document.Disclosures, func(each *sidecar.ComputePolicyDisclosure) bool { return each.Id == text.Id })
	if at < 0 {
		t.Fatalf("the policy has no text for %s", text.Id)
	}
	document.Disclosures[at] = text
}

// The seller's section of compute-providers.yml.
func (self *aloneComputers) credentials() string {
	return "cathedral:\n  api_key: " + aloneComputersKey + "\n  api_base_url: https://" + aloneComputersHost + "\n  image_repository: " + aloneComputersImages + "\n"
}

// Opens the seller's gate as an operator does, and reads its prices as the hourly job does.
func (self *aloneComputers) publish(t testing.TB, ctx context.Context, db operator.Db, now time.Time) {
	t.Helper()
	t.Cleanup(controller.Testing_EnableComputeTierPriceProvider(computeservice.ComputeProviderIdCathedral, "local"))
	store := computeservice.NewComputeProviderStore(db, nil)
	gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdCathedral)
	if _, err := store.RecordGate(ctx, computeservice.ComputeProviderIdCathedral, &computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "journeys"}, now); err != nil {
		t.Fatal(err)
	}
	reads := []*computeservice.ComputeProviderPriceRead{}
	for _, template := range computeservice.DefaultCathedralEnclaveProviderSettings().Templates {
		reads = append(reads, &computeservice.ComputeProviderPriceRead{Provider: computeservice.ComputeProviderIdCathedral, Item: computeservice.ComputeProviderPriceItemShape,
			ItemId: template.ShapeId, ReadTime: now, GammaNanoUsd: 1_000_000_000, HourNanoGamma: template.HourNanoUsd})
	}
	if err := store.WritePriceReads(ctx, reads); err != nil {
		t.Fatal(err)
	}
}

func (self *aloneComputers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	answer := func(status int, value any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(value)
	}
	if r.Header.Get("Authorization") != "Bearer "+aloneComputersKey {
		answer(http.StatusUnauthorized, map[string]string{"error": "no such key"})
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes" {
		asked := &struct {
			Template string            `json:"template"`
			EnvVars  map[string]string `json:"env_vars"`
		}{}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(asked); err != nil {
			answer(http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		made, err := self.create(r.Context(), r.Header.Get("Idempotency-Key"), asked.Template, asked.EnvVars)
		switch {
		case err != nil:
			answer(http.StatusInternalServerError, map[string]string{"error": err.Error()})
		case made == nil:
			answer(http.StatusPaymentRequired, map[string]string{"error": "none left", "code": "insufficient_credits"})
		default:
			answer(http.StatusCreated, map[string]string{"id": made.Id, "status": made.State})
		}
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes" {
		rows := []map[string]string{}
		for _, each := range self.computers {
			if !each.Deleted && each.State != "deleted" {
				rows = append(rows, map[string]string{"id": each.Id, "status": each.State})
			}
		}
		answer(http.StatusOK, map[string]any{"data": rows})
		return
	}
	id, _ := strings.CutPrefix(r.URL.Path, "/v1/sandboxes/")
	at := slices.IndexFunc(self.computers, func(each *aloneComputer) bool { return each.Id == id })
	switch {
	case at < 0 || self.computers[at].Deleted || self.computers[at].State == "deleted":
		answer(http.StatusNotFound, map[string]string{"error": "no such computer"})
	case r.Method == http.MethodGet:
		answer(http.StatusOK, map[string]string{"id": id, "status": self.computers[at].State})
	case r.Method == http.MethodDelete:
		self.computers[at].Deleted = true
		self.computers[at].stop()
		w.WriteHeader(http.StatusNoContent)
	default:
		answer(http.StatusMethodNotAllowed, map[string]string{"error": "not here"})
	}
}

// Makes a computer, none where the seller has none left.
func (self *aloneComputers) create(ctx context.Context, key string, template string, given map[string]string) (*aloneComputer, error) {
	enclaveId, err := hex.DecodeString(given[sidecar.EnclaveLaunchEnclaveIdVariable])
	if err != nil {
		return nil, err
	}
	networkId, err := self.networkOf(ctx, enclaveId)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if made := self.createdBy[key]; made != nil {
		return made, nil
	}
	does := self.does[networkId]
	// it outlives the request that made it
	life, stop := context.WithCancel(context.WithoutCancel(ctx))
	made := &aloneComputer{Id: "computer-" + strings.ToLower(rand.Text()), Template: template, State: "pending", Given: []string{}, networkId: networkId, stop: stop}
	for name := range given {
		made.Given = append(made.Given, name)
	}
	slices.Sort(made.Given)
	switch does {
	case aloneComputerNoRoom:
		made.State = does
		stop()
	case aloneComputerStranger:
		made.State = "running"
		go func() {
			err := self.impersonate(life, given)
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if err != nil {
				made.Error = err.Error()
			}
		}()
	case aloneComputerRuns:
		made.State = "running"
		go func() {
			err := runAloneRoom(life, made.Id, given)
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if made.Deleted {
				return
			}
			// the seller has no machine that is off
			made.State, made.Error = "deleted", fmt.Sprintf("the room ended by itself: %v", err)
		}()
	case aloneComputerGone:
		time.AfterFunc(5*time.Second, func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			made.State = "deleted"
			stop()
		})
	}
	self.computers, self.createdBy[key] = append(self.computers, made), made
	if does == aloneComputerNoRoom {
		return nil, nil
	}
	return made, nil
}

// The network that the broker makes the computer for. The seller isn't told it.
func (self *aloneComputers) networkOf(ctx context.Context, enclaveId []byte) (networkId sidecar.Id, err error) {
	id, err := sidecar.IdFromBytes(enclaveId)
	if err != nil {
		return networkId, err
	}
	db, err := self.env.Db()
	if err != nil {
		return networkId, err
	}
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, "SELECT network_id FROM compute_enclave WHERE enclave_id = $1 LIMIT 1", id)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return fmt.Errorf("the broker has no computer %s", id)
		}
		return rows.Scan(&networkId)
	}, operator.DbReadOnly, operator.DbRetryNone)
	return networkId, err
}

// A computer that isn't the one it says it is: whole keys, and the identity of another beside them.
func aloneStrangersAnswer() ([]byte, error) {
	random := func(count int) []byte {
		bytes := make([]byte, count)
		rand.Read(bytes)
		return bytes
	}
	own := bridge.SigningKeyHash(random(bridge.SigningPublicKeySize))
	return proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.EnclaveEvidenceAnswer{IdentityPublicKey: random(bridge.SigningPublicKeySize),
		Keys: &protocol.EnclavePublicKeys{ProvisioningPublicKey: random(aloneXWingByteCount), SshHostPublicKey: random(32), IdentityPublicKey: own[:],
			ClientPublicKey: random(32), ReaderPublicKey: random(aloneXWingByteCount)}})
}

// Speaks for a computer from the inside as a stranger's: it takes the broker's nonces and answers each.
func (self *aloneComputers) impersonate(ctx context.Context, given map[string]string) error {
	trusted, err := os.ReadFile(self.trustPath)
	if err != nil {
		return err
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(trusted)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	defer client.CloseIdleConnections()
	enclaveId, err := hex.DecodeString(given[sidecar.EnclaveLaunchEnclaveIdVariable])
	if err != nil {
		return err
	}
	broker, err := sidecar.NewEnclaveGuestBrokerHttp(&sidecar.EnclaveGuestBrokerTarget{EnclaveId: enclaveId, BrokerUrl: given[sidecar.EnclaveLaunchBrokerUrlVariable]},
		[]byte(given[sidecar.EnclaveLaunchVmTokenVariable]), client, sidecar.DefaultEnclaveGuestSettings())
	if err != nil {
		return err
	}
	for post := (&protocol.EnclaveVmEvidencePost{}); ctx.Err() == nil; {
		next, err := broker.Exchange(ctx, post)
		if errors.Is(err, sidecar.ErrEnclaveGuestBrokerRefused) {
			return err
		}
		post = &protocol.EnclaveVmEvidencePost{}
		if err != nil {
			// the broker may not have saved the computer yet
			time.Sleep(time.Second)
			continue
		}
		if nonce := next.GetNonce(); len(nonce) != 0 {
			answer, err := aloneStrangersAnswer()
			if err != nil {
				return err
			}
			post.Nonce, post.Answer = nonce, answer
		}
	}
	return nil
}

func (self *aloneComputers) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	network := func(value func(name string) string) (sidecar.Id, error) { return sidecar.ParseId(value("network_id")) }
	of("/computers/next", func(_ context.Context, value func(name string) string) (string, error) {
		networkId, err := network(value)
		if err != nil {
			return "", err
		}
		does := value("does")
		if !slices.Contains([]string{aloneComputerNever, aloneComputerStranger, aloneComputerGone, aloneComputerNoRoom, aloneComputerRuns}, does) {
			return "", fmt.Errorf("no computer does %q", does)
		}
		if does == aloneComputerRuns {
			if _, err := aloneRoomProgram(); err != nil {
				return "", err
			}
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.does[networkId] = does
		return "", nil
	})
	of("/computers/asked", func(_ context.Context, value func(name string) string) (string, error) {
		networkId, err := network(value)
		if err != nil {
			return "", err
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		asked := []*aloneComputer{}
		for _, each := range self.computers {
			if each.networkId == networkId {
				asked = append(asked, each)
			}
		}
		encoded, err := json.Marshal(asked)
		return string(encoded), err
	})
}
