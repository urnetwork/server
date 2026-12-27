package connect

import (
	"context"
	"encoding/binary"
	"fmt"
	"github.com/gorilla/websocket"
	clientconnect "github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"strings"
	"time"
)

type sessionNotificationListener struct {
	recheck func()
	hint    func(*protocol.NetworkSessionsChanged)
}
type sessionNotificationGroup struct {
	ctx       context.Context
	cancel    context.CancelFunc
	kick      chan struct{}
	listeners map[int64]sessionNotificationListener
	// the revision each hint listener last received, so an unchanged
	// revision is not sent again (S1 W11)
	delivered map[int64]string
	// the hint of the last revision read and its key; nil before one
	lastHint *protocol.NetworkSessionsChanged
	lastKey  string
	// counts the kicks that can find a new revision (an inventory event, a
	// resync). The last read is current while this is still the count its
	// read started at, lastChanges
	changes     uint64
	lastChanges uint64
}

// The inventory revision (eid) changes on every session created, revoked or
// expired; its events refresh the hints. The revocation event (rid) is written
// after every revocation record of the network refuses the revoked sessions
// (session/session_revocation_event.go); only its events recheck the leases.
func sessionEventPattern(db int) string { return fmt.Sprintf("__keyspace@%d__:{ns_*}eid", db) }
func sessionRevocationEventPattern(db int) string {
	return fmt.Sprintf("__keyspace@%d__:{ns_*}rid", db)
}
func parseSessionEvent(channel string) (server.Id, bool) {
	return parseSessionKeyEvent(channel, "}eid")
}
func parseSessionRevocationEvent(channel string) (server.Id, bool) {
	return parseSessionKeyEvent(channel, "}rid")
}
func parseSessionKeyEvent(channel string, suffix string) (server.Id, bool) {
	at := strings.Index(channel, ":{ns_")
	if at < 0 || !strings.HasSuffix(channel, suffix) {
		return server.Id{}, false
	}
	id, err := server.ParseId(channel[at+5 : len(channel)-len(suffix)])
	return id, err == nil
}

// One group per network/process does one bounded revision read, coalescing
// outbound hints for five seconds. Local authorization kicks do not wait on it.
//
// Registration rechecks only the new listener. A session event that landed
// between its final authorization check and this registration reached no
// listener of its own, so the new listener revalidates once. A peer joining
// changes no other listener's authorization: rechecking the whole network
// here made every connection cost one authoritative PostgreSQL check per
// connection of its network on the process, quadratic in a reconnect wave.
//
// A new hint listener gets its group's last revision when nothing that could
// change it arrived since that read (CPUOPT20 connect 2, item 7); otherwise,
// or before the group's first read, it kicks the coalesced revision read. A
// listener without hints kicks nothing: the read only makes hints.
func (self *keyEventSubscriber) AddSessionListener(networkId server.Id, recheck func(), hint func(*protocol.NetworkSessionsChanged)) func() {
	var reused *protocol.NetworkSessionsChanged
	self.stateLock.Lock()
	if self.sessionListeners == nil {
		self.sessionListeners = map[server.Id]*sessionNotificationGroup{}
	}
	group := self.sessionListeners[networkId]
	if group == nil {
		ctx, cancel := context.WithCancel(self.ctx)
		group = &sessionNotificationGroup{ctx: ctx, cancel: cancel, kick: make(chan struct{}, 1), listeners: map[int64]sessionNotificationListener{}, delivered: map[int64]string{}}
		self.sessionListeners[networkId] = group
		go self.runSessionNotifications(networkId, group)
	}
	id := self.nextListenerId
	self.nextListenerId++
	group.listeners[id] = sessionNotificationListener{recheck, hint}
	if hint != nil {
		if group.lastHint != nil && group.lastChanges == group.changes {
			reused = group.lastHint
			group.delivered[id] = group.lastKey
		} else {
			// the coalesced revision read delivers the new listener its first hint
			select {
			case group.kick <- struct{}{}:
			default:
			}
		}
	}
	self.stateLock.Unlock()
	if reused != nil {
		hint(reused)
	}
	if recheck != nil {
		recheck()
	}
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(group.listeners, id)
		delete(group.delivered, id)
		if len(group.listeners) == 0 && self.sessionListeners[networkId] == group {
			delete(self.sessionListeners, networkId)
			group.cancel()
		}
	}
}

// A change of the network's session inventory refreshes its hints. It
// rechecks no lease: a new, extended or expired session ends no transport's
// authority.
func (self *keyEventSubscriber) kickSessionHints(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if group := self.sessionListeners[networkId]; group != nil {
		group.changes += 1
		select {
		case group.kick <- struct{}{}:
		default:
		}
	}
}

// A revocation rechecks every lease of the network at once. The records
// already refuse the revoked sessions when the event is written.
func (self *keyEventSubscriber) recheckSessionListeners(networkId server.Id) {
	self.stateLock.Lock()
	group := self.sessionListeners[networkId]
	listeners := []sessionNotificationListener{}
	if group != nil {
		for _, listener := range group.listeners {
			listeners = append(listeners, listener)
		}
	}
	self.stateLock.Unlock()
	for _, listener := range listeners {
		if listener.recheck != nil {
			listener.recheck()
		}
	}
}

// A resync nudges each group's revision read, so hint listeners converge
// without waiting: an inventory event in the gap reached no group.
func (self *keyEventSubscriber) kickSessionGroups() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, group := range self.sessionListeners {
		group.changes += 1
		select {
		case group.kick <- struct{}{}:
		default:
		}
	}
}

// The group re-reads the revision once per corrective period of the key-event
// delivery (KeyEventDeliverySettings.CorrectivePollInterval, 5 minutes) after
// its last read, the bound every other key-event listener has on a lost event.
// A change kicks the read at once through the network's eid event, every
// resync (resubscribe and the subscriber's own corrective poll) kicks every
// group, and a hint listener's registration kicks its group unless the last
// read is still current, so the period only bounds a lost event.
// It was a fixed 60 s ticker, which made about 5k revision reads a second over
// the fleet that found nothing new (CPUOPT20 connect 4).
func (self *keyEventSubscriber) runSessionNotifications(networkId server.Id, group *sessionNotificationGroup) {
	var last time.Time
	correctiveTimeout := defaultKeyEventCorrectivePollInterval
	if self.settings != nil && 0 < self.settings.CorrectivePollInterval {
		correctiveTimeout = self.settings.CorrectivePollInterval
	}
	correctiveTimer := time.NewTimer(correctiveTimeout)
	defer correctiveTimer.Stop()
	for {
		select {
		case <-group.ctx.Done():
			return
		case <-group.kick:
		case <-correctiveTimer.C:
			// The corrective pass refreshes hints only. Each lease rechecks
			// on its own timer at most a minute apart, and session events and
			// resubscribe resyncs still recheck at once; rechecking every
			// lease here checked each connection twice a minute.
		}
		if delay := time.Until(last.Add(5 * time.Second)); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-group.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		select {
		case <-group.kick:
		default:
		}
		// The revision read only produces hints, and it returns every live
		// session of the network while its prune can publish a session event
		// that rechecks every listener of the network on every process. Skip
		// it while no listener of the group consumes hints.
		hinted := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			for _, listener := range group.listeners {
				if listener.hint != nil {
					return true
				}
			}
			return false
		}()
		// the next corrective pass is a full period after this one
		correctiveTimer.Reset(correctiveTimeout)
		if !hinted {
			continue
		}
		revision := self.sessionRevision
		if revision == nil {
			revision = session.ReadNetworkSessionRevision
		}
		readChanges := func() uint64 {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return group.changes
		}()
		ctx, cancel := context.WithTimeout(group.ctx, 100*time.Millisecond)
		generation, eventId, err := revision(ctx, networkId)
		cancel()
		if err != nil {
			continue
		}
		hint := &protocol.NetworkSessionsChanged{Generation: generation, EventId: eventId}
		// Each hint listener gets a revision once. Every resident used to be
		// sent the network's revision every minute whether or not it changed;
		// a new listener, or a change, still gets it at once.
		key := fmt.Sprintf("%s/%d", generation, eventId)
		self.stateLock.Lock()
		group.lastHint = hint
		group.lastKey = key
		group.lastChanges = readChanges
		hints := []func(*protocol.NetworkSessionsChanged){}
		for id, listener := range group.listeners {
			if listener.hint != nil && group.delivered[id] != key {
				group.delivered[id] = key
				hints = append(hints, listener.hint)
			}
		}
		self.stateLock.Unlock()
		last = time.Now()
		for _, deliver := range hints {
			deliver(hint)
		}
	}
}

func writeConnectAuthorizationClose(conn clientconnect.H1MessageConn, code int) {
	reason := uint32(code - 4000)
	message := []byte{clientconnect.TransportControlClose, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(message[1:], reason)
	_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = conn.WriteMessage(websocket.BinaryMessage, message)
	if ws, ok := clientconnect.H1WebSocketConn(conn); ok {
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, "authorization ended"), time.Now().Add(time.Second))
	}
}
