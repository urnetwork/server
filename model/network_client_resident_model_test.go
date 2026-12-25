package model

import (
	"context"
	"fmt"
	mathrand "math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"maps"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

func TestNominateResident(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// run n parallel nominations
		// after nomination, each gets the current value
		// all the current values should agree

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var mutex sync.Mutex

		clientId := server.NewId()
		instanceId := server.NewId()

		var residentIdToReplace *server.Id

		for i := range 32 {
			nominationResidents := map[server.Id]*NetworkClientResident{}

			host := fmt.Sprintf("host_%d", i)
			service := fmt.Sprintf("service_%d", i)
			block := fmt.Sprintf("block_%d", i)
			internalPorts := map[int]bool{}
			for range mathrand.IntN(32) {
				internalPorts[mathrand.IntN(10000)] = true
			}

			if mathrand.IntN(4) == 0 {
				instanceId = server.NewId()
			}

			var wg sync.WaitGroup
			for range 128 {
				wg.Add(1)
				go func() {
					defer wg.Done()

					internalPorts_ := slices.Collect(maps.Keys(internalPorts))
					// note gob uses nil to encode empty slices
					if len(internalPorts_) == 0 {
						internalPorts_ = nil
					}

					ttl := 1 * time.Minute

					nomination := &NetworkClientResident{
						ClientId:              clientId,
						InstanceId:            instanceId,
						ResidentId:            server.NewId(),
						ResidentHost:          host,
						ResidentService:       service,
						ResidentBlock:         block,
						ResidentInternalPorts: internalPorts_,
					}
					nominated := NominateResident(
						ctx,
						residentIdToReplace,
						nomination,
						ttl,
					)
					if nominated {
						func() {
							mutex.Lock()
							defer mutex.Unlock()
							nominationResidents[nomination.ResidentId] = nomination
						}()
					} else {
						resident := GetResidentForClient(ctx, clientId, ttl)
						func() {
							mutex.Lock()
							defer mutex.Unlock()
							nominationResidents[nomination.ResidentId] = resident
						}()
					}
				}()
			}
			wg.Wait()

			residents := slices.Collect(maps.Values(nominationResidents))
			for i := 1; i < len(residents); i += 1 {
				connect.AssertEqual(t, *residents[i-1], *residents[i])
			}

			residentId := residents[0].ResidentId
			if residentIdToReplace != nil {
				connect.AssertNotEqual(t, *residentIdToReplace, residentId)
			}
			residentIdToReplace = &residentId
		}
	})
}

// Only an answer that the key is not there reads as absent: a record is present, and a read that got no answer says
// nothing, where GetResidentForClient returns nil for it too.
func TestResidentRecordAbsent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clientId := server.NewId()
		if !ResidentRecordAbsent(ctx, clientId) {
			t.Fatal("a client that has no record has one")
		}
		if !NominateResident(ctx, nil, &NetworkClientResident{ClientId: clientId, InstanceId: server.NewId(), ResidentId: server.NewId(), ResidentHost: "host"}, time.Minute) {
			t.Fatal("not nominated")
		}
		if ResidentRecordAbsent(ctx, clientId) {
			t.Fatal("a record that is there reads as absent")
		}
		// the look leaves the record as it was, whoever holds it: it renews nothing
		expireTimeMillis := Testing_ResidentRecordExpireTimeMillis(ctx, clientId)
		ResidentRecordAbsent(ctx, clientId)
		if after := Testing_ResidentRecordExpireTimeMillis(ctx, clientId); after != expireTimeMillis {
			t.Fatalf("a look moved the record's expiry from %d to %d", expireTimeMillis, after)
		}
		// a read that ended with its caller raises, as every read here does, and connect takes it for no answer
		endedCtx, end := context.WithCancel(ctx)
		end()
		if server.HandleErrorWithReturn(func() bool { return ResidentRecordAbsent(endedCtx, server.NewId()) }) {
			t.Fatal("a read without an answer reads as absent")
		}
	})
}

func TestResidentTtl(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		// nominate a resident
		// after ttl, it should go away

		// nominate a resident
		// get in a loop less than ttl
		// it should not go away

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		for i := range 2 {
			clientId := server.NewId()
			instanceId := server.NewId()

			host := fmt.Sprintf("host_%d", i)
			service := fmt.Sprintf("service_%d", i)
			block := fmt.Sprintf("block_%d", i)
			internalPorts := map[int]bool{}
			for range mathrand.IntN(32) {
				internalPorts[mathrand.IntN(10000)] = true
			}

			ttl := 1 * time.Second

			nomination := &NetworkClientResident{
				ClientId:              clientId,
				InstanceId:            instanceId,
				ResidentId:            server.NewId(),
				ResidentHost:          host,
				ResidentService:       service,
				ResidentBlock:         block,
				ResidentInternalPorts: slices.Collect(maps.Keys(internalPorts)),
			}
			nominated := NominateResident(
				ctx,
				nil,
				nomination,
				1*time.Second,
			)
			connect.AssertEqual(t, nominated, true)

			select {
			case <-time.After(4 * time.Second):
			}

			resident := GetResidentForClient(ctx, clientId, ttl)
			connect.AssertEqual(t, resident, nil)

			nomination = &NetworkClientResident{
				ClientId:              clientId,
				InstanceId:            instanceId,
				ResidentId:            server.NewId(),
				ResidentHost:          host,
				ResidentService:       service,
				ResidentBlock:         block,
				ResidentInternalPorts: slices.Collect(maps.Keys(internalPorts)),
			}
			nominated = NominateResident(
				ctx,
				nil,
				nomination,
				ttl,
			)
			connect.AssertEqual(t, nominated, true)

			// the get should keep the key alive
			for range 16 {
				select {
				case <-time.After(200 * time.Millisecond):
				}

				resident = GetResidentForClient(ctx, clientId, ttl)
				connect.AssertNotEqual(t, resident, nil)
			}

			RemoveResidentForClient(ctx, clientId, resident.ResidentId)

			resident = GetResidentForClient(ctx, clientId, ttl)
			connect.AssertEqual(t, resident, nil)
		}
	})
}
