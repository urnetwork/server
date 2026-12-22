package evshost

// A test's recorder hears each request evs's block serves (INTEGRATION.md 10.8 item 17), and a block given none runs as
// production's does.

import (
	"net/http"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
)

type hostTestTransferRecorder struct {
	records []*evsservice.TransferMeterRecord
}

func (self *hostTestTransferRecorder) RecordTransfer(record *evsservice.TransferMeterRecord) {
	self.records = append(self.records, record)
}

func TestHostTellsATestsRecorderOfEachTransfer(t *testing.T) {
	recorder := &hostTestTransferRecorder{}
	evsHost := newHostTestHost(t, func(host *sidecar.ServiceHost, deps *HostDeps) {
		deps.TransferRecorder = recorder
	})
	path := "/evs/v1/repos/" + sidecar.EvsKeyId(sidecar.Id{1})
	served := hostTestServe(evsHost.Handler(), http.MethodGet, path)
	connect.AssertEqual(t, len(recorder.records), 1)
	// a caller who named no network counts to none, its answer's octets still told
	connect.AssertEqual(t, recorder.records[0].NetworkId, connect.Id{})
	connect.AssertEqual(t, recorder.records[0].ResponseBodyByteCount, int64(served.Body.Len()))
	connect.AssertEqual(t, 0 < recorder.records[0].RequestHeadByteCount, true)

	plain := newHostTestHost(t, nil)
	connect.AssertEqual(t, hostTestServe(plain.Handler(), http.MethodGet, path).Code, served.Code)
	connect.AssertEqual(t, len(recorder.records), 1)
}
