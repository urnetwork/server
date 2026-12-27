//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-6: a confidential machine in Sam's own cloud. Sam works in the apps' SDK over the real daemon of his device, whose
// setup wizard, admission, approvals and evidence check are the product's; the clouds, the guest and its processor's
// evidence are FS-145's (sidecartest/fault/fs145.go), since no processor here signs a report.
//
//	TestE2eUserEnc6         each machine's label, holder and line on its plan, its approval card and its own card, and a
//	                        region that has no such machine
//	TestE2eUserEnc6Refused  another measurement, a rewritten boot disk, another machine's report and old collateral, each
//	                        refused by name in the app and its machine deleted, on both clouds
//	TestE2eUserEnc6Store    the holder of the network's store, deleted only after the move or with the store given up
//	TestE2eUserEnc6ImageUpdate
//	                        Google Cloud's enclaves moved to a newer image, a second machine beside the first until it is
//	                        checked and admitted, and each refusal, which leaves the first running
//	TestE2eUserEnc6DiskElsewhere
//	                        a data disk that a machine of Sam's own has: the cloud gives it to no second one, and the move
//	                        goes on once it is free
//	TestE2eUserEnc6Launch   what the real adapters hand a machine on each cloud, read by the real guest, which refuses a
//	                        missing, repeated or unknown value
//	TestE2eUserEnc6Rules    the admission, tag, indexer and ssh key rules, the same at api and in every service's gate
//
// The tests that skip, at the end, name what the product does not have yet.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/gkmservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// The app Sam works in: the apps' SDK attached to his device's daemon, as fault.Fs145App has it.
type userEnc6App struct {
	directory string
	app       *sdk.Sidecar
	// what it showed, for the case's close
	notes     *userEnc5Notes
	closeOnce sync.Once
}

// See fault.Fs145App. The daemon's socket has a name of its own, so the app finds it by a link under the app group's.
func (self *userEnc6App) Open(socketPath string) error {
	const instance = "sam-enclaves"
	directory, err := os.MkdirTemp("", "enc6-")
	if err != nil {
		return err
	}
	self.directory = directory
	if err := os.Symlink(socketPath, filepath.Join(directory, sidecar.DaemonAppGroupSocketName(instance))); err != nil {
		return err
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, directory
	self.app, err = sdk.NewSidecarRemote(nil, settings)
	return err
}

// See fault.Fs145App.
func (self *userEnc6App) Close() {
	self.closeOnce.Do(func() {
		if self.app != nil {
			self.app.Close()
		}
		if self.directory != "" {
			os.RemoveAll(self.directory)
		}
	})
}

// One call's one answer.
func userEnc6Answer[R any](ctx context.Context, app *userEnc6App, what string, call func(callback connect.ApiCallback[R])) (R, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	callback, answers := connect.NewBlockingApiCallback[R](ctx)
	call(callback)
	select {
	case answer := <-answers:
		app.notes.show("laptop", what, userEnc5Text(answer.Result, answer.Error))
		return answer.Result, answer.Error
	case <-ctx.Done():
		var none R
		return none, fmt.Errorf("the app did not answer %s: %w", what, ctx.Err())
	}
}

// The refusal the app shows for err, or err where it names no code of a cloud's.
func userEnc6Refusal(err error) error {
	code := userEnc5Code(err)
	if code == "" {
		return err
	}
	return &fault.Fs145AppError{Code: code, Message: err.Error()}
}

// See fault.Fs145App.
func (self *userEnc6App) Plan(ctx context.Context, args *sidecar.CloudPlanArgs) (*fault.Fs145AppPlan, error) {
	plan, err := userEnc6Answer(ctx, self, "a plan", func(callback connect.ApiCallback[*sdk.SidecarCloudPlan]) {
		self.app.CloudSetup().Plan(&sdk.SidecarCloudSpec{
			Cloud: args.Cloud, Kind: args.Kind, Region: args.Region, Size: args.Shape, DiskByteCount: args.DataDiskGiB * 1024 * 1024 * 1024,
		}, callback)
	})
	if err != nil {
		return nil, userEnc6Refusal(err)
	}
	if plan == nil || plan.PlanId == nil {
		return nil, errors.New("the app planned nothing")
	}
	planId, err := sidecar.ParseId(plan.PlanId.String())
	if err != nil {
		return nil, err
	}
	return &fault.Fs145AppPlan{
		PlanId: planId, MachineType: plan.MachineType, Confidential: plan.Confidential,
		Label: plan.Label, Holder: plan.Holder, Disclosure: plan.Disclosure,
	}, nil
}

// The app's own form of an id.
func userEnc6Id(id sidecar.Id) (*sdk.Id, error) {
	return sdk.ParseId(id.String())
}

// See fault.Fs145App.
func (self *userEnc6App) Create(ctx context.Context, plan *fault.Fs145AppPlan) (<-chan *fault.Fs145AppResource, error) {
	planId, err := userEnc6Id(plan.PlanId)
	if err != nil {
		return nil, err
	}
	steps := newUserEnc6Steps(self.notes)
	self.app.CloudSetup().Create(planId, steps)
	return steps.told, nil
}

// See fault.Fs145App.
func (self *userEnc6App) Resume(ctx context.Context, stackId sidecar.Id) (<-chan *fault.Fs145AppResource, error) {
	resourceId, err := userEnc6Id(stackId)
	if err != nil {
		return nil, err
	}
	steps := newUserEnc6Steps(self.notes)
	self.app.CloudSetup().Resume(resourceId, steps)
	return steps.told, nil
}

// See fault.Fs145App: the app follows an update as it does a stack it opens again.
func (self *userEnc6App) Update(ctx context.Context, stackId sidecar.Id) (<-chan *fault.Fs145AppResource, error) {
	resourceId, err := userEnc6Id(stackId)
	if err != nil {
		return nil, err
	}
	result, err := userEnc6Answer(ctx, self, "an update", func(callback connect.ApiCallback[*sdk.SidecarResult]) {
		self.app.CloudSetup().Update(resourceId, callback)
	})
	if err := userEnc6Done("an update", result, err); err != nil {
		return nil, err
	}
	return self.Resume(ctx, stackId)
}

// See fault.Fs145App.
func (self *userEnc6App) Resource(ctx context.Context, stackId sidecar.Id) (*fault.Fs145AppResource, error) {
	resourceId, err := userEnc6Id(stackId)
	if err != nil {
		return nil, err
	}
	resource, err := userEnc6Answer(ctx, self, "a machine's card", func(callback connect.ApiCallback[*sdk.SidecarCloudResource]) {
		self.app.CloudSetup().Resource(resourceId, callback)
	})
	if err != nil {
		return nil, userEnc6Refusal(err)
	}
	if resource == nil {
		return nil, errors.New("the app has no card of the machine")
	}
	return userEnc6Card(resource), nil
}

// See fault.Fs145App.
func (self *userEnc6App) Stop(ctx context.Context, stackId sidecar.Id) error {
	resourceId, err := userEnc6Id(stackId)
	if err != nil {
		return err
	}
	result, err := userEnc6Answer(ctx, self, "a stop", func(callback connect.ApiCallback[*sdk.SidecarResult]) {
		self.app.CloudSetup().Stop(resourceId, callback)
	})
	return userEnc6Done("a stop", result, err)
}

// See fault.Fs145App.
func (self *userEnc6App) Delete(ctx context.Context, stackId sidecar.Id, deleteStore bool) error {
	resourceId, err := userEnc6Id(stackId)
	if err != nil {
		return err
	}
	result, err := userEnc6Answer(ctx, self, "a delete", func(callback connect.ApiCallback[*sdk.SidecarResult]) {
		self.app.CloudSetup().Delete(resourceId, deleteStore, callback)
	})
	return userEnc6Done("a delete", result, err)
}

// The app's answer to an act of Sam's as an error, nil where it was taken.
func userEnc6Done(what string, result *sdk.SidecarResult, err error) error {
	switch {
	case err != nil:
		return userEnc6Refusal(err)
	case result == nil:
		return errors.New("the app answered " + what + " with nothing")
	case !result.Ok:
		return &fault.Fs145AppError{Code: result.Code, Message: result.Message}
	}
	return nil
}

// A machine's card as the app shows it.
func userEnc6Card(resource *sdk.SidecarCloudResource) *fault.Fs145AppResource {
	card := &fault.Fs145AppResource{
		State: resource.State, Step: resource.Step, Label: resource.Label, Holder: resource.Holder, Code: resource.Code, Message: resource.Message,
		UpdateOffered: resource.UpdateOffered,
	}
	if resource.ResourceId != nil {
		if stackId, err := sidecar.ParseId(resource.ResourceId.String()); err == nil {
			card.StackId = stackId
		}
	}
	return card
}

// What the app tells of one create, to its end.
type userEnc6Steps struct {
	told  chan *fault.Fs145AppResource
	notes *userEnc5Notes

	stateLock sync.Mutex
	ended     bool
}

// A create nothing was told of yet, with room for more steps than one has.
func newUserEnc6Steps(notes *userEnc5Notes) *userEnc6Steps {
	return &userEnc6Steps{told: make(chan *fault.Fs145AppResource, 1024), notes: notes}
}

// See sdk.SidecarCloudListener: the last is the first that is no longer creating.
func (self *userEnc6Steps) CloudProgress(resource *sdk.SidecarCloudResource) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.ended {
		return
	}
	self.notes.show("laptop", "a machine being made", userEnc5Text(resource, nil))
	self.told <- userEnc6Card(resource)
	if resource.State != "creating" {
		self.ended = true
		close(self.told)
	}
}

// Runs one of ENC-6's schedules with Sam in the app, and holds what it left to end. Under chaos his device's daemon starts
// again on the way.
func runUserEnc6(t *testing.T, name string, schedule func(net *fault.Net, app fault.Fs145App, restart bool) *fault.Schedule, end *userEnc6End) {
	t.Helper()
	stock := readUserParStockOn(t, name, "fake-clouds")
	// last of the cleanups, so that what the shared close finds withholds it
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, "ENC-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		app := &userEnc6App{notes: newUserEnc5Notes()}
		defer app.Close()
		sidecart3.Run(t, func(net *fault.Net) *fault.Schedule {
			watchUserEnc6(t, closing, net)
			steps := schedule(net, &userEnc6ClosingApp{userEnc6App: app, left: func(ctx context.Context, world *sidecartest.CloudWorld, names map[string]sidecar.Id) error {
				end.close(ctx, t, closing, app.notes, world, names)
				return nil
			}}, stock.chaos)
			// the world has ended, and the stores still stand
			steps.Steps = append(steps.Steps, &fault.Step{Actor: "setup", Action: func(context.Context, *fault.Net) error {
				closing.readClosed()
				return nil
			}})
			return steps
		}, nil)
		if t.Failed() {
			return
		}
		if stock.chaos {
			stock.cuts++
		}
		stock.completed = true
	})
}

// Sam makes an indexer enclave on Google Cloud's TDX and an agents' enclave on AWS's SEV-SNP. Each says what it is
// before he creates it, on the card he approves and once his device checked it, and not in between.
func TestE2eUserEnc6(t *testing.T) {
	runUserEnc6(t, "ENC-6", fault.Fs145AppLabels, &userEnc6End{
		admitted: []string{"indexer 1", "agents 1"}, made: []string{"indexer 1", "agents 1"},
		statements: []string{"sidecar_admit by desktop", "sidecar_admit by laptop", "indexer_set by laptop", "sidecar_admit by laptop"},
		says:       map[string][]string{"a plan": {sidecar.CloudCodeNotOffered}, "a machine being made": {`"state":"running"`}, "a machine's card": {`"state":"running"`}},
	})
}

// Seven machines that are not what they say. Sam's app names the check that refused each, his device deletes the machine
// and admits nothing, and the sound ones run on.
func TestE2eUserEnc6Refused(t *testing.T) {
	refused := []string{"aged 1"}
	for index := range 6 {
		refused = append(refused, fmt.Sprintf("refused%d 1", index))
	}
	runUserEnc6(t, "ENC-6 refused", fault.Fs145AppRefusals, &userEnc6End{
		admitted: []string{"indexer 1", "agents 1"}, made: append([]string{"indexer 1", "agents 1"}, refused...), deleted: refused,
		statements: []string{"sidecar_admit by desktop", "sidecar_admit by laptop", "indexer_set by laptop", "sidecar_admit by laptop"},
		says:       map[string][]string{"a machine being made": {`"state":"running"`, sidecar.CloudCodeEvidence}},
	})
}

// Sam's network's store is on an enclave. He stops and deletes one after the store moved home, and the other only with
// "delete the store too". Each act of his ends the machine's device first.
func TestE2eUserEnc6Store(t *testing.T) {
	runUserEnc6(t, "ENC-6 store", fault.Fs145AppStore, &userEnc6End{
		admitted: []string{"indexer 1", "second 1"}, made: []string{"indexer 1", "second 1"}, deleted: []string{"indexer 1", "second 1"},
		statements: []string{
			"sidecar_admit by desktop", "sidecar_admit by laptop", "indexer_set by laptop",
			// the desktop takes the store from the indexer, whose device the stop then ends
			"indexer_set by desktop", "indexer_set by desktop", "indexer_set by desktop", "sidecar_revoke by laptop",
			// the second indexer takes the first one's place, and is given up with the store on it
			"sidecar_admit by laptop", "indexer_set by laptop", "indexer_set by laptop", "indexer_set by desktop", "indexer_set by desktop",
			"sidecar_revoke by laptop",
		},
		says: map[string][]string{"a delete": {sidecar.CloudCodeHoldsStore, "holds the network's store", "move it first"}, "a stop": {sidecar.CloudCodeHoldsStore}},
	})
}

// Sam moves his enclaves on Google Cloud to a newer image. A second machine boots it beside the first, which runs on with
// the disk until his device checked and his network admitted the next; then the disk moves and the first is gone. A no
// on his phone, another measurement and an enclave that holds the store each leave the first as it ran, and AWS's says
// that it is not offered. The store's holder is updated as its refusal says: the store moves to the desktop, the enclave
// updates, and the store moves back.
func TestE2eUserEnc6ImageUpdate(t *testing.T) {
	runUserEnc6(t, "ENC-6 image update", fault.Fs145AppUpdate, &userEnc6End{
		admitted: []string{"indexer 1", "indexer 2", "indexer 3", "agents 1", "agents 2", "agents on AWS 1"},
		// the machine whose evidence was refused had the name its successor took, and the schedule saw it end
		made:    []string{"indexer 1", "indexer 2", "indexer 3", "agents 1", "agents 2", "agents on AWS 1"},
		deleted: []string{"indexer 1", "indexer 2", "agents 1"},
		statements: []string{
			"sidecar_admit by desktop", "sidecar_admit by laptop", "indexer_set by laptop", "sidecar_admit by laptop", "sidecar_admit by laptop",
			// each move admits the next incarnation and ends the earlier one; the indexer's designation names the enclave
			"sidecar_admit by laptop", "sidecar_revoke by laptop", "sidecar_admit by laptop", "sidecar_revoke by laptop",
			// the store is put on the indexer, which then may not move
			"indexer_set by desktop",
			// it moves home and off the enclave, whose next incarnation is admitted, and then back
			"indexer_set by desktop", "indexer_set by desktop",
			"sidecar_admit by laptop", "sidecar_revoke by laptop",
			"indexer_set by desktop", "indexer_set by desktop",
		},
		says: map[string][]string{"an update": {"newest image already", "Google Cloud alone", "move the store first"}, "a stop": {sidecar.CloudCodeHoldsStore}, "a machine being made": {sidecar.CloudCodeDenied, sidecar.CloudCodeEvidence}},
	})
}

// The metadata service of a cloud's machine: what the machine's record at the fake cloud holds, by method and url.
type userEnc6Metadata struct {
	cloud string
	// Google Cloud's attributes by name
	attributes map[string]string
	// AWS's user data
	userData string
	// how many times an answer names Google's flavor
	flavors int

	stateLock sync.Mutex
	seen      []string
}

// The metadata service's addresses and headers, the clouds' own.
const (
	userEnc6GcpAttributes = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/"
	userEnc6GcpFlavor     = "Metadata-Flavor"
	userEnc6AwsToken      = "http://169.254.169.254/latest/api/token"
	userEnc6AwsUserData   = "http://169.254.169.254/latest/user-data"
	userEnc6AwsTtl        = "X-Aws-Ec2-Metadata-Token-Ttl-Seconds"
	userEnc6AwsSession    = "X-Aws-Ec2-Metadata-Token"
)

// The session token this service hands out, which is no secret of anybody's.
const userEnc6ImdsToken = "synthetic-imds-session"

// See http.RoundTripper: what the service does not hold, or a request without its header, is refused as the cloud does.
func (self *userEnc6Metadata) RoundTrip(request *http.Request) (*http.Response, error) {
	address := request.URL.String()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.seen = append(self.seen, request.Method+" "+address)
	}()
	status, body, header := http.StatusNotFound, "", http.Header{}
	switch {
	case self.cloud == sidecar.CloudGcp && request.Method == http.MethodGet && strings.HasPrefix(address, userEnc6GcpAttributes):
		value, ok := self.attributes[strings.TrimPrefix(address, userEnc6GcpAttributes)]
		if request.Header.Get(userEnc6GcpFlavor) != "Google" {
			status = http.StatusForbidden
		} else if ok {
			status, body = http.StatusOK, value
		}
		for range self.flavors {
			header.Add(userEnc6GcpFlavor, "Google")
		}
	case self.cloud == sidecar.CloudAws && request.Method == http.MethodPut && address == userEnc6AwsToken:
		if request.Header.Get(userEnc6AwsTtl) == "" {
			status = http.StatusBadRequest
		} else {
			status, body = http.StatusOK, userEnc6ImdsToken
		}
	case self.cloud == sidecar.CloudAws && request.Method == http.MethodGet && address == userEnc6AwsUserData:
		if request.Header.Get(userEnc6AwsSession) != userEnc6ImdsToken {
			status = http.StatusUnauthorized
		} else {
			status, body = http.StatusOK, self.userData
		}
	}
	return &http.Response{
		StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: request,
	}, nil
}

// The guest's own read of its launch at boot, and what it asked for.
func (self *userEnc6Metadata) boot(ctx context.Context) (*sidecar.EnclaveCloudLaunch, []string, error) {
	reader := &sidecar.EnclaveCloudMetadata{Cloud: self.cloud, Client: &http.Client{Transport: self}}
	launch, err := reader.ReadCloudLaunch(ctx)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return launch, slices.Clone(self.seen), err
}

// A device's keychain, in memory.
type userEnc6Secrets struct {
	stateLock sync.Mutex
	values    map[string][]byte
}

// See sidecar.SidecarSecrets.
func (self *userEnc6Secrets) Get(name string) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	value, ok := self.values[name]
	if !ok {
		return nil, sidecar.ErrSidecarStoreAbsent
	}
	return bytes.Clone(value), nil
}

// See sidecar.SidecarSecrets.
func (self *userEnc6Secrets) Put(name string, value []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[name] = bytes.Clone(value)
	return nil
}

// See sidecar.SidecarSecrets.
func (self *userEnc6Secrets) Delete(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.values, name)
	return nil
}

// See sidecar.SidecarSecrets.
func (self *userEnc6Secrets) List(prefix string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	names := []string{}
	for name := range self.values {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// Sam's device as its cloud adapters see it: its keychain, its keys and the two real adapters over the fake clouds.
type userEnc6Maker struct {
	sam         *userEnc5Sam
	settings    *sidecar.CloudSettings
	sidecarId   sidecar.Id
	secrets     *userEnc6Secrets
	keyring     *sidecar.CloudKeyring
	credentials *sidecar.CloudCredentialStore
	gcp         *sidecar.CloudGcpAdapter
	aws         sidecar.CloudAdapter
}

// A device with an empty keychain on fake clouds of its own, set as a release sets the real ones.
func newUserEnc6Maker(t testing.TB) *userEnc6Maker {
	t.Helper()
	sam := &userEnc5Sam{
		clock: &userEnc5Clock{},
		gcp: sidecartest.NewFakeGcp(&sidecartest.FakeGcpArgs{
			Project: userEnc5Project, ProjectNumber: userEnc5ProjectNumber, OauthClientId: userEnc5OauthClient, Clock: sidecar.RealClock{},
		}),
		aws: sidecartest.NewFakeAws(time.Now, userEnc5Template),
	}
	settings := sidecar.DefaultSidecarSettings()
	sam.configure(settings)
	maker := &userEnc6Maker{
		sam: sam, settings: settings.Cloud, sidecarId: sidecar.NewId(), secrets: &userEnc6Secrets{values: map[string][]byte{}},
	}
	maker.open(t)
	return maker
}

// The device's adapters over its keychain, as its daemon makes them when it starts.
func (self *userEnc6Maker) open(t testing.TB) {
	t.Helper()
	var err error
	self.keyring, err = sidecar.NewCloudKeyring(&sidecar.CloudKeyringArgs{Secrets: self.secrets, Now: self.sam.clock.Now, Settings: self.settings})
	if err != nil {
		t.Fatal(err)
	}
	self.credentials = sidecar.NewCloudCredentialStore(self.secrets)
	self.gcp, err = sidecar.NewCloudGcpAdapter(&sidecar.CloudGcpAdapterArgs{
		Keyring: self.keyring, Credentials: self.credentials,
		SidecarId:     func() (sidecar.Id, error) { return self.sidecarId, nil },
		Clock:         self.sam.clock,
		HttpClient:    &http.Client{Transport: self.sam.gcp.Transport()},
		MtlsTransport: self.sam.gcp.MtlsTransport,
		RedirectUri:   "https://app.gcp.example/oauth/gcp",
		Settings:      self.settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	self.aws, err = sidecar.NewCloudAwsAdapter(&sidecar.CloudAwsAdapterArgs{
		Keyring: self.keyring, Credentials: self.credentials, Client: &http.Client{Transport: self.sam.aws.Transport()},
		Now: self.sam.clock.Now, Settings: self.settings,
	})
	if err != nil {
		t.Fatal(err)
	}
}

// What one machine is launched with.
type userEnc6Launch struct {
	bootstrap []byte
	nonce     []byte
	invite    string
}

// A new enclave's launch on cloud: its real bootstrap bundle, a fresh nonce and an invite.
func (self *userEnc6Maker) launch(t testing.TB, cloud string, kind string) *userEnc6Launch {
	t.Helper()
	role := protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
	if kind == sidecar.CloudKindIndexerEnclave {
		role = protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
	}
	payload := sha256.Sum256([]byte("a synthetic payload root"))
	bootstrap, err := sidecar.NewEnclaveBootstrap(&sidecar.EnclaveBootstrapArgs{
		EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1, NetworkId: sidecar.NewId(), Role: role,
		ImageVersion: "2026.12.0-synthetic", PayloadRootSha256: payload[:], SidecarId: self.sidecarId, Cloud: cloud,
	}, sidecar.DefaultEnclaveFormatSettings())
	if err != nil {
		t.Fatal(err)
	}
	launch := &userEnc6Launch{bootstrap: bootstrap, nonce: make([]byte, 32), invite: "ur-authkey-synthetic-" + cloud + "-" + strings.ReplaceAll(kind, "_", "-")}
	rand.Read(launch.nonce)
	return launch
}

// Makes a machine of kind on cloud through the real adapter, Sam at the browser; what the cloud keeps for its metadata
// service, and its resources.
func (self *userEnc6Maker) create(ctx context.Context, t testing.TB, cloud string, kind string, launch *userEnc6Launch) (*userEnc6Metadata, *sidecar.CloudStackResources) {
	t.Helper()
	stackId := sidecar.NewId()
	identity, err := self.keyring.Identity(stackId, self.sidecarId, true)
	if err != nil {
		t.Fatal(err)
	}
	args := &sidecar.CloudCreateArgs{StackId: stackId, Invite: launch.invite, Identity: identity, Bootstrap: launch.bootstrap, Nonce: launch.nonce}
	planArgs := &sidecar.CloudPlanArgs{Cloud: cloud, Kind: kind, Shape: "cpu-2", Region: userEnc5GcpRegion}
	if cloud == sidecar.CloudAws {
		planArgs.Region = userEnc5AwsRegion
		if args.Plan, err = self.aws.Plan(ctx, planArgs); err != nil {
			t.Fatal(err)
		}
		creator, ok := self.aws.(sidecar.CloudConsoleCreator)
		if !ok {
			t.Fatal("the AWS adapter opens no console page")
		}
		start, err := creator.BeginConsoleCreate(ctx, args)
		if err != nil {
			t.Fatalf("AWS's %s: %v", kind, err)
		}
		returnLink, err := self.sam.aws.ApproveQuickCreate(start.Url)
		if err != nil {
			t.Fatalf("Sam approves AWS's %s in his console: %v", kind, err)
		}
		credential, err := creator.EndSignIn(ctx, start, returnLink)
		if err != nil {
			t.Fatal(err)
		}
		if err := self.credentials.Put(credential); err != nil {
			t.Fatal(err)
		}
		resources, err := self.aws.FindStack(ctx, stackId)
		if err != nil || resources == nil {
			t.Fatalf("AWS's %s is not found: %v", kind, err)
		}
		userData, ok := self.sam.aws.UserData(stackId)
		if !ok {
			t.Fatalf("AWS's %s has no user data", kind)
		}
		return &userEnc6Metadata{cloud: cloud, userData: userData}, resources
	}
	if args.Plan, err = self.gcp.Plan(ctx, planArgs); err != nil {
		t.Fatal(err)
	}
	self.signInGcp(ctx, t, sidecar.Id{})
	resources, err := self.gcp.CreateStack(ctx, args)
	if err != nil {
		t.Fatalf("Google Cloud's %s: %v", kind, err)
	}
	return &userEnc6Metadata{cloud: cloud, attributes: self.sam.gcp.InstanceMetadata(resources.Names["instance"]), flavors: 1}, resources
}

// Sam signs in to Google Cloud at the browser, for a new stack or for the one named.
func (self *userEnc6Maker) signInGcp(ctx context.Context, t testing.TB, stackId sidecar.Id) {
	t.Helper()
	start, err := self.gcp.BeginSignIn(ctx, &sidecar.CloudSignInBeginArgs{Cloud: sidecar.CloudGcp, StackId: stackId})
	if err != nil {
		t.Fatal(err)
	}
	start.HoldForTest(stackId, self.sam.clock.Now().Add(10*time.Minute))
	redirect, err := self.sam.gcp.Approve(start.Url)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(map[string]string{"redirect_url": redirect, "project": userEnc5Project})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.gcp.EndSignIn(ctx, start, string(answer)); err != nil {
		t.Fatalf("Sam's sign-in to Google Cloud: %v", err)
	}
}

// Fails unless the guest refuses to boot on metadata.
func userEnc6BootRefused(ctx context.Context, t testing.TB, what string, metadata *userEnc6Metadata) {
	t.Helper()
	if launch, _, err := metadata.boot(ctx); !errors.Is(err, sidecar.ErrEnclaveBootRefused) || launch != nil {
		t.Errorf("%s: a guest with %s was not refused: %v", metadata.cloud, what, err)
	}
}

// On each cloud the real adapter hands a machine three values, and the real guest reads those three from the cloud's
// metadata service and nothing else, no broker among them. A value missing, given twice, out of its form or of a name it
// does not know refuses the whole boot.
func TestE2eUserEnc6Launch(t *testing.T) {
	stock := readUserParStockOn(t, "ENC-6 launch", "fake-clouds")
	t.Cleanup(func() { stock.report(t) })
	closing := closeUserEnc6Alone(t, "the case reads what the guest makes of each launch, which no app shows")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	maker := newUserEnc6Maker(t)
	closing.Effects().Read(userEnc5MachineEffect, func(context.Context) ([]string, error) { return maker.sam.machinesStanding() })
	for _, cloud := range []string{sidecar.CloudGcp, sidecar.CloudAws} {
		for _, kind := range []string{sidecar.CloudKindIndexerEnclave, sidecar.CloudKindAgentsEnclave} {
			launch := maker.launch(t, cloud, kind)
			metadata, resources := maker.create(ctx, t, cloud, kind, launch)
			closing.Effects().Did(userEnc5MachineEffect, userEnc5MachineKey(cloud, resources.StackId))
			read, asked, err := metadata.boot(ctx)
			if err != nil {
				t.Fatalf("%s's %s does not read its launch: %v", cloud, kind, err)
			}
			if read.Cloud != cloud || !bytes.Equal(read.Bootstrap, launch.bootstrap) || !bytes.Equal(read.Nonce, launch.nonce) || read.Invite != launch.invite {
				t.Errorf("%s's %s read another launch than its device wrote", cloud, kind)
			}
			want := []string{"PUT " + userEnc6AwsToken, "GET " + userEnc6AwsUserData}
			if cloud == sidecar.CloudGcp {
				want = []string{}
				for _, name := range []string{sidecar.EnclaveCloudMetadataBootstrap, sidecar.EnclaveCloudMetadataNonce, sidecar.EnclaveCloudMetadataInvite} {
					want = append(want, "GET "+userEnc6GcpAttributes+name)
				}
			}
			if !slices.Equal(asked, want) {
				t.Errorf("%s's %s asked its metadata service for %q, want %q", cloud, kind, asked, want)
			}
			// the bundle names the person's cloud and no broker, and none can name both
			bootstrap, err := sidecar.ParseEnclaveBootstrap(read.Bootstrap, sidecar.DefaultEnclaveFormatSettings())
			if err != nil || bootstrap.GetCloud() != cloud || bootstrap.GetBrokerUrl() != "" || !bytes.Equal(bootstrap.GetSidecarId(), maker.sidecarId.Bytes()) {
				t.Errorf("%s's %s has the bundle %+v, %v", cloud, kind, bootstrap, err)
			}
			if stock.chaos && stock.cuts == 0 {
				// his device's daemon starts again with the machine made, and finds it by what its keychain kept
				maker.open(t)
				if found, err := maker.gcp.FindStack(ctx, resources.StackId); err != nil || found == nil || found.StackId != resources.StackId {
					t.Fatalf("after its restart Sam's device does not find the machine: %+v, %v", found, err)
				}
				stock.cuts++
			}
			if kind == sidecar.CloudKindIndexerEnclave {
				continue
			}
			if cloud == sidecar.CloudGcp {
				userEnc6GcpRefusals(ctx, t, metadata, launch)
			} else {
				userEnc6AwsRefusals(ctx, t, metadata)
			}
		}
	}
	brokered := &sidecar.EnclaveBootstrapArgs{
		EnclaveId: sidecar.NewEnclaveId(), Incarnation: 1, NetworkId: sidecar.NewId(), Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS,
		ImageVersion: "2026.12.0-synthetic", PayloadRootSha256: make([]byte, sha256.Size), SidecarId: maker.sidecarId,
		Cloud: sidecar.CloudGcp, BrokerUrl: "https://broker.example",
	}
	if _, err := sidecar.NewEnclaveBootstrap(brokered, sidecar.DefaultEnclaveFormatSettings()); !errors.Is(err, sidecar.ErrEnclaveBootstrapInvalid) {
		t.Errorf("a bundle of the person's cloud took a broker too: %v", err)
	}
	closing.finishAlone(ctx)
	stock.completed = !t.Failed()
}

// Google Cloud's attributes with one of the three missing, or out of its form, and an answer that is not the service's.
func userEnc6GcpRefusals(ctx context.Context, t testing.TB, sound *userEnc6Metadata, launch *userEnc6Launch) {
	t.Helper()
	changed := func(change func(attributes map[string]string)) *userEnc6Metadata {
		metadata := &userEnc6Metadata{cloud: sound.cloud, attributes: map[string]string{}, flavors: 1}
		for name, value := range sound.attributes {
			metadata.attributes[name] = value
		}
		change(metadata.attributes)
		return metadata
	}
	for _, name := range []string{sidecar.EnclaveCloudMetadataBootstrap, sidecar.EnclaveCloudMetadataNonce, sidecar.EnclaveCloudMetadataInvite} {
		userEnc6BootRefused(ctx, t, "no "+name, changed(func(attributes map[string]string) { delete(attributes, name) }))
		userEnc6BootRefused(ctx, t, "an empty "+name, changed(func(attributes map[string]string) { attributes[name] = "" }))
		userEnc6BootRefused(ctx, t, name+" on two lines", changed(func(attributes map[string]string) { attributes[name] += "\n" + attributes[name] }))
	}
	userEnc6BootRefused(ctx, t, "a nonce of 16 bytes", changed(func(attributes map[string]string) {
		attributes[sidecar.EnclaveCloudMetadataNonce] = base64.RawURLEncoding.EncodeToString(launch.nonce[:16])
	}))
	userEnc6BootRefused(ctx, t, "a nonce of zeros", changed(func(attributes map[string]string) {
		attributes[sidecar.EnclaveCloudMetadataNonce] = base64.RawURLEncoding.EncodeToString(make([]byte, len(launch.nonce)))
	}))
	for flavors, what := range map[int]string{0: "an answer that names no cloud", 2: "an answer that names its cloud twice"} {
		metadata := changed(func(map[string]string) {})
		metadata.flavors = flavors
		userEnc6BootRefused(ctx, t, what, metadata)
	}
	// an attribute of another name is another tool's, and the guest never asks for it
	metadata := changed(func(attributes map[string]string) { attributes["ur-other"] = "1" })
	if _, asked, err := metadata.boot(ctx); err != nil || slices.Contains(asked, "GET "+userEnc6GcpAttributes+"ur-other") {
		t.Errorf("a guest beside another attribute asked for %q, %v", asked, err)
	}
}

// AWS's user data with one of its three lines missing or given twice, a line it does not know, or lines out of form.
func userEnc6AwsRefusals(ctx context.Context, t testing.TB, sound *userEnc6Metadata) {
	t.Helper()
	lines := strings.SplitAfter(strings.TrimSuffix(sound.userData, "\n"), "\n")
	lines[len(lines)-1] += "\n"
	if len(lines) != 3 {
		t.Fatalf("the machine's user data is %d lines", len(lines))
	}
	of := func(lines ...string) *userEnc6Metadata {
		return &userEnc6Metadata{cloud: sound.cloud, userData: strings.Join(lines, "")}
	}
	for index, line := range lines {
		name, _, _ := strings.Cut(line, "=")
		userEnc6BootRefused(ctx, t, "no "+name, of(slices.Delete(slices.Clone(lines), index, index+1)...))
		userEnc6BootRefused(ctx, t, name+" twice", of(append(slices.Clone(lines), line)...))
		empty := slices.Clone(lines)
		empty[index] = name + "=\n"
		userEnc6BootRefused(ctx, t, "an empty "+name, of(empty...))
	}
	userEnc6BootRefused(ctx, t, "a line of another name", of(append(slices.Clone(lines), "ur-other=1\n")...))
	userEnc6BootRefused(ctx, t, "another name in a line's place", of(lines[0], lines[1], "ur-other=1\n"))
	userEnc6BootRefused(ctx, t, "a line of no name", of(append(slices.Clone(lines), "1\n")...))
	userEnc6BootRefused(ctx, t, "no end to its last line", of(strings.TrimSuffix(sound.userData, "\n")))
	userEnc6BootRefused(ctx, t, "no user data", of())
}

// The enclave's data disk and a second machine, by the real adapter on Google Cloud. The cloud gives the disk to one
// machine at a time, so Sam's own cannot have it beside the enclave's. Once he took it off by hand and gave it to his
// own, an image update makes nothing and stops nothing, and says what to do; and it goes on once the disk is free.
func TestE2eUserEnc6DiskElsewhere(t *testing.T) {
	stock := readUserParStockOn(t, "ENC-6 disk elsewhere", "fake-clouds")
	t.Cleanup(func() { stock.report(t) })
	closing := closeUserEnc6Alone(t, "the case reads each refusal of the adapter, which TestE2eUserEnc6ImageUpdate reads in the app")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	maker := newUserEnc6Maker(t)
	google := maker.sam.gcp
	const own = "sams-own-machine"
	_, resources := maker.create(ctx, t, sidecar.CloudGcp, sidecar.CloudKindAgentsEnclave, maker.launch(t, sidecar.CloudGcp, sidecar.CloudKindAgentsEnclave))
	first, disk, zone := resources.Names["instance"], resources.Names["disk"], resources.Names["zone"]
	stands := func(what string, diskUser string, machines ...string) {
		t.Helper()
		if user := google.DiskUser(disk); user != diskUser {
			t.Fatalf("%s: %q has the disk, not %q", what, user, diskUser)
		}
		for _, machine := range machines {
			if _, state := google.Instance(machine); state != "RUNNING" {
				t.Fatalf("%s: %s is %q", what, machine, state)
			}
		}
	}
	refused := func(what string, err error, says string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Fatalf("%s: %v, want %s", what, err, says)
		}
	}
	refused("Sam's own machine beside the enclave's", google.AttachByHand(ctx, zone, own, disk), "RESOURCE_IN_USE_BY_ANOTHER_RESOURCE")
	stands("after the cloud's refusal", first, first)

	next, err := maker.gcp.NextVm(resources, 2)
	if err != nil {
		t.Fatal(err)
	}
	launch := maker.launch(t, sidecar.CloudGcp, sidecar.CloudKindAgentsEnclave)
	plan, err := maker.gcp.Plan(ctx, &sidecar.CloudPlanArgs{Cloud: sidecar.CloudGcp, Kind: sidecar.CloudKindAgentsEnclave, Shape: "cpu-2", Region: userEnc5GcpRegion})
	if err != nil {
		t.Fatal(err)
	}
	update := &sidecar.CloudNextVmArgs{
		Next: next, Kind: sidecar.CloudKindAgentsEnclave, MachineType: plan.MachineType,
		Boot: &sidecar.CloudVmBoot{Bootstrap: launch.bootstrap, Nonce: launch.nonce, Invite: launch.invite},
	}
	hand := func(attach bool) {
		t.Helper()
		if err := google.DetachByHand(ctx, zone, disk); err != nil {
			t.Fatal(err)
		}
		if !attach {
			return
		}
		if err := google.AttachByHand(ctx, zone, own, disk); err != nil {
			t.Fatal(err)
		}
	}
	maker.signInGcp(ctx, t, resources.StackId)
	hand(true)
	refused("a next machine while Sam's own has the disk", maker.gcp.MakeNextVm(ctx, update), sidecar.CloudCodeConflict)
	stands("after the refused update", own, first, own)
	if _, state := google.Instance(next.Names["instance"]); state != "" {
		t.Fatalf("the refused update left a machine: %s", state)
	}

	hand(false)
	if err := maker.gcp.MakeNextVm(ctx, update); err != nil {
		t.Fatal(err)
	}
	if err := google.AttachByHand(ctx, zone, own, disk); err != nil {
		t.Fatal(err)
	}
	refused("the move while Sam's own has the disk", maker.gcp.MoveDataDisk(ctx, resources, next), sidecar.CloudCodeConflict)
	stands("after the refused move", own, first, own, next.Names["instance"])
	if stock.chaos {
		// his device's daemon starts again: its sign-in was in memory alone, and he signs in once more
		maker.open(t)
		refused("a move with no sign-in", maker.gcp.MoveReady(resources), sidecar.CloudCodeSignIn)
		maker.signInGcp(ctx, t, resources.StackId)
		stock.cuts++
	}
	hand(false)
	if err := maker.gcp.MoveDataDisk(ctx, resources, next); err != nil {
		t.Fatal(err)
	}
	stands("after the move", next.Names["instance"], next.Names["instance"], own)
	refused("Sam's own machine beside the next", google.AttachByHand(ctx, zone, own, disk), "RESOURCE_IN_USE_BY_ANOTHER_RESOURCE")
	// the refused update made no machine and no disk beside these
	for _, machine := range []string{"disk:" + disk, "instance:" + first, "instance:" + next.Names["instance"], "instance:" + own} {
		closing.Effects().Did(userEnc6HeldEffect, machine)
	}
	closing.Effects().Read(userEnc6HeldEffect, func(context.Context) ([]string, error) {
		return slices.DeleteFunc(google.Resources(), func(resource string) bool {
			return !strings.HasPrefix(resource, "instance:") && !strings.HasPrefix(resource, "disk:")
		}), nil
	})
	closing.finishAlone(ctx)
	stock.completed = !t.Failed()
}

// The gate caches each service of the platform keeps of the network's log, each its own as each runs in its own process.
type userEnc6Gate struct {
	service string
	cache   *sidecar.AclGateCache
	close   func()
}

// Sam's network, its log at api's own sequencer, read by the services' gates.
type userEnc6Rules struct {
	t         testing.TB
	net       *sidecartest.Net
	admission *sidecartest.AdmissionNet
	gates     []*userEnc6Gate
	// what every reader is asked about
	devices  []*sidecartest.AdmissionDevice
	enclaves []sidecar.Id
	keys     [][]byte
	// every statement landed, as caseNetwork has them
	statements []string
}

// A gate as its service starts it, over the stores api writes.
func (self *userEnc6Rules) openGate(service string) *userEnc6Gate {
	self.t.Helper()
	cache, closeCache, err := sidecarhost.WatchAclGate(self.net.Context(), self.net.Host(), nil, nil)
	if err != nil {
		self.t.Fatalf("%s's gate: %v", service, err)
	}
	return &userEnc6Gate{service: service, cache: cache, close: closeCache}
}

// The gate's state at the log's tip, nil where it did not get there.
func (self *userEnc6Rules) at(ctx context.Context, gate *userEnc6Gate) *sidecar.ConfigState {
	self.t.Helper()
	networkId, tip := self.admission.NetworkId(), self.admission.Tip()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := gate.cache.AwaitVersion(ctx, networkId, tip.GetVersion()); err != nil {
		self.t.Errorf("%s's gate does not reach %d: %v", gate.service, tip.GetVersion(), err)
		return nil
	}
	snapshot, status := gate.cache.State(networkId)
	if status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Config == nil || !proto.Equal(snapshot.Pin, tip) {
		self.t.Errorf("%s's gate stands at %+v, %v, the log at %+v", gate.service, snapshot, status, tip)
		return nil
	}
	return snapshot.Config
}

// Fails unless each service reads every device, claim, designation and key as api does, and answers for it by them.
func (self *userEnc6Rules) agree(ctx context.Context, what string) {
	self.t.Helper()
	networkId, want, now := self.admission.NetworkId(), self.admission.State(), self.admission.Clock().Now()
	acl, err := want.Acl()
	if err != nil {
		self.t.Fatal(err)
	}
	for _, gate := range self.gates {
		state := self.at(ctx, gate)
		if state == nil {
			continue
		}
		for _, device := range self.devices {
			if got, row := state.SidecarRow(device.SidecarId), want.SidecarRow(device.SidecarId); row == nil || !proto.Equal(got, row) {
				self.t.Errorf("after %s, %s reads %s as %v and api as %v", what, gate.service, device.Name, got, row)
			}
		}
		for _, enclaveId := range self.enclaves {
			tagId := sidecar.EnclaveIdTagAtom(enclaveId)
			if got, claim := state.EnclaveTagClaim(tagId), want.EnclaveTagClaim(tagId); !proto.Equal(got, claim) {
				self.t.Errorf("after %s, %s reads the claim of %s as %v and api as %v", what, gate.service, enclaveId, got, claim)
			}
			if got, incarnations := state.EnclaveIncarnations(tagId), want.EnclaveIncarnations(tagId); !slices.Equal(got, incarnations) {
				self.t.Errorf("after %s, %s reads %v under %s and api %v", what, gate.service, got, enclaveId, incarnations)
			}
		}
		for _, keyId := range self.keys {
			if got, key := state.RegisteredKey(keyId), want.RegisteredKey(keyId); !proto.Equal(got, key) {
				self.t.Errorf("after %s, %s reads a key as %v and api as %v", what, gate.service, got, key)
			}
		}
		got, gotOk := state.EnclaveIndexer(now.UnixMilli(), 24*time.Hour, nil)
		indexer, ok := want.EnclaveIndexer(now.UnixMilli(), 24*time.Hour, nil)
		if gotOk != ok || (ok && fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", *indexer)) {
			self.t.Errorf("after %s, %s reads the indexer as %+v and api as %+v", what, gate.service, got, indexer)
		}
		self.answers(gate, networkId, want, acl, now, what)
	}
}

// Fails unless the service's own reader of its gate answers for each device by api's state.
func (self *userEnc6Rules) answers(gate *userEnc6Gate, networkId sidecar.Id, want *sidecar.ConfigState, acl *sidecar.AclState, now time.Time, what string) {
	self.t.Helper()
	switch gate.service {
	case "evs":
		// a push's checks read the network's state through this view
		view, answer := evsservice.NewAclGateViews(gate.cache).View(networkId)
		if answer != evsservice.EvsAuthAllowed || view == nil || !proto.Equal(view.Pin(), self.admission.Tip()) {
			self.t.Fatalf("after %s, evs has no view of the network: %v", what, answer)
		}
		for _, device := range self.devices {
			if !proto.Equal(view.SidecarRow(device.SidecarId), want.SidecarRow(device.SidecarId)) {
				self.t.Errorf("after %s, evs's push view reads %s as %v", what, device.Name, view.SidecarRow(device.SidecarId))
			}
		}
	case "gkm":
		state := gkmservice.NewAclGkmAuthState(gate.cache, nil, self.admission.Clock())
		for _, device := range self.devices {
			facts, answer := state.Sidecar(&sidecar.Principal{NetworkId: connect.Id(networkId)}, device.SidecarId)
			standing := sidecar.GkmSidecarStandingAt(want, device.SidecarId, now)
			if answer != gkmservice.GkmAuthAllowed || facts == nil || standing == nil {
				self.t.Errorf("after %s, gkm does not know %s: %v", what, device.Name, answer)
				continue
			}
			enclave, ok := sidecar.ConfigRowEnclaveAdmission(want.SidecarRow(device.SidecarId))
			if agents := ok && enclave.Agents; facts.Enclave != agents ||
				(facts.MemberId == nil) != (standing.MemberId == nil) || (facts.MemberId != nil && *facts.MemberId != *standing.MemberId) ||
				facts.Revoked != standing.Revoked || facts.ReadOnly != standing.ReadOnly {
				self.t.Errorf("after %s, gkm reads %s as %+v", what, device.Name, facts)
			}
		}
	case "mxedge":
		abuse := sidecartest.NewFakeAbuseGate()
		abuse.Set(connect.Id(networkId), sidecar.AbuseStandingStandard, true)
		view, socket := sidecar.NewAclGateView(gate.cache, abuse, nil), sidecar.AclSocketName{PublicName: "smtp/25/mx"}
		for _, device := range self.devices {
			subject := sidecar.AclSidecarSubject(device.SidecarId)
			if got, decision := view.MayListen(networkId, subject, socket, now), acl.MayListen(subject, socket, now); got.Allowed != decision.Allowed || got.Reason != decision.Reason {
				self.t.Errorf("after %s, mxedge answers %s for its mail listener with %+v, and api's state with %+v", what, device.Name, got, decision)
			}
		}
	}
}

// Lands one statement, and holds every service to it.
func (self *userEnc6Rules) land(ctx context.Context, what string, signer *sidecartest.AdmissionDevice, signedType bridge.SignedType, body proto.Message) {
	self.t.Helper()
	self.admission.MustLand(self.admission.Sign(signer, signedType, body))
	self.statements = append(self.statements, strings.ToLower(strings.TrimPrefix(signedType.String(), "SIGNED_"))+" by "+signer.Name)
	self.agree(ctx, what)
}

// Fails unless api refuses the statement and every reader refuses it by the same rule. Nothing of it reaches a gate.
func (self *userEnc6Rules) refuse(ctx context.Context, signer *sidecartest.AdmissionDevice, signedType bridge.SignedType, body proto.Message, want error) {
	self.t.Helper()
	self.admission.MustRefuse(self.admission.Sign(signer, signedType, body), want)
}

// A device nobody admitted yet, asked about from here on once it is.
func (self *userEnc6Rules) incarnation(label string) *sidecartest.AdmissionDevice {
	return self.admission.Device(label, sidecar.Id{})
}

// The admission of an agents' enclave's incarnation: its sponsor beside the two tags, and the enclave's capability.
func (self *userEnc6Rules) agents(incarnation *sidecartest.AdmissionDevice, sponsorId sidecar.Id, enclaveId sidecar.Id) *protocol.SidecarAdmit {
	admit := self.admission.Admission(incarnation, []sidecar.Id{sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(enclaveId)}, false,
		self.admission.Clock().Now().Add(time.Hour).UnixMilli(), uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE))
	admit.MemberId = sponsorId.Bytes()
	return admit
}

// The admission of the indexer enclave's incarnation: the two tags, nobody's.
func (self *userEnc6Rules) indexer(incarnation *sidecartest.AdmissionDevice, enclaveId sidecar.Id) *protocol.SidecarAdmit {
	return self.admission.Admission(incarnation, []sidecar.Id{sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(enclaveId)}, false,
		self.admission.Clock().Now().Add(7*24*time.Hour).UnixMilli(), 0)
}

// The designation of an enclave as the network's indexer, or its end.
func (self *userEnc6Rules) designation(enclaveId sidecar.Id, retire bool) *protocol.IndexerSet {
	designation := &protocol.IndexerSet{
		Header: self.admission.Header(), EnclaveId: enclaveId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_NETWORK, Retire: retire,
	}
	if !retire {
		designation.SealedServices = []byte("synthetic sealed services")
	}
	return designation
}

// An ssh key of a label, for the member it names, none for the zero Id.
func (self *userEnc6Rules) sshKey(label string, memberId sidecar.Id) *protocol.KeyRegister {
	seed := sha256.Sum256([]byte("synthetic ssh key " + label))
	register := &protocol.KeyRegister{
		Header: self.admission.Header(), KeyId: self.admission.Id(label).Bytes(), Alg: bridge.KeyAlg_KEY_ALG_SSH_ED25519,
		PublicKey: ed25519.NewKeyFromSeed(seed[:]).Public().(ed25519.PublicKey), Purpose: bridge.KeyPurpose_KEY_PURPOSE_SSH,
		NotAfter: self.admission.Clock().Now().Add(24 * time.Hour).UnixMilli(),
	}
	if memberId != (sidecar.Id{}) {
		register.MemberId = memberId.Bytes()
	}
	return register
}

// Sam's network at api's own sequencer, and the gate evs, gkm and mxedge each keep of its log. An enclave's admission,
// its tag's claim, the indexer's designation and an ssh key are taken or refused by one rule everywhere: what api lands
// each service reads as api does, and what api refuses every reader refuses by the same name and no service ever sees.
func TestE2eUserEnc6Rules(t *testing.T) {
	stock := readUserParStockOn(t, "ENC-6 rules", "fake-clouds")
	t.Cleanup(func() { stock.report(t) })
	closing := newCaseClose(t, "ENC-6", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything of their own: the case signs admissions, designations and keys"
	closing.leaveOut("the case has no app: it reads what api answers and what each service's gate holds", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		net := sidecart3.NewNet(t, nil)
		defer net.Close()
		watchUserEnc6(t, closing, net)
		defer closing.readClosed()
		tier, err := net.AdmissionTier()
		if err != nil {
			t.Fatal(err)
		}
		tier.AclCompile = sidecartest.AclAdmissionCompile
		tier.NewApi = sidecart3.ConfigLogApiWith(func(settings *model.ConfigLogSettings) {
			settings.EntryCache = model.NewConfigLogRedisEntryCache(nil)
		}, model.AdvanceNetworkAclHead)
		admission := sidecartest.NewAdmissionNet(t, tier)
		defer admission.Close()
		rules := &userEnc6Rules{t: t, net: net, admission: admission}
		// each member's seat and first device, by the owner
		for range 2 {
			rules.statements = append(rules.statements, "member_admit by "+admission.Owner().Name, "sidecar_admit by "+admission.Owner().Name)
		}
		for _, service := range []string{"evs", "gkm", "mxedge"} {
			rules.gates = append(rules.gates, rules.openGate(service))
		}
		defer func() {
			for _, gate := range rules.gates {
				gate.close()
			}
		}()
		// the feature is on in this build and in the network from its start
		if sidecar.AuthFeaturesImplemented()&sidecar.AuthFeatureEnclaves == 0 || !admission.State().AuthFeatureOn(sidecar.AuthFeatureEnclaves) {
			t.Fatal("the enclaves feature is not on")
		}
		owner := admission.Owner()
		samId, sam := admission.ConsentedMember("sam")
		taraId, tara := admission.ConsentedMember("tara")
		rules.devices = append(rules.devices, owner, sam, tara)
		rules.agree(ctx, "the members' admissions")

		rules.admissions(ctx, samId, sam, taraId, tara)
		if stock.chaos {
			// evs starts again, with nothing but the stores to read
			rules.gates[0].close()
			rules.gates[0] = rules.openGate("evs")
			rules.agree(ctx, "evs's restart")
			stock.cuts++
		}
		rules.designations(ctx, sam)
		rules.sshKeys(ctx, samId, sam, taraId, tara)

		// a new base, which a service that starts now reads in place of the log
		admission.Fold(true)
		rules.agree(ctx, "a new base")
		late := rules.openGate("evs")
		rules.gates = append(rules.gates, late)
		rules.agree(ctx, "a service's start at the new base")

		// Sam leaves, and his enclave's devices go with his own
		before := admission.State()
		rules.land(ctx, "Sam's removal", owner, bridge.SignedType_SIGNED_MEMBER_REVOKE, admission.MemberRevoke(samId))
		for _, device := range rules.devices {
			row := admission.State().SidecarRow(device.SidecarId)
			gone := bytes.Equal(row.GetMemberId(), samId.Bytes()) && before.SidecarRow(device.SidecarId).GetRevokedAt() == 0
			if gone != (row.GetRevokedAt() == admission.Tip().GetVersion()) {
				t.Errorf("%s was revoked at %d by Sam's removal at %d", device.Name, row.GetRevokedAt(), admission.Tip().GetVersion())
			}
		}
		deviceNames := map[sidecar.Id]string{}
		for _, device := range rules.devices {
			deviceNames[device.SidecarId] = device.Name
		}
		closing.expect(userEnc6Network(admission, deviceNames, rules.statements))
		closing.finish(ctx, t)
		stock.completed = !t.Failed()
	})
}

// The admission's shape, its signers and its tag's claim.
func (self *userEnc6Rules) admissions(ctx context.Context, samId sidecar.Id, sam *sidecartest.AdmissionDevice, taraId sidecar.Id, tara *sidecartest.AdmissionDevice) {
	t := self.t
	t.Helper()
	owner, admit := self.admission.Owner(), bridge.SignedType_SIGNED_SIDECAR_ADMIT
	buildId := self.admission.Id("sam's build enclave")
	first := self.incarnation("the build enclave's first run")
	self.devices, self.enclaves = append(self.devices, first), append(self.enclaves, buildId)
	self.land(ctx, "the first run's admission", sam, admit, self.agents(first, samId, buildId))
	row, claim := self.admission.State().SidecarRow(first.SidecarId), self.admission.State().EnclaveTagClaim(sidecar.EnclaveIdTagAtom(buildId))
	if enclave, ok := sidecar.ConfigRowEnclaveAdmission(row); !ok || !enclave.Agents || enclave.MemberId != samId || enclave.EnclaveTagId != sidecar.EnclaveIdTagAtom(buildId) {
		t.Errorf("the first run's row is %v", row)
	}
	if claim == nil || claim.GetAdmins() || !bytes.Equal(claim.GetMemberId(), samId.Bytes()) || !bytes.Equal(claim.GetSidecarId(), first.SidecarId.Bytes()) {
		t.Errorf("the build enclave's tag is claimed by %v", claim)
	}
	if self.admission.State().EnclaveTagClaim(sidecar.EnclaveTagAtom()) != nil {
		t.Error("the tag of every enclave was claimed")
	}

	for _, shape := range []struct {
		name   string
		change func(admission *protocol.SidecarAdmit)
	}{
		{name: "read only", change: func(admission *protocol.SidecarAdmit) {
			admission.Capabilities |= uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY)
		}},
		{name: "invited", change: func(admission *protocol.SidecarAdmit) {
			admission.Capabilities |= uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED)
		}},
		{name: "ephemeral", change: func(admission *protocol.SidecarAdmit) { admission.Ephemeral = true }},
		{name: "with no end", change: func(admission *protocol.SidecarAdmit) { admission.NotAfter = 0 }},
		{name: "with a third tag", change: func(admission *protocol.SidecarAdmit) {
			admission.TagIds = append(admission.TagIds, self.admission.Id("a third tag").Bytes())
		}},
		{name: "without the enclaves' tag", change: func(admission *protocol.SidecarAdmit) {
			admission.TagIds = [][]byte{self.admission.Id("some tag").Bytes(), sidecar.EnclaveIdTagAtom(buildId).Bytes()}
		}},
		{name: "naming nobody", change: func(admission *protocol.SidecarAdmit) { admission.MemberId = nil }},
		{name: "without the enclave's capability", change: func(admission *protocol.SidecarAdmit) { admission.Capabilities = 0 }},
	} {
		statement := self.agents(self.incarnation("a run "+shape.name), samId, self.admission.Id("an enclave "+shape.name))
		shape.change(statement)
		self.refuse(ctx, sam, admit, statement, sidecar.ErrConfigRule)
	}

	readOnly := self.admission.Device("sam's read-only tablet", samId)
	self.admission.AdmitDevice(owner, readOnly, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY))
	self.statements = append(self.statements, "sidecar_admit by "+owner.Name)
	self.devices = append(self.devices, readOnly)
	for _, signed := range []struct {
		name   string
		signer *sidecartest.AdmissionDevice
		want   error
	}{
		{name: "Sam's read-only tablet", signer: readOnly, want: sidecar.ErrConfigReadOnly},
		{name: "the enclave itself", signer: first, want: sidecar.ErrConfigAuthority},
		{name: "Tara", signer: tara, want: sidecar.ErrConfigAuthority},
		{name: "the Owner alone", signer: owner, want: sidecar.ErrConfigAuthority},
	} {
		self.refuse(ctx, signed.signer, admit, self.agents(self.incarnation("a run signed by "+signed.name), samId, buildId), signed.want)
	}

	// the tag is Sam's: his next run takes it, and nobody else's does
	self.refuse(ctx, tara, admit, self.agents(self.incarnation("tara's run"), taraId, buildId), sidecar.ErrConfigAuthority)
	self.refuse(ctx, owner, admit, self.indexer(self.incarnation("an indexer's run under sam's tag"), buildId), sidecar.ErrConfigAuthority)
	self.refuse(ctx, owner, admit, self.admission.Admission(self.incarnation("a server under sam's tag"), []sidecar.Id{sidecar.EnclaveIdTagAtom(buildId)}, false,
		self.admission.Clock().Now().Add(time.Hour).UnixMilli(), 0), sidecar.ErrConfigRule)
	second := self.incarnation("the build enclave's second run")
	self.devices = append(self.devices, second)
	self.land(ctx, "the second run's admission", sam, admit, self.agents(second, samId, buildId))
	if runs := self.admission.State().EnclaveIncarnations(sidecar.EnclaveIdTagAtom(buildId)); !slices.Equal(runs, []sidecar.Id{first.SidecarId, second.SidecarId}) {
		t.Errorf("the build enclave's runs are %v", runs)
	}
	// the first run is lost: Sam ends it, and Tara cannot
	revoke := bridge.SignedType_SIGNED_SIDECAR_REVOKE
	self.refuse(ctx, tara, revoke, self.admission.Revocation(first, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST, 0), sidecar.ErrConfigAuthority)
	self.land(ctx, "the first run's end", sam, revoke, self.admission.Revocation(first, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST, 0))
}

// The network's indexer enclave and its designation.
func (self *userEnc6Rules) designations(ctx context.Context, sam *sidecartest.AdmissionDevice) {
	t := self.t
	t.Helper()
	owner, admit, set := self.admission.Owner(), bridge.SignedType_SIGNED_SIDECAR_ADMIT, bridge.SignedType_SIGNED_INDEXER_SET
	indexerId, otherId := self.admission.Id("the indexer enclave"), self.admission.Id("another indexer enclave")
	self.enclaves = append(self.enclaves, indexerId, otherId)
	first, second := self.incarnation("the indexer's first run"), self.incarnation("the indexer's second run")
	self.refuse(ctx, sam, admit, self.indexer(self.incarnation("sam's indexer"), otherId), sidecar.ErrConfigAuthority)
	self.devices = append(self.devices, first)
	self.land(ctx, "the indexer's admission", owner, admit, self.indexer(first, indexerId))
	if claim := self.admission.State().EnclaveTagClaim(sidecar.EnclaveIdTagAtom(indexerId)); !claim.GetAdmins() || len(claim.GetMemberId()) != 0 {
		t.Errorf("the indexer's tag is claimed by %v", claim)
	}

	self.land(ctx, "the indexer's designation", owner, set, self.designation(indexerId, false))
	running := func(what string, want *sidecartest.AdmissionDevice) {
		t.Helper()
		indexer, ok := self.admission.State().EnclaveIndexer(self.admission.Clock().Now().UnixMilli(), 24*time.Hour, nil)
		if !ok || indexer.EnclaveId != indexerId || !indexer.HasRunning || indexer.Running != want.SidecarId || !indexer.Receiving {
			t.Errorf("after %s the network's indexer is %+v, %t", what, indexer, ok)
		}
	}
	running("its designation", first)
	self.refuse(ctx, owner, set, self.designation(otherId, false), sidecar.ErrConfigRule)
	self.refuse(ctx, sam, set, self.designation(indexerId, false), sidecar.ErrConfigAuthority)
	personal := self.designation(indexerId, false)
	personal.Scope = protocol.IndexerScope_INDEXER_SCOPE_MEMBER
	self.refuse(ctx, owner, set, personal, sidecar.ErrConfigRule)
	both := self.designation(indexerId, false)
	both.SidecarId = first.SidecarId.Bytes()
	self.refuse(ctx, owner, set, both, sidecar.ErrConfigRule)

	// a second run joins, and serves on alone once the first has ended
	self.devices = append(self.devices, second)
	self.land(ctx, "the indexer's second run", owner, admit, self.indexer(second, indexerId))
	running("its second run joined", first)
	self.land(ctx, "the end of the indexer's first run", owner, bridge.SignedType_SIGNED_SIDECAR_REVOKE,
		self.admission.Revocation(first, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED, 0))
	running("its first run ended", second)
	self.land(ctx, "the end of the designation", owner, set, self.designation(indexerId, true))
	if indexer, ok := self.admission.State().EnclaveIndexer(self.admission.Clock().Now().UnixMilli(), 24*time.Hour, nil); ok {
		t.Errorf("a designation that ended still names %+v", indexer)
	}
	self.land(ctx, "another designation", owner, set, self.designation(otherId, false))
}

// The ssh keys of a device, of an enclave and of the indexer.
func (self *userEnc6Rules) sshKeys(ctx context.Context, samId sidecar.Id, sam *sidecartest.AdmissionDevice, taraId sidecar.Id, tara *sidecartest.AdmissionDevice) {
	t := self.t
	t.Helper()
	register, revoke := bridge.SignedType_SIGNED_KEY_REGISTER, bridge.SignedType_SIGNED_KEY_REVOKE
	named := func(name string) *sidecartest.AdmissionDevice {
		index := slices.IndexFunc(self.devices, func(device *sidecartest.AdmissionDevice) bool { return device.Name == name })
		return self.devices[index]
	}
	enclave, indexer, readOnly := named("the build enclave's second run"), named("the indexer's second run"), named("sam's read-only tablet")
	for _, own := range []struct {
		label    string
		signer   *sidecartest.AdmissionDevice
		memberId sidecar.Id
	}{
		{label: "sam's key", signer: sam, memberId: samId},
		{label: "the enclave's host key", signer: enclave, memberId: samId},
		{label: "the indexer's host key", signer: indexer},
	} {
		keyId := self.admission.Id(own.label).Bytes()
		self.keys = append(self.keys, keyId)
		self.land(ctx, own.label, own.signer, register, self.sshKey(own.label, own.memberId))
		if key := self.admission.State().RegisteredKey(keyId); key == nil || !bytes.Equal(key.GetSigner(), own.signer.SidecarId.Bytes()) ||
			key.GetPurpose() != bridge.KeyPurpose_KEY_PURPOSE_SSH || key.GetRevokedAt() != 0 {
			t.Errorf("%s stands as %v", own.label, key)
		}
	}
	self.refuse(ctx, sam, register, self.sshKey("a key for tara", taraId), sidecar.ErrConfigRule)
	self.refuse(ctx, indexer, register, self.sshKey("an indexer's key for sam", samId), sidecar.ErrConfigRule)
	self.refuse(ctx, readOnly, register, self.sshKey("the tablet's key", samId), sidecar.ErrConfigReadOnly)
	self.refuse(ctx, sam, register, self.sshKey("sam's key", samId), sidecar.ErrConfigRule)
	signing := self.sshKey("the enclave's signing key", samId)
	signing.Purpose = bridge.KeyPurpose_KEY_PURPOSE_SSHSIG
	self.refuse(ctx, enclave, register, signing, sidecar.ErrConfigAuthority)
	short := self.sshKey("a short key", samId)
	short.PublicKey = short.PublicKey[:31]
	self.refuse(ctx, sam, register, short, sidecar.ErrConfigRule)

	hostKeyId := self.admission.Id("the enclave's host key").Bytes()
	self.refuse(ctx, tara, revoke, &protocol.KeyRevoke{Header: self.admission.Header(), KeyId: hostKeyId}, sidecar.ErrConfigAuthority)
	self.land(ctx, "the end of the enclave's host key", enclave, revoke, &protocol.KeyRevoke{Header: self.admission.Header(), KeyId: hostKeyId})
	if key := self.admission.State().RegisteredKey(hostKeyId); key.GetRevokedAt() != self.admission.Tip().GetVersion() {
		t.Errorf("the enclave's host key was revoked at %d", key.GetRevokedAt())
	}
}

// The store served from the enclave's own disk through a move, no push lost.
func TestE2eUserEnc6StoreDisk(t *testing.T) {
	t.Skip("not run: the store on an own-cloud enclave's disk opens only in the measured guest. EnclaveCloudStore mounts a dm-crypt block " +
		"device as root under the ur_enclave build (sidecar/enclave_cloud_store.go), and this container has neither; TestE2eUserEnc6Store " +
		"holds the designation, the move's order and the delete, the designation signed as the Owner's app signs it")
}

// What a machine of Sam's own reads from the disk once it has it.
func TestE2eUserEnc6DiskRead(t *testing.T) {
	t.Skip("not run: the store's key opens only in an admitted incarnation of the enclave, and what the disk shows to any other machine is " +
		"dm-crypt's, which needs a block device, root and the ur_enclave build (sidecar/enclave_cloud_store.go); this container has none")
}

// A real machine on each cloud.
func TestE2eUserEnc6Live(t *testing.T) {
	t.Skip("not run: needs Google Cloud and AWS accounts, published ur-enclave images and a release that signs what they measure to on " +
		"Google's n2d and c3 machines (enclave-measurements.json, format 2; sidecar/cloud_release_measurements.go), which no release does. " +
		"Until then no build names a source of a release's files (CloudEnclaveSettings.Release), and Google Cloud's SEV-SNP machines hold no " +
		"enclave, and no default Google Cloud shape names a TDX machine (sidecar/cloud_settings.go). TestE2eUserTee10MilanCustodian and " +
		"TestE2eUserScope4GoogleSnp make one on fake clouds")
}
