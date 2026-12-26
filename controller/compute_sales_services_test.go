package controller

// What this package links, and so api, taskworker and every other program that sells: without a service here its sales
// are closed for good, however open the service stands on the compute block.

import (
	"slices"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
)

func TestEveryProgramThatSellsAsksTheThreeServices(t *testing.T) {
	names := sidecarcontroller.ComputeSpendableServiceNames()
	for _, name := range []string{computeservice.ComputeSalesInference, computeservice.ComputeSalesWebSearch, computeservice.ComputeSalesEnclaves} {
		if !slices.Contains(names, name) {
			t.Errorf("nothing asks whether %s can spend a network's credit: %v", name, names)
		}
	}
}
