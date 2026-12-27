//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a plan case's last scan reads of a device that is an app the SDK opened. The T3 world keeps only the logs of the
// devices it enrolls itself, and their stores are in memory.
package sidecare2e

import (
	"github.com/urnetwork/connect"

	"github.com/urnetwork/sidecar"
)

// Keeps an app's log and its folder for checkTokens. Called as the app opens.
func (self *userPlanWorld) watchApp(name, folder string, settings *sidecar.SidecarSettings) {
	settings.Log = &userPlanAppLog{printed: connect.DefaultLogger(), kept: self.T3().Net().Capture().Logger(userPlanLogSource(name))}
	self.appFolders = append(self.appFolders, folder)
}

// Where the world's capture keeps a device's log, whoever opened the device.
func userPlanLogSource(name string) string {
	return "sidecar " + name
}

// An app's log as it is printed, kept too.
type userPlanAppLog struct {
	printed connect.Logger
	kept    sidecar.Logger
}

// See sidecar.Logger.
func (self *userPlanAppLog) Info(args ...any) {
	self.printed.Info(args...)
	self.kept.Info(args...)
}

// See sidecar.Logger.
func (self *userPlanAppLog) Infof(format string, args ...any) {
	self.printed.Infof(format, args...)
	self.kept.Infof(format, args...)
}

// See sidecar.Logger.
func (self *userPlanAppLog) Warningf(format string, args ...any) {
	self.printed.Warningf(format, args...)
	self.kept.Warningf(format, args...)
}

// See sidecar.Logger.
func (self *userPlanAppLog) Errorf(format string, args ...any) {
	self.printed.Errorf(format, args...)
	self.kept.Errorf(format, args...)
}

// See sidecar.Logger. A level that is not printed is not kept.
func (self *userPlanAppLog) V(level int32) sidecar.Verbose {
	return &userPlanAppVerbose{printed: self.printed.V(level), kept: self.kept.V(level)}
}

// A daemon's log lines, printed as they come and kept for the close.
type userPlanAppVerbose struct {
	printed connect.Verbose
	kept    sidecar.Verbose
}

// See sidecar.Verbose.
func (self *userPlanAppVerbose) Enabled() bool {
	return self.printed.Enabled()
}

// See sidecar.Verbose.
func (self *userPlanAppVerbose) Info(args ...any) {
	if self.Enabled() {
		self.printed.Info(args...)
		self.kept.Info(args...)
	}
}

// See sidecar.Verbose.
func (self *userPlanAppVerbose) Infof(format string, args ...any) {
	if self.Enabled() {
		self.printed.Infof(format, args...)
		self.kept.Infof(format, args...)
	}
}
