package perfvar

// The test's side of an SDK device in a process of its own (perfvardevice):
// starts the program, makes its dials from the device's emulated access
// interface, and carries the application's packets.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	clientconnect "github.com/urnetwork/connect"
	"github.com/urnetwork/server/connect/perfvardevice"
)

// The device's program, built before the test, to compare builds of the device
// against one platform and its providers; unset, the test builds it.
const sdkDeviceProgramEnv = "PERFVAR_SDK_DEVICE_PROGRAM"

type sdkDeviceProcessConfig struct {
	perfvardevice.Config
	// the path of the device's program (buildSdkDeviceProgram)
	program string
}

// The device's program, built for this test unless its caller has built it
// (sdkDeviceProgramEnv). Before the fixture, whose times a build would disturb.
func buildSdkDeviceProgram(t testing.TB) string {
	t.Helper()
	if program := os.Getenv(sdkDeviceProgramEnv); program != "" {
		return program
	}
	const device = "github.com/urnetwork/server/connect/perfvardevice"
	program := filepath.Join(t.TempDir(), "device")
	if output, err := exec.Command("go", "build", "-o", program,
		"-ldflags=-X "+device+".Sources="+sdkDeviceProgramSources(t), device+"/program").CombinedOutput(); err != nil {
		t.Fatalf("build the device's program: %v: %s", err, output)
	}
	return program
}

// The commits of connect and the sdk that the device's program is built from,
// for the log; without spaces, as the linker takes it.
func sdkDeviceProgramSources(t testing.TB) string {
	t.Helper()
	sources := []string{}
	for _, name := range []string{"connect", "sdk"} {
		source := name + ":unknown"
		if dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/"+name).Output(); err == nil {
			git := func(args ...string) (string, error) {
				output, err := exec.Command("git", append([]string{"-C", strings.TrimSpace(string(dir))}, args...)...).Output()
				return strings.TrimSpace(string(output)), err
			}
			if commit, err := git("rev-parse", "--short=9", "HEAD"); err == nil {
				source = name + ":" + commit
				if changes, err := git("status", "--porcelain"); err != nil || changes != "" {
					source += "+changes"
				}
			}
		}
		sources = append(sources, source)
	}
	return strings.Join(sources, ",")
}

type sdkDeviceProcess struct {
	// ends the dials that still wait
	ctx      context.Context
	cancel   context.CancelFunc
	fixture  *syntheticFastNativeFixture
	command  *exec.Cmd
	checkLog *syntheticFastExitCheckLog
	listener net.Listener
	control  net.Conn
	// what of its dials has left the phone
	sockets *sdkDeviceSockets
	// each connection of the device's process, closed at the end
	stateLock   sync.Mutex
	connections map[net.Conn]bool
	closed      bool
	workers     sync.WaitGroup
}

// Starts the device's process for a fixture that has its platform, providers
// and application tun, and returns once the device's window is full. The
// fixture ends the process, also after an error.
func startSdkDeviceProcess(t testing.TB, fixture *syntheticFastNativeFixture, config *sdkDeviceProcessConfig) error {
	t.Helper()
	// a socket's path is short: 108 bytes at most
	socketDir, err := os.MkdirTemp("", "device")
	if err != nil {
		return err
	}
	t.Cleanup(func() { os.RemoveAll(socketDir) })
	socketPath := filepath.Join(socketDir, "s")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	processCtx, cancelProcess := context.WithCancel(fixture.ctx)
	process := &sdkDeviceProcess{
		ctx:         processCtx,
		cancel:      cancelProcess,
		fixture:     fixture,
		listener:    listener,
		connections: map[net.Conn]bool{},
		sockets:     newSdkDeviceSockets(),
	}
	fixture.deviceProcess = process
	if err := fixture.environment.network.setSockets(fixture.deviceCarrier, process.sockets); err != nil {
		return err
	}
	controls := make(chan net.Conn, 1)
	process.workers.Add(1)
	go func() {
		defer process.workers.Done()
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			if !process.own(connection) {
				return
			}
			go func() {
				defer process.workers.Done()
				process.serve(connection, controls)
			}()
		}
	}()
	process.command = exec.Command(config.program)
	process.command.Env = append(os.Environ(), perfvardevice.SocketEnv+"="+socketPath)
	process.checkLog = &syntheticFastExitCheckLog{output: os.Stderr}
	process.command.Stdout, process.command.Stderr = process.checkLog, process.checkLog
	if err := process.command.Start(); err != nil {
		process.command = nil
		return err
	}
	select {
	case process.control = <-controls:
	case <-time.After(30 * time.Second):
		return errors.New("the device's process did not start in 30 s")
	}
	if err := perfvardevice.WriteLine(process.control, &config.Config); err != nil {
		return err
	}
	report, err := process.readReport(150 * time.Second)
	if err != nil {
		return err
	}
	t.Logf("the device's program is built from %s", report.Sources)
	t.Logf("the device's process holds %.1f MiB of heap and stacks before it makes the device, and at most %.1f MiB until its window is full, %d collections",
		sdkDeviceProcessMib(report.IdleByteCount), sdkDeviceProcessMib(report.HighestByteCount), report.CollectionCount)
	return nil
}

func sdkDeviceProcessMib(byteCount int64) float64 {
	return float64(byteCount) / (1024 * 1024)
}

// The results of the device's checks of its exits; nil without a process.
func (self *sdkDeviceProcess) exitCheckLog() *syntheticFastExitCheckLog {
	if self == nil {
		return nil
	}
	return self.checkLog
}

// Takes a connection and a worker for it; false once the process is closed.
func (self *sdkDeviceProcess) own(connection net.Conn) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.closed {
		connection.Close()
		return false
	}
	self.connections[connection] = true
	self.workers.Add(1)
	return true
}

func (self *sdkDeviceProcess) disown(connection net.Conn) {
	connection.Close()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.connections, connection)
}

func (self *sdkDeviceProcess) serve(connection net.Conn, controls chan<- net.Conn) {
	var hello perfvardevice.Hello
	if err := perfvardevice.ReadLine(connection, &hello); err != nil {
		self.disown(connection)
		return
	}
	switch hello.Kind {
	case perfvardevice.KindControl:
		select {
		case controls <- connection:
		default:
			self.disown(connection)
		}
	case perfvardevice.KindPackets:
		defer self.disown(connection)
		self.servePackets(connection)
	case perfvardevice.KindDial:
		defer self.disown(connection)
		self.serveDial(connection, &hello)
	case perfvardevice.KindSent:
		defer self.disown(connection)
		self.serveSent(connection, &hello)
	default:
		self.disown(connection)
	}
}

// One dial of the device, from its emulated access interface.
func (self *sdkDeviceProcess) serveDial(connection net.Conn, hello *perfvardevice.Hello) {
	// The device sends nothing before the dial's answer, so the end of its
	// connection is a dial it gave up, which ends here too.
	dialCtx, cancelDial := context.WithCancel(self.ctx)
	defer cancelDial()
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		var b [1]byte
		if _, err := connection.Read(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			cancelDial()
		}
	}()
	upstream, err := self.fixture.deviceCarrier.DialContext(dialCtx, hello.Network, hello.Address)
	_ = connection.SetReadDeadline(time.Unix(1, 0))
	<-watched
	_ = connection.SetReadDeadline(time.Time{})
	if err != nil {
		_ = perfvardevice.WriteLine(connection, &perfvardevice.DialResult{Error: err.Error()})
		return
	}
	defer upstream.Close()
	if err := connection.(*net.UnixConn).SetWriteBuffer(perfvardevice.DialBufferByteCount); err != nil {
		return
	}
	if err := perfvardevice.WriteLine(connection, &perfvardevice.DialResult{
		LocalAddress: upstream.LocalAddr().String(), RemoteAddress: upstream.RemoteAddr().String()}); err != nil {
		return
	}
	// either end closes both, as a carrier's socket does
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.CopyBuffer(struct{ io.Writer }{upstream}, struct{ io.Reader }{connection}, make([]byte, perfvardevice.DialBufferByteCount))
		upstream.Close()
	}()
	_, _ = io.CopyBuffer(struct{ io.Writer }{connection}, struct{ io.Reader }{upstream}, make([]byte, perfvardevice.DialBufferByteCount))
	connection.Close()
	<-done
}

// Tells the device's process what of one of its dials has left the phone, at once
// each time that more has, until the process closes the dial.
func (self *sdkDeviceProcess) serveSent(connection net.Conn, hello *perfvardevice.Hello) {
	sent := self.sockets.sent(hello.LocalAddress, hello.Address)
	if sent == nil {
		fmt.Fprintf(os.Stderr, "the harness did not see the dial from %s to %s begin\n", hello.LocalAddress, hello.Address)
		return
	}
	ctx, cancel := context.WithCancel(self.ctx)
	defer cancel()
	go func() {
		defer cancel()
		var b [1]byte
		_, _ = connection.Read(b[:])
	}()
	var byteCount [4]byte
	for {
		select {
		case <-ctx.Done():
			return
		case <-sent.more:
		}
		binary.BigEndian.PutUint32(byteCount[:], sent.nextNumber.Load()-sent.firstNumber)
		if _, err := connection.Write(byteCount[:]); err != nil {
			return
		}
	}
}

// The application's packets, from its tun to the device and back.
func (self *sdkDeviceProcess) servePackets(connection net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		batch := make([]byte, 1024*1024)
		packets := [][]byte{}
		for {
			byteCount, _, err := perfvardevice.ReadBatch(connection, batch)
			if err != nil {
				return
			}
			packets = packets[:0]
			for offset := 0; offset < byteCount; {
				end := offset + 2 + int(binary.BigEndian.Uint16(batch[offset:]))
				packets = append(packets, batch[offset+2:end])
				offset = end
			}
			self.fixture.receiveApplicationPackets(packets)
		}
	}()
	packets := make([][]byte, defaultTunResourceProfile().BatchSize)
	receiveWindow := newLinuxReceiveWindow()
	b := []byte{}
	for {
		count, err := self.fixture.appTun.ReadBatch(packets)
		if err != nil {
			break
		}
		for _, packet := range packets[:count] {
			receiveWindow.apply(packet)
		}
		b = perfvardevice.AppendBatch(b[:0], packets[:count])
		for index, packet := range packets[:count] {
			clientconnect.MessagePoolReturn(packet)
			packets[index] = nil
		}
		if _, err := connection.Write(b); err != nil {
			break
		}
	}
	connection.Close()
	<-done
}

func (self *sdkDeviceProcess) readReport(timeout time.Duration) (*perfvardevice.Report, error) {
	if err := self.control.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	var report perfvardevice.Report
	if err := perfvardevice.ReadLine(self.control, &report); err != nil {
		return nil, fmt.Errorf("the device's process did not report: %w", err)
	}
	if report.Error != "" {
		return nil, fmt.Errorf("the device's process: %s", report.Error)
	}
	return &report, nil
}

// What the device's process saw since the report before.
func (self *sdkDeviceProcess) report() (*perfvardevice.Report, error) {
	if err := perfvardevice.WriteLine(self.control, struct{}{}); err != nil {
		return nil, err
	}
	return self.readReport(30 * time.Second)
}

// Ends the device's process, and joins every connection of it.
func (self *sdkDeviceProcess) close() {
	if self == nil {
		return
	}
	self.stateLock.Lock()
	self.closed = true
	connections := []net.Conn{}
	for connection := range self.connections {
		if connection != self.control {
			connections = append(connections, connection)
		}
	}
	self.stateLock.Unlock()
	if self.control != nil {
		// the device closes while its carriers still answer
		self.control.Close()
	}
	if self.command != nil {
		kill := time.AfterFunc(30*time.Second, func() { self.command.Process.Kill() })
		_ = self.command.Wait()
		kill.Stop()
	}
	self.cancel()
	self.listener.Close()
	for _, connection := range connections {
		connection.Close()
	}
	self.workers.Wait()
}
