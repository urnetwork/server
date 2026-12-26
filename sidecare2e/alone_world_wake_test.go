//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_wake_test.go -- the two companies that wake a phone, for the journeys of one app (alone_world_test.go). Our sender
// runs as in a release, and what it gives a company for a token waits here until the phone takes it. Nothing is sent anywhere.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

type aloneWakes struct {
	vendors map[string]*sidecartest.FakeWakeVendor
}

func newAloneWakes(t testing.TB, ctx context.Context, world *World) *aloneWakes {
	t.Helper()
	wakes := &aloneWakes{vendors: map[string]*sidecartest.FakeWakeVendor{}}
	vendors := []pushservice.WakeVendor{}
	for _, platform := range []string{pushservice.WakePlatformApns, pushservice.WakePlatformFcm} {
		wakes.vendors[platform] = sidecartest.NewFakeWakeVendor(platform, sidecar.RealClock{})
		vendors = append(vendors, wakes.vendors[platform])
	}
	settings := pushservice.DefaultWakeSenderSettings()
	settings.ReadBlock = 250 * time.Millisecond
	settings.ClientWindow = 100 * time.Millisecond
	settings.FcmWindow = 500 * time.Millisecond
	sender, err := pushservice.NewWakeSender(ctx, &pushservice.WakeSenderArgs{
		Redis: world.T3().Host().Redis, Vendors: vendors, Consumer: "alone-phones", Settings: settings, Clock: sidecar.RealClock{},
		Enabled: func() bool { return server.CurrentSidecarConfig().Wake() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.Close)
	return wakes
}

// What a wake brings to the phone.
type aloneWake struct {
	Class   string `json:"t"`
	Version string `json:"v"`
}

func (self *aloneWakes) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// every wake for the phone's token so far, in order
	of("/wakes", func(_ context.Context, value func(name string) string) (string, error) {
		vendor := self.vendors[value("platform")]
		if vendor == nil || value("token") == "" {
			return "", fmt.Errorf("no company wakes %q", value("platform"))
		}
		wakes := []*aloneWake{}
		for _, submission := range vendor.Submissions() {
			if submission.Token == value("token") {
				wakes = append(wakes, &aloneWake{Class: submission.Payload.TopicClass, Version: pushservice.FormatVersion(submission.Payload.Version)})
			}
		}
		encoded, err := json.Marshal(wakes)
		return string(encoded), err
	})
}
