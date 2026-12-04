// The notice of a client's removal (CLIENTCLOSE.md section 3). A process that
// removes clients writes each client's removed flag (client_close_model.go),
// and then publishes one notice for each client, its id, on a sharded channel.
// Every connect and proxy process subscribes every channel, and closes what it
// holds of the client.
//
// A removal is then one message to each of those processes. The flag's
// keyspace events are three (set and expire, and expired two hours later), of
// which only set is used (CPUOPT10, data tier item 1).
//
// This build sends and reads both. So a process before the notices, which
// knows only the flag's events, may run beside it, and so may a process of the
// build after it, which reads only the notices, in any order of rolls and
// rollbacks:
//   - a sender before the notices writes the flag alone, and this build's
//     listeners read its set event;
//   - this build's senders still cause that event, for a listener before the
//     notices, and publish the notice for every later one.
//
// Those two may not run beside each other: a listener that reads only the
// notices does not hear a sender that sends none.
//
// What a process holds of a client closes once, however many reports of the
// removal reach it and in whatever order (ClientRemovedOutcome).
//
// A notice is best effort, as the event is: it is lost with its socket. So a
// process reads the flags of the clients it holds each time the subscription
// to their channel starts. Of the four steps the sender writes the flag (1)
// and then publishes (2), and the listener's subscription applies (3) and then
// the listener reads the flag (4). Where 3 comes before 2 the notice is
// delivered. Where it does not, 1 comes before 4 and the read finds the flag.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// The clients' channels, by bucket. The count and the tags are part of the wire
// format.
const clientRemovedNoticeBucketCount = 16

// The hash tag of each bucket's channel. Its slot is the middle of the bucket's
// own sixteenth of the cluster's slots, so where nodes hold even, contiguous
// slots no node of a cluster of 16 or more serves two of the channels.
var clientRemovedNoticeTags = [clientRemovedNoticeBucketCount]string{
	"1768", "92cd", "1f0e", "9ce9", "17c2", "cde9", "29098", "acd",
	"265", "19c59", "29d8", "1d6c", "40ba2", "5f", "ceb", "7c18",
}

var clientRemovedNoticeChannels = func() (channels [clientRemovedNoticeBucketCount]string) {
	for bucket, tag := range clientRemovedNoticeTags {
		channels[bucket] = fmt.Sprintf("client-removed:v1:{%s}", tag)
	}
	return
}()

// An id ends in random bytes, so the clients spread evenly.
func clientRemovedNoticeBucket(clientId server.Id) int {
	return int(clientId[len(clientId)-1]) % clientRemovedNoticeBucketCount
}

func clientRemovedNoticeChannel(clientId server.Id) string {
	return clientRemovedNoticeChannels[clientRemovedNoticeBucket(clientId)]
}

// One process's side of the removals, by event class. Sending: sent, send_failed
// and resent (a moved channel refused the notice, which reached no one, and it
// was sent again). Notices read: subscribed and resubscribed (a channel's
// subscription started), received, and one of used, duplicate and ignored for
// each received, as its ClientRemovedOutcome; invalid is not a notice. Checks
// after a subscription start: check_read and check_failed (flags) and
// check_used (a removal the check found and acted on). The removed flag's
// keyspace events, beside the notices: key_event_received (set), one of
// key_event_used, key_event_duplicate and key_event_ignored for each, and
// key_event_other, the flag's other events, which nothing uses.
var clientRemovedNoticeCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_client_removed_notices_total",
	Help: "Client removal notices by a fixed event class. Sent: sent, send_failed, resent (after a moved channel refused it). Read: subscribed, resubscribed, received, then used (it closed something here), duplicate (an earlier report closed it) or ignored (nothing of the client is here), and invalid. Checks after a subscription start: check_read and check_failed flags, check_used removals. The removed flag's keyspace events: key_event_received (set) with key_event_used, key_event_duplicate and key_event_ignored, and key_event_other (expired, del)",
}, []string{"event"})

// The sum of the SPUBLISH replies: with received, how many of the sent notices
// a listener should have read.
var clientRemovedNoticeDeliveriesCounter = prometheus.NewCounter(prometheus.CounterOpts{
	Name: "urnetwork_client_removed_notice_deliveries_total",
	Help: "Listening sockets that Redis delivered this process's client removal notices to",
})

var (
	clientRemovedSentCounter         = clientRemovedNoticeCounter.WithLabelValues("sent")
	clientRemovedSendFailedCounter   = clientRemovedNoticeCounter.WithLabelValues("send_failed")
	clientRemovedResentCounter       = clientRemovedNoticeCounter.WithLabelValues("resent")
	clientRemovedSubscribedCounter   = clientRemovedNoticeCounter.WithLabelValues("subscribed")
	clientRemovedResubscribedCounter = clientRemovedNoticeCounter.WithLabelValues("resubscribed")
	clientRemovedReceivedCounter     = clientRemovedNoticeCounter.WithLabelValues("received")
	clientRemovedInvalidCounter      = clientRemovedNoticeCounter.WithLabelValues("invalid")
	clientRemovedCheckReadCounter    = clientRemovedNoticeCounter.WithLabelValues("check_read")
	clientRemovedCheckFailedCounter  = clientRemovedNoticeCounter.WithLabelValues("check_failed")
	clientRemovedCheckUsedCounter    = clientRemovedNoticeCounter.WithLabelValues("check_used")

	clientRemovedNoticeOutcomeCounters = [clientRemovedOutcomeCount]prometheus.Counter{
		ClientRemovedNotHeld:       clientRemovedNoticeCounter.WithLabelValues("ignored"),
		ClientRemovedClosed:        clientRemovedNoticeCounter.WithLabelValues("used"),
		ClientRemovedAlreadyClosed: clientRemovedNoticeCounter.WithLabelValues("duplicate"),
	}

	clientRemovedKeyEventReceivedCounter = clientRemovedNoticeCounter.WithLabelValues("key_event_received")
	clientRemovedKeyEventOtherCounter    = clientRemovedNoticeCounter.WithLabelValues("key_event_other")
	clientRemovedKeyEventOutcomeCounters = [clientRemovedOutcomeCount]prometheus.Counter{
		ClientRemovedNotHeld:       clientRemovedNoticeCounter.WithLabelValues("key_event_ignored"),
		ClientRemovedClosed:        clientRemovedNoticeCounter.WithLabelValues("key_event_used"),
		ClientRemovedAlreadyClosed: clientRemovedNoticeCounter.WithLabelValues("key_event_duplicate"),
	}
)

func init() {
	prometheus.MustRegister(clientRemovedNoticeCounter, clientRemovedNoticeDeliveriesCounter)
}

// What a process found of a removed client when it was told of the removal.
type ClientRemovedOutcome int

const (
	// nothing of the client is here
	ClientRemovedNotHeld ClientRemovedOutcome = iota
	// this report closed something of the client
	ClientRemovedClosed
	// earlier reports of the removal closed all of the client that is here
	ClientRemovedAlreadyClosed

	clientRemovedOutcomeCount
)

// What told a process of a removal.
type ClientRemovedTrigger string

const (
	// the set event of the client's removed flag
	ClientRemovedTriggerEvent  ClientRemovedTrigger = "event"
	ClientRemovedTriggerNotice ClientRemovedTrigger = "notice"
	// the flag, read after a subscription started
	ClientRemovedTriggerCheck ClientRemovedTrigger = "check"
)

// Counts a set event of a removed flag and what it found.
func CountClientRemovedKeyEvent(outcome ClientRemovedOutcome) {
	clientRemovedKeyEventReceivedCounter.Inc()
	clientRemovedKeyEventOutcomeCounters[outcome].Inc()
}

// Counts a removed flag's event that is not a removal.
func CountClientRemovedOtherKeyEvent() {
	clientRemovedKeyEventOtherCounter.Inc()
}

// How a removal's flags are written and its notices sent.
type ClientRemovedSendSettings struct {
	// How long a removed flag lasts: long enough for a process that
	// resubscribes to find the flag of a client it still holds.
	FlagTtl time.Duration
	// The longest one batch of notices may take, its resends included. Past it
	// the rest are dropped. The removal's request waits for it.
	NoticeTimeout time.Duration
	// The pause before a notice that a moved channel refused is sent again. The
	// refusal has the Redis client reload its slot map meanwhile.
	NoticeMovedTimeout time.Duration
}

func DefaultClientRemovedSendSettings() *ClientRemovedSendSettings {
	return &ClientRemovedSendSettings{
		FlagTtl:            2 * time.Hour,
		NoticeTimeout:      time.Second,
		NoticeMovedTimeout: 100 * time.Millisecond,
	}
}

// One notice's publication: how many sockets it reached, or why it was not
// sent.
type clientRemovedPublication struct {
	receiverCount int64
	err           error
}

var errClientRemovedNoticeNotSent = errors.New("the client removal notice was not sent")

// Sends one notice for each client, whose flags were written before. Best
// effort: it raises nothing, and takes at most NoticeTimeout (and what
// OptRedisKeepLateReplies adds) of time that is its own, so that a flag write
// that used up the caller's costs no notices.
func sendClientRemovedNotices(ctx context.Context, clientIds []server.Id, settings *ClientRemovedSendSettings) {
	server.HandleError(func() {
		noticeCtx, noticeCancel := context.WithTimeout(context.WithoutCancel(ctx), settings.NoticeTimeout)
		defer noticeCancel()
		publishClientRemovedNotices(noticeCtx, clientIds, settings, spublishClientRemovedNotices)
	})
}

// Publishes each client's notice once, and again only where the channel's slot
// had moved: that refusal reached no one. Without the resend a slot move would
// lose the notices of every sender whose slot map is behind, after its
// listeners had already followed the slot and read the flags.
func publishClientRemovedNotices(
	ctx context.Context,
	clientIds []server.Id,
	settings *ClientRemovedSendSettings,
	spublish func(ctx context.Context, clientIds []server.Id) []clientRemovedPublication,
) {
	pendingClientIds := clientIds
	for 0 < len(pendingClientIds) {
		movedClientIds := []server.Id{}
		for i, publication := range spublish(ctx, pendingClientIds) {
			if publication.err == nil {
				clientRemovedSentCounter.Inc()
				clientRemovedNoticeDeliveriesCounter.Add(float64(publication.receiverCount))
			} else if _, moved := redis.IsMovedError(publication.err); moved {
				movedClientIds = append(movedClientIds, pendingClientIds[i])
			} else {
				clientRemovedSendFailedCounter.Inc()
			}
		}
		if len(movedClientIds) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			clientRemovedSendFailedCounter.Add(float64(len(movedClientIds)))
			return
		case <-time.After(settings.NoticeMovedTimeout):
		}
		clientRemovedResentCounter.Add(float64(len(movedClientIds)))
		pendingClientIds = movedClientIds
	}
}

// One SPUBLISH for each client, in one pipeline over the channels' nodes. The
// pool bounds a slow node to its one-second socket timeouts, and replays no
// command: a notice is delivered at most once.
func spublishClientRemovedNotices(ctx context.Context, clientIds []server.Id) []clientRemovedPublication {
	commands := make([]*redis.IntCmd, len(clientIds))
	executed := false
	err := server.RedisWithDeadline(ctx, func(r server.RedisClient) error {
		_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for i, clientId := range clientIds {
				commands[i] = pipe.SPublish(ctx, clientRemovedNoticeChannel(clientId), clientId.String())
			}
			return nil
		})
		executed = true
		return err
	}, server.OptRedisKeepLateReplies())
	if err == nil {
		err = errClientRemovedNoticeNotSent
	}
	publications := make([]clientRemovedPublication, len(clientIds))
	for i := range publications {
		if executed {
			// each command has its own result: a call that failed, or ended past
			// its deadline, may have sent some
			publications[i].receiverCount, publications[i].err = commands[i].Result()
		} else {
			publications[i].err = err
		}
	}
	return publications
}

// How a process reads the removal notices.
type ClientRemovedNoticeSettings struct {
	// each channel's detection and reconnect bounds
	Subscription server.RedisShardSubscriptionSettings
	// The most removed flags one round trip of a check reads. A check reads its
	// batches one after another.
	CheckBatchSize int
	// Bounds each of a check's round trips.
	CheckTimeout time.Duration

	// Where the channels' sockets come from, and how a check reads the flags:
	// the clients whose flag is set, and how many of the flags could not be
	// read. Nil uses Redis; tests replace them.
	SubscriptionSource   *server.RedisShardSubscriptionSource
	ReadRemovedClientIds func(ctx context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int)
}

func DefaultClientRemovedNoticeSettings() *ClientRemovedNoticeSettings {
	return &ClientRemovedNoticeSettings{
		Subscription:   *server.DefaultRedisShardSubscriptionSettings(),
		CheckBatchSize: 256,
		CheckTimeout:   5 * time.Second,
	}
}

// A process's side of the removals. Its functions are called from several
// goroutines at once and must not block.
type ClientRemovedNoticeHandler struct {
	// closes what the process holds of a removed client, and reports what it
	// found
	Removed func(clientId server.Id, trigger ClientRemovedTrigger) ClientRemovedOutcome
	// the clients the process holds, whose flags a check reads
	HeldClientIds func() []server.Id
}

// A process's subscriptions to the removal notices of every client. Each
// channel has one reader goroutine, which hands its notices to the handler, and
// one goroutine runs the checks. All of them end with the context. Safe for
// concurrent use.
type ClientRemovedNotices struct {
	ctx      context.Context
	settings *ClientRemovedNoticeSettings
	handler  *ClientRemovedNoticeHandler

	stateLock sync.Mutex
	// the buckets whose subscription started since a check last took them
	checkBuckets map[int]bool
	checkWake    chan struct{}

	// closed when the readers and the checks have ended
	done chan struct{}
}

// Starts the subscriptions. The settings and the handler must be complete.
func NewClientRemovedNotices(
	ctx context.Context,
	settings *ClientRemovedNoticeSettings,
	handler *ClientRemovedNoticeHandler,
) *ClientRemovedNotices {
	if settings.CheckBatchSize <= 0 || settings.CheckTimeout <= 0 || handler.Removed == nil || handler.HeldClientIds == nil {
		panic(errors.New("invalid client removed notice settings"))
	}
	notices := &ClientRemovedNotices{
		ctx:          ctx,
		settings:     settings,
		handler:      handler,
		checkBuckets: map[int]bool{},
		checkWake:    make(chan struct{}, 1),
		done:         make(chan struct{}),
	}
	go server.HandleError(func() {
		defer close(notices.done)
		notices.run()
	})
	return notices
}

// Closed when the subscriptions have ended, after the context.
func (self *ClientRemovedNotices) Done() <-chan struct{} {
	return self.done
}

func (self *ClientRemovedNotices) run() {
	var readers sync.WaitGroup
	defer readers.Wait()
	for bucket := range clientRemovedNoticeBucketCount {
		readers.Add(1)
		go server.HandleError(func() {
			defer readers.Done()
			self.runReader(bucket)
		})
	}
	self.runChecks()
}

// Keeps the subscription of the bucket's channel until the context ends. A
// raise would otherwise end it for the life of the process.
func (self *ClientRemovedNotices) runReader(bucket int) {
	for {
		server.HandleError(func() {
			server.RunRedisShardSubscription(
				self.ctx,
				clientRemovedNoticeChannels[bucket],
				&self.settings.Subscription,
				self.settings.SubscriptionSource,
				self.bucketHandler(bucket),
			)
		})
		select {
		case <-self.ctx.Done():
			return
		case <-time.After(self.settings.Subscription.MinReconnectTimeout):
		}
	}
}

func (self *ClientRemovedNotices) bucketHandler(bucket int) *server.RedisShardSubscriptionHandler {
	channel := clientRemovedNoticeChannels[bucket]
	return &server.RedisShardSubscriptionHandler{
		Subscribed: func(resubscribed bool) {
			if resubscribed {
				clientRemovedResubscribedCounter.Inc()
			} else {
				clientRemovedSubscribedCounter.Inc()
			}
			self.requestCheck(bucket)
		},
		Message: func(message server.RedisMessage) bool {
			clientId, err := server.ParseId(message.Payload)
			if message.Channel != channel || err != nil {
				clientRemovedInvalidCounter.Inc()
				return false
			}
			clientRemovedReceivedCounter.Inc()
			if outcome, ok := self.removed(clientId, ClientRemovedTriggerNotice); ok {
				clientRemovedNoticeOutcomeCounters[outcome].Inc()
			}
			return true
		},
	}
}

// Hands one removal to the handler. Its raise must not end the caller, which
// reads every other client's removals too.
func (self *ClientRemovedNotices) removed(clientId server.Id, trigger ClientRemovedTrigger) (outcome ClientRemovedOutcome, ok bool) {
	server.HandleError(func() {
		outcome = self.handler.Removed(clientId, trigger)
		ok = true
	})
	return
}

// Notices published while the bucket's channel had no subscription are gone.
func (self *ClientRemovedNotices) requestCheck(bucket int) {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.checkBuckets[bucket] = true
	}()
	select {
	case self.checkWake <- struct{}{}:
	default:
	}
}

// A subscription that starts during a check asks for another.
func (self *ClientRemovedNotices) runChecks() {
	for {
		select {
		case <-self.ctx.Done():
			return
		case <-self.checkWake:
		}
		server.HandleError(self.check)
	}
}

// Reads the removed flags of the clients the process holds in the buckets
// whose subscription started, and hands the removed ones to the handler. A
// flag that cannot be read counts as not set: the next subscription reads it
// again, and what closes the client without a notice remains.
func (self *ClientRemovedNotices) check() {
	checkBuckets := func() map[int]bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		checkBuckets := self.checkBuckets
		self.checkBuckets = map[int]bool{}
		return checkBuckets
	}()
	checkClientIds := []server.Id{}
	for _, clientId := range self.handler.HeldClientIds() {
		if checkBuckets[clientRemovedNoticeBucket(clientId)] {
			checkClientIds = append(checkClientIds, clientId)
		}
	}
	readRemovedClientIds := self.settings.ReadRemovedClientIds
	if readRemovedClientIds == nil {
		readRemovedClientIds = getRemovedClientIds
	}
	for clientIds := range slices.Chunk(checkClientIds, self.settings.CheckBatchSize) {
		if self.ctx.Err() != nil {
			return
		}
		readCtx, readCancel := context.WithTimeout(self.ctx, self.settings.CheckTimeout)
		removedClientIds, failedCount := readRemovedClientIds(readCtx, clientIds)
		readCancel()
		clientRemovedCheckReadCounter.Add(float64(len(clientIds) - failedCount))
		clientRemovedCheckFailedCounter.Add(float64(failedCount))
		for _, clientId := range removedClientIds {
			if outcome, ok := self.removed(clientId, ClientRemovedTriggerCheck); ok && outcome == ClientRemovedClosed {
				clientRemovedCheckUsedCounter.Inc()
			}
		}
	}
}

// The clients whose removed flag is set, in one pipeline, and how many of the
// flags could not be read. One node's failure hides no other node's flags.
func getRemovedClientIds(ctx context.Context, clientIds []server.Id) (removedClientIds []server.Id, failedCount int) {
	commands := make([]*redis.IntCmd, len(clientIds))
	executed := false
	server.HandleError(func() {
		server.Redis(ctx, func(r server.RedisClient) {
			_, _ = r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, clientId := range clientIds {
					commands[i] = pipe.Exists(ctx, clientRemovedKey(clientId))
				}
				return nil
			})
			executed = true
		}, server.OptNoRetry())
	})
	if !executed {
		return nil, len(clientIds)
	}
	for i, clientId := range clientIds {
		count, err := commands[i].Result()
		if err != nil {
			failedCount += 1
		} else if 0 < count {
			removedClientIds = append(removedClientIds, clientId)
		}
	}
	return
}
