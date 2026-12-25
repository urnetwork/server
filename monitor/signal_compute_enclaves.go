package monitor

// Signal compute-enclaves implements SIGNALS.md §33.5 (CSRV-M12-06; DESIGN-COMPUTE §14.7, §11.6): the enclaves'
// metrics, enclaves by state, read each minute from Mimir while monitor.yml's compute block enables the enclaves
// family (compute_signals.go). Beside whether its series is current, whose lack reads compute-enclaves-unobservable
// and says the orchestrator publishes nothing, one class pages, §10.5's:
//
//   - compute-enclave-room-unknown: a room at the enclave provider that no enclave owns.

// SIGNALS.md §33.5's signal.
func NewComputeEnclavesSignal() Signal {
	return newComputeFamilySignal(computeEnclavesFamily())
}

const computeEnclaveRoomUnknownAction = "The broker's log names the rooms. Each is on URnetwork's account and guest and is billed to it: a create whose answer was lost made it, or somebody with the account's key did. Compare its creation time with compute_enclave's failed rows that have no provider_vm_id, and with who used the key. Delete it at the provider once nobody claims it, and rotate the key if nobody can say who made it. An enclave whose create was lost starts again by itself after that."

// The enclaves' family.
func computeEnclavesFamily() *computeFamily {
	return &computeFamily{
		family: computeFamilyEnclaves, number: "33.5", key: "compute-enclaves", name: "Compute enclaves",
		probeId: "compute/enclaves", liveness: computeMetricEnclaves, unobservableClass: "compute-enclaves-unobservable",
		rules: []*computeRule{
			computeAlarmRule(
				"compute-enclave-room-unknown",
				[]string{"enclave_room_unknown"},
				"a room at the enclave provider belongs to no enclave, so a create whose answer was lost, or somebody else, made it",
				computeEnclaveRoomUnknownAction,
			),
		},
	}
}
