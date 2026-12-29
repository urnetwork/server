//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The link between one device and the platform, for the cases that cut or slow it. A device's own process can be on it too.

package sidecare2e

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// Carries one device's connections to the platform. Cut, it drops those it has and every new one; slowed, it holds each
// part of what comes back for the delay, in order.
type userPlatformLink struct {
	// where the device connects, and what for
	address string
	front   string

	stateLock sync.Mutex
	conns     map[net.Conn]bool
	cut       bool
	delay     time.Duration
	restored  chan struct{}
	refused   int
	slowed    int
}

// Opens a device's link to front. Each connection is carried until the test ends.
func newUserPlatformLink(t testing.TB, front string) *userPlatformLink {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("open the device's link: %v", err)
	}
	link := &userPlatformLink{address: listener.Addr().String(), front: front, conns: map[net.Conn]bool{}, restored: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var running sync.WaitGroup
		defer running.Wait()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			running.Go(func() { link.carry(conn) })
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		link.set(true, 0)
		<-done
	})
	return link
}

// Takes a connection unless the device is cut off.
func (self *userPlatformLink) admit(conns ...net.Conn) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.cut {
		self.refused += 1
		return false
	}
	for _, conn := range conns {
		self.conns[conn] = true
	}
	return true
}

// Carries one of the device's connections both ways until either end closes or the link is cut.
func (self *userPlatformLink) carry(device net.Conn) {
	defer device.Close()
	front, err := net.Dial("tcp4", self.front)
	if err != nil {
		return
	}
	defer front.Close()
	if !self.admit(device, front) {
		return
	}
	defer func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.conns, device)
		delete(self.conns, front)
	}()
	var sending sync.WaitGroup
	sending.Go(func() {
		io.Copy(front, device)
		front.Close()
	})
	self.answer(device, front)
	device.Close()
	sending.Wait()
}

// One part of an answer and when it came.
type userPlatformPart struct {
	data []byte
	at   time.Time
}

// Carries what comes back, each part held for the delay from when it came, so a
// long answer is late and not slower by the part.
func (self *userPlatformLink) answer(device, front net.Conn) {
	parts := make(chan *userPlatformPart, 4096)
	go func() {
		defer close(parts)
		for {
			buffer := make([]byte, 16*1024)
			count, err := front.Read(buffer)
			if 0 < count {
				parts <- &userPlatformPart{data: buffer[:count], at: time.Now()}
			}
			if err != nil {
				return
			}
		}
	}()
	for part := range parts {
		self.hold(part)
		if _, err := device.Write(part.data); err != nil {
			front.Close()
		}
	}
}

// Holds a part of an answer back for the link's delay, or until the link changes.
func (self *userPlatformLink) hold(part *userPlatformPart) {
	self.stateLock.Lock()
	delay, restored := self.delay, self.restored
	if 0 < delay {
		self.slowed += 1
	}
	self.stateLock.Unlock()
	if delay <= 0 {
		return
	}
	timer := time.NewTimer(time.Until(part.at.Add(delay)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-restored:
	}
}

// Cuts, slows or restores the link, and answers how many connections it refused and parts it slowed until now.
func (self *userPlatformLink) set(cut bool, delay time.Duration) (refused, slowed int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	refused, slowed = self.refused, self.slowed
	self.refused, self.slowed, self.cut, self.delay = 0, 0, cut, delay
	close(self.restored)
	self.restored = make(chan struct{})
	if cut {
		for conn := range self.conns {
			conn.Close()
		}
	}
	return refused, slowed
}
