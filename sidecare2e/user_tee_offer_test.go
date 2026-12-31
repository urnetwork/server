//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-6: the create sheet names who holds each machine and what that holder could read, and nothing is created before
// the person has acknowledged it. The stock broker creates at Cathedral alone, so these cases hold a pick of another
// provider to being refused there with nothing created, and name what waits.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTeeOfferProvider   = "hippius"
	userTeeOfferDisclosure = "enclave:" + userTeeOfferProvider
	userTeeOfferShape      = "cpu-1"
	userTeeOfferRegion     = "Germany"
	// An AMD machine too, and the dearest: the list by processor and the list by price place it at opposite ends.
	userTeeOfferDearest = "fixture-cloud"
	// an hour at Cathedral, twice the anonymous holder's
	userTeeOfferHourNanoUsd = int64(6_000_000)

	userTeeOfferMembers = "Its holder could read every member’s mail it receives."
	userTeeOfferLine    = "Whoever holds this machine could read everything your devices hold, by an attack no check can detect."
	userTeeOfferHolder  = "anonymous holder · seller says it’s in " + userTeeOfferRegion + " · " + userTeeOfferLine

	// what the shared close calls the two surfaces
	userTeeOfferCreate  = "ur enclave create"
	userTeeOfferCard    = "the create's approval"
	userTeeOfferRegions = "her cloud's regions"
	userTeeOfferOwn     = "an enclave in her own cloud"
)

// Dana's laptop as the create sheet's host: the offers it lists, the stock broker's own create behind them, and her
// phone, on which each request waits.
type userTeeOffers struct {
	dana  *userTeePerson
	rooms *payEnclaves
	gate  *sidecar.ApprovalGate
	phone *sidecar.ApprovalApprover
	// each request the launcher filed, which it then waits on, and her answer to it
	filed   chan sidecar.Id
	decided chan struct{}

	stateLock sync.Mutex
	// The provider the broker names in place of the picked one, empty for none.
	instead string
	// What the broker answered each create it was sent.
	refusals []error
}

// What the provider asks for an hour.
func (self *userTeeOffers) hour(provider string) int64 {
	switch provider {
	case userTeeOfferProvider:
		return userTeeOfferHourNanoUsd / 2
	case userTeeOfferDearest:
		return userTeeOfferHourNanoUsd * 2
	}
	return userTeeOfferHourNanoUsd
}

// See sidecar.EnclaveShapeSource. The dearest comes first, as a catalog in any order may have it.
func (self *userTeeOffers) EnclaveShapes(ctx context.Context) ([]*sidecar.EnclaveShape, error) {
	return []*sidecar.EnclaveShape{
		{Provider: userTeeOfferDearest, ShapeId: userTeeOfferShape, Cpu: sidecar.ComputePolicyCpuSnp, Label: string(sidecar.ComputeLabelAp), HourNanoUsd: self.hour(userTeeOfferDearest)},
		{Provider: sidecar.EnclaveProviderCathedral, ShapeId: userTeeOfferShape, HourNanoUsd: self.hour(sidecar.EnclaveProviderCathedral)},
		{Provider: userTeeOfferProvider, ShapeId: userTeeOfferShape, Cpu: sidecar.ComputePolicyCpuSnp, Label: string(sidecar.ComputeLabelAp),
			HourNanoUsd: self.hour(userTeeOfferProvider), RegionClaim: userTeeOfferRegion},
	}, ctx.Err()
}

// Names the provider that is offered in place of the one asked for.
func (self *userTeeOffers) setInstead(provider string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.instead = provider
}

// See sidecar.EnclaveLaunchHost.
func (self *userTeeOffers) Quote(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	self.stateLock.Lock()
	provider := self.instead
	self.stateLock.Unlock()
	if provider == "" {
		provider = review.Provider
	}
	shapes, err := self.EnclaveShapes(ctx)
	if err != nil {
		return sidecar.EnclaveLaunchQuote{}, err
	}
	index := slices.IndexFunc(shapes, func(shape *sidecar.EnclaveShape) bool {
		return shape.Provider == provider && shape.ShapeId == review.Shape
	})
	if index < 0 {
		return sidecar.EnclaveLaunchQuote{}, sidecar.ErrEnclaveShapeUnoffered
	}
	return sidecar.EnclaveLaunchQuote{Provider: provider, Label: shapes[index].Label, RegionClaim: shapes[index].RegionClaim,
		HourNanoUsd: shapes[index].HourNanoUsd, StoppedIncarnation: review.Incarnation - 1, Store: review.Store}, nil
}

// See sidecar.EnclaveLaunchHost: files the request and waits for the phone's answer.
func (self *userTeeOffers) Decide(ctx context.Context, canonical []byte) (*bridge.Signed, error) {
	stored, err := sidecar.ParseStoredCanonicalAction(canonical)
	if err != nil {
		return nil, err
	}
	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskHigh, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		return nil, err
	}
	action.Effect = enclaveUnapprovedEffect{}
	var pending *sidecar.ApprovalPendingError
	if err := self.dana.running.Authorize(ctx, action, nil); !errors.As(err, &pending) {
		return nil, fmt.Errorf("the create waited for no approval: %w", err)
	}
	if err := flushCaseRecord(ctx, self.dana.writer); err != nil {
		return nil, err
	}
	select {
	case self.filed <- pending.ApprovalId:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-self.decided:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	decision, err := self.dana.writer.Approvals().Decision(ctx, pending.ApprovalId)
	if err != nil {
		return nil, err
	}
	if decision == nil {
		return nil, errors.New("the phone's decision did not reach the laptop")
	}
	return decision.Signed, nil
}

// See sidecar.EnclaveLaunchHost: the broker takes the exact approved bytes, and a refusal of it creates nothing.
func (self *userTeeOffers) Run(ctx context.Context, review sidecar.EnclaveLaunchReview, canonical []byte, effectKey []byte) ([]byte, error) {
	spend, ok := sidecar.ApprovalSpendFromContext(ctx)
	if !ok {
		return nil, sidecar.ErrSidecarEffectNotDone
	}
	role := protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS
	if review.Role == "indexer" {
		role = protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER
	}
	request, err := self.rooms.request(computeservice.EnclaveIncarnation{
		NetworkId: review.NetworkId, EnclaveId: review.EnclaveId, Incarnation: review.Incarnation,
	}, role, review.ReserveMonth)
	if err != nil {
		return nil, err
	}
	request.ApprovedAction = canonical
	request.Authorization = &computeservice.EnclaveAuthorization{ApprovalId: spend.ApprovalId}
	if copy(request.Authorization.EffectKey[:], effectKey) != len(request.Authorization.EffectKey) {
		return nil, sidecar.ErrSidecarEffectNotDone
	}
	// as the device's own host says before it asks the broker
	sidecar.EnclaveSellerAsked(ctx)
	if _, err := self.rooms.rooms.Create(ctx, request); err != nil {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.refusals = append(self.refusals, err)
		return nil, errors.Join(sidecar.ErrSidecarEffectNotDone, err)
	}
	return review.EnclaveId.Bytes(), nil
}

// See sidecar.EnclaveLaunchHost.
func (self *userTeeOffers) Lookup(context.Context, []byte, []byte) (*sidecar.SidecarOutcome, error) {
	return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
}

// One of ur daemon's enclave methods, whose registration is the command's own: a launch outlasts the 30 s a call may
// take, since the daemon sees a machine that was asked for through.
func userTeeOfferMethod[Params any](name string, confirm bool, run func(context.Context, *Params) (any, error)) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: name, Confirm: confirm, Finishes: name == "enclave.launch", Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		if confirm && !call.Confirmed {
			return nil, sidecar.ErrHarnessPersonOnly
		}
		params := new(Params)
		if err := json.Unmarshal(call.Params, params); err != nil {
			return nil, err
		}
		return run(ctx, params)
	}}
}

// The enclave methods of ur daemon that running's host backs: what it offers, a review, a create and the cards.
func userTeeOfferMethods(running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	type network struct {
		Name string `json:"name"`
	}
	type launch struct {
		Spec   sidecar.EnclaveLaunchSpec    `json:"spec"`
		Review *sidecar.EnclaveLaunchReview `json:"review"`
	}
	return []*sidecar.DaemonMethod{
		userTeeOfferMethod("enclave.machines", false, func(ctx context.Context, _ *network) (any, error) {
			launcher, err := running.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Machines(ctx)
		}),
		userTeeOfferMethod("enclave.launch_plan", false, func(ctx context.Context, params *launch) (any, error) {
			launcher, err := running.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Plan(ctx, params.Spec)
		}),
		userTeeOfferMethod("enclave.launch", true, func(ctx context.Context, params *launch) (any, error) {
			launcher, err := running.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			if params.Review == nil {
				return nil, sidecar.ErrHarnessPersonOnly
			}
			if err := launcher.Launch(ctx, params.Spec, *params.Review, sidecar.SidecarActConfirmed); err != nil {
				return nil, err
			}
			return map[string]any{"enclave_id": params.Review.EnclaveId}, nil
		}),
		userTeeOfferMethod("enclave.list", false, func(ctx context.Context, params *network) (any, error) {
			cards, err := running.EnclaveSummaries(ctx, params.Name, "")
			return map[string]any{"cards": cards}, err
		}),
	}
}

// Puts the offers on the person's laptop, for her app, her terminal and her agents.
func (self *userTeePerson) openOffers(ctx context.Context) *userTeeOffers {
	t := self.world.t
	t.Helper()
	gate, err := self.world.InstallApprovalGate(ctx, self.device)
	if err != nil {
		t.Fatal(err)
	}
	phone := self.network.Clients[1].Sidecar()
	registry, err := phone.ComputeDisclosureRegistry()
	if err != nil {
		t.Fatal(err)
	}
	approver, err := phone.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	offers := &userTeeOffers{
		dana: self, gate: gate, filed: make(chan sidecar.Id), decided: make(chan struct{}),
		phone: approver.WithDisclosureLines(enclaveFixtureDisclosureLines{registry: registry}).ForHost(sidecar.ApprovalHostAppLocal),
		rooms: newPayEnclavesOfShape(self.world.computeLedgerWorld, self.device, userTeeOfferShape, userTeeOfferHourNanoUsd/2),
	}
	remove, err := self.running.InstallEnclaveLaunchHost(offers)
	if err != nil {
		t.Fatalf("put the enclave offers on the laptop: %v", err)
	}
	t.Cleanup(remove)

	for _, method := range userTeeOfferMethods(self.running) {
		if err := self.cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return offers
}

// The request's card once her phone shows it, the whole action in the words she decides on, and the hash that names it.
func (self *userTeeOffers) card(ctx context.Context, approvalId sidecar.Id) (string, string) {
	t := self.dana.world.t
	t.Helper()
	card, requestSha256 := "", ""
	awaitPassiveVaultT3(t, ctx, "the create's approval on Dana's phone", func(ctx context.Context) (bool, error) {
		items, err := self.phone.Pending(ctx)
		if err != nil {
			return false, err
		}
		index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
			return item.ApprovalId == approvalId && item.Render != nil && item.Render.Whole()
		})
		if index < 0 {
			return false, nil
		}
		if kind := items[index].Render.Kind; kind != sidecar.SidecarActionEnclaveCreate {
			return false, fmt.Errorf("the phone shows a request of kind %d", kind)
		}
		card, requestSha256 = items[index].Render.Text(), items[index].RequestSha256
		return true, nil
	})
	return card, requestSha256
}

// Dana's answer on her phone to the card it showed her, carried to the laptop's gate.
func (self *userTeeOffers) answer(ctx context.Context, approvalId sidecar.Id, requestSha256 string, decision string) {
	t := self.dana.world.t
	t.Helper()
	if err := self.phone.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: decision, RequestSha256: requestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Dana answers %s on her phone: %v", decision, err)
	}
	answers, err := self.dana.network.Clients[1].Sidecar().Record()
	if err == nil {
		err = flushCaseRecord(ctx, answers)
	}
	if err == nil {
		err = self.gate.Inbox().Poll(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// Nothing waits on her phone, no machine runs, no card stands, and the broker was sent requests creates.
func (self *userTeeOffers) requireNothingCreated(ctx context.Context, when string, requests int) {
	t := self.dana.world.t
	t.Helper()
	items, err := self.phone.Pending(ctx)
	if err != nil || len(items) != 0 {
		t.Fatalf("%s: her phone shows %d requests, %v", when, len(items), err)
	}
	machines, err := self.rooms.provider.ListVms(ctx)
	if err != nil || len(machines) != 0 {
		t.Fatalf("%s: the broker runs %d machines, %v", when, len(machines), err)
	}
	// a create that the broker refused made nothing, which whoever asked heard from it, so no card stays of it
	encoded, err := self.dana.app.Enclaves().List()
	cards := []*sidecar.EnclaveSummary{}
	if err != nil || json.Unmarshal([]byte(encoded), &cards) != nil || len(cards) != 0 {
		t.Fatalf("%s: the app shows the enclaves %s, %v", when, encoded, err)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.refusals) != requests {
		t.Fatalf("%s: the broker was sent %d creates, wanted %d: %v", when, len(self.refusals), requests, self.refusals)
	}
}

// ur enclave create at Dana's terminal, where she answers what it asks: its request's card on her phone, answered with
// decision once between has run, and what the terminal then showed.
func (self *userTeeOffers) create(ctx context.Context, decision string, between func(), answers []userFlAnswer, args ...string) (string, *userFlTerminal) {
	t := self.dana.world.t
	t.Helper()
	terminal := self.dana.cli.converseAside(ctx, answers, append([]string{"enclave", "create"}, args...)...)
	var approvalId sidecar.Id
	select {
	case approvalId = <-self.filed:
	case ended := <-terminal:
		t.Fatalf("ur enclave create %v ended before its approval: %v\n%s", args, ended.err, ended.output)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	card, requestSha256 := self.card(ctx, approvalId)
	if between != nil {
		between()
	}
	self.answer(ctx, approvalId, requestSha256, decision)
	select {
	case self.decided <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case ended := <-terminal:
		return card, ended
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return "", nil
}

// The tools the last model call of the world named to its model.
func (self *userTeeWorld) offeredTools() []string {
	self.t.Helper()
	calls := self.seller.service.Calls()
	if len(calls) == 0 {
		self.t.Fatal("no model was called")
	}
	body := struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}{}
	if err := json.Unmarshal(calls[len(calls)-1].Body, &body); err != nil {
		self.t.Fatalf("the model's request does not decode: %v", err)
	}
	names := []string{}
	for _, tool := range body.Tools {
		names = append(names, tool.Function.Name)
	}
	return names
}

// The call a turn parked or resumed, nil for none.
func (self *userTeeTurn) parked(eventType sidecar.HarnessEventType) *sidecar.HarnessParkedCall {
	for _, event := range self.events {
		if event.Type == eventType {
			return event.ParkedCall()
		}
	}
	return nil
}

// See INTEGRATION.md, TEE-6.
func TestE2eUserTee6(t *testing.T) {
	const name = "juniper-research"
	runUserTeeCase(t, 6, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Mail: true, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, "the laptop acts on each answer as it stands in her record, signed on her phone (userTeeOffers.Decide)")
		screens := closing.Screens()
		screens.Says(userTeeLaptop, userTeeOfferCreate, userTeeOfferHolder, "choose a provider with --provider", sidecar.ErrEnclaveLaunchChanged.Error())
		screens.Says(userTeePhone, userTeeOfferCard, "label AP", strings.TrimSuffix(userTeeOfferLine, "."), strings.TrimSuffix(userTeeOfferMembers, "."))
		screens.Says(userTeeLaptop, userTeeView, "It waits for her.", "She declined it.")
	}}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		showed := caseCloseRunning.Load().Screens().Showed
		plantUserTee("enclave's name", name)
		published := userTeePublishedText(t, userTeeOfferDisclosure)
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			for _, disclosure := range policy.Disclosures {
				if disclosure.Id == userTeeOfferDisclosure {
					disclosure.Locales = []*sidecar.ComputePolicyDisclosureText{published}
				}
			}
		})
		dana := world.addPerson(ctx, "user-tee-6-dana")
		offers := dana.openOffers(ctx)

		// Step 1: the offers by hourly price, each with its label, its holder and its line, and none picked for her.
		output, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, "enclave", "create", name, "--shape="+userTeeOfferShape))
		price := func(provider string) string {
			return sidecar.EnclavePriceText(uint64(offers.hour(provider))) + " an hour"
		}
		cheapest := "hippius  cpu-1  AMD SEV-SNP  AP  " + price(userTeeOfferProvider) + "  " + userTeeOfferHolder + "\n"
		dearer := "cathedral  cpu-1  CPU unspecified  unattested  " + price(sidecar.EnclaveProviderCathedral) + "  " + sidecar.EnclaveCathedralBadge + "\n"
		dearest := userTeeOfferDearest + "  cpu-1  AMD SEV-SNP  AP  " + price(userTeeOfferDearest) + "  anonymous holder · " + userTeeOfferLine + "\n"
		if err == nil || !strings.Contains(string(output), cheapest+dearer+dearest) || !strings.Contains(string(output), "choose a provider with --provider") {
			t.Fatalf("ur enclave create lists the offers as\n%s, %v", output, err)
		}
		showed(userTeeLaptop, userTeeOfferCreate, string(output))
		machines, err := dana.app.Enclaves().Machines()
		if err != nil {
			t.Fatal(err)
		}
		listed := []*sidecar.EnclaveShape{}
		if err := json.Unmarshal([]byte(machines), &listed); err != nil || len(listed) != 3 {
			t.Fatalf("the app lists the offers %s, %v", machines, err)
		}
		// The app is given AMD's machines first (QD-2002) and each price, by which its sheet sorts them.
		for index, want := range []*sidecar.EnclaveShape{
			{Provider: userTeeOfferDearest, Cpu: sidecar.ComputePolicyCpuSnp, Label: "AP"},
			{Provider: userTeeOfferProvider, Cpu: sidecar.ComputePolicyCpuSnp, Label: "AP", RegionClaim: userTeeOfferRegion},
			{Provider: sidecar.EnclaveProviderCathedral},
		} {
			want.ShapeId, want.HourNanoUsd = userTeeOfferShape, offers.hour(want.Provider)
			if *listed[index] != *want {
				t.Fatalf("the app lists %+v at %d, wanted %+v", listed[index], index, want)
			}
		}
		if plan, err := dana.app.Enclaves().LaunchPlan(`{"name":"` + name + `","shape":"cpu-1"}`); err == nil {
			t.Fatalf("the app reviews an enclave on a machine nobody picked: %s", plan)
		}

		// Step 2: before she has acknowledged what its holder could read, neither her app, her terminal nor her agent
		// gets as far as an approval.
		spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{Name: name, Shape: userTeeOfferShape, Provider: userTeeOfferProvider})
		if err != nil {
			t.Fatal(err)
		}
		plan, err := dana.app.Enclaves().LaunchPlan(string(spec))
		if err != nil {
			t.Fatal(err)
		}
		reviewed := struct {
			Review *sidecar.EnclaveLaunchReview `json:"review"`
		}{}
		if err := json.Unmarshal([]byte(plan), &reviewed); err != nil || reviewed.Review == nil || !reviewed.Review.NeedsDisclosure ||
			reviewed.Review.Provider != userTeeOfferProvider || reviewed.Review.Label != "AP" || reviewed.Review.RegionClaim != userTeeOfferRegion {
			t.Fatalf("the app's review of the pick: %s, %v", plan, err)
		}
		if created, err := dana.app.Enclaves().Create(plan); err == nil {
			t.Fatalf("the app created an enclave whose disclosure nobody read: %s", created)
		}
		pick := []string{name, "--shape=" + userTeeOfferShape, "--provider=" + userTeeOfferProvider, "--no-reserve-month"}
		read := userFlAnswer{question: "Hippius", until: "or anything else for Not now: ", reply: "not now"}
		declined := dana.cli.converse(ctx, []userFlAnswer{read}, append([]string{"enclave", "create"}, pick...)...)
		if text := strings.Join(strings.Fields(declined.output), " "); declined.err == nil || !strings.Contains(text, published.Summary) || !strings.Contains(text, "a physical attack on its memory that no check detects") {
			t.Fatalf("her terminal showed\n%s, %v", declined.output, declined.err)
		}
		arguments := map[string]any{"name": name, "shape": userTeeOfferShape, "provider": userTeeOfferProvider, "reserve_month": false}
		world.scriptPlan("start the survey's enclave")
		world.scriptTool("enclave_create", arguments)
		plantUserTee("answer", "It was not created.")
		world.script("It was not created.")
		early := dana.newAgent("survey", userTeeModel, sidecar.HarnessHedgeOff).prompt(ctx, "Start an enclave for the survey.")
		if answers := strings.Join(early.toolAnswers(), "\n"); early.failure != "" || !strings.Contains(answers, "enclave_create: ") || !strings.Contains(answers, userTeeOfferDisclosure) {
			t.Fatalf("her agent's create before the acknowledgment ended %q: %s", early.failure, answers)
		}
		offers.requireNothingCreated(ctx, "before the acknowledgment", 0)
		world.cutAt(ctx, 0, 2, dana)

		// Step 3: the broker names another provider than she picked, first in its offer and then behind her approval. Her
		// laptop refuses it before anything is sent.
		offers.setInstead(sidecar.EnclaveProviderCathedral)
		if changed, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, append([]string{"enclave", "create"}, pick...)...)); err == nil ||
			!strings.Contains(string(changed), sidecar.ErrEnclaveLaunchChanged.Error()) {
			t.Fatalf("a create the broker offers elsewhere: %s, %v", changed, err)
		} else {
			showed(userTeeLaptop, userTeeOfferCreate, string(changed))
		}
		offers.setInstead("")
		understood := read
		understood.reply = sidecar.HarnessDisclosureAcknowledgment
		confirmed := userFlAnswer{question: "Trust label AP · " + userTeeOfferHolder, reply: "y"}
		requireCard := func(card string, lines ...string) {
			t.Helper()
			showed(userTeePhone, userTeeOfferCard, card)
			for _, line := range append(lines, userTeeOfferProvider, "label AP", price(userTeeOfferProvider), "anonymous holder · "+strings.TrimSuffix(userTeeOfferLine, ".")) {
				if !strings.Contains(card, line) {
					t.Fatalf("the card on her phone lacks %q:\n%s", line, card)
				}
			}
		}
		card, terminal := offers.create(ctx, sidecar.SidecarDecisionApprove, func() { offers.setInstead(sidecar.EnclaveProviderCathedral) },
			[]userFlAnswer{understood, confirmed}, pick...)
		requireCard(card, name)
		if terminal.err == nil || !strings.Contains(terminal.output, sidecar.ErrEnclaveLaunchChanged.Error()) {
			t.Fatalf("an approved create the broker moved elsewhere ended %v:\n%s", terminal.err, terminal.output)
		}
		offers.requireNothingCreated(ctx, "after a changed provider", 0)
		offers.setInstead("")

		// Step 2, on: her acknowledgment and her approval of exactly this machine reach the broker, which can create at
		// Cathedral alone. It creates nothing, and nothing in its place.
		card, terminal = offers.create(ctx, sidecar.SidecarDecisionApprove, nil, []userFlAnswer{confirmed}, pick...)
		requireCard(card, name)
		if terminal.err == nil || strings.Contains(terminal.output, " started") {
			t.Fatalf("a create the broker cannot make ended %v:\n%s", terminal.err, terminal.output)
		}
		offers.requireNothingCreated(ctx, "after the approval", 1)
		if refusal := offers.refusals[0]; !errors.Is(refusal, computeservice.ErrEnclaveInvalid) {
			t.Fatalf("the broker refused the create with %v", refusal)
		}
		world.cutAt(ctx, 1, 2, dana)

		// Step 4, her side of it: an indexer there would read every member's mail, says her terminal and her phone, where
		// she thinks better of it. None is offered while the network's mail is off, since it would receive nothing.
		members := confirmed
		members.question += " " + userTeeOfferMembers
		indexer := []string{"juniper-search", "--shape=" + userTeeOfferShape, "--provider=" + userTeeOfferProvider, "--role=indexer", "--no-reserve-month"}
		if off, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, append([]string{"enclave", "create"}, indexer...)...)); err == nil ||
			!strings.Contains(string(off), sidecar.ErrMailReceiveNetworkOff.Error()) {
			t.Fatalf("a mail indexer's create while the network's mail is off: %s, %v", off, err)
		}
		mail, err := world.StartMail(ctx, dana.device, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, dana.device, mail, nil); err != nil {
			t.Fatal(err)
		}
		card, terminal = offers.create(ctx, sidecar.SidecarDecisionDeny, nil, []userFlAnswer{members}, indexer...)
		requireCard(card, "juniper-search", strings.TrimSuffix(userTeeOfferMembers, "."))
		if terminal.err == nil {
			t.Fatalf("a declined create ended well:\n%s", terminal.output)
		}
		offers.requireNothingCreated(ctx, "after a declined indexer", 1)

		// Step 5: her agent asks for the same machine. Its request waits with the holder and the line, the agent is told
		// nothing happened yet, and her answer is what it hears next.
		world.scriptPlan("start the survey's enclave")
		world.scriptTool("enclave_create", arguments)
		plantUserTee("answer", "It waits for her.")
		world.script("It waits for her.")
		agent := dana.newAgent("survey-again", userTeeModel, sidecar.HarnessHedgeOff)
		asked := agent.prompt(ctx, "Start the enclave for the survey now.")
		parked := asked.parked(sidecar.HarnessEventCallParked)
		if parked == nil || parked.ToolName != "enclave_create" || parked.ApprovalId == (sidecar.Id{}) || asked.failure != "" || asked.answer != "It waits for her." ||
			!strings.Contains(strings.Join(asked.toolAnswers(), "\n"), "This hasn't happened yet.") {
			t.Fatalf("her agent's create did not wait for her: %+v, %q, %q, %q", parked, asked.answer, asked.failure, asked.toolAnswers())
		}
		// and it has nothing to answer its own request with: only she can
		if tools := world.offeredTools(); !slices.Contains(tools, "enclave_create") || slices.ContainsFunc(tools, func(tool string) bool { return strings.Contains(tool, "approv") }) {
			t.Fatalf("her agent is offered the tools %q", tools)
		}
		if err := flushCaseRecord(ctx, dana.writer); err != nil {
			t.Fatal(err)
		}
		shown, requestSha256 := offers.card(ctx, parked.ApprovalId)
		requireCard(shown, name)
		plantUserTee("answer", "She declined it.")
		world.script("She declined it.")
		after := dana.events.count(agent.id)
		offers.answer(ctx, parked.ApprovalId, requestSha256, sidecar.SidecarDecisionDeny)
		told := agent.await(ctx, after)
		if resumed := told.parked(sidecar.HarnessEventCallResumed); resumed == nil || resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedDenied ||
			told.failure != "" || told.answer != "She declined it." {
			t.Fatalf("her agent's declined create came out as %+v, %q, %q", resumed, told.answer, told.failure)
		}
		offers.requireNothingCreated(ctx, "after her agent's request", 1)

		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"the enclave's name": name})
	})
}

// TEE-6, step 2: the create at Hippius, and the card that names its holder from then on.
func TestE2eUserTee6AnonymousCreate(t *testing.T) {
	t.Skip("not run: nothing creates an enclave at Hippius. The broker's orchestrator takes Cathedral's provider alone " +
		"(computeservice/enclave_orchestrator.go), its launch route and its check of an approval refuse any other name " +
		"(enclave_launch_route.go, enclave_approval.go), and so does the device's provisioner (sidecar/enclave_provision.go): CO-143, CO-145")
}

// TEE-6, step 3's evidence: a machine at another provider than the one picked.
func TestE2eUserTee6EvidenceElsewhere(t *testing.T) {
	t.Skip("not run: a brokered enclave's evidence is read only once its machine is created, and none is created at an attested provider " +
		"(TestE2eUserTee6AnonymousCreate). EnclaveVerifier's own refusal, its check \"approval\", is held by sidecar's unit tests")
}

// TEE-6, step 4: lee's own acknowledgment before the first mailbox grant.
func TestE2eUserTee6MemberGrant(t *testing.T) {
	t.Skip("not run: a member's grant names the running indexer that her device verified (sidecar/enclave_indexer_grant.go), and no indexer runs " +
		"on an anonymous holder's machine (TestE2eUserTee6AnonymousCreate). ENC-4 holds the grant's own acknowledgment on Cathedral's")
}

// How far each region's endpoint is from her phone, which stands for AWS's public ones.
type userTeeRegionTrips struct {
	stateLock sync.Mutex
	trips     map[string]time.Duration
}

// Sets how long a trip to region takes.
func (self *userTeeRegionTrips) set(region string, trip time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.trips["ec2."+region+".amazonaws.com"] = trip
}

// The trip to host, none for one the case set none for.
func (self *userTeeRegionTrips) connect(_ context.Context, host string) time.Duration {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.trips[host]
}

// Publishes a policy that also admits the release's AWS enclaves: AMD machines at AP.
func (self *userTeeWorld) publishAwsEnclaves() *computetest.FakeGceRelease {
	self.t.Helper()
	evidence := self.seller.evidence
	root := sha256.Sum256([]byte("user-tee enclave payload"))
	profile := evidence.SnpProfile("aws-snp-enclave", evidence.SnpImage("user-tee enclave"))
	profile.GuestVersion, profile.PayloadRootSha256 = aloneCloudVersion, hex.EncodeToString(root[:])
	self.publishPolicy(func(policy *sidecar.ComputePolicy) {
		policy.Providers = append(policy.Providers, &sidecar.ComputePolicyProvider{
			Id: sidecar.EnclaveProviderAws, Cpus: []string{sidecar.ComputePolicyCpuSnp}, Label: sidecar.ComputeLabelAp,
			Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession, sidecar.ComputePolicySchemeEnclaveSshSetup},
			Roots:   []*sidecar.ComputePolicyProviderRoot{}, Models: []*sidecar.ComputePolicyModel{}, Profiles: []*sidecar.ComputePolicyProfile{profile},
		})
	})
	signer, err := evidence.NewGce(nil)
	if err != nil {
		self.t.Fatal(err)
	}
	release, err := signer.Release(&computetest.FakeGceReleaseArgs{Version: aloneCloudVersion, Machines: []*computetest.FakeGceReleaseMachine{
		{Cloud: sidecar.CloudReleaseCloudAws, MachineType: userTeeAwsMachine, Vcpus: 2, Profile: profile},
	}})
	if err != nil {
		self.t.Fatal(err)
	}
	return release
}

// AWS's cpu-2.
const userTeeAwsMachine = "m6a.large"

// The disks of an enclave in a cloud account: the smallest data disk, and the machine's own two (sidecar's
// cloud_aws_price.go).
const userTeeAwsDisksGiB = 10 + sidecar.CloudAwsBootDiskGiB + sidecar.CloudEnclaveScratchGiB

// Has the devices that settings make check an enclave's image against release, as a program checks it against its own
// release's: without one no app offers an enclave in a person's own cloud. Nil leaves them as they are.
func trustUserTeeRelease(t testing.TB, settings *sidecar.CloudSettings, release *computetest.FakeGceRelease) {
	t.Helper()
	if release == nil {
		return
	}
	source, err := release.Source()
	if err != nil {
		t.Error(err)
		return
	}
	settings.SetEnclaveReleaseForTest(source, release.Keys)
}

// TEE-6's cloud wizard, on her phone: each region of an enclave in her own cloud with its price and round trip, and the
// cheapest within 50 ms of her preselected. AWS's are the regions the wizard compares.
func TestE2eUserTee6CloudRegions(t *testing.T) {
	const cheaper, dearer = "us-east-2", "eu-west-1"
	trips := &userTeeRegionTrips{trips: map[string]time.Duration{}}
	// what her devices, made once the policy is out, check the enclaves' image against
	var release *computetest.FakeGceRelease
	args := &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Cloud: func(settings *sidecar.CloudSettings) {
		trustUserTeeRelease(t, settings, release)
		// what a release names for a stack in her account: comparing regions makes none and asks AWS nothing
		settings.Aws.TemplateUrl, settings.Aws.DeviceTemplateUrl = userEnc5Template, userEnc5DeviceTemplate
		// the dated table a release carries
		settings.Aws.PriceTable = sidecar.CloudPriceTable{
			Date:                  "2026-12-01",
			VmNanoUsdPerHour:      map[string]map[string]int64{cheaper: {"m6a.large": 20_000_000}, dearer: {"m6a.large": 22_000_000}},
			DiskGibNanoUsdPerHour: map[string]int64{cheaper: 100_000, dearer: 100_000},
		}
		settings.SetRegionConnectForTest(trips.connect)
	}, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, "comparing regions is a read, which her record takes nothing of")
		closing.Screens().Says(userTeePhone, userTeeOfferRegions, cheaper, dearer, `"preferred":true`)
		closing.Screens().Says(userTeePhone, userTeeOfferRegions, sidecar.CloudCodeNotOffered, "unavailable on this device")
	}}
	runUserTeeCase(t, 6, args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		release = world.publishAwsEnclaves()
		dana := world.addPerson(ctx, "user-tee-6-regions")
		cloud := sdk.NewSidecarCloudSetupForTest(t, dana.network.Clients[1].Sidecar())
		// where her machine might stand is between her phone and her cloud
		closing := caseCloseRunning.Load()
		closing.Plant(closing.currentCapture(), "region she compares", cheaper)
		closing.Plant(closing.currentCapture(), "region she compares", dearer)
		read := func() *sdk.SidecarBytes {
			t.Helper()
			answer := make(chan *sdk.SidecarBytes, 1)
			cloud.Regions(&sdk.SidecarCloudSpec{Cloud: sidecar.CloudAws, Kind: sidecar.CloudKindAgentsEnclave, Size: "cpu-2"},
				userFindBytesCallback(func(reply *sdk.SidecarBytes, err error) {
					if err != nil {
						t.Errorf("her phone's read of the regions: %v", err)
					}
					answer <- reply
				}))
			select {
			case reply := <-answer:
				if reply == nil {
					t.Fatal("her phone read no regions")
				}
				caseCloseRunning.Load().Screens().Showed(userTeePhone, userTeeOfferRegions, string(reply.Data)+reply.Code+" "+reply.Message)
				return reply
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			return nil
		}

		// The first ask begins the read of the image's release, and says that nothing is offered until it is in.
		trips.set(cheaper, 95*time.Millisecond)
		trips.set(dearer, 12*time.Millisecond)
		awaitPassiveVaultT3(t, ctx, "the release of the enclaves' image", func(context.Context) (bool, error) {
			return read().Ok, nil
		})

		// the cheaper region at each distance from her, and the one the wizard preselects, empty for none
		for _, step := range []struct {
			cheaper   time.Duration
			dearer    time.Duration
			preselect string
		}{
			{cheaper: 95 * time.Millisecond, dearer: 12 * time.Millisecond, preselect: dearer},
			{cheaper: 50 * time.Millisecond, dearer: 12 * time.Millisecond, preselect: cheaper},
			{cheaper: 50*time.Millisecond + time.Nanosecond, dearer: 180 * time.Millisecond},
		} {
			trips.set(cheaper, step.cheaper)
			trips.set(dearer, step.dearer)
			reply := read()
			offers := []*sidecar.CloudRegionOffer{}
			if err := json.Unmarshal(reply.Data, &offers); !reply.Ok || err != nil || len(offers) != 2 {
				t.Fatalf("her phone lists the regions as %s: %s %s, %v", reply.Data, reply.Code, reply.Message, err)
			}
			for index, want := range []struct {
				region string
				hour   uint64
				trip   time.Duration
			}{
				{region: cheaper, hour: 22_000_000 + userTeeAwsDisksGiB*100_000, trip: step.cheaper},
				{region: dearer, hour: 24_200_000 + userTeeAwsDisksGiB*100_000, trip: step.dearer},
			} {
				offer := offers[index]
				if offer.Region != want.region || offer.HourNanoUsd != want.hour || offer.Preferred != (want.region == step.preselect) ||
					time.Duration(offer.RoundTripMicros)*time.Microsecond < want.trip || want.trip+time.Microsecond <= time.Duration(offer.RoundTripMicros)*time.Microsecond ||
					offer.Label != sidecar.ComputeLabelAp || offer.Holder != "AWS" || offer.Disclosure == "" {
					t.Fatalf("with %s at %s and %s at %s the wizard lists %+v", cheaper, step.cheaper, dearer, step.dearer, offer)
				}
			}
		}
		world.cutAt(ctx, 0, 1, dana)

		// A region that does not answer leaves nothing to compare, and the wizard says so rather than suggest the other.
		trips.set(dearer, 0)
		if reply := read(); reply.Ok || reply.Code != sidecar.CloudCodeNotOffered || len(reply.Data) != 0 || reply.Message == "" {
			t.Fatalf("with a region that does not answer the wizard lists %s: %s %s", reply.Data, reply.Code, reply.Message)
		}
		if calls, requests := world.sentCounts(); calls != 0 || requests != 0 {
			t.Fatalf("comparing regions sent %d calls and %d requests", calls, requests)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}

// Dana's phone over the clouds the case gives her, and what its sheet reads of an enclave there.
type userTeeOwnCloud struct {
	world  *userTeeWorld
	clouds *userEnc5Sam
	dana   *userTeePerson
	phone  *userEnc5Device
}

// Fake clouds of her own, before she has any device.
func newUserTeeClouds() *userEnc5Sam {
	return &userEnc5Sam{
		notes: newUserEnc5Notes(), clock: &userEnc5Clock{}, creates: map[string]*userEnc5Create{}, aws: sidecartest.NewFakeAws(time.Now, userEnc5Template),
		gcp: sidecartest.NewFakeGcp(&sidecartest.FakeGcpArgs{
			Project: userEnc5Project, ProjectNumber: userEnc5ProjectNumber, OauthClientId: userEnc5OauthClient, Clock: sidecar.RealClock{},
		}),
	}
}

// A person who runs enclaves in a cloud account of their own, with the phone they approve on.
func newUserTeeOwnCloud(ctx context.Context, world *userTeeWorld, clouds *userEnc5Sam, name string) *userTeeOwnCloud {
	t := world.t
	t.Helper()
	self := &userTeeOwnCloud{world: world, clouds: clouds, dana: world.addPerson(ctx, name)}
	clouds.world, clouds.network = world.World, self.dana.network
	core := self.dana.network.Clients[1].Sidecar()
	self.phone = &userEnc5Device{
		sam: clouds, name: userTeePhone, core: core, app: sdk.NewSidecarOverCoreForTest(t, core), browser: &userEnc5Browser{sam: clouds},
		approvals: sdk.NewSidecarApprovalsForTest(t, core),
	}
	self.phone.app.SetConnectHost(self.phone.browser)
	self.phone.awaitVault(ctx, t)
	return self
}

// What her sheet is given for an enclave of kind and size.
func (self *userTeeOwnCloud) read(ctx context.Context, kind string, size string) *sdk.SidecarBytes {
	t := self.world.t
	t.Helper()
	reply, err := userEnc5Answer(ctx, t, self.phone, "price an enclave in her cloud", func(callback connect.ApiCallback[*sdk.SidecarBytes]) {
		self.phone.app.CloudSetup().EnclaveOffers(&sdk.SidecarCloudSpec{Kind: kind, Size: size}, callback)
	})
	if err != nil || reply == nil {
		t.Fatalf("her phone's price of an enclave in her cloud: %v", err)
	}
	caseCloseRunning.Load().Screens().Showed(userTeePhone, userTeeOfferOwn, string(reply.Data)+reply.Code+" "+reply.Message)
	return reply
}

// No row of her own cloud, and the sheet says so.
func (self *userTeeOwnCloud) requireNoRow(ctx context.Context, when string) {
	self.world.t.Helper()
	if reply := self.read(ctx, sidecar.CloudKindAgentsEnclave, "cpu-2"); reply.Ok || reply.Code != sidecar.CloudCodeNotOffered || len(reply.Data) != 0 || reply.Message == "" {
		self.world.t.Fatalf("%s her phone prices an enclave in her cloud: %s, %s %s", when, reply.Data, reply.Code, reply.Message)
	}
}

// Exactly one row for each kind of enclave of size, and it is want: a mark on the row, or the account it is of, would be
// a field the row does not have.
func (self *userTeeOwnCloud) requireRow(ctx context.Context, size string, want sidecar.CloudEnclaveOffer) {
	self.world.t.Helper()
	for _, kind := range []string{sidecar.CloudKindAgentsEnclave, sidecar.CloudKindIndexerEnclave} {
		reply := self.read(ctx, kind, size)
		offers := []sidecar.CloudEnclaveOffer{}
		decoder := json.NewDecoder(bytes.NewReader(reply.Data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&offers); !reply.Ok || err != nil || len(offers) != 1 || offers[0] != want {
			self.world.t.Fatalf("her phone prices an %s in her cloud as %s: %s %s, %v, wanted %+v", kind, reply.Data, reply.Code, reply.Message, err, want)
		}
	}
}

// Her phone makes a machine of hers on cloud, in account and region, and shows it.
func (self *userTeeOwnCloud) connect(ctx context.Context, cloud string, account string, region string) {
	t := self.world.t
	t.Helper()
	// whose account it is, and where the machine stands, is between her phone and the cloud
	closing := caseCloseRunning.Load()
	closing.Plant(closing.currentCapture(), "her cloud account", account)
	closing.Plant(closing.currentCapture(), "her machine's region", region)
	create := self.phone.create(ctx, t, self.phone.plan(ctx, t, userEnc5Spec(cloud)).PlanId)
	self.phone.approve(ctx, t, self.clouds.boot(ctx, t, cloud, create.stack, ""))
	resource := create.running(ctx, t)
	shown, err := json.Marshal(resource)
	if err != nil || resource.Account != account {
		t.Fatalf("her phone shows the machine as %s, %v, in %s", shown, err, account)
	}
	closing.Screens().Showed(userTeePhone, userTeeOfferOwn, string(shown))
	// The invite the machine enrolled by is api's own to mint and to take.
	for _, body := range []string{"api response body", "api request body"} {
		if err := closing.currentCapture().ExpectCredential("cloud_invite", sidecartest.PrivacyClassHandler, body); err != nil {
			t.Fatal(err)
		}
	}
}

// TEE-6's row for her own cloud, beside the providers': once her phone has made a machine in her AWS account, its sheet
// is given that account's price for the enclave, with the label, who holds the machine and what they could do, and with
// nothing picked. The apps sort it into the providers' offers.
func TestE2eUserTee6OwnCloudRow(t *testing.T) {
	clouds := newUserTeeClouds()
	// what her devices, made once the policy is out, check the enclaves' image against
	var release *computetest.FakeGceRelease
	args := &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Cloud: func(settings *sidecar.CloudSettings) {
		clouds.configure(&sidecar.SidecarSettings{Cloud: settings})
		trustUserTeeRelease(t, settings, release)
	}, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, "a price is a read, which her record takes nothing of; the machine's admission is ENC-5's")
		closing.Screens().Says(userTeePhone, userTeeOfferOwn, `"holder":"AWS"`, `"label":"AP"`, "could change what it boots without your devices seeing")
		closing.Screens().Says(userTeePhone, userTeeOfferOwn, sidecar.CloudCodeNotOffered, "unavailable on this device")
	}}
	runUserTeeCase(t, 6, args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		release = world.publishAwsEnclaves()
		own := newUserTeeOwnCloud(ctx, world, clouds, "user-tee-6-own-cloud")
		dana := own.dana
		own.requireNoRow(ctx, "with no cloud connected")
		own.connect(ctx, sidecar.CloudAws, clouds.aws.Account(), userEnc5AwsRegion)
		world.cutAt(ctx, 0, 1, dana)

		// The first ask begins the read of the image's release, and says that nothing is offered until it is in.
		awaitPassiveVaultT3(t, ctx, "the release of the enclaves' image", func(context.Context) (bool, error) {
			return own.read(ctx, sidecar.CloudKindAgentsEnclave, "cpu-2").Ok, nil
		})

		// the release's dated price: the machine, AWS's tenth for SEV-SNP, ten GiB of disk, the machine's own disks and its
		// address
		own.requireRow(ctx, "cpu-2", sidecar.CloudEnclaveOffer{
			Cloud: sidecar.CloudAws, Region: userEnc5AwsRegion, Shape: "cpu-2", Label: sidecar.ComputeLabelAp, Holder: "AWS",
			Disclosure:  "AWS, and whoever holds this AWS account, could change what it boots without your devices seeing",
			HourNanoUsd: userEnc5AwsSmallNanoUsd + userEnc5AwsSmallNanoUsd/10 + userTeeAwsDisksGiB*userEnc5AwsDiskNanoUsd + userEnc5AwsAddressNanoUsd,
		})

		// a policy that no longer admits AWS's enclaves takes the row away
		world.publishPolicy(nil)
		dana.fetchPolicy(ctx)
		own.requireNoRow(ctx, "once the policy leaves AWS out")
		if calls, requests := world.sentCounts(); calls != 0 || requests != 0 {
			t.Fatalf("pricing her own cloud sent %d calls and %d requests", calls, requests)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}

// The policy admits enclaves in her own Google Cloud on both its confidential machines: a TDX one at A1, and an AMD one,
// whose label is AP whatever the line says. The answer is the signed release that lists the image for the two machine
// types an app offers, without which no app offers an enclave there.
func (self *userTeeWorld) publishGoogleEnclaves(amd string, tdx string) *computetest.FakeGceRelease {
	self.t.Helper()
	release, publish := self.signGoogleEnclaves(amd, tdx)
	publish()
	return release
}

// publishGoogleEnclaves with the policy still to come: publish puts it out.
func (self *userTeeWorld) signGoogleEnclaves(amd string, tdx string) (release *computetest.FakeGceRelease, publish func()) {
	self.t.Helper()
	evidence := self.seller.evidence
	google, err := evidence.NewGce(nil)
	if err != nil {
		self.t.Fatal(err)
	}
	root := sha256.Sum256([]byte("user-tee enclave payload"))
	profiles := []*sidecar.ComputePolicyProfile{
		google.TdxProfile("gcp-tdx-enclave", evidence.TdxImage("user-tee enclave")), google.SnpProfile("gcp-snp-enclave", "user-tee enclave"),
	}
	for _, profile := range profiles {
		profile.GuestVersion, profile.PayloadRootSha256 = aloneCloudVersion, hex.EncodeToString(root[:])
	}
	release, err = google.Release(&computetest.FakeGceReleaseArgs{Version: aloneCloudVersion, Machines: []*computetest.FakeGceReleaseMachine{
		{Cloud: sidecar.CloudReleaseCloudGcp, MachineType: tdx, Vcpus: 4, Profile: profiles[0]},
		{Cloud: sidecar.CloudReleaseCloudGcp, MachineType: amd, Vcpus: 2, Profile: profiles[1]},
	}})
	if err != nil {
		self.t.Fatal(err)
	}
	return release, func() {
		self.t.Helper()
		self.publishPolicy(func(policy *sidecar.ComputePolicy) {
			policy.Providers = append(policy.Providers, &sidecar.ComputePolicyProvider{
				Id: sidecar.EnclaveProviderGcp, Cpus: []string{sidecar.ComputePolicyCpuTdx, sidecar.ComputePolicyCpuSnp}, Label: sidecar.ComputeLabelA1,
				Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession, sidecar.ComputePolicySchemeEnclaveSshSetup},
				Roots:   google.Roots(), Models: []*sidecar.ComputePolicyModel{}, Profiles: profiles,
			})
		})
	}
}

// TEE-6's row for her own Google Cloud, beside the providers' offers: once her phone has made a machine in her project,
// the row names Google Cloud as the custodian, in the machine's region, with what the project's catalog says an enclave
// there costs. A TDX machine reads "A1 · custodian: Google Cloud, us-central1", and the AMD one AP. Pricing it asks
// Google nothing more.
func TestE2eUserTee6CustodianRow(t *testing.T) {
	clouds := newUserTeeClouds()
	regions := []string{userEnc5GcpRegion}
	clouds.gcp.SetCatalogPages(sidecartest.FakeGcpCatalogPages(append(
		sidecartest.FakeGcpEnclaveSkus("n2d", regions...), sidecartest.FakeGcpEnclaveSkus("c3", regions...)[:4]...,
	)))
	const checksAll, checksReport = "Your devices check everything it boots", "Google vouches for the rest of what it boots"
	const amdMachine, tdxMachine = "n2d-standard-2", "c3-standard-4"
	// what her devices, made once the policy is out, check the enclaves' image against
	var release *computetest.FakeGceRelease
	args := &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Cloud: func(settings *sidecar.CloudSettings) {
		clouds.configure(&sidecar.SidecarSettings{Cloud: settings})
		if machine := settings.Clouds[sidecar.CloudGcp].ShapeMachineTypes["cpu-2"]; machine != amdMachine {
			t.Errorf("Google Cloud's cpu-2 is a %s, and the release lists %s", machine, amdMachine)
		}
		settings.Clouds[sidecar.CloudGcp].ShapeMachineTypes["cpu-4"] = tdxMachine
		trustUserTeeRelease(t, settings, release)
	}, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, "a price is a read, which her record takes nothing of; the machine's admission is ENC-5's")
		closing.Screens().Says(userTeePhone, userTeeOfferOwn, `"holder":"Google Cloud"`, `"label":"A1"`, checksAll)
		closing.Screens().Says(userTeePhone, userTeeOfferOwn, `"holder":"Google Cloud"`, `"label":"AP"`, checksReport)
		closing.Screens().Says(userTeePhone, userTeeOfferOwn, sidecar.CloudCodeNotOffered, "unavailable on this device")
	}}
	runUserTeeCase(t, 6, args, func(ctx context.Context, world *userTeeWorld) {
		release = world.publishGoogleEnclaves(amdMachine, tdxMachine)
		own := newUserTeeOwnCloud(ctx, world, clouds, "user-tee-6-custodian")
		own.requireNoRow(ctx, "with no cloud connected")
		own.phone.signInGoogle(ctx, world.t)
		own.connect(ctx, sidecar.CloudGcp, userEnc5Project, userEnc5GcpRegion)
		world.cutAt(ctx, 0, 1, own.dana)

		// The first ask begins the read of the image's release, and says that nothing is offered until it is in.
		awaitPassiveVaultT3(world.t, ctx, "the release of the enclaves' image", func(context.Context) (bool, error) {
			return own.read(ctx, sidecar.CloudKindAgentsEnclave, "cpu-2").Ok, nil
		})

		// a vCPU, four GiB of memory and the confidential fee on both for each vCPU, ten GiB of disk, the machine's own disks
		// and its address
		const vcpuNanoUsd = sidecartest.FakeGcpCoreNanoUsd + sidecartest.FakeGcpConfidentialCoreNanoUsd +
			4*(sidecartest.FakeGcpRamNanoUsd+sidecartest.FakeGcpConfidentialRamNanoUsd)
		google := sidecar.DefaultCloudGcpSettings()
		fixedNanoUsd := uint64((10+google.BootDiskGiB+sidecar.CloudEnclaveScratchGiB)*sidecartest.FakeGcpDiskNanoUsd + google.PriceAddressNanoUsdPerHour)
		asked := len(clouds.gcp.Calls())
		own.requireRow(ctx, "cpu-2", sidecar.CloudEnclaveOffer{
			Cloud: sidecar.CloudGcp, Region: userEnc5GcpRegion, Shape: "cpu-2", Label: sidecar.ComputeLabelAp, Holder: "Google Cloud",
			Disclosure:  "Your devices check its chip's report and its firmware. " + checksReport,
			HourNanoUsd: 2*vcpuNanoUsd + fixedNanoUsd,
		})
		own.requireRow(ctx, "cpu-4", sidecar.CloudEnclaveOffer{
			Cloud: sidecar.CloudGcp, Region: userEnc5GcpRegion, Shape: "cpu-4", Label: sidecar.ComputeLabelA1, Holder: "Google Cloud",
			Disclosure: checksAll, HourNanoUsd: 4*vcpuNanoUsd + fixedNanoUsd,
		})
		if calls := len(clouds.gcp.Calls()); calls != asked {
			world.t.Fatalf("pricing her own cloud asked Google %d times", calls-asked)
		}

		// a policy that no longer admits Google's enclaves takes the row away
		world.publishPolicy(nil)
		own.dana.fetchPolicy(ctx)
		own.requireNoRow(ctx, "once the policy leaves Google Cloud out")
		if calls, requests := world.sentCounts(); calls != 0 || requests != 0 {
			world.t.Fatalf("pricing her own cloud sent %d calls and %d requests", calls, requests)
		}
		world.requireLedger(ctx, directFixtureFunding, own.dana)
	})
}

// TEE-6's weights file, loaded into a Lium GPU enclave.
func TestE2eUserTee6Weights(t *testing.T) {
	t.Skip("not run: there is no GPU enclave to load weights into and no such line: no build creates at Lium " +
		"(TestE2eUserTee6AnonymousCreate), and nothing in the product takes a weights file")
}
