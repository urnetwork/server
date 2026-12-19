//go:build !linux && !darwin

// Keep the test mailbox bridge off without a supported peer check.
package monitor

// No delivery is authorized where the operator identity cannot be proved.
func mailAuthOperator(fd int) bool {
	return false
}
