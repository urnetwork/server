package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

func crashReportTestReport(reportId string) *CrashReport {
	exceptionType, signal := 1, 11
	return &CrashReport{
		ReportId:           reportId,
		Platform:           "ios",
		Source:             CrashReportSourceMetricKit,
		Kind:               CrashReportKindCrash,
		Day:                "2026-12-07",
		AppVersion:         "2026.12.8",
		AppBuild:           "1119217940",
		OsVersion:          "iPhone OS 26.2 (23C55)",
		DeviceType:         "iPhone14,5",
		Architecture:       "arm64e",
		BundleId:           "network.ur",
		ExceptionType:      &exceptionType,
		ExceptionCode:      "0x0",
		Signal:             &signal,
		ExceptionName:      "NSInvalidArgumentException",
		ExceptionClass:     "NSException",
		TerminationReason:  "Namespace SIGNAL, Code 11 Segmentation fault: 11",
		CallStackPerThread: true,
		CallStacks: []*CrashReportCallStack{{
			ThreadAttributed: true,
			Frames: []*CrashReportFrame{{
				BinaryName:  "URnetwork",
				BinaryUuid:  "3983c40f-ee4f-3ac1-b771-e83a79d9521e",
				Offset:      7733064,
				SampleCount: 1,
				SubFrames:   []*CrashReportFrame{{BinaryName: "libsystem_kernel.dylib", BinaryUuid: "5D2B8A8B1B2C3D4E5F60718293A4B5C6", Offset: 2048}},
			}},
		}},
	}
}

const crashReportTestId = "0123456789abcdef0123456789abcdef"

// Only the allow list is stored: a value that is not one of its kind is
// blanked, never cut, and a report without its id, platform, source or kind is
// refused.
func TestNormalizeCrashReportKeepsOnlyTheAllowList(t *testing.T) {
	settings := DefaultCrashReportSettings()
	report := crashReportTestReport(crashReportTestId)
	report.AppVersion = "2026.12.8 /Users/jane"
	report.DeviceType = "jane@example.com"
	report.OsVersion = strings.Repeat("x", 100)
	report.ExceptionCode = "0x1234567890"
	report.TerminationReason = "Library missing at /private/var/containers/Bundle/Application/x/URnetwork"
	report.CallStacks[0].Frames[0].BinaryName = "/private/var/containers/Bundle/URnetwork"
	report.CallStacks[0].Frames[0].BinaryUuid = "not-a-uuid"
	normal, err := NormalizeCrashReport(report, settings)
	if err != nil {
		t.Fatal(err)
	}
	if normal.AppVersion != "" || normal.DeviceType != "" || normal.OsVersion != "" || normal.ExceptionCode != "" || normal.TerminationReason != "" ||
		normal.CallStacks[0].Frames[0].BinaryName != "" || normal.CallStacks[0].Frames[0].BinaryUuid != "" {
		t.Fatalf("a value that is not one of its kind was kept: %+v %+v", normal, normal.CallStacks[0].Frames[0])
	}
	if normal.AppBuild != "1119217940" || normal.CallStacks[0].Frames[0].Offset != 7733064 ||
		normal.CallStacks[0].Frames[0].SubFrames[0].BinaryUuid != "5D2B8A8B-1B2C-3D4E-5F60-718293A4B5C6" {
		t.Fatalf("a value of its kind was lost: %+v", normal)
	}

	for name, change := range map[string]func(r *CrashReport){
		"no id":          func(r *CrashReport) { r.ReportId = "" },
		"dash misplaced": func(r *CrashReport) { r.ReportId = crashReportTestId[:4] + "-" + crashReportTestId[4:] },
		"platform":       func(r *CrashReport) { r.Platform = "beos" },
		"source":         func(r *CrashReport) { r.Source = "upload" },
		"kind":           func(r *CrashReport) { r.Kind = "oom" },
		"too large":      func(r *CrashReport) { r.CallStacks[0].Frames[0].BinaryName = "URnetwork"; r.Truncated = false },
		"no report sent": nil,
	} {
		t.Run(name, func(t *testing.T) {
			if change == nil {
				if _, err := NormalizeCrashReport(nil, settings); err == nil {
					t.Fatal("no report was accepted")
				}
				return
			}
			report := crashReportTestReport(crashReportTestId)
			change(report)
			settings := DefaultCrashReportSettings()
			if name == "too large" {
				settings.MaxReportByteCount = 200
			}
			if _, err := NormalizeCrashReport(report, settings); err == nil {
				t.Fatal("refused report was accepted")
			}
		})
	}

	// the call stacks' bounds
	report = crashReportTestReport(crashReportTestId)
	for i := 0; i < 10; i += 1 {
		report.CallStacks = append(report.CallStacks, report.CallStacks[0])
	}
	settings.MaxCallStackCount = 3
	normal, err = NormalizeCrashReport(report, settings)
	if err != nil {
		t.Fatal(err)
	}
	if len(normal.CallStacks) != 3 || !normal.Truncated {
		t.Fatalf("stacks %d truncated %t", len(normal.CallStacks), normal.Truncated)
	}
}

// The root cause for empty reports in the store: a report was checked for its
// id, platform, source and kind only, so one that says nothing of what happened
// was stored. It is refused, also when what it did say is no value of its kind.
func TestNormalizeCrashReportRefusesOneThatSaysNothing(t *testing.T) {
	for name, change := range map[string]func(r *CrashReport){
		"nothing else": func(r *CrashReport) {},
		"a hang":       func(r *CrashReport) { r.Kind = CrashReportKindHang },
		"the app, os and device alone": func(r *CrashReport) {
			r.Day, r.AppVersion, r.AppBuild, r.BundleId = "2026-12-07", "2026.12.8", "1119217940", "network.ur"
			r.OsVersion, r.DeviceType, r.Architecture = "iPhone OS 26.2 (23C55)", "iPhone14,5", "arm64e"
		},
		"stacks without a frame": func(r *CrashReport) {
			r.CallStacks = []*CrashReportCallStack{nil, {ThreadAttributed: true}, {Frames: []*CrashReportFrame{nil}}}
		},
		"frames of no binary": func(r *CrashReport) {
			r.CallStacks = []*CrashReportCallStack{{ThreadAttributed: true, Frames: []*CrashReportFrame{
				{Offset: 1, SampleCount: 1, SubFrames: []*CrashReportFrame{{Offset: 2}}},
			}}}
		},
		"values that are not of their kind": func(r *CrashReport) {
			exceptionType, signal := -1, 1<<20
			r.ExceptionType, r.Signal, r.ExceptionCode = &exceptionType, &signal, "0x1234567890"
			r.ExceptionName, r.ExceptionClass = "jane@example.com", strings.Repeat("x", 100)
			r.TerminationReason, r.HangDuration = "/Users/jane", "/Users/jane"
			r.CallStacks = []*CrashReportCallStack{{Frames: []*CrashReportFrame{{BinaryName: "/Users/jane", BinaryUuid: "not-a-uuid", Offset: 1}}}}
		},
	} {
		report := &CrashReport{ReportId: crashReportTestId, Platform: "ios", Source: CrashReportSourceMetricKit, Kind: CrashReportKindCrash}
		change(report)
		if normal, err := NormalizeCrashReport(report, DefaultCrashReportSettings()); err == nil {
			t.Errorf("%s: a report that says nothing was taken: %+v", name, normal)
		}
	}
}

// Any one fact of what happened is enough: a real report is never refused for
// what its system left out.
func TestNormalizeCrashReportTakesOneFact(t *testing.T) {
	zero := 0
	for name, change := range map[string]func(r *CrashReport){
		"exception type":     func(r *CrashReport) { r.ExceptionType = &zero },
		"exception code":     func(r *CrashReport) { r.ExceptionCode = "0x0" },
		"signal":             func(r *CrashReport) { r.Signal = &zero },
		"exception name":     func(r *CrashReport) { r.ExceptionName = "NSInvalidArgumentException" },
		"exception class":    func(r *CrashReport) { r.ExceptionClass = "NSException" },
		"termination reason": func(r *CrashReport) { r.TerminationReason = "Namespace SIGNAL, Code 11" },
		"hang duration":      func(r *CrashReport) { r.Kind, r.HangDuration = CrashReportKindHang, "1 sec" },
		"a frame's binary": func(r *CrashReport) {
			r.CallStacks = []*CrashReportCallStack{{Frames: []*CrashReportFrame{{BinaryName: "URnetwork", Offset: 1}}}}
		},
		"a sub frame's uuid": func(r *CrashReport) {
			r.CallStacks = []*CrashReportCallStack{{Frames: []*CrashReportFrame{
				{Offset: 1, SubFrames: []*CrashReportFrame{{BinaryUuid: "3983C40F-EE4F-3AC1-B771-E83A79D9521E", Offset: 2}}},
			}}}
		},
	} {
		report := &CrashReport{ReportId: crashReportTestId, Platform: "ios", Source: CrashReportSourceMetricKit, Kind: CrashReportKindCrash}
		change(report)
		if _, err := NormalizeCrashReport(report, DefaultCrashReportSettings()); err != nil {
			t.Errorf("%s: a report with this one fact was refused: %s", name, err)
		}
	}
}

// A report is stored once under its day, platform and id, as the stored
// object carries only the report and the day; the list reads the keys, and
// the get reads one by its id.
func TestStoreListAndGetCrashReports(t *testing.T) {
	ctx := context.Background()
	store := server.NewLocalBlobStore(t.TempDir(), CrashReportKeyPrefix)
	settings := DefaultCrashReportSettings()
	day1 := time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)
	day2 := day1.Add(24 * time.Hour)
	ids := []string{
		"00000000000000000000000000000001",
		"00000000000000000000000000000002",
		"00000000000000000000000000000003",
	}
	for i, id := range ids {
		report, err := NormalizeCrashReport(crashReportTestReport(id), settings)
		if err != nil {
			t.Fatal(err)
		}
		now := day1
		if 0 < i {
			now = day2
		}
		created, err := StoreCrashReport(ctx, store, report, settings, now)
		if err != nil || !created {
			t.Fatal("store", id, created, err)
		}
		// an upload retried the same day is stored once
		created, err = StoreCrashReport(ctx, store, report, settings, now)
		if err != nil || created {
			t.Fatal("a retried report was stored again", id, created, err)
		}
	}

	all, err := ListCrashReports(ctx, store, day1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].ReportId != ids[0] || all[0].StoredDay != "2026-12-07" || all[0].Platform != "ios" ||
		all[0].Key != "crash/2026-12-07/ios/"+ids[0]+".json" || all[0].ByteCount <= 0 {
		t.Fatalf("list: %+v", all)
	}
	since, err := ListCrashReports(ctx, store, day2, 0)
	if err != nil || len(since) != 2 || since[0].StoredDay != "2026-12-08" {
		t.Fatalf("list since day 2: %+v %v", since, err)
	}
	limited, err := ListCrashReports(ctx, store, day1, 1)
	if err != nil || len(limited) != 1 || limited[0].ReportId != ids[0] {
		t.Fatalf("list limit 1: %+v %v", limited, err)
	}

	// a report sent again with the id's other spelling is the same report, and is found by either
	dashedId := server.RequireParseId(ids[1]).String()
	respelled, err := NormalizeCrashReport(crashReportTestReport(dashedId), settings)
	if err != nil || respelled.ReportId != ids[1] {
		t.Fatalf("a dashed report id: %+v %v", respelled, err)
	}
	if created, err := StoreCrashReport(ctx, store, respelled, settings, day2); err != nil || created {
		t.Fatal("a report was stored again under its id's other spelling", created, err)
	}
	if stored, err := GetCrashReport(ctx, store, strings.ToUpper(dashedId), settings); err != nil || stored.Report.ReportId != ids[1] {
		t.Fatalf("get by a dashed id: %+v %v", stored, err)
	}

	stored, err := GetCrashReport(ctx, store, ids[1], settings)
	if err != nil {
		t.Fatal(err)
	}
	if stored.StoredDay != "2026-12-08" || stored.Report.ReportId != ids[1] || stored.Report.AppVersion != "2026.12.8" {
		t.Fatalf("get: %+v", stored)
	}
	if _, err := GetCrashReport(ctx, store, "ffffffffffffffffffffffffffffffff", settings); !errors.Is(err, ErrCrashReportNotFound) {
		t.Fatalf("get of an unknown id: %v", err)
	}
	if _, err := GetCrashReport(ctx, store, "../../etc/passwd", settings); !errors.Is(err, ErrCrashReportNotFound) {
		t.Fatalf("get of a path: %v", err)
	}

	// the stored object is the report and the day, nothing else
	reader, err := store.Get(ctx, all[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := io.ReadAll(reader)
	reader.Close()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(content, &object); err != nil {
		t.Fatal(err)
	}
	if len(object) != 2 || object["stored_day"] == nil || object["report"] == nil {
		t.Fatalf("stored object: %s", content)
	}
}

// The retention rule expires crash/ after 30 days.
func TestCrashReportLifecycleRules(t *testing.T) {
	store := server.NewLocalBlobStore(t.TempDir(), CrashReportKeyPrefix)
	rules := CrashReportLifecycleRules(store, DefaultCrashReportSettings())
	if len(rules) != 1 || rules[0].KeyPrefix != "crash/" || rules[0].TTL != 30*24*time.Hour {
		t.Fatalf("rules %+v", rules)
	}
}
