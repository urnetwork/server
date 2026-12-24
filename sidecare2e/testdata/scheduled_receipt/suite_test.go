// A small suite of the shape of sidecare2e, for TestScheduledReceiptReaderFindsPlantedFaults: tests that report themselves
// in the ways the suite's do, and one for each fault that run.py refuses. scheduled-tests.txt beside it has a row for each.
package sidecare2e

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

type run struct {
	Case    string `json:"case"`
	Variant string `json:"variant"`
}

const hosted = "hosted"

var caseName = regexp.MustCompile("^TestE2eUser(Enc|Due)([0-9]+)")

// Reads the case out of a longer name, as the suite's own does.
func userCaseOf(name string) string { return regexp.MustCompile("^[A-Z]+-[0-9]+").FindString(name) }

func reportUserCase(t *testing.T, name, variant string) {
	t.Cleanup(func() { t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q}`, name, variant) })
}

func newRun(t *testing.T, name string, served ...string) *run {
	self := &run{Case: name, Variant: os.Getenv("SIDECAR_E2E_VARIANT")}
	if self.Variant == "" {
		self.Variant = served[0]
	}
	t.Cleanup(func() { self.report(t) })
	return self
}

func (self *run) report(t *testing.T) {
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q}`, userCaseOf(self.Case), self.Variant)
}

func (self *run) reportWhole(t *testing.T) {
	payload, _ := json.Marshal(self)
	t.Logf("SIDECAR_E2E_QUALIFICATION %s", payload)
}

func (self *run) reportExactly(t *testing.T) {
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q}`, self.Case, self.Variant)
}

// what several tests share
func journey(t *testing.T, name string, stock *run) {
	if stock != nil {
		stock.Variant = hosted
	}
}

func shared(t *testing.T, name string) {
	stock := &run{Case: name, Variant: "default"}
	defer stock.reportExactly(t)
	journey(t, name, stock)
}

func numbered(t *testing.T, number int) { shared(t, fmt.Sprintf("ENC-%d", number)) }

func TestE2eUserEnc1(t *testing.T)         { reportUserCase(t, "ENC-1", "default") }
func TestE2eUserEnc1Shared(t *testing.T)   { shared(t, "ENC-1") }
func TestE2eUserEnc1Longer(t *testing.T)   { newRun(t, "ENC-1-longer", "default") }
func TestE2eUserEnc1Numbered(t *testing.T) { numbered(t, 1) }
func TestE2eUserEnc1Whole(t *testing.T)    { (&run{Case: "ENC-1", Variant: "default"}).reportWhole(t) }
func TestE2eUserEnc1Skips(t *testing.T)    { t.Skip("requires a cloud account") }
func TestE2eUserEnc1Table(t *testing.T) {
	for _, name := range []string{"ENC-1"} {
		shared(t, name)
	}
}
func TestE2eUserEnc1OwnName(t *testing.T) {
	name := caseName.FindStringSubmatch(t.Name())
	shared(t, strings.ToUpper(name[1])+"-"+name[2])
}
func TestE2eUserEnc1Named(t *testing.T)     { shared(t, "TestE2eUserEnc1Named") }
func TestE2eUserEnc1Neighbour(t *testing.T) { reportUserCase(t, "ENC-2", "default") }
func TestE2eUserEnc1Silent(t *testing.T)    { journey(t, "ENC-1", nil) }
func TestE2eUserEnc1Unset(t *testing.T) {
	stock := &run{Variant: "default"}
	defer stock.reportExactly(t)
	journey(t, "ENC-1", stock)
}
func TestE2eUserEnc1Twice(t *testing.T) {
	reportUserCase(t, "ENC-1", "default")
	newRun(t, "ENC-1", "default")
}
func TestE2eUserEnc1Elsewhere(t *testing.T)   { reportUserCase(t, "ENC-1", hosted) }
func TestE2eUserEnc1Environment(t *testing.T) { shared(t, os.Getenv("CASE")) }
