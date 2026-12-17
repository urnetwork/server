//go:build sidecar_pending

// Exercise replica races, replay, retention and release receipts on the private primary.
package computet3

import (
	"bytes"
	"errors"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/model"
)

// Competing replicas see the same committed nonce, network request and terminal decision (QD-1966).
func TestComputeTeeGrantFencesReplicas(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ctx, db := t3.ctx, t3.db
		at := time.Date(2027, 1, 4, 13, 0, 0, 0, time.UTC)
		first := model.ComputeTeeGrant{Issued: at, Expires: at.Add(time.Minute)}
		first.NonceDigest[0], first.KeyDigest[0], first.AdmissionDigest[0] = 1, 2, 3
		other := first
		other.NonceDigest[0] = 4
		if err := model.ComputeTeeIssue(ctx, db, []model.ComputeTeeGrant{first}); err != nil {
			t.Fatal(err)
		}
		if err := model.ComputeTeeIssue(ctx, db, []model.ComputeTeeGrant{other, first}); !errors.Is(err, model.ErrComputeTeeGrant) {
			t.Fatalf("duplicate nonce accepted: %v", err)
		}
		if err := model.ComputeTeeIssue(ctx, db, []model.ComputeTeeGrant{other}); err != nil {
			t.Fatalf("duplicate batch was partially committed: %v", err)
		}
		now := func() time.Time { return at }
		claim := func(grant model.ComputeTeeGrant, id operator.Id) error {
			return model.ComputeTeeClaim(ctx, db, grant.NonceDigest, grant.AdmissionDigest, [32]byte{5}, id, now,
				func(stored model.ComputeTeeGrant, when time.Time) bool { return stored == grant && when == at })
		}
		if err := claim(model.ComputeTeeGrant{NonceDigest: first.NonceDigest, AdmissionDigest: other.NonceDigest}, sidecar.NewId()); err == nil {
			t.Fatal("wrong selection admitted")
		}
		type result struct {
			id  operator.Id
			err error
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		for range 2 {
			go func() {
				id := sidecar.NewId()
				<-start
				results <- result{id: id, err: claim(first, id)}
			}()
		}
		close(start)
		a, b := <-results, <-results
		if a.err != nil {
			a, b = b, a
		}
		if a.err != nil || !errors.Is(b.err, model.ErrComputeTeeGrant) {
			t.Fatalf("claims: %v, %v", a.err, b.err)
		}
		if err := claim(other, sidecar.NewId()); err == nil {
			t.Fatal("one network request claimed two nonces")
		}
		opKey := sidecar.NewId()
		operation, decision := []byte("admitted terms"), []byte("confirmed usage")
		if err := model.ComputeTeeBind(ctx, db, a.id, opKey, operation); err != nil {
			t.Fatal(err)
		}
		if _, err := model.ComputeTeeDecide(ctx, db, opKey, operation, decision, false); err == nil {
			t.Fatal("charge before dispatch")
		}
		if err := model.ComputeTeeDispatch(ctx, db, opKey, operation, func() time.Time { return first.Expires }); err == nil {
			t.Fatal("sent at exclusive deadline")
		}
		if err := model.ComputeTeeDispatch(ctx, db, opKey, operation, now); err != nil {
			t.Fatal(err)
		}
		if err := model.ComputeTeeDispatch(ctx, db, opKey, operation, now); err == nil {
			t.Fatal("sent twice")
		}
		if done, err := model.ComputeTeeDecide(ctx, db, opKey, operation, decision, false); err != nil || done {
			t.Fatalf("decision: %v, %v", done, err)
		}
		if _, err := model.ComputeTeeDecide(ctx, db, opKey, operation, []byte("different"), true); err == nil {
			t.Fatal("changed decision")
		}
		if err := model.ComputeTeePrune(ctx, db, at.Add(2*time.Hour), at.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		row, err := model.ComputeTeeRead(ctx, db, opKey)
		if err != nil || !row.Dispatched || row.Finished || !bytes.Equal(row.Operation, operation) || !bytes.Equal(row.Decision, decision) {
			t.Fatalf("reopen: %+v, %v", row, err)
		}
		if err := model.ComputeTeeFinish(ctx, db, opKey, operation, decision, at); err != nil {
			t.Fatal(err)
		}
		if done, err := model.ComputeTeeDecide(ctx, db, opKey, operation, decision, false); err != nil || !done {
			t.Fatalf("repeat decision: %v, %v", done, err)
		}
		if err := model.ComputeTeePrune(ctx, db, at.Add(2*time.Hour), at.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := model.ComputeTeeRead(ctx, db, opKey); !errors.Is(err, model.ErrComputeTeeGrant) {
			t.Fatalf("receipt retained past cutoff: %v", err)
		}
	})
}

// A missing or mismatched account is never evidence of a released hold.
func TestComputeTeeReleaseRequiresAnAccountReceipt(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		account, at := testComputeUsdcT3Account(t3, 100)
		id := sidecar.NewId()
		if _, _, err := model.ComputeUsdcReservation(t3.env, t3.ctx, account, id); err == nil {
			t.Fatal("absent hold has a receipt")
		}
		if err := model.ComputeUsdcReserve(t3.env, t3.ctx, account, id, 8, at, func(model.ComputeUsdcAccountState) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if units, released, err := model.ComputeUsdcReservation(t3.env, t3.ctx, account, id); err != nil || released || units != 8 {
			t.Fatalf("open hold: %d %t %v", units, released, err)
		}
		if err := model.ComputeUsdcRelease(t3.env, t3.ctx, account, id, at); err != nil {
			t.Fatal(err)
		}
		if units, released, err := model.ComputeUsdcReservation(t3.env, t3.ctx, account, id); err != nil || !released || units != 8 {
			t.Fatalf("release: %d %t %v", units, released, err)
		}
		account.UnitId = "changed"
		if _, _, err := model.ComputeUsdcReservation(t3.env, t3.ctx, account, id); err == nil {
			t.Fatal("different account unit has a receipt")
		}
	})
}
