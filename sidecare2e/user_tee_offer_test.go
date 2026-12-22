//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-6: the create sheet names who holds each machine and what that holder could read, and nothing is created before
// the person has acknowledged it. The stock broker creates at Cathedral alone, so these cases hold a pick of another
// provider to being refused there with nothing created, and name what waits.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userTeeOfferProvider   = "hippius"
	userTeeOfferDisclosure = "enclave:" + userTeeOfferProvider
	userTeeOfferShape      = "cpu-1"
	userTeeOfferRegion     = "Germany"
	// an hour at Cathedral, twice the anonymous holder's
	userTeeOfferHourNanoUsd = int64(6_000_000)

	userTeeOfferMembers = "Its holder could read every member’s mail it receives."
	userTeeOfferLine    = "Whoever holds this machine could read everything your devices hold, by an attack no check can detect."
	userTeeOfferHolder  = "anonymous holder · seller says it’s in " + userTeeOfferRegion + " · " + userTeeOfferLine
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

func (self *userTeeOffers) hour(provider string) int64 {
	if provider == userTeeOfferProvider {
		return userTeeOfferHourNanoUsd / 2
	}
	return userTeeOfferHourNanoUsd
}

// See sidecar.EnclaveShapeSource. The dearer comes first, as a catalog in any order may have it.
func (self *userTeeOffers) EnclaveShapes(ctx context.Context) ([]*sidecar.EnclaveShape, error) {
	return []*sidecar.EnclaveShape{
		{Provider: sidecar.EnclaveProviderCathedral, ShapeId: userTeeOfferShape, HourNanoUsd: self.hour(sidecar.EnclaveProviderCathedral)},
		{Provider: userTeeOfferProvider, ShapeId: userTeeOfferShape, Cpu: sidecar.ComputePolicyCpuSnp, Label: string(sidecar.ComputeLabelAp),
			HourNanoUsd: self.hour(userTeeOfferProvider), RegionClaim: userTeeOfferRegion},
	}, ctx.Err()
}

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
	if err := self.dana.writer.Flush(ctx); err != nil {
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

// One of ur daemon's enclave methods, whose registration is the command's own.
func userTeeOfferMethod[Params any](name string, confirm bool, run func(context.Context, *Params) (any, error)) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: name, Confirm: confirm, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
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

	type network struct {
		Name string `json:"name"`
	}
	type launch struct {
		Spec   sidecar.EnclaveLaunchSpec    `json:"spec"`
		Review *sidecar.EnclaveLaunchReview `json:"review"`
	}
	for _, method := range []*sidecar.DaemonMethod{
		userTeeOfferMethod("enclave.machines", false, func(ctx context.Context, _ *network) (any, error) {
			launcher, err := self.running.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Machines(ctx)
		}),
		userTeeOfferMethod("enclave.launch_plan", false, func(ctx context.Context, params *launch) (any, error) {
			launcher, err := self.running.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Plan(ctx, params.Spec)
		}),
		userTeeOfferMethod("enclave.launch", true, func(ctx context.Context, params *launch) (any, error) {
			launcher, err := self.running.EnclaveLauncher()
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
			cards, err := self.running.EnclaveSummaries(ctx, params.Name, "")
			return map[string]any{"cards": cards}, err
		}),
	} {
		if err := self.cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return offers
}

// The request's card once her phone shows it: the whole action, in the words she decides on.
func (self *userTeeOffers) card(ctx context.Context, approvalId sidecar.Id) string {
	t := self.dana.world.t
	t.Helper()
	card := ""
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
		card = items[index].Render.Text()
		return true, nil
	})
	return card
}

// Dana's answer on her phone, carried to the laptop's gate.
func (self *userTeeOffers) answer(ctx context.Context, approvalId sidecar.Id, decision string) {
	t := self.dana.world.t
	t.Helper()
	if err := self.phone.Decide(ctx, approvalId, &sidecar.SidecarRequestDecision{Decision: decision}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Dana answers %s on her phone: %v", decision, err)
	}
	answers, err := self.dana.network.Clients[1].Sidecar().Record()
	if err == nil {
		err = answers.Flush(ctx)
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
	if cards, err := self.dana.app.Enclaves().List(); err != nil || cards != "[]" {
		t.Fatalf("%s: the app shows the enclaves %s, %v", when, cards, err)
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
	card := self.card(ctx, approvalId)
	if between != nil {
		between()
	}
	self.answer(ctx, approvalId, decision)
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
	runUserTeeCase(t, 6, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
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
		dearest := "cathedral  cpu-1  CPU unspecified  unattested  " + price(sidecar.EnclaveProviderCathedral) + "  " + sidecar.EnclaveCathedralBadge + "\n"
		if first, second := strings.Index(string(output), cheapest), strings.Index(string(output), dearest); err == nil || first < 0 || second < first ||
			!strings.Contains(string(output), "choose a provider with --provider") {
			t.Fatalf("ur enclave create lists the offers as\n%s, %v", output, err)
		}
		machines, err := dana.app.Enclaves().Machines()
		if err != nil {
			t.Fatal(err)
		}
		listed := []*sidecar.EnclaveShape{}
		if err := json.Unmarshal([]byte(machines), &listed); err != nil || len(listed) != 2 {
			t.Fatalf("the app lists the offers %s, %v", machines, err)
		}
		for _, shape := range listed {
			if want := map[string]string{userTeeOfferProvider: "AP", sidecar.EnclaveProviderCathedral: ""}; shape.Label != want[shape.Provider] || shape.HourNanoUsd != offers.hour(shape.Provider) {
				t.Fatalf("the app lists %+v", shape)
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
		}
		offers.setInstead("")
		understood := read
		understood.reply = sidecar.HarnessDisclosureAcknowledgment
		confirmed := userFlAnswer{question: "Trust label AP · " + userTeeOfferHolder, reply: "y"}
		requireCard := func(card string, lines ...string) {
			t.Helper()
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
		// she thinks better of it.
		members := confirmed
		members.question += " " + userTeeOfferMembers
		card, terminal = offers.create(ctx, sidecar.SidecarDecisionDeny, nil, []userFlAnswer{members}, "juniper-search", "--shape="+userTeeOfferShape,
			"--provider="+userTeeOfferProvider, "--role=indexer", "--no-reserve-month")
		requireCard(card, "juniper-search", strings.TrimSuffix(userTeeOfferMembers, "."))
		if terminal.err == nil {
			t.Fatalf("a declined create ended well:\n%s", terminal.output)
		}
		offers.requireNothingCreated(ctx, "after a declined indexer", 1)

		// Step 5: her agent asks for the same machine. Its request waits with the holder and the line, the agent is told
		// nothing happened yet, and her answer is what it hears next.
		world.scriptPlan("start the survey's enclave")
		world.scriptTool("enclave_create", arguments)
		world.script("It waits for her.")
		agent := dana.newAgent("survey-again", userTeeModel, sidecar.HarnessHedgeOff)
		asked := agent.prompt(ctx, "Start the enclave for the survey now.")
		parked := asked.parked(sidecar.HarnessEventCallParked)
		if parked == nil || parked.ToolName != "enclave_create" || parked.ApprovalId == (sidecar.Id{}) || asked.failure != "" || asked.answer != "It waits for her." ||
			!strings.Contains(strings.Join(asked.toolAnswers(), "\n"), "This hasn't happened yet.") {
			t.Fatalf("her agent's create did not wait for her: %+v, %q, %q, %q", parked, asked.answer, asked.failure, asked.toolAnswers())
		}
		if err := dana.writer.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		requireCard(offers.card(ctx, parked.ApprovalId), name)
		world.script("She declined it.")
		after := dana.events.count(agent.id)
		offers.answer(ctx, parked.ApprovalId, sidecar.SidecarDecisionDeny)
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

// TEE-6's own-cloud row, and the wizard's cheapest region within 50 ms.
func TestE2eUserTee6CloudRegions(t *testing.T) {
	t.Skip("not run: the wizard times a region by a connection to AWS's public address for it, resolved by the system's resolver " +
		"(sidecar/cloud_region_read.go), which no stand-in can answer, and compares no Google Cloud region at all. The row " +
		"\"A1 · custodian: Google Cloud, us-central1\" waits on an own-cloud enclave's custodian as TestE2eUserTee3OwnCloudEnclave does")
}

// TEE-6's weights file, loaded into a Lium GPU enclave.
func TestE2eUserTee6Weights(t *testing.T) {
	t.Skip("not run: there is no GPU enclave to load weights into and no such line: no build creates at Lium " +
		"(TestE2eUserTee6AnonymousCreate), and nothing in the product takes a weights file")
}
