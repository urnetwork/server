// External registration tests use the same scheduling step as worker startup.
// Keep retired task cleanup and retention observers outside this fixture.
package taskworker

import "context"

// Run just the bounded scheduling transaction and its expiry sweep.
func InitTaskScheduleForTest(ctx context.Context) {
	initTaskSchedule(ctx)
}
