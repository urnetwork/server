package session

// The connection authority a lease publishes. The lease owns it to the end:
// it stops renewing before it retires the authority, retires it once, and an
// admission refused after the publication retires what it published. Each
// test runs the real lease goroutines in a synctest bubble with an injected
// check and an injected authority, so every order is forced, not raced.

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The publications and retirements of one lease's authority, in order, with
// the transport's own close.
type recordedLeaseAuthority struct {
	stateLock sync.Mutex
	events    []string
	// called by the retirement once it is recorded
	onRetire func()
}

func (self *recordedLeaseAuthority) record(event string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
}

func (self *recordedLeaseAuthority) publish(ctx context.Context, deadline time.Time) error {
	self.record("publish")
	return nil
}

func (self *recordedLeaseAuthority) retire(ctx context.Context) error {
	self.record("retire")
	if self.onRetire != nil {
		self.onRetire()
	}
	return nil
}

func (self *recordedLeaseAuthority) recorded() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]string(nil), self.events...)
}

// A check that answers admission at once and holds each recheck until the
// test releases it.
type heldLeaseRecheck struct {
	stateLock sync.Mutex
	calls     int
	entered   chan struct{}
	release   chan struct{}
}

func (self *heldLeaseRecheck) check(ctx context.Context, credential *ByJwt) error {
	self.stateLock.Lock()
	self.calls += 1
	admission := self.calls == 1
	self.stateLock.Unlock()
	if admission {
		return nil
	}
	self.entered <- struct{}{}
	<-self.release
	return nil
}

// A renewal whose check answers just as the lease retires its authority must
// not publish after the retirement: Close stops the renewals first. The
// retirement itself releases the renewal and waits until the lease goroutine
// has done all it will do with that answer.
func TestAuthorizationLeaseCloseStopsRenewalBeforeRetiringAuthority(t *testing.T) {
	defer Testing_SetRejectExpired(false)()
	synctest.Test(t, func(t *testing.T) {
		check := &heldLeaseRecheck{entered: make(chan struct{}, 1), release: make(chan struct{})}
		authority := &recordedLeaseAuthority{}
		authority.onRetire = func() {
			close(check.release)
			synctest.Wait()
		}
		lease, err := startAuthorizationLeaseWithAuthority(context.Background(), scriptedLeaseCredential(), func(code int) {
			t.Errorf("a healthy lease retired its transport with %d", code)
		}, authority.publish, authority.retire, check.check, nil)
		if err != nil {
			t.Fatal(err)
		}
		lease.Recheck()
		<-check.entered
		lease.Close()
		synctest.Wait()
		if got, want := authority.recorded(), []string{"publish", "retire"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("authority events %v, want %v: a renewal answered at the retirement published after it", got, want)
		}
	})
}

// A lease that retires its transport (here a definitive revocation) stops,
// closes the transport, and retires the authority; the transport's own Close
// that follows retires nothing more and returns only with the authority
// retired.
func TestAuthorizationLeaseRetirementRetiresAuthorityOnce(t *testing.T) {
	defer Testing_SetRejectExpired(false)()
	synctest.Test(t, func(t *testing.T) {
		check := &scriptedLeaseCheck{results: []error{nil, ErrSessionRevoked}}
		authority := &recordedLeaseAuthority{}
		closes := make(chan int, 1)
		lease, err := startAuthorizationLeaseWithAuthority(context.Background(), scriptedLeaseCredential(), func(code int) {
			authority.record("close transport")
			closes <- code
		}, authority.publish, authority.retire, check.check, nil)
		if err != nil {
			t.Fatal(err)
		}
		lease.Recheck()
		if code := <-closes; code != AuthorizationRevokedCloseCode {
			t.Fatalf("the transport closed with %d, want %d", code, AuthorizationRevokedCloseCode)
		}
		lease.Close()
		synctest.Wait()
		if got, want := authority.recorded(), []string{"publish", "close transport", "retire"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("authority events %v, want %v", got, want)
		}
	})
}

// An admission refused because its caller ended during the publication
// retires the authority, which may have reached Redis.
func TestAuthorizationLeaseRefusedAdmissionRetiresItsPublication(t *testing.T) {
	defer Testing_SetRejectExpired(false)()
	synctest.Test(t, func(t *testing.T) {
		check := &scriptedLeaseCheck{otherwise: nil}
		authority := &recordedLeaseAuthority{}
		ended, cancel := context.WithCancel(context.Background())
		publish := func(ctx context.Context, deadline time.Time) error {
			authority.record("publish")
			cancel()
			return errors.New("synthetic publication failure")
		}
		lease, err := startAuthorizationLeaseWithAuthority(ended, scriptedLeaseCredential(), func(int) {}, publish, authority.retire, check.check, nil)
		if err == nil || lease != nil {
			t.Fatalf("an ended caller was admitted: %v", err)
		}
		if got, want := authority.recorded(), []string{"publish", "retire"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("authority events %v, want %v", got, want)
		}
	})
}
