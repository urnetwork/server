package api

// An idle window of a client built before connect cf682f2d (2026-12-10) sends
// each network quality change to its exit on the exit's return lane: a
// companion contract request whose origin is a contract the exit holds open
// toward the window. An idle exit holds none. The window retires its exit on a
// Reliability answer to it (multiClientWindow.contractStatusFromClient), and
// Android sends a change on every change of cell bars or cell type. This test
// drives the real router, window credentials and controller against the test
// database.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/connect/v2026/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
	"github.com/urnetwork/server/v2026/model"
)

// Posts one control pack of frame under token and returns its one contract
// result. Safe to call from any goroutine.
func (self *controlReplayFixture) postContract(token string, frame *protocol.Frame) (*protocol.CreateContractResult, error) {
	packBytes, err := proto.Marshal(&protocol.Pack{Frames: []*protocol.Frame{frame}})
	connect.MessagePoolReturn(frame.MessageBytes)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(&controller.ConnectControlArgs{Pack: base64.StdEncoding.EncodeToString(packBytes)})
	if err != nil {
		return nil, err
	}
	request := httptest.NewRequest(http.MethodPost, "/connect/control", bytes.NewReader(body)).WithContext(self.observed)
	request.RemoteAddr = "192.0.2.1:4000"
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	self.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		return nil, fmt.Errorf("status %d", response.Code)
	}
	var result controller.ConnectControlResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		return nil, err
	}
	resultBytes, err := base64.StdEncoding.DecodeString(result.Pack)
	if err != nil {
		return nil, err
	}
	var resultPack protocol.Pack
	if err := proto.Unmarshal(resultBytes, &resultPack); err != nil {
		return nil, err
	}
	if len(resultPack.Frames) != 1 {
		return nil, fmt.Errorf("%d result frames", len(resultPack.Frames))
	}
	message, err := connect.FromFrame(resultPack.Frames[0])
	if err != nil {
		return nil, err
	}
	contractResult, ok := message.(*protocol.CreateContractResult)
	if !ok {
		return nil, fmt.Errorf("result %T", message)
	}
	return contractResult, nil
}

// Six windows of one device, each with an idle exit, and ten network quality
// changes: on each, every window sends its hint toward its exit as a companion
// request. Every one is refused, and none with the Reliability on which the
// window of a client built before connect cf682f2d retires its exit: zero
// exclusions, and the six exits stay. Before, the first change retired all six.
func TestConnectControlNetworkQualityHintsOfIdleWindowsExcludeNoExit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fixture, closeFixture := newControlReplayFixture(t, ctx)
		defer closeFixture()
		const windowCount = 6
		const hintCount = 10

		// windows derived from the device's own client, with an exit each that
		// provides publicly and on Stream, as a current provider does
		windowIds := make([]server.Id, windowCount)
		exitIds := make([]server.Id, windowCount)
		tokens := make([]string, windowCount)
		for i := range windowCount {
			windowIds[i] = server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				createTime := server.NowUtc()
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_client (
						client_id,
						network_id,
						device_id,
						description,
						create_time,
						auth_time,
						source_client_id
					)
					VALUES ($1, $2, $3, $4, $5, $5, $6)
				`, windowIds[i], fixture.networkId, fixture.deviceId, "synthetic window", createTime, fixture.providerId))
			})
			tokens[i] = fixture.token(fixture.deviceId, windowIds[i], nil)
			exitNetworkId := server.NewId()
			exitIds[i] = server.NewId()
			model.Testing_CreateNetwork(ctx, exitNetworkId, "window-hint-exit-"+exitNetworkId.String(), server.NewId())
			model.Testing_CreateDevice(ctx, exitNetworkId, server.NewId(), exitIds[i], "synthetic exit", "synthetic")
			model.SetProvide(ctx, exitIds[i], map[model.ProvideMode][]byte{
				model.ProvideModePublic: bytes.Repeat([]byte{41}, 32),
				model.ProvideModeStream: bytes.Repeat([]byte{42}, 32),
			})
		}

		answerCounts := map[string]int{}
		// the exits an old client's windows retire and exclude, at the first
		// Reliability answer toward each
		excludedExitIds := map[server.Id]bool{}
		for range hintCount {
			answers := make([]*protocol.CreateContractResult, windowCount)
			errs := make([]error, windowCount)
			var hints sync.WaitGroup
			for i := range windowCount {
				hints.Go(func() {
					frame, err := connect.ToFrame(&protocol.CreateContract{
						DestinationId:     exitIds[i].Bytes(),
						TransferByteCount: uint64(1024 * 1024),
						Companion:         true,
						SenderRole:        protocol.SequenceRole_SequenceRoleClient.Enum(),
					}, connect.DefaultProtocolVersion)
					if err != nil {
						errs[i] = err
						return
					}
					answers[i], errs[i] = fixture.postContract(tokens[i], frame)
				})
			}
			hints.Wait()
			fixture.statements.take()
			for i, answer := range answers {
				if errs[i] != nil {
					t.Fatalf("window %d's hint: %v", i, errs[i])
				}
				switch {
				case answer.Contract != nil:
					answerCounts["a contract"] += 1
				case answer.Error == nil:
					answerCounts["nothing"] += 1
				default:
					answerCounts[answer.Error.String()] += 1
					// the window of a client built before connect cf682f2d
					if *answer.Error == protocol.ContractError_Reliability {
						excludedExitIds[exitIds[i]] = true
					}
				}
			}
		}
		if len(excludedExitIds) != 0 || answerCounts[protocol.ContractError_Setup.String()] != windowCount*hintCount {
			t.Fatalf("an old client's windows exclude %d of their %d idle exits; the %d hints were answered %v; want no exclusion, every hint Setup", len(excludedExitIds), windowCount, windowCount*hintCount, answerCounts)
		}
	})
}
