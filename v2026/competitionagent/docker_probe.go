//go:build linux

// Only the pinned root host audit can use this read-only private-engine role.
// It never creates an untracked namespace probe or touches the user's daemon.
package competitionagent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// The CLI opens the protected role once. The batch revalidates it only after
// collecting its live facts, never before each individual Docker query.
func RunDockerProbeFromConfig(ctx context.Context, path string, arguments []string, output io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	config, err := LoadDockerProbeConfig(path)
	if err != nil {
		return err
	}
	return runValidatedDockerProbe(ctx, config, arguments, output)
}

// No worker sudo rule grants this entrypoint. Its closed CLI grammar allows
// bounded local metadata only; daemon mutations remain per-run owned requests.
func RunDockerProbe(ctx context.Context, config *Config, arguments []string, output io.Writer) error {
	if os.Geteuid() != 0 || config == nil {
		return errors.New("private Docker facts require the root host-audit role")
	}
	if err := config.validateForPurpose(true, true); err != nil {
		return err
	}
	return runValidatedDockerProbe(ctx, config, arguments, output)
}

// Neither the batch nor individual probes can switch executable or endpoint.
func runValidatedDockerProbe(ctx context.Context, config *Config, arguments []string, output io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil || executable != config.Agent.Path {
		return errors.New("Docker host audit is not its pinned installed executable")
	}
	if len(arguments) == 1 && arguments[0] == "engine-profile" {
		profile, err := protectedDockerEngineProfile(config)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(profile)
	}
	client, err := protectedDockerProbeClient(config)
	if err != nil {
		return err
	}
	agentSettings := DefaultAgentSettings()
	query := func(queryCtx context.Context, arguments []string) ([]byte, error) {
		return runDockerProbeQuery(queryCtx, config, client, arguments, agentSettings)
	}
	if len(arguments) == 1 && arguments[0] == "host-audit" {
		auditCtx, cancel := context.WithTimeout(ctx, agentSettings.SelfCheckTimeout)
		defer cancel()
		profile, err := protectedDockerEngineProfile(config)
		if err != nil {
			return err
		}
		content, err := readHostCheckConfiguration(config.HostCheckConfiguration, agentSettings.ConfigBytes, true)
		if err != nil {
			return err
		}
		opening := dockerHostAuditGeneration{roleSha256: config.configSha256, client: *client, profile: *profile}
		return writeDockerHostAudit(auditCtx, opening, content, query, func(closingCtx context.Context) (dockerHostAuditGeneration, error) {
			return observeClosingDockerHostAudit(closingCtx, config.configPath, opening.roleSha256)
		}, agentSettings.DiagnosticBytes, output)
	}
	content, err := query(ctx, arguments)
	if err != nil {
		return err
	}
	return writeDockerClientBytes(output, content)
}

// Both ends of the batch select the same protected public client policy as the
// private role; no query may select a different daemon or user configuration.
func protectedDockerProbeClient(config *Config) (*DockerClientConfig, error) {
	client, err := loadDockerClientConfig(config.Agent.Path, defaultDockerClientSettings(), true)
	if err != nil || client.Docker != config.Docker || client.BaseDirectory != config.BaseDirectory || client.WorkDirectory != config.WorkDirectory {
		return nil, errors.New("host audit selected another public Docker role")
	}
	return client, nil
}

// Recheck the one executable used by each query. The full role is checked at
// the batch boundaries rather than rehashed for each metadata read.
func runDockerProbeQuery(ctx context.Context, config *Config, client *DockerClientConfig, arguments []string, agentSettings AgentSettings) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	arguments, err := dockerProbeArguments(config, client, arguments)
	if err != nil {
		return nil, err
	}
	if err := validatePin(config.Docker, true); err != nil {
		return nil, err
	}
	operationCtx, cancel := context.WithTimeout(ctx, agentSettings.CleanupCommandTimeout)
	defer cancel()
	buffer := &boundedOutput{maximum: agentSettings.DiagnosticBytes}
	command := exec.Command(config.Docker.Path, arguments...)
	command.Env = append(controlEnvironment(), "HOME="+client.DockerConfigurationDirectory,
		"DOCKER_CONFIG="+client.DockerConfigurationDirectory, "DOCKER_HOST=unix://"+config.DockerSocketPath)
	command.Stdout, command.Stderr = buffer, &discardWriter{}
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	code, err := runProcessGroup(operationCtx, command, agentSettings.CancelGrace)
	if err != nil || code != 0 || buffer.exceeded {
		return nil, errors.New("bounded private Docker fact query failed")
	}
	return buffer.Bytes(), nil
}

// Use the same protected documents and scope for both single and batched reads.
func protectedDockerEngineProfile(config *Config) (*dockerEngineProfile, error) {
	operator, err := trustedOperatorUid(config.TrustedOperatorUser)
	if err != nil {
		return nil, err
	}
	worker, err := workerCredential(config.WorkerUser)
	if err != nil {
		return nil, err
	}
	scope := RuntimeResourceScope{BaseDirectory: config.BaseDirectory, StateDirectory: config.StateDirectory, WorkDirectory: config.WorkDirectory, ScratchDirectory: config.DockerRole.ScratchDirectory, TrustedOperatorUid: operator, WorkerUid: worker.Uid, WorkerGid: worker.Gid}
	return readDockerEngineProfile(config.DockerRole.ResourceBoundary, scope, runtimeBoundaryNativeHost{}, DefaultRuntimeResourceBoundarySettings())
}

// Configuration identity is separate from kernel/pressure qualification. The
// host audit uses the exact native private profile, never the legacy daemon's
// different log/network settings. This operation executes no Docker command.
type dockerEngineProfile struct {
	Schema         int    `json:"schema"`
	Kind           string `json:"kind"`
	BoundarySha256 string `json:"private_runtime_boundary_sha256"`
	EngineSha256   string `json:"engine_config_sha256"`
}

// The seam replaces protected file I/O only; production policy comparison is
// shared with native admission and the provisioning renderer.
func readDockerEngineProfile(pin Pin, scope RuntimeResourceScope, host interface {
	Document(Pin, int64) ([]byte, error)
}, settings RuntimeResourceBoundarySettings) (*dockerEngineProfile, error) {
	if err := validateRuntimeResourceBoundarySettings(settings); err != nil {
		return nil, err
	}
	content, err := host.Document(pin, settings.DocumentBytes)
	if err != nil {
		return nil, err
	}
	boundary := RuntimeResourceBoundary{}
	if validateDocumentKeys(content) != nil || decodeStrict(content, &boundary) != nil {
		return nil, errors.New("invalid private engine audit boundary")
	}
	if err = boundary.validate(scope); err != nil {
		return nil, err
	}
	engine, err := host.Document(boundary.EngineConfig, settings.DocumentBytes)
	if err != nil {
		return nil, err
	}
	containerd, err := host.Document(boundary.ContainerdConfig, settings.DocumentBytes)
	if err != nil {
		return nil, err
	}
	network, err := host.Document(boundary.NetworkPolicy, settings.DocumentBytes)
	if err != nil {
		return nil, err
	}
	if err = validateRuntimeBoundaryDocuments(boundary, engine, containerd, network, settings); err != nil {
		return nil, err
	}
	return &dockerEngineProfile{Schema: Schema, Kind: "sim-latency-private-engine-profile/v1", BoundarySha256: pin.Sha256, EngineSha256: boundary.EngineConfig.Sha256}, nil
}

// Fixed format strings prevent general template evaluation, while immutable
// local image references cannot pull, exec, mount, copy or inspect a container.
func dockerProbeArguments(config *Config, client *DockerClientConfig, arguments []string) ([]string, error) {
	if config == nil || client == nil || len(arguments) < 3 {
		return nil, errors.New("invalid fixed Docker fact query")
	}
	valid := false
	if len(arguments) == 3 && arguments[1] == "--format" {
		valid = arguments[0] == "version" && arguments[2] == "{{.Server.Version}}" ||
			arguments[0] == "info" && (arguments[2] == "{{.CgroupVersion}}" || arguments[2] == "{{json .SecurityOptions}}")
	}
	if len(arguments) == 5 && arguments[0] == "image" && arguments[1] == "inspect" && arguments[2] == "--format" && arguments[3] == "{{.Id}}" {
		valid = dockerProbeImageReference(arguments[4])
	}
	if !valid || config.DockerSocketPath == "" || client.DockerConfigurationDirectory == "" {
		return nil, errors.New("Docker host audit has no such read-only operation")
	}
	result := []string{"--host", "unix://" + config.DockerSocketPath, "--config", client.DockerConfigurationDirectory}
	return append(result, arguments...), nil
}

// Images are local immutable digests, never pulling or inspecting a mutable tag.
func dockerProbeImageReference(reference string) bool {
	if dockerProbeImageDigest(reference) {
		return true
	}
	name, digest, found := strings.Cut(reference, "@")
	return found && name != "" && dockerProbeImageDigest(digest) &&
		!strings.ContainsAny(name, "\x00\r\n\t ") && !strings.HasPrefix(name, "-")
}

// The daemon's returned image identity is a bare content digest.
func dockerProbeImageDigest(value string) bool {
	digest, found := strings.CutPrefix(value, "sha256:")
	return found && digestPattern.MatchString(digest)
}
