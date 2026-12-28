// The device's process of a perfvar page test (perfvardevice), started by the
// test with its socket in the environment.
package main

import (
	"os"

	"github.com/urnetwork/server/v2026/connect/perfvardevice"
)

func main() {
	os.Exit(perfvardevice.Run(os.Getenv(perfvardevice.SocketEnv)))
}
