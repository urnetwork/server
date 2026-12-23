//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The HOME-10 fixture's positive read waits for the original NAS connection before HTTP begins.
package sidecare2e

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// An authorized dial observes a missing registration, then delivers the same successful connection after retry.
func TestHome10RetainedStoreDialWaitsForListener(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := make(chan time.Time)
	firstAttempt := make(chan struct{})
	connection, peer := net.Pipe()
	defer connection.Close()
	defer peer.Close()
	type result struct {
		connection net.Conn
		err        error
		attempts   int
	}
	finished := make(chan result, 1)
	go func() {
		attempts := 0
		accepted, err := awaitUserHome10StoreDial(ctx, nil, ready, func() (net.Conn, error) {
			attempts++
			if attempts == 1 {
				close(firstAttempt)
				return nil, &net.OpError{Op: "dial", Net: "ur", Err: sidecar.ErrSocketNoListener}
			}
			return connection, nil
		})
		finished <- result{connection: accepted, err: err, attempts: attempts}
	}()
	select {
	case <-firstAttempt:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case ready <- time.Time{}:
	case got := <-finished:
		t.Fatalf("the dial returned before the retry signal: %v", got.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case got := <-finished:
		if got.err != nil || got.connection != connection || got.attempts != 2 {
			t.Fatalf("the dial did not use the first recovered connection: attempts=%d, error=%v", got.attempts, got.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// A denied dial and termination of the original holder end the wait immediately.
func TestHome10RetainedStoreDialStopsOnRefusalOrHolderEnd(t *testing.T) {
	for _, run := range []struct {
		result    error
		want      error
		holderEnd bool
	}{
		{result: sidecar.ErrSocketDenied, want: sidecar.ErrSocketDenied},
		{result: sidecar.ErrSocketNoListener, want: errUserHome10HolderEnded, holderEnd: true},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		holderDone := make(chan struct{})
		attempts := 0
		connection, err := awaitUserHome10StoreDial(ctx, holderDone, nil, func() (net.Conn, error) {
			attempts++
			if run.holderEnd {
				close(holderDone)
			}
			return nil, run.result
		})
		cancel()
		if connection != nil || !errors.Is(err, run.want) || attempts != 1 {
			t.Fatalf("the retained dial retried a terminal result: want=%v, got=%v, attempts=%d", run.want, err, attempts)
		}
	}
}
