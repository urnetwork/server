// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/reengagement"
)

// reengagementReconnectUpdate is whether the lapsed R3's button opens the new
// version (reengagement.ReconnectUpdate) rather than the app: one of the
// changes the email names, `highlights`, reached the reader's platform after
// the day the version of their newest app names. Only an app on the
// episode's platform counts, the one the "what changed" items were chosen
// for; without one, or without news, the button opens the app.
func reengagementReconnectUpdate(ctx context.Context, row *model.NetworkReengagement, highlights []string) bool {
	if len(highlights) == 0 || row.Platform == "" {
		return false
	}
	build := model.GetNetworkNewestClientBuild(ctx, row.NetworkId)
	if build == nil || platformFromDeviceSpec(build.DeviceSpec) != row.Platform {
		return false
	}
	return reengagement.ReconnectUpdate(model.Reengagement().ParsedHighlights(), highlights, row.Platform, build.ClientVersion)
}
