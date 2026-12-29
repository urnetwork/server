//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_test.go -- our server for the journeys of a person who has one app (sdk's cgo/alone/, INTEGRATION.md). It runs
// until it is told to stop, at the addresses of the host table this program and the apps are built with, and has no account.
// The apps are processes of their own and reach it as they reach the real one.
//
// Its control address stands for what comes to a person from outside their device and for nothing else: the mail with the
// sign-up's code, a payment that has arrived, days that pass (alone_world_people_test.go), what our team does
// (alone_world_rest_test.go), a wake that has come for a phone (alone_world_wake_test.go), and the mail and the calendars outside
// (alone_world_mail_test.go); and, with the internet's names
// in its container, what a scripted model says (alone_world_compute_test.go), what a person does at a git host
// (alone_world_git_test.go) and what a service that they connect has heard (alone_world_service_test.go). It approves nothing and
// lets no device in, but for the Owner of another person's Team, who lets the invited person's in and sets the Team's mail up
// (alone_world_indexer_test.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// The folder in which the server says where it is, absolute.
const aloneWorldEnv = "URNETWORK_ALONE_WORLD_DIRECTORY"

// How long it runs at most.
const aloneWorldTimeout = 2 * time.Hour

func TestAloneWorld(t *testing.T) {
	directory := os.Getenv(aloneWorldEnv)
	if directory == "" {
		t.Skip("set " + aloneWorldEnv + ": the sdk's journeys run beside this one")
	}
	// before anything reads the platform's authorities
	internet := (*aloneServices)(nil)
	if os.Getenv(aloneWorldInternetEnv) != "" {
		internet = newAloneServices(t, directory)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), aloneWorldTimeout)
		defer cancel()
		settings := &userTerminalSettings{internet: os.Getenv(userTerminalProofCheckEnv) != "", rootKey: aloneRootKey(t),
			// Sidecar is open for everybody, and an earlier sign-in is a limited one, as at the release (session/AUTH.md,
			// section 4). The services read the features that the apps' first record turns on, without which no network whose
			// storage is with us starts. The storage format is the release's only one (owner decision 1583): with the earlier
			// one no secret, calendar or provider key can be saved on our storage. What was replaced is deleted for real from
			// the first day (owner decision 1585). A network may move its storage to our servers, without which no Team is sold to
			// one that keeps it on a phone or a Mac, and files are deleted after a plan's end, as at the release
			sidecarYamlLines: []string{worldAuthFeaturesForBuild(), "  availability: {enabled: true}", "  wake: {enabled: true}", "  escrow_draw_order: {enabled: true}",
				"  format2: {purge: on, drop: on}", "  storage_move: {enabled: true}", "  downgrade_grace: {mode: on}",
				"  full_sign_ins_since: " + server.NowUtc().Add(-time.Hour).Format(time.RFC3339)}}
		// Teams are sold only while that order holds (DESIGN.md 20.9). On a server that runs for days it has held for
		// longer than the 90 s that credit waits for; this one forgets the wait, and the world's own sidecar.yml says on
		t.Cleanup(model.Testing_SetEscrowDrawOrder(true))
		// Every sign-in begins a session, as at the release: by it the server tells the person's own devices, to which it shows
		// what a network that keeps its own storage spent, from those that a key added. The test's vault says nothing of it
		t.Cleanup(session.Testing_SetSessionCreationEnabled(true))
		// A network that signs up gets the day's free data, as pro.yml's free.data gives it. The test's stack has no pro.yml,
		// and without data no two devices of a network can reach each other
		freeData := model.Pro().Free.Data
		model.Pro().Free.Data = 30 * model.Gib
		t.Cleanup(func() { model.Pro().Free.Data = freeData })
		// api is built with stage 2's tag at the release: every network can set up a device
		t.Cleanup(model.Testing_SetSidecarStage2Live(true))
		settings.world = func(settings *WorldSettings) {
			if settings.T3.Exchange == nil {
				settings.T3.Exchange = sidecart3.DefaultExchangeSettings()
			}
			// connect admits our one browser page, by the origin that a release's connect.yml names
			settings.T3.Exchange.Handler.SessionAdmissionOrigin.BrowserOrigins = []string{"https://sidecar.ur.io"}
			// the plans' own numbers of devices connected at once (owner decision 1511), enforced as at the release
			settings.T3.SidecarLimits.FreeDevices, settings.T3.SidecarLimits.ProDevices = 4, 2000
			if internet != nil {
				aloneComputeSettings(settings)
				settings.Blocks = withoutDnsBlocks(settings.Blocks)
			}
		}
		if internet != nil {
			// before the API is mounted, and until it is gone
			t.Cleanup(publishAloneSearchTerms())
		}
		// with the real check of mail proofs where its program was built
		aloneWebAddresses(t)
		world, client, listener := newUserTerminalWorld(t, settings)
		listener = &aloneHomeListener{Listener: listener}
		web := newAloneWeb(ctx, world)
		rest := newAloneRest(t, world)
		people := newAlonePeople(t, world)
		parts := []aloneControlled{people, rest, newAloneCompany(t, world), aloneAsked{}, newAloneWakes(t, ctx, world), newAloneIndexers(ctx, world), alonePlanEnd{}}
		search, service := (*aloneSearch)(nil), (*aloneService)(nil)
		if internet != nil {
			edge := startAloneEdge(t, world)
			defer edge.stop()
			parts = append(parts, edge, newAloneAssistants(edge))
			internet.services[aloneAuthorityHost] = edge.authority(t)
			internet.services[aloneSupportHost] = rest.support.Handler()
			serveAloneEngine(t, ctx, internet)
			compute := newAloneCompute(t, ctx, world, internet)
			search = compute.search
			// what a person connects once (alone_world_service_test.go)
			service = newAloneService(t, compute.model)
			parts = append(parts, compute, compute.computers, &aloneStorage{compute: compute}, newAloneGit(t), search, service, newAloneX(t, internet))
			// one App Store, since our server trusts one
			money := newAloneMoney(t, world, compute, internet, people)
			parts = append(parts, money, &aloneAppStore{stores: money.stores, play: money.play, money: money})
		} else {
			parts = append(parts, newAloneAppStore(t))
		}
		_, caPath := startS5PlatformProxyWithIngress(t, world, client, directory, listener)
		parts = append(parts, newAloneInternet(t, ctx, world, caPath, web, search, service), web)
		trustPath := ""
		if internet != nil {
			internet.trust(t, caPath)
			trustPath = internet.trustPath
		}

		mailbox := &aloneMailbox{codes: map[string]chan string{}}
		previous := controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		t.Cleanup(func() { controller.SetMessageSender(previous) })

		stopped := make(chan struct{})
		control := httptest.NewServer(aloneControl(mailbox, sync.OnceFunc(func() { close(stopped) }), parts...))
		t.Cleanup(control.Close)
		api, err := url.Parse(client.ApiUrl)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(map[string]string{"host_name": strings.TrimPrefix(api.Hostname(), "api."), "api_url": client.ApiUrl,
			"platform_url": client.PlatformUrl, "ca_file": caPath, "control_url": control.URL, "trust_file": trustPath})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(directory, "world.json")
		if err := os.WriteFile(path+".new", encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		select {
		case <-stopped:
		case <-ctx.Done():
			t.Fatal("nobody stopped the server")
		}
	})
}

// The mail of every account: each address and the sign-up codes sent to it.
type aloneMailbox struct {
	stateLock sync.Mutex
	codes     map[string]chan string
}

func (self *aloneMailbox) of(address string) chan string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.codes[address] == nil {
		self.codes[address] = make(chan string, 8)
	}
	return self.codes[address]
}

func (self *aloneMailbox) SendAccountMessageTemplate(address string, template controller.Template, _ ...any) error {
	verification, ok := template.(*controller.AuthVerifyTemplate)
	if !ok {
		return nil
	}
	select {
	case self.of(address) <- verification.VerifyCode:
		return nil
	default:
		return errors.New("nobody reads this mailbox")
	}
}

// A payment names the country it came from, as the stores' and the cards' do (controller/network_billed_region.go), and
// everybody here lives in the United States. Without it a network counts as one of the EEA, where no model runs on a machine
// whose holder isn't named.
func alonePaidFromHome(ctx context.Context, networkId server.Id) error {
	if failure := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.SetNetworkBilledRegionInTx(tx, ctx, networkId, server.NowUtc(), "US")
		})
	}); failure != nil {
		return fmt.Errorf("where the payment came from isn't kept: %v", failure)
	}
	return nil
}

// A part of the world with addresses of its own.
type aloneControlled interface {
	control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error)))
}

func aloneControl(mailbox *aloneMailbox, stop func(), parts ...aloneControlled) http.Handler {
	mux := http.NewServeMux()
	of := func(path string, do func(ctx context.Context, value func(name string) string) (string, error)) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			answer, err := do(r.Context(), r.URL.Query().Get)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, answer)
		})
	}
	of("/code", func(ctx context.Context, value func(name string) string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		select {
		case code := <-mailbox.of(value("address")):
			return code, nil
		case <-ctx.Done():
			return "", errors.New("no code has come")
		}
	})
	of("/pay", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		if plan := value("plan"); plan != "pro" && plan != "compute" {
			return "", fmt.Errorf("no payment for %q here yet", plan)
		}
		if err := worldVerifyNetwork(ctx, networkId, true, 1024*1024*1024, 100_000_000, 30*24*time.Hour); err != nil {
			return "", err
		}
		if value("plan") == "compute" {
			if failure := server.HandleError(func() {
				model.Testing_SetNetworkComputePlan(ctx, networkId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, server.NowUtc())
			}); failure != nil {
				return "", fmt.Errorf("the compute plan isn't kept: %v", failure)
			}
		}
		return "", alonePaidFromHome(ctx, networkId)
	})
	of("/age", func(ctx context.Context, value func(name string) string) (string, error) {
		networkId, err := server.ParseId(value("network_id"))
		if err != nil {
			return "", err
		}
		days, err := strconv.Atoi(value("days"))
		if err != nil {
			return "", err
		}
		return "", worldAgeNetwork(ctx, networkId, time.Duration(days)*24*time.Hour)
	})
	for _, part := range parts {
		part.control(of)
	}
	of("/stop", func(context.Context, func(name string) string) (string, error) {
		stop()
		return "", nil
	})
	return mux
}
