//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The agents' container of an import's room, as IMP-6 to IMP-10 reach it. Its socket, its MCP server, its hooks, its
// gateway and the Harness's service around it are the enclave daemon's own (sidecar/cli/cmd_harness_serve.go and
// cmd_enclave_daemon.go), over the container stand-in of user_par_enclave_test.go: the root is a directory here, and
// each command is a real process group.
//
// The room's `ur` is the release's own for the relay and the hooks. The image's build of it, which asks the container's
// socket for a gateway grant instead of asking the person, exists for measured boot alone, so this test binary stands
// in for those two commands as `ur-room`, through the same socket methods and the same installer.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

const (
	userImportRoomInstance = "import"
	// The name this test binary runs under as the image's `ur install` and `ur gateway token`.
	userImportRoomUrName = "ur-room"
	// The command it answers as a worker of the container's, before the container's root and the worker's own arguments.
	userImportRoomWorker = "worker"
)

// Names the file in which the image's `ur gateway token` notes, for each token it gives, the time and when it ends.
const userImportRoomTimesEnv = "UR_IMPORT_ROOM_TOKEN_TIMES"

// The image's ur: the release's own, but for the two commands only the image's build has.
const userImportRoomUr = `#!/bin/sh
case "$1" in
install|gateway) exec "${0%/*}/` + userImportRoomUrName + `" "$@" ;;
esac
exec "${0%/*}/release/ur" "$@"
`

// A test binary started as the image's ur is that command, before the testing package reads a flag.
func init() {
	if filepath.Base(os.Args[0]) != userImportRoomUrName {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	err := runUserImportRoomUr(ctx, os.Args[1:])
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ur: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// `ur install <harness> --gateway` and `ur gateway token`, as sidecar/cli/cmd_gateway_enclave.go runs them, and the
// container's workers.
func runUserImportRoomUr(ctx context.Context, args []string) error {
	if 2 < len(args) && args[0] == userImportRoomWorker {
		return sidecar.ServeEnclaveContainerWorkerForTest(ctx, args[1], args[2:], os.Stdin, os.Stdout)
	}
	instance := os.Getenv("UR_INSTANCE")
	socketPath, err := sidecar.DaemonSocketPath(instance)
	if err != nil {
		return err
	}
	call := func(method string, params any, result any) error {
		client, err := sidecar.DialDaemon(ctx, socketPath, &sidecar.DaemonHello{
			Mode: sidecar.DaemonModeControl, Version: sidecar.Version, Pid: int64(os.Getpid()),
		})
		if err != nil {
			return err
		}
		defer client.Close()
		return client.Call(ctx, method, params, false, result)
	}
	option := func(name string) string {
		for index, arg := range args {
			if value, found := strings.CutPrefix(arg, name+"="); found {
				return value
			}
			if arg == name && index+1 < len(args) {
				return args[index+1]
			}
		}
		return ""
	}
	grant := &sidecar.EnclaveContainerGrant{}
	switch {
	case (len(args) == 3 || len(args) == 4 && args[3] == "--default") && args[0] == "install" && args[2] == "--gateway":
		if err := call(sidecar.EnclaveContainerGatewayGrantMethod, &sidecar.EnclaveContainerGrantRequest{Harness: args[1]}, grant); err != nil {
			return err
		}
		return installUserImportRoomHarness(instance, args[1], grant, len(args) == 4)
	case 2 <= len(args) && args[0] == "gateway" && args[1] == "token":
		harness, agent := option("--harness"), option("--agent")
		if err := call(sidecar.EnclaveContainerGatewayGrantMethod, &sidecar.EnclaveContainerGrantRequest{
			Harness: harness, Agent: agent, Network: option("--network"), Preview: true, Existing: true,
		}, grant); err != nil {
			return err
		}
		if err := sidecar.ProveContainerGateway(ctx, sidecar.DefaultGatewaySettings(), grant); err != nil {
			return err
		}
		token := &sidecar.EnclaveContainerToken{}
		if err := call(sidecar.EnclaveContainerGatewayTokenMethod, &sidecar.EnclaveContainerTokenRequest{Harness: grant.Harness, Agent: grant.Agent}, token); err != nil {
			return err
		}
		if !strings.HasPrefix(token.Token, sidecar.GatewayTokenPrefix) {
			return sidecar.ErrEnclaveContainerNoGrant
		}
		times, err := os.OpenFile(os.Getenv(userImportRoomTimesEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(times, grant.Harness, time.Now().UnixMilli(), token.ExpiresMillis)
		if err := errors.Join(err, times.Close()); err != nil {
			return err
		}
		_, err = fmt.Println(token.Token)
		return err
	}
	return fmt.Errorf("the image has no ur %v", args)
}

// Writes the harness's entries, its gateway settings among them, into the room's own home.
func installUserImportRoomHarness(instance string, harness string, grant *sidecar.EnclaveContainerGrant, makeDefault bool) error {
	state, err := sidecar.SidecarStateDirectory(instance)
	if err != nil {
		return err
	}
	// no agent, as none was asked for: the tokens then name the grant's own
	gateway := &mcp.HarnessGateway{
		NetworkId: grant.NetworkId, Port: grant.Port, Tiers: grant.Tiers, Default: makeDefault,
		StreamIdleTimeoutMillis: sidecar.DefaultGatewaySettings().HarnessStreamIdleTimeout.Milliseconds(),
	}
	for _, model := range grant.Models {
		gateway.Models = append(gateway.Models, &mcp.HarnessGatewayModel{
			Name: model.Name, ContextWindow: model.ContextWindow, MaxOutput: model.MaxOutput,
			Tools: model.Tools, Images: model.Images, Effort: model.Effort,
		})
	}
	plan, err := mcp.PlanHarnessInstall(&mcp.HarnessInstallArgs{
		Harness: harness, Instance: instance, Home: os.Getenv("HOME"), UrPath: filepath.Join(filepath.Dir(os.Args[0]), "ur"),
		StateDirectory: state, Enclave: true, RecordRequired: true, Gateway: gateway, Ingest: sidecar.DefaultSidecarSettings().Ingest,
	})
	if err != nil {
		return err
	}
	defer plan.Close()
	return plan.Write()
}

// The container stand-in, whose processes the room's socket and gateway also know by their ancestry: a process is in
// the container where one of its ancestors is a command the container started. Safe for concurrent use.
type userImportRoomSystem struct {
	*userParContainer
	// The guest's own directory, outside the container's root, where a root session runs.
	guest string
	// What root's sessions find in their environment beside the guest's own (giveRoot).
	rootEnv []string
	// What those commands print, which the daemon's own errors leave out.
	rootSaid userImportRoomSaid
	// The commands of root sessions, under the container's lock.
	outside []string
	// See userImportRoomWorldSettings.Workers.
	workers bool
	// The commands with a person's private values, under the container's lock (user_import_room_private_test.go).
	private []*userImportRoomPrivate
	// The import's room whose container this is, where the product hosts it: its commands name the container's own
	// paths. Setup is its setup's container, which has no socket.
	room  *userImportRoom
	setup bool
}

var _ sidecar.EnclaveContainerSystem = (*userImportRoomSystem)(nil)

// The room shares the test's own network.
func (self *userImportRoomSystem) Listen(_ int, network string, address string) (net.Listener, error) {
	return net.Listen(network, address)
}

// The room shares the test's own network.
func (self *userImportRoomSystem) ListenPacket(_ int, network string, address string) (net.PacketConn, error) {
	return net.ListenPacket(network, address)
}

// The container has the runner's own pid namespace, so a pid in it is the same outside.
func (self *userImportRoomSystem) NamespacePid(pid int, leaderPid int) (int, bool) {
	processes := sidecar.SystemProcessTable()
	for current := pid; 1 < current && current != leaderPid; {
		if self.runs(current) {
			return pid, true
		}
		process, err := processes.Process(current)
		if err != nil {
			return 0, false
		}
		current = process.ParentPid
	}
	return 0, false
}

// Whether pid is a command of the container's that still runs.
func (self *userImportRoomSystem) runs(pid int) bool {
	return slices.ContainsFunc(self.started(), func(run *userParRun) bool {
		select {
		case <-run.done:
			return false
		default:
			return run.process == pid
		}
	})
}

// As userParContainer runs one, known to the container before its first call can reach the socket.
func (self *userImportRoomSystem) Run(_ context.Context, command *sidecar.EnclaveContainerCommand) (sidecar.EnclaveContainerProcess, error) {
	program := slices.Index(command.Argv[2:], "--")
	if program < 0 && command.CgroupLeaf {
		// the guest runs a root session itself, in a cgroup of its own, with no container to enter
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.outside = append(self.outside, strings.Join(command.Argv, " "))
			if self.rootEnv != nil {
				own := *command
				own.Env = slices.Concat(command.Env, self.rootEnv)
				own.Stdout, own.Stderr = self.rootSaid.beside(command.Stdout), self.rootSaid.beside(command.Stderr)
				command = &own
			}
		}()
		return self.start(command, command.Argv[0], command.Argv, self.guest)
	}
	if program < 0 || len(command.Argv) <= program+3 {
		return nil, fmt.Errorf("the room got no program: %v", command.Argv)
	}
	entered, argv := command.Argv[2:program+2], command.Argv[program+3:]
	if self.room != nil {
		inside := *command
		argv, inside.Env = self.room.enter(argv, command.Env)
		if self.setup {
			inside.Stderr = self.rootSaid.beside(command.Stderr)
		}
		command = &inside
		self.room.entered(argv, command.Env, self.setup)
	}
	dir := self.root
	for _, argument := range entered {
		if name, found := strings.CutPrefix(argument, "--wdns="); found {
			dir = filepath.Join(self.root, name)
		}
	}
	if sidecar.GitContainerWorkerCommandForTest(argv) || self.workers && sidecar.EnclaveContainerWorkerArgForTest(argv[1:]) {
		// the image's read-only ur, whose worker this binary runs over the folder that is the container's root: the store of
		// a repository lies in there too. The room's git names its folder as the runner has it.
		worker := []string{userImportRoomUrName, userImportRoomWorker, self.root}
		for _, argument := range argv[1:] {
			if inside, found := strings.CutPrefix(argument, self.root); found {
				argument = filepath.Join("/", inside)
			}
			worker = append(worker, argument)
		}
		return self.start(command, filepath.Join(self.bin, userImportRoomUrName), worker, self.root)
	}
	found, err := userImportRoomProgram(argv[0], command.Env)
	if err != nil {
		return nil, err
	}
	return self.start(command, found, argv, dir)
}

// Starts one command of the room's in a process group of its own, on the terminal it was given.
func (self *userImportRoomSystem) start(command *sidecar.EnclaveContainerCommand, program string, argv []string, dir string) (sidecar.EnclaveContainerProcess, error) {
	cmd := exec.Command(program, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir, cmd.Env = dir, slices.Clone(command.Env)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = command.Stdin, command.Stdout, command.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if terminal, held := command.Stdin.(*os.File); held {
		if _, err := pty.GetsizeFull(terminal); err == nil {
			// a person's shell leads a session with its terminal, as the image starts one, or no interrupt reaches what it runs
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	run := &userParRun{command: strings.Join(argv, " "), process: cmd.Process.Pid, done: make(chan struct{})}
	if user := slices.Index(command.Argv, "--setuid"); 0 <= user && user+1 < len(command.Argv) {
		run.user = command.Argv[user+1]
	}
	self.userParContainer.runs = append(self.userParContainer.runs, run)
	return &userParProcess{cmd: cmd, run: run}, nil
}

// Has root's sessions run in an environment of their own beside the guest's, where the image's `ur` finds root's route.
func (self *userImportRoomSystem) giveRoot(env []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.rootEnv = env
}

// What the commands of root's sessions printed, each stream of each beside the others.
type userImportRoomSaid struct {
	stateLock sync.Mutex
	printed   bytes.Buffer
}

// See io.Writer.
func (self *userImportRoomSaid) Write(data []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.printed.Write(data)
}

// What was written so far.
func (self *userImportRoomSaid) String() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.printed.String()
}

// A command's stream that is kept here too.
func (self *userImportRoomSaid) beside(stream io.Writer) io.Writer {
	if stream == nil {
		return self
	}
	return io.MultiWriter(stream, self)
}

// The commands root sessions ran in the guest itself.
func (self *userImportRoomSystem) rootRuns() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.outside)
}

// The program a name means inside the container: on the path of the command's own environment, not of this process.
func userImportRoomProgram(name string, environ []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	search := ""
	for _, entry := range environ {
		if value, found := strings.CutPrefix(entry, "PATH="); found {
			search = value
		}
	}
	for _, dir := range filepath.SplitList(search) {
		file := filepath.Join(dir, name)
		if info, err := os.Stat(file); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return file, nil
		}
	}
	return "", fmt.Errorf("the room has no %s on %q", name, search)
}

// Who dialed the room's socket, by the kernel's word, as the enclave's build reads it.
func userImportRoomPeer(conn net.Conn) (sidecar.EnclaveContainerPeer, error) {
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return sidecar.EnclaveContainerPeer{}, errors.New("the room's socket is no unix socket")
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return sidecar.EnclaveContainerPeer{}, err
	}
	var credentials *syscall.Ucred
	var readErr error
	if err := raw.Control(func(descriptor uintptr) {
		credentials, readErr = syscall.GetsockoptUcred(int(descriptor), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || readErr != nil {
		return sidecar.EnclaveContainerPeer{}, errors.Join(err, readErr)
	}
	return sidecar.EnclaveContainerPeer{Pid: int(credentials.Pid), Uid: credentials.Uid, Gid: credentials.Gid}, nil
}

// Makes the container's directories and programs.
func (self *userImportRoom) prepare(executable string) error {
	root, err := self.world.newDirectory("ur-room-")
	if err != nil {
		return err
	}
	self.root = root
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	for _, dir := range []string{"home", "run/ur", "state/ur/" + userImportRoomInstance, "config", "bin/release", "work", "etc/claude-code"} {
		if err := os.MkdirAll(self.path(dir), 0o700); err != nil {
			return err
		}
	}
	links := map[string]string{"bin/" + userImportRoomUrName: binary, "bin/release/ur": executable}
	for name := range userFlHarnessClients {
		links["bin/"+name] = binary
	}
	for name, target := range links {
		if err := os.Symlink(target, self.path(name)); err != nil {
			return err
		}
	}
	self.env = []string{
		"HOME=" + self.path("home"), "XDG_RUNTIME_DIR=" + self.path("run"), "XDG_STATE_HOME=" + self.path("state"),
		"XDG_CONFIG_HOME=" + self.path("config"), "UR_INSTANCE=" + userImportRoomInstance,
		"PATH=" + self.searchPath(), "TERM=dumb",
		userImportRoomTimesEnv + "=" + self.path("token-times"),
	}
	// the image's ur finds the container's socket at its one path, whatever its session's environment names; this one
	// finds the room's, unless it is given another daemon's
	route := "if [ -z \"$UR_INSTANCE\" ]; then\n"
	for _, entry := range self.env {
		if strings.HasPrefix(entry, "HOME=") || strings.HasPrefix(entry, "XDG_") || strings.HasPrefix(entry, "UR_INSTANCE=") {
			route += "  export '" + entry + "'\n"
		}
	}
	text := strings.Replace(userImportRoomUr, "#!/bin/sh\n", "#!/bin/sh\n"+route+"fi\n", 1)
	return os.WriteFile(self.path("bin/ur"), []byte(text), 0o755)
}

// A file of the container's, outside it.
func (self *userImportRoom) path(name string) string {
	if self.product != nil && self.product.hosted {
		return self.product.path(self.root, name)
	}
	return filepath.Join(self.root, name)
}

// Where the room finds a program by its name.
func (self *userImportRoom) searchPath() string {
	folders := []string{self.path("bin")}
	if self.product != nil && self.product.hosted {
		// the link that the daemon leaves in the container's own /usr/local/bin leads nowhere on the runner, so the folders of
		// the harness that it laid down are named themselves
		harness := filepath.Join(self.root, "usr/local/lib/ur-harness")
		folders = append(folders, harness, filepath.Join(harness, "bin"))
	}
	return strings.Join(append(folders, "/usr/local/bin", "/usr/bin", "/bin"), ":")
}

// A release's container, over this room's paths and the runner's one user.
func (self *userImportRoom) fitContainer(settings *sidecar.EnclaveContainerSettings) {
	// no user namespace here: the container's root is the runner's own user
	settings.Agents.UidBase, settings.Agents.UidCount = uint32(os.Getuid()), 1
	if self.world.settings.Private {
		// the guest's own count, so the plan has the private commands' user
		settings.Agents.UidCount = sidecar.DefaultEnclaveContainerSettings().Agents.UidCount
	}
	settings.ExecSearchPath = self.searchPath()
	socketSettings := *settings.Socket
	socketSettings.Path = self.path("run/ur/" + userImportRoomInstance + ".sock")
	socketSettings.MountPath = filepath.Join(filepath.Dir(socketSettings.MountPath), userImportRoomInstance+".sock")
	settings.Socket = &socketSettings
}

// Runs one command in the container and answers all it printed.
func (self *userImportRoom) exec(ctx context.Context, env map[string]string, argv ...string) (string, error) {
	output := &userParSyncBuffer{}
	environ := slices.Clone(self.env)
	for name, value := range env {
		environ = append(environ, name+"="+value)
	}
	process, err := self.container.Exec(ctx, &sidecar.EnclaveContainerExec{User: "root", Argv: argv, Env: environ, Dir: "/work", Stdout: output, Stderr: output})
	if err != nil {
		return "", err
	}
	stop := context.AfterFunc(ctx, func() { process.Kill() })
	defer stop()
	code, err := process.Wait()
	if err == nil && code != 0 {
		err = fmt.Errorf("%v ended with %d: %s", argv, code, output.String())
	}
	return output.String(), errors.Join(err, ctx.Err())
}

// A command's output, written by the process's copier and read by the test.
type userParSyncBuffer struct {
	stateLock sync.Mutex
	text      strings.Builder
}

// See io.Writer.
func (self *userParSyncBuffer) Write(data []byte) (int, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.text.Write(data)
}

// What was written so far.
func (self *userParSyncBuffer) String() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.text.String()
}

// Serves the agents' role, as startUrEnclaveHarness and buildUrEnclaveHarness do in the image: the container's socket,
// its MCP server and hooks, the container, the Harness's service and the gateway, closed in the reverse order.
func (self *userImportRoom) serve(ctx context.Context, binding *sidecar.EnclaveSshBinding, address netip.Addr,
	read func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)) (_ *sidecar.EnclaveDaemonService, returnErr error) {
	core, settings := self.room.guest.Sidecar(), self.room.guest.Settings
	networkId := core.Identity().NetworkId
	guest, err := self.world.newDirectory("ur-guest-")
	if err != nil {
		return nil, err
	}
	self.system = &userImportRoomSystem{userParContainer: &userParContainer{root: self.root, bin: self.path("bin")}, guest: guest, workers: self.world.settings.Workers}
	containerSettings := sidecar.DefaultEnclaveContainerSettings()
	self.fitContainer(containerSettings)
	if self.product != nil && self.product.hosted {
		self.system.room = self
	}
	container, err := sidecar.NewEnclaveContainer(&sidecar.EnclaveContainerArgs{
		Settings: containerSettings, Role: sidecar.EnclaveContainerRoleAgents, System: self.system, Firewall: self.system,
	})
	if err != nil {
		return nil, fmt.Errorf("plan the room's container: %w", err)
	}
	closes := []func(){}
	stop := sync.OnceFunc(func() {
		for _, end := range slices.Backward(closes) {
			end()
		}
	})
	defer func() {
		if returnErr != nil {
			stop()
		}
	}()

	// as the image's build opens the container's socket to its git
	sidecar.OpenGitContainerPipeForTest()
	dispatch, cancel := context.WithCancel(ctx)
	closes = append(closes, cancel)
	daemon, err := binding.ContainerDispatcher(dispatch)
	if err != nil {
		return nil, fmt.Errorf("the container's dispatcher: %w", err)
	}
	closes = append(closes, func() { daemon.RemoveSidecar(networkId) })
	server := mcp.NewMcpServer(mcp.DaemonOf(daemon), mcp.NewMcpServerSettings(settings, sidecar.Version))
	ingest := mcp.NewIngest(&mcp.IngestArgs{Server: server, Record: settings.Record})
	closes = append(closes, func() {
		closing, finish := context.WithTimeout(context.Background(), containerSettings.StopTimeout)
		defer finish()
		ingest.Close(closing)
	})
	catalog := mcp.NewDaemonMcpCatalog(server, ingest)
	catalog.Install(server)
	mcp.InstallMcpCatalogPlaceholders(catalog, server)
	mcp.NewDaemonMcpResources(dispatch, server).Install()
	if err := daemon.RegisterMode(sidecar.DaemonModeMcp, server.Serve); err != nil {
		return nil, err
	}
	for _, method := range server.DaemonMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			return nil, err
		}
	}
	gateway, err := binding.ContainerGateway(daemon, server.Binder().GatewayRunBinder(), container)
	if err != nil {
		return nil, fmt.Errorf("the container's gateway: %w", err)
	}
	closes = append(closes, gateway.Close)

	socket, err := sidecar.NewEnclaveContainerSocket(&sidecar.EnclaveContainerSocketArgs{
		Settings: containerSettings.Socket, Local: settings.LocalSettings, Ingest: settings.Ingest, Version: sidecar.Version,
		Container: container, Host: sidecar.NewEnclaveContainerDaemonHost(daemon, networkId), Gateway: gateway,
		InboxGuard: core.InboxWriteRefused,
		Peer:       userImportRoomPeer,
	})
	if err != nil {
		return nil, fmt.Errorf("the container's socket: %w", err)
	}
	listener, err := socket.Listen()
	if err != nil {
		return nil, err
	}
	if err := container.Start(ctx); err != nil {
		listener.Close()
		return nil, fmt.Errorf("start the room's container: %w", err)
	}
	self.container, self.binding = container, binding
	closes = append(closes, func() {
		for _, run := range slices.Concat(self.system.started(), self.system.privateRuns()) {
			select {
			case <-run.done:
			default:
				syscall.Kill(-run.process, syscall.SIGKILL)
			}
		}
		stopping, finish := context.WithTimeout(context.Background(), containerSettings.StopTimeout)
		defer finish()
		if err := container.Stop(stopping); err != nil {
			self.world.t.Errorf("stop the room's container: %v", err)
		}
	})
	socketCtx, endSocket := context.WithCancel(ctx)
	socketDone := make(chan struct{})
	go func() {
		defer close(socketDone)
		socket.Serve(socketCtx, listener)
	}()
	closes = append(closes, func() {
		endSocket()
		<-socketDone
	})
	supervisorDone, err := container.SupervisorDone()
	if err != nil {
		return nil, err
	}
	if !address.IsValid() {
		return nil, sidecar.ErrEnclaveDaemonUnavailable
	}
	service, err := binding.StartHarness(ctx, container, read, func() {})
	if err != nil {
		return nil, fmt.Errorf("start the room's Harness: %w", err)
	}
	closes = append(closes, service.Close)
	// as the shipped daemon does, so its Harness reads its sponsor's mail (cli/cmd_enclave_daemon.go)
	if _, err := core.StartMail(); err != nil {
		return nil, fmt.Errorf("start the room's mail: %w", err)
	}
	if err := gateway.Start(); err != nil {
		return nil, fmt.Errorf("start the room's gateway: %w", err)
	}
	// first. The room's stop has ended the socket already, as the shipped daemon's does before its container's, so the
	// harness's SessionEnd hook says that no daemon answers. Nothing is lost by it: the ingest's Close seals the coverage
	// of every run that is still open
	closes = append(closes, self.endSession)
	if self.world.settings.Commands {
		if err := binding.InstallCommandsForTest(container, func() {}); err != nil {
			return nil, fmt.Errorf("let the room take its sponsor's commands: %w", err)
		}
	}
	// the shipped daemon opens the enclave to its sponsor's devices once its Harness runs, and shuts it before anything else
	if err := binding.Enable(); err != nil {
		return nil, fmt.Errorf("open the room to its sponsor's devices: %w", err)
	}
	closes = append(closes, binding.Close)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-supervisorDone:
		case <-socketDone:
		case <-service.Done:
		case <-socketCtx.Done():
		}
	}()
	close(self.served)
	return &sidecar.EnclaveDaemonService{Done: done, Close: stop,
		Dependencies: append([]<-chan struct{}{supervisorDone, service.Done, socketDone}, service.Dependencies...)}, nil
}

// The recorded harness of the import, one process in its container for as long as the room runs. It is the one of
// user_fl_harness_process_test.go, so what the import sees is what `ur install` wrote.
type userImportRoomSession struct {
	id      string
	binary  string
	process sidecar.EnclaveContainerProcess
	input   *os.File
	encoder *json.Encoder
	decoder *json.Decoder
	output  *userParSyncBuffer
	// one call at a time, as a harness takes its person's and its model's
	callLock sync.Mutex
	ended    bool
}

// Starts the import's harness on the gateway settings its install wrote.
func (self *userImportRoom) openSession(ctx context.Context, binary string) (*userImportRoomSession, error) {
	program := self.path("bin/" + binary)
	if self.product != nil && self.product.hosted {
		// the one that the enclave downloaded, which no image has
		program = binary
	}
	args := []string{program}
	switch binary {
	case userFlClaude:
		args = append(args, "--settings", mcp.ClaudeGatewaySettingsPath(self.path("home")))
	case userFlCodex:
		args = append(args, "--profile", "ur")
	default:
		return nil, fmt.Errorf("no recorded %s", binary)
	}
	stdin, input, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	output, stdout, err := os.Pipe()
	if err != nil {
		return nil, errors.Join(err, stdin.Close(), input.Close())
	}
	session := &userImportRoomSession{id: "import-" + sidecar.NewId().String(), binary: binary, input: input,
		encoder: json.NewEncoder(input), decoder: json.NewDecoder(output), output: &userParSyncBuffer{}}
	session.process, err = self.container.Exec(ctx, &sidecar.EnclaveContainerExec{
		User: "root", Argv: args, Dir: "/work", Env: append(slices.Clone(self.env), userFlHarnessEnv+"="+session.id,
			userFlManagedSettingsEnv+"="+self.path("etc/claude-code/managed-settings.json")),
		Stdin: stdin, Stdout: stdout, Stderr: session.output,
	})
	stdin.Close()
	stdout.Close()
	if err != nil {
		return nil, errors.Join(err, input.Close(), output.Close())
	}
	if _, err := session.read("start"); err != nil {
		return nil, errors.Join(err, session.process.Kill())
	}
	return session, nil
}

// Reads the harness's answer to op.
func (self *userImportRoomSession) read(op string) (*userFlHarnessReply, error) {
	reply := &userFlHarnessReply{}
	if err := self.decoder.Decode(reply); err != nil {
		return nil, fmt.Errorf("the import's %s ended at %s: %w\n%s", self.binary, op, err, self.output.String())
	}
	if reply.Error != "" {
		return nil, fmt.Errorf("the import's %s at %s: %s\n%s", self.binary, op, reply.Error, self.output.String())
	}
	return reply, nil
}

// Makes one call of the harness at a time, and reads its answer.
func (self *userImportRoomSession) call(call *userFlHarnessCall) (*userFlHarnessReply, error) {
	self.callLock.Lock()
	defer self.callLock.Unlock()
	if self.ended {
		return nil, fmt.Errorf("the import's %s has left", self.binary)
	}
	if err := self.encoder.Encode(call); err != nil {
		return nil, fmt.Errorf("type into the import's %s: %w\n%s", self.binary, err, self.output.String())
	}
	return self.read(call.Op)
}

// Leaves the harness, or, where a call holds it, lets the container's stop end it.
func (self *userImportRoom) endSession() {
	session := self.current()
	if session == nil || !session.callLock.TryLock() {
		return
	}
	defer session.callLock.Unlock()
	if session.ended {
		return
	}
	session.ended = true
	session.encoder.Encode(&userFlHarnessCall{Op: "end"})
	if _, err := session.read("end"); err != nil {
		self.world.t.Logf("%v", err)
	}
	session.input.Close()
	session.process.Wait()
}
