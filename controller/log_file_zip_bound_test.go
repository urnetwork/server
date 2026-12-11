package controller

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A zip end record stating a central directory of entryCount entries in
// byteCount bytes at offset, with no comment.
func testingZipEndRecord(entryCount uint16, byteCount uint32, offset uint32) []byte {
	end := make([]byte, zipDirectoryEndLength)
	binary.LittleEndian.PutUint32(end[0:], zipDirectoryEndSignature)
	binary.LittleEndian.PutUint16(end[8:], entryCount)
	binary.LittleEndian.PutUint16(end[10:], entryCount)
	binary.LittleEndian.PutUint32(end[12:], byteCount)
	binary.LittleEndian.PutUint32(end[16:], offset)
	return end
}

// The end records of a zip64 zip whose zip64 end record is at offset at: that
// record, stating a central directory of entryCount entries in byteCount
// bytes at offset, its locator, and an end record that defers to them.
func testingZip64EndRecords(entryCount uint64, byteCount uint64, offset uint64, at uint64) []byte {
	end := make([]byte, zipDirectory64EndLength+zipDirectory64LocatorLength)
	binary.LittleEndian.PutUint32(end[0:], zipDirectory64EndSignature)
	// the length of the record after this field
	binary.LittleEndian.PutUint64(end[4:], zipDirectory64EndLength-12)
	binary.LittleEndian.PutUint16(end[12:], 45)
	binary.LittleEndian.PutUint16(end[14:], 45)
	binary.LittleEndian.PutUint64(end[24:], entryCount)
	binary.LittleEndian.PutUint64(end[32:], entryCount)
	binary.LittleEndian.PutUint64(end[40:], byteCount)
	binary.LittleEndian.PutUint64(end[48:], offset)
	locator := end[zipDirectory64EndLength:]
	binary.LittleEndian.PutUint32(locator[0:], zipDirectory64LocatorSignature)
	binary.LittleEndian.PutUint64(locator[8:], at)
	// one disk
	binary.LittleEndian.PutUint32(locator[16:], 1)
	return append(end, testingZipEndRecord(zipDirectory64EntryCount, zipDirectory64Uint32, zipDirectory64Uint32)...)
}

// A body of a million central directory records is refused from its end
// records, before the directory is parsed: parsing one took 2.3 s and 565 MiB,
// and its scrubbed copy of 114 MB was stored (2026-12-09 review). It is
// refused however the end records state the directory: by the zip64 record's
// count, by the count modulo 65536 that archive/zip checks, by a small count
// with the directory's true size, and by a small directory that does not end
// where the end records begin, which archive/zip reads whole anyway.
func TestScrubFeedbackLogRefusesAMillionEntryDirectoryCheaply(t *testing.T) {
	const entryCount = 1000 * 1000
	// a directory entry, which a scrub writes without opening anything
	name := "d/"
	record := make([]byte, 46+len(name))
	binary.LittleEndian.PutUint32(record[0:], 0x02014b50)
	binary.LittleEndian.PutUint16(record[4:], 20)
	binary.LittleEndian.PutUint16(record[6:], 20)
	binary.LittleEndian.PutUint16(record[28:], uint16(len(name)))
	copy(record[46:], name)
	entryDirectory := bytes.Repeat(record, entryCount)
	byteCount := uint64(len(entryDirectory))

	directory := t.TempDir()
	sourcePath := directory + "/upload.zip"
	source, err := os.Create(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if _, err := source.Write(entryDirectory); err != nil {
		t.Fatal(err)
	}
	entryDirectory = nil

	cases := []struct {
		name string
		end  []byte
		want error
	}{
		{name: "zip64 count", end: testingZip64EndRecords(entryCount, byteCount, 0, byteCount), want: errFeedbackLogTooManyEntries},
		{name: "count modulo 65536", end: testingZipEndRecord(uint16(entryCount%65536), uint32(byteCount), 0), want: errFeedbackLogTooManyEntries},
		{name: "small count", end: testingZipEndRecord(100, uint32(byteCount), 0), want: errFeedbackLogTooManyEntries},
		{name: "small directory", end: testingZipEndRecord(100, 100*48, 0), want: errFeedbackLogNotZip},
	}
	for _, c := range cases {
		if err := source.Truncate(int64(byteCount)); err != nil {
			t.Fatal(err)
		}
		if _, err := source.WriteAt(c.end, int64(byteCount)); err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		var before runtime.MemStats
		var after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), DefaultFeedbackLogScrubSettings())
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: scrubFeedbackLog = %v, want %v", c.name, err, c.want)
		}
		// the end records alone are read: a few windows of bytes, where
		// parsing the directory took seconds and hundreds of MiB
		if time.Second < elapsed {
			t.Errorf("%s: refused after %s", c.name, elapsed)
		}
		if allocated := after.TotalAlloc - before.TotalAlloc; 16*1024*1024 < allocated {
			t.Errorf("%s: refused after allocating %d bytes", c.name, allocated)
		}
	}
}

// A zip of as many entries as the settings allow is scrubbed, and one of an
// entry more is refused, as is a central directory past its byte bound: the
// entries an upload held were bounded by nothing but its size.
func TestScrubFeedbackLogTakesEntriesUpToTheCap(t *testing.T) {
	settings := DefaultFeedbackLogScrubSettings()
	settings.MaxEntryCount = 8
	settings.MaxDirectoryByteCount = 1024
	entries := func(count int, nameLength int) map[string]string {
		entryNameContents := map[string]string{}
		for i := range count {
			name := fmt.Sprintf("app/synthetic-%03d", i)
			entryNameContents[name+strings.Repeat("x", max(0, nameLength-len(name)))] = "synthetic line\n"
		}
		return entryNameContents
	}
	directory := t.TempDir()
	for _, c := range []struct {
		name              string
		entryNameContents map[string]string
		want              error
	}{
		{name: "at the cap", entryNameContents: entries(8, 16), want: nil},
		{name: "past the cap", entryNameContents: entries(9, 16), want: errFeedbackLogTooManyEntries},
		{name: "names past the directory bound", entryNameContents: entries(8, 200), want: errFeedbackLogTooManyEntries},
	} {
		sourcePath := directory + "/upload.zip"
		if err := os.WriteFile(sourcePath, testingLogZip(t, c.entryNameContents), 0600); err != nil {
			t.Fatal(err)
		}
		err := scrubFeedbackLog(sourcePath, directory+"/scrubbed.zip", time.Now(), settings)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: scrubFeedbackLog = %v, want %v", c.name, err, c.want)
		}
	}
}

// A zip whose end record defers to zip64 end records is read from them: one
// within the settings is scrubbed, one whose zip64 count is past them is
// refused, and one with data between its zip64 end record and the locator,
// where headers could follow the directory unbounded, is not a zip.
func TestScrubFeedbackLogReadsZip64EndRecords(t *testing.T) {
	body := testingLogZip(t, map[string]string{
		"app/urnetwork.host.user.log.INFO.20261208-120000.101": "I1208 12:00:00.000000 1 net.go:10] [net]dial 203.0.113.5:443\n",
	})
	// the entries and the directory, as the end record archive/zip wrote states them
	end := body[len(body)-zipDirectoryEndLength:]
	entryCount := uint64(binary.LittleEndian.Uint16(end[10:]))
	byteCount := uint64(binary.LittleEndian.Uint32(end[12:]))
	offset := uint64(binary.LittleEndian.Uint32(end[16:]))
	entriesAndDirectory := body[:offset+byteCount]
	zip64Body := func(entryCount uint64, extensible []byte) []byte {
		records := testingZip64EndRecords(entryCount, byteCount, offset, uint64(len(entriesAndDirectory)))
		binary.LittleEndian.PutUint64(records[4:], zipDirectory64EndLength-12+uint64(len(extensible)))
		zip64 := append([]byte{}, entriesAndDirectory...)
		zip64 = append(zip64, records[:zipDirectory64EndLength]...)
		zip64 = append(zip64, extensible...)
		return append(zip64, records[zipDirectory64EndLength:]...)
	}
	directory := t.TempDir()
	for _, c := range []struct {
		name string
		body []byte
		want error
	}{
		{name: "within the settings", body: zip64Body(entryCount, nil), want: nil},
		{name: "count past the settings", body: zip64Body(2000, nil), want: errFeedbackLogTooManyEntries},
		{name: "extensible data", body: zip64Body(entryCount, make([]byte, 64)), want: errFeedbackLogNotZip},
	} {
		sourcePath := directory + "/upload.zip"
		scrubbedPath := directory + "/scrubbed.zip"
		if err := os.WriteFile(sourcePath, c.body, 0600); err != nil {
			t.Fatal(err)
		}
		err := scrubFeedbackLog(sourcePath, scrubbedPath, time.Now(), DefaultFeedbackLogScrubSettings())
		if !errors.Is(err, c.want) {
			t.Errorf("%s: scrubFeedbackLog = %v, want %v", c.name, err, c.want)
			continue
		}
		if c.want != nil {
			continue
		}
		for entryName, content := range testingReadLogZip(t, scrubbedPath) {
			if !strings.Contains(content, "[net]dial ") || strings.Contains(content, "203.0.113.5") {
				t.Errorf("%s: %q scrubbed to %q", c.name, entryName, content)
			}
		}
	}
}
