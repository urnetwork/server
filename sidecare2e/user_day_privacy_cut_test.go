//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The NAS's file listener goes away by itself, once the scheduled NAS absence and the sender's retry have recovered.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// One file an existing authorized device reads through the NAS socket.
type userDay3CutFile struct {
	reader  *sidecar.Sidecar
	key     *sidecar.EvsRepoKey
	object  *userHomeStoreObject
	content string
}

// Withdraws only the file listener. The same real MX registration and the
// already delivered signed mailbox file stay available through the cut.
func checkUserDay3FileCut(ctx context.Context, t testing.TB, nas, phone *sidecart3.T3Device,
	phoneMail *sidecar.MailClient, mailRetry *userDay3MailRetry, active *userHomeStoreHolder,
	reopen func() *userHomeStoreHolder, probe userDay3CutFile) *userHomeStoreHolder {
	t.Helper()
	nasCore := nas.Sidecar()
	identity := nasCore.Identity()
	beforeClient := newUserHomeStoreClient(probe.reader, identity)
	defer beforeClient.CloseIdleConnections()
	before := requireUserHomeStoreGet(ctx, t, beforeClient, probe.object)
	requireUserHomeStoreContent(t, probe.key, probe.object, before, probe.content)
	mailListenId := mailRetry.awaitReceiver(ctx, t, identity.ClientId)

	active.close(t)
	requireUserHomeStoreOffline(ctx, t, beforeClient, probe.object)
	if nas.Sidecar() != nasCore || mailRetry.awaitReceiver(ctx, t, identity.ClientId) != mailListenId {
		t.Fatal("the extra file fault interrupted the same NAS mail listener")
	}
	mailRetry.verifyRecovered(ctx, t, phone.Sidecar(), phoneMail)
	requireUserHomeStoreOffline(ctx, t, beforeClient, probe.object)

	restored := reopen()
	verified := false
	defer func() {
		if !verified {
			restored.close(t)
		}
	}()
	afterClient := newUserDay3RecoveredStoreClient(probe.reader, identity)
	defer afterClient.CloseIdleConnections()
	after := requireUserHomeStoreGet(ctx, t, afterClient, probe.object)
	requireUserHomeStoreContent(t, probe.key, probe.object, after, probe.content)
	if !bytes.Equal(after, before) || mailRetry.awaitReceiver(ctx, t, identity.ClientId) != mailListenId {
		t.Fatal("the extra recovery changed the original sealed file or mail listener")
	}
	verified = true
	return restored
}

// Retries only the missing-listener result while the real registration
// converges. The authenticated connection that succeeds serves the GET.
func newUserDay3RecoveredStoreClient(reader *sidecar.Sidecar, identity *sidecar.SidecarIdentity) *http.Client {
	client := newUserHomeStoreClient(reader, identity)
	transport := client.Transport.(*http.Transport)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		wait, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		tick := time.NewTicker(150 * time.Millisecond)
		defer tick.Stop()
		for {
			conn, err := dial(wait, network, address)
			if !errors.Is(err, sidecar.ErrSocketNoListener) {
				return conn, err
			}
			select {
			case <-wait.Done():
				return nil, errors.Join(err, wait.Err())
			case <-tick.C:
			}
		}
	}
	return client
}
