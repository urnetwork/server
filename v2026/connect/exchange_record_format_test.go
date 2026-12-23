package connect

import (
	"bytes"
	"encoding/gob"
	"os"
	"path/filepath"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

func exchangeRecordFormatConfigHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("WARP_CONFIG_HOME", home)
	t.Setenv("WARP_ENV", "test")
	return home
}

// Both records are typed unless connect.yml sets each back to gob. A file or
// key that cannot be read writes gob, what every reader reads; a key it does
// not know leaves the others read.
func TestExchangeRecordFormatSettingsFromConfig(t *testing.T) {
	home := exchangeRecordFormatConfigHome(t)
	path := filepath.Join(home, connectConfigResourceName)
	if settings := exchangeRecordFormatSettingsFromConfig(); !settings.TypedResidentRecords || !settings.TypedExchangeHeaders {
		t.Fatalf("without connect.yml: %+v", *settings)
	}
	for _, c := range []struct {
		config             string
		wantTypedResidents bool
		wantTypedHeaders   bool
	}{
		{config: "", wantTypedResidents: true, wantTypedHeaders: true},
		{config: "# nothing set\n", wantTypedResidents: true, wantTypedHeaders: true},
		{config: "typed_resident_records: true\n", wantTypedResidents: true, wantTypedHeaders: true},
		{config: "typed_exchange_headers: true\n", wantTypedResidents: true, wantTypedHeaders: true},
		{config: "typed_resident_records: true\ntyped_exchange_headers: true\n", wantTypedResidents: true, wantTypedHeaders: true},
		{config: "typed_resident_records: false\n", wantTypedResidents: false, wantTypedHeaders: true},
		{config: "typed_exchange_headers: false\n", wantTypedResidents: true, wantTypedHeaders: false},
		{config: "typed_resident_records: false\ntyped_exchange_headers: false\n", wantTypedResidents: false, wantTypedHeaders: false},
		{config: "typed_resident_records: false\na_later_key: 7\n", wantTypedResidents: false, wantTypedHeaders: true},
		{config: "typed_resident_records:\ntyped_exchange_headers: false\n", wantTypedResidents: true, wantTypedHeaders: false},
		// unreadable: every record is gob
		{config: "typed_resident_records: true\ntyped_exchange_headers: maybe\n", wantTypedResidents: false, wantTypedHeaders: false},
		{config: "typed_exchange_headers: true\ntyped_exchange_headers: true\n", wantTypedResidents: false, wantTypedHeaders: false},
		{config: "- typed_exchange_headers\n", wantTypedResidents: false, wantTypedHeaders: false},
		{config: "typed_resident_records: [true\n", wantTypedResidents: false, wantTypedHeaders: false},
	} {
		if err := os.WriteFile(path, []byte(c.config), 0600); err != nil {
			t.Fatal(err)
		}
		settings := exchangeRecordFormatSettingsFromConfig()
		if settings.TypedResidentRecords != c.wantTypedResidents || settings.TypedExchangeHeaders != c.wantTypedHeaders {
			t.Errorf("%q: %+v, want typed resident records %t, typed exchange headers %t", c.config, *settings, c.wantTypedResidents, c.wantTypedHeaders)
		}
	}
}

// The defaults, which the connect run, embedders and tests start from, write
// both records typed (CPUOPT10.md, connect item 4): gob back as the default
// would undo the saving. The run takes connect.yml's keys over them.
func TestExchangeSettingsForRunReadsRecordFormats(t *testing.T) {
	defaults := DefaultExchangeSettings()
	if !defaults.TypedResidentRecords || !defaults.TypedExchangeHeaders || defaults.residentRecordFormat() != model.NetworkClientResidentFormatTyped {
		t.Fatalf("the default settings write a gob record: %+v", defaults.ExchangeRecordFormatSettings)
	}
	home := exchangeRecordFormatConfigHome(t)
	if settings := exchangeSettingsForRun(RunOptions{Port: 443}); !settings.TypedResidentRecords || !settings.TypedExchangeHeaders || settings.residentRecordFormat() != model.NetworkClientResidentFormatTyped {
		t.Fatalf("a run without connect.yml writes a gob record: %+v", settings.ExchangeRecordFormatSettings)
	}
	config := "typed_resident_records: false\ntyped_exchange_headers: false\n"
	if err := os.WriteFile(filepath.Join(home, connectConfigResourceName), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	settings := exchangeSettingsForRun(RunOptions{Port: 443})
	if settings.TypedResidentRecords || settings.TypedExchangeHeaders || settings.residentRecordFormat() != model.NetworkClientResidentFormatGob {
		t.Fatalf("a run did not take connect.yml's record formats: %+v", settings.ExchangeRecordFormatSettings)
	}
}

// A nomination with the default settings, through the real model over the
// in-memory Redis of the move arrival tests: it replaces the gob record a
// connect from before wrote, as a mixed roll does, with a typed record, which
// the readers read as the new resident and a reader from before cannot read.
// Gob back as the default would undo the saving.
func TestDefaultExchangeNominationWritesATypedRecordOverAGobRecord(t *testing.T) {
	fixture := newResidentMoveArrivalFixture(t)
	if fixture.exchange.settings.ExchangeRecordFormatSettings != *DefaultExchangeRecordFormatSettings() {
		t.Fatal("the arrival exchange does not write the default formats")
	}
	key := "ncr_" + fixture.current.ClientId.String()
	record := func() []byte {
		fixture.redis.stateLock.Lock()
		defer fixture.redis.stateLock.Unlock()
		return []byte(fixture.redis.valueKVs[key])
	}
	// a typed record starts with a byte no gob stream starts with
	isGob := func(record []byte) bool {
		return 0 < len(record) && (record[0] < 0x80 || 0xf8 <= record[0])
	}
	if !isGob(record()) {
		t.Fatal("the record before the arrival is not gob")
	}
	fixture.publish(t, fixture.intent)
	if !fixture.exchange.takeOverMovedResident(fixture.ctx, fixture.current.ClientId, fixture.current.InstanceId, fixture.current, true) {
		t.Fatal("healthy arrival was refused")
	}
	local := fixture.exchange.localResident(fixture.current.ClientId)
	if local == nil || fixture.redis.nominations != 1 {
		t.Fatal("the arrival did not nominate one live resident")
	}
	typedRecord := record()
	if len(typedRecord) == 0 || isGob(typedRecord) {
		t.Fatalf("the default nomination wrote a record starting %x", typedRecord[:min(1, len(typedRecord))])
	}
	var old model.NetworkClientResident
	if err := gob.NewDecoder(bytes.NewBuffer(typedRecord)).Decode(&old); err == nil {
		t.Fatalf("a reader from before read the typed record as %+v", old)
	}
	resident := model.GetResidentForClient(fixture.ctx, fixture.current.ClientId, 0)
	if resident == nil ||
		resident.ClientId != fixture.current.ClientId ||
		resident.InstanceId != fixture.current.InstanceId ||
		resident.ResidentId != local.residentId ||
		resident.ResidentHost != fixture.exchange.host ||
		resident.ResidentService != fixture.exchange.service ||
		resident.ResidentBlock != fixture.exchange.block {
		t.Fatalf("the readers read the typed record as %+v", resident)
	}
}
