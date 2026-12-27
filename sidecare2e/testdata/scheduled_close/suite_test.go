// A small suite of the shape of sidecare2e, for TestScheduledCloseReaderFindsPlantedFaults: tests that come to the shared
// close in the ways the suite's do, and tests that never do. scheduled-tests.txt beside it has a row for each.
package sidecare2e

import "testing"

type caseClose struct{}

func newCaseClose(t *testing.T, caseId string) *caseClose { return newCaseCloseFor(t, t, caseId) }

func newCaseCloseFor(t testing.TB, reporter testing.TB, caseId string) *caseClose {
	return &caseClose{}
}

func (self *caseClose) finish() {}

// A close of the test's own, of another name.
func newOwnClose(t *testing.T) *caseClose { return &caseClose{} }

type worldSettings struct {
	Close func(closing *caseClose)
	Mail  bool
}

func runWorld(t *testing.T, settings *worldSettings) {
	if settings.Close != nil {
		settings.Close(newCaseClose(t, "ENC-1"))
	}
}

func runMailWorld(t *testing.T, closes bool) {
	if closes && t != nil {
		newCaseClose(t, "ENC-1")
	}
}

type desk struct{}

func (self *desk) close(t *testing.T) { newCaseClose(t, "ENC-1") }

func (self *desk) open(t *testing.T) {}

type closer interface{ closeAll(t *testing.T) }

type house struct{}

func (self *house) closeAll(t *testing.T) { newCaseClose(t, "ENC-1") }

var steps = []func(t *testing.T){func(t *testing.T) { newCaseClose(t, "ENC-1") }}

func TestE2eUserEnc1(t *testing.T) { newCaseClose(t, "ENC-1").finish() }

func TestE2eUserEnc1Shared(t *testing.T) { (&desk{}).close(t) }

func TestE2eUserEnc1Field(t *testing.T) {
	runWorld(t, &worldSettings{Close: func(closing *caseClose) { closing.finish() }})
}

func TestE2eUserEnc1Told(t *testing.T) { runMailWorld(t, true) }

func TestE2eUserEnc1Interface(t *testing.T) {
	var every closer = &house{}
	every.closeAll(t)
}

func TestE2eUserEnc1Value(t *testing.T) {
	last := (&desk{}).close
	defer last(t)
}

func TestE2eUserEnc1Variable(t *testing.T) {
	for _, step := range steps {
		step(t)
	}
}

// Its close is made by whichever of its processes does the work.
func TestE2eUserEnc1Child(t *testing.T) {
	child := func() { newCaseClose(t, "ENC-1") }
	child()
}

// It says newCaseClose and calls none.
func TestE2eUserEnc1Comment(t *testing.T) { t.Log("newCaseClose") }

// The shared world makes a close for a case that asks, and this one doesn't.
func TestE2eUserEnc1Forgets(t *testing.T) { runWorld(t, &worldSettings{Mail: true}) }

// Another method of the type whose close would make one.
func TestE2eUserEnc1Method(t *testing.T) { (&desk{}).open(t) }

func TestE2eUserEnc1Named(t *testing.T) { newOwnClose(t).finish() }

func TestE2eUserEnc1NoField(t *testing.T) { runWorld(t, &worldSettings{Close: nil}) }

func TestE2eUserEnc1Nothing(t *testing.T) {}

func TestE2eUserEnc1Off(t *testing.T) { runMailWorld(t, false) }

func TestE2eUserEnc1Skips(t *testing.T) { t.Skip("not run: needs a real cloud") }

func TestE2eUserEnc2Stock(t *testing.T) {}

func TestE2eUserEnc2Closes(t *testing.T) { newCaseClose(t, "ENC-2") }

func TestE2eUserDue1(t *testing.T) {}

// Its close is judged by a reporter of its own.
func TestE2eUserEnc1Reporter(t *testing.T) { newCaseCloseFor(t, t, "ENC-1") }

func TestE2eUserDue1Owed(t *testing.T) {}

func TestE2eUserDue1Paid(t *testing.T) { newCaseClose(t, "DUE-1") }

type World struct{}

func NewWorld(t *testing.T) *World { return &World{} }

func openEnc2(t *testing.T) *World { return NewWorld(t) }

func TestE2eUserEnc2World(t *testing.T) { openEnc2(t) }

func TestE2eUserEnc2Net(t *testing.T) { sidecart3.NewNet(t, nil) }
