package evshost

// The block hands its engine the transfer recorder its HostDeps name, so a harness reads by part what evs counted.

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Keeps the records in order. One request at a time tells it, before the request returns.
type hostTestTransfers struct {
	records []*evsservice.TransferMeterRecord
}

func (self *hostTestTransfers) RecordTransfer(record *evsservice.TransferMeterRecord) {
	self.records = append(self.records, record)
}

func TestHostTellsItsTransferRecorderEachRequest(t *testing.T) {
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fakes := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
	transfers := &hostTestTransfers{}
	evsHost, err := NewHost(t.Context(), fakes.ServiceHost(), DefaultHostSettings(), &HostDeps{
		AuthState:        hostTestAuthState{},
		GateViews:        hostTestGateViews{},
		ReceiptKeys:      hostTestReceiptKeys(t, clock.Now()),
		TransferRecorder: transfers,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer evsHost.Close()

	// no token verifies, so the bytes cross and count for no one
	reply := httptest.NewRecorder()
	evsHost.Engine().Handler().ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/evs/v1/repos/none/head", nil))
	if len(transfers.records) != 1 {
		t.Fatalf("one request told the recorder %d records", len(transfers.records))
	}
	record := transfers.records[0]
	if record.NetworkId != (connect.Id{}) || record.RequestHeadByteCount <= 0 || record.RequestBodyByteCount != 0 ||
		record.ResponseHeadByteCount <= 0 || record.ResponseBodyByteCount != int64(reply.Body.Len()) {
		t.Fatalf("a request answered %d with %d bytes was recorded as %+v", reply.Code, reply.Body.Len(), record)
	}
}
