package main

// The block's engine and what it stands on (main.go's header): the ServiceHost with Postgres, the waking hint writer
// over a resolver of sidecars to their current clients, the service, and its retention passes, run through
// sidecarhost.Run until ctx ends.

import (
	"context"
	"fmt"
	"net"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/pushservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/feedback"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

// The block's <svc>, urnetwork_feedback_*.
const hostService = "feedback"

// What a test gives the block in place of its own. Each nil takes the block's.
type hostDeps struct {
	// /status's listener: a test's on 127.0.0.1:0.
	StatusListener net.Listener
	// The host the engine runs on.
	Host *sidecar.ServiceHost
	// Attachments' bytes; nil until ops names the bucket, so every attachment answers 503.
	Blobs feedback.FeedbackBlobs
	// The optional mounted digest for the independent triage credential.
	TriageDigest []byte
	// The model that drafts replies, as the vault's setting names it (model.go). nil: none.
	Model feedback.SupportModel
	// The newest verified compute policy. nil, with a model: the host's own holder.
	Policy func() *sidecar.ComputePolicy
}

// Resolves sidecars to their current clients for the support topic's hints, straight from sidecar_identity_binding
// (model.GetSidecarCurrentClients) in batches of the internal route's size, as taskworker's gkm resolver does. An
// unknown or revoked sidecar is absent, which loses its hint until the client's hourly resync (§6.8). Safe for
// concurrent use.
type hostPushResolver struct {
	format *server.SidecarIdentityClientsGateFormatSettings
}

var _ pushservice.PushClientResolver = (*hostPushResolver)(nil)

// pushservice.PushClientResolver's.
func (self *hostPushResolver) PushClientIds(ctx context.Context, sidecarIds []connect.Id) (map[connect.Id]connect.Id, error) {
	clientIds := map[connect.Id]connect.Id{}
	if !server.SidecarMg1Linked() {
		return clientIds, nil
	}
	batchCount := max(1, self.format.SidecarIdMaxCount)
	for first := 0; first < len(sidecarIds); first += batchCount {
		batch := sidecarIds[first:min(first+batchCount, len(sidecarIds))]
		serverIds := make([]server.Id, len(batch))
		for index, sidecarId := range batch {
			serverIds[index] = server.Id(sidecarId)
		}
		clients, err := model.GetSidecarCurrentClients(ctx, serverIds)
		if err != nil {
			return nil, err
		}
		for sidecarId, client := range clients {
			clientIds[connect.Id(sidecarId)] = connect.Id(client.ClientId)
		}
	}
	return clientIds, nil
}

// The block's engine: the service, with its retention passes until its Close.
type hostEngine struct {
	*feedback.FeedbackService
	cancel context.CancelFunc
	done   chan struct{}
}

// Ends the passes, then the service.
func (self *hostEngine) Close() {
	self.cancel()
	<-self.done
	self.FeedbackService.Close()
}

// Runs a retention pass each SweepInterval on clock until ctx ends.
func runSweeps(ctx context.Context, service *feedback.FeedbackService, settings *feedback.FeedbackSettings, clock sidecar.Clock, done chan struct{}) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-clock.After(settings.SweepInterval):
		}
		if !server.SidecarFeedbackTriageLinked() {
			continue
		}
		sweep, err := service.Sweep(ctx)
		if err != nil {
			glog.Infof("[feedback]retention pass failed\n")
			continue
		}
		if 0 < sweep.BodyCount+sweep.BundleCount+sweep.ClientRefCount {
			glog.Infof("[feedback]retention removed %d bodies, %d bundles and %d client refs\n", sweep.BodyCount, sweep.BundleCount, sweep.ClientRefCount)
		}
	}
}

// The ServiceHost of the block's process: Redis, metrics, the feedback tokens' authenticator and sidecar.yml's gates.
// The process holds a Postgres pool, which server/feedback's store takes from server itself. Nothing here schedules a
// task, so it holds no Tasks.
func newProcessHost(ctx context.Context) *sidecar.ServiceHost {
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{Postgres: true})
	host.Tasks = nil
	return host
}

// The block's engine on deps' host or its own: an error for a host that could not be built.
func newHostEngine(ctx context.Context, settings *feedback.FeedbackSettings, deps *hostDeps) (*hostEngine, error) {
	host := deps.Host
	if host == nil {
		host = newProcessHost(ctx)
	}
	// the support topic is a wake class: a hint to a token holder is followed by §18.7's enqueue while the wake
	// switch is on (§28.9)
	wake, err := pushservice.NewWakeEnqueuer(host.Redis, nil, host.ClockOrReal(), func() bool {
		return host.GatesOrClosed().Switch(sidecar.GateSwitchWake)
	}, host.Metrics)
	if err != nil {
		return nil, fmt.Errorf("the wake enqueuer: %w", err)
	}
	push, err := pushservice.NewWakingHintWriter(host.Redis, nil, &hostPushResolver{format: server.DefaultSidecarIdentityClientsGateFormatSettings()}, host.Metrics, wake)
	if err != nil {
		return nil, fmt.Errorf("the hint writer: %w", err)
	}
	sweepCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	policy := deps.Policy
	if deps.Model != nil && policy == nil {
		// what the signed policy says of who reads support, held in memory (computeservice's policy_holder.go)
		environment, _ := server.Env()
		policies, err := computeservice.NewComputePolicyHolder(&computeservice.ComputePolicyHolderArgs{
			Redis: host.Redis, Clock: host.Clock, Environment: environment,
		})
		if err != nil {
			cancel()
			return nil, fmt.Errorf("the compute policy's holder: %w", err)
		}
		go policies.Run(sweepCtx)
		policy = policies.Policy
	}
	service, err := feedback.NewFeedbackService(ctx, settings, &feedback.FeedbackServiceDeps{
		Authenticator: host.Authenticator,
		TriageDigest:  deps.TriageDigest,
		Model:         deps.Model,
		Policy:        policy,
		Blobs:         deps.Blobs,
		Redis:         host.Redis,
		Push:          push,
		Clock:         host.Clock,
		Ready:         server.SidecarFeedbackTriageLinked,
		// Both a global hold and an unreconciled incident can change after readiness.
		RestoreHeld: func(ctx context.Context) bool { return server.SidecarRecoveryHeld(ctx, hostService) },
	})
	if err != nil {
		cancel()
		return nil, err
	}
	engine := &hostEngine{FeedbackService: service, cancel: cancel, done: make(chan struct{})}
	go runSweeps(sweepCtx, service, settings, host.ClockOrReal(), engine.done)
	return engine, nil
}

// Runs the block until ctx ends (§19.4): GET /status on statusPort from the first moment, the routes beside it once
// MG-F1 is at the head, then the drain and Close.
func runHost(ctx context.Context, settings *feedback.FeedbackSettings, deps *hostDeps, statusPort int) error {
	if settings == nil {
		settings = feedback.DefaultFeedbackSettings()
	}
	if deps == nil {
		deps = &hostDeps{}
	}
	engine, err := newHostEngine(ctx, settings, deps)
	if err != nil {
		return err
	}
	return sidecarhost.Run(ctx, &sidecarhost.RunOptions{
		Service:        hostService,
		StatusPort:     statusPort,
		StatusListener: deps.StatusListener,
		Engine:         engine,
		Http:           engine,
		Postgres:       true,
		Groups: []*sidecarhost.RunGroup{
			{Name: "MG-F1", Linked: server.SidecarMgF1Linked},
			{Name: "support triage", Linked: server.SidecarFeedbackTriageLinked},
		},
	})
}
