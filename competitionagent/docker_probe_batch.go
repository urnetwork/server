//go:build linux

// One authenticated private Docker role supplies the complete, live metadata
// tuple. The batch owns no execution and never retains facts across checks.
package competitionagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// Image references and the document digest tie the observations to the exact
// host audit input rather than letting the shell combine different snapshots.
type dockerHostAudit struct {
	Schema                       int                  `json:"schema"`
	Kind                         string               `json:"kind"`
	HostCheckConfigurationSha256 string               `json:"host_check_configuration_sha256"`
	ServerVersion                string               `json:"server_version"`
	CgroupVersion                string               `json:"cgroup_version"`
	SecurityOptions              json.RawMessage      `json:"security_options"`
	EngineProfile                *dockerEngineProfile `json:"engine_profile"`
	PostgresImage                string               `json:"postgres_image"`
	PostgresImageId              string               `json:"postgres_image_id"`
	RedisImage                   string               `json:"redis_image"`
	RedisImageId                 string               `json:"redis_image_id"`
}

// Hold the opening static authority by value. This detects persistent drift,
// not an atomic snapshot or a substitute for native peer and workspace checks.
type dockerHostAuditGeneration struct {
	roleSha256 string
	client     DockerClientConfig
	profile    dockerEngineProfile
}

// Re-read the same role and all its pins after the final fact, before reporting
// anything. A changed role never gets to direct additional validation I/O.
func observeClosingDockerHostAudit(ctx context.Context, configPath, openingRoleSha256 string) (dockerHostAuditGeneration, error) {
	if err := ctx.Err(); err != nil {
		return dockerHostAuditGeneration{}, err
	}
	config, err := readProtectedAgentConfig(configPath)
	if err != nil || config.configSha256 != openingRoleSha256 {
		return dockerHostAuditGeneration{}, errors.New("protected Docker host audit role changed or was unreadable")
	}
	if err := ctx.Err(); err != nil {
		return dockerHostAuditGeneration{}, err
	}
	if err := config.validateForPurpose(true, true); err != nil {
		return dockerHostAuditGeneration{}, err
	}
	if err := ctx.Err(); err != nil {
		return dockerHostAuditGeneration{}, err
	}
	client, err := protectedDockerProbeClient(config)
	if err != nil {
		return dockerHostAuditGeneration{}, err
	}
	if err := ctx.Err(); err != nil {
		return dockerHostAuditGeneration{}, err
	}
	profile, err := protectedDockerEngineProfile(config)
	if err != nil {
		return dockerHostAuditGeneration{}, err
	}
	return dockerHostAuditGeneration{roleSha256: config.configSha256, client: *client, profile: *profile}, nil
}

// Only a complete live tuple bounded by the same static generation is written.
// Each batch has exactly one closing observation and no Docker-query replay.
func writeDockerHostAudit(ctx context.Context, opening dockerHostAuditGeneration, hostContent []byte,
	query func(context.Context, []string) ([]byte, error), observeClosing func(context.Context) (dockerHostAuditGeneration, error),
	maximum int64, output io.Writer,
) error {
	if !digestPattern.MatchString(opening.roleSha256) || query == nil || observeClosing == nil || maximum <= 0 || output == nil {
		return errors.New("private Docker host audit requires a bounded closing generation check")
	}
	audit, err := collectDockerHostAudit(ctx, hostContent, &opening.profile, query)
	if err != nil {
		return err
	}
	content, err := json.Marshal(audit)
	if err != nil || int64(len(content)) >= maximum {
		return errors.New("private Docker host audit exceeds its output bound")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	closing, err := observeClosing(ctx)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil || closing != opening {
		return errors.New("protected Docker host audit generation changed or could not be confirmed")
	}
	return writeDockerClientBytes(output, append(content, '\n'))
}

// Use the same fixed, per-command bounded query grammar as the single-fact
// probe. Only a complete live tuple is returned, with no fallback to old data.
func collectDockerHostAudit(ctx context.Context, hostContent []byte, profile *dockerEngineProfile, query func(context.Context, []string) ([]byte, error)) (*dockerHostAudit, error) {
	var host struct {
		Schema        int    `json:"schema"`
		PostgresImage string `json:"postgres_image"`
		RedisImage    string `json:"redis_image"`
	}
	if profile == nil || validateDocumentKeys(hostContent) != nil || json.Unmarshal(hostContent, &host) != nil ||
		host.Schema != Schema || !dockerProbeImageReference(host.PostgresImage) || !dockerProbeImageReference(host.RedisImage) {
		return nil, errors.New("private Docker host audit requires two pinned local images")
	}
	audit := &dockerHostAudit{Schema: Schema, Kind: "sim-latency-private-docker-host-audit/v1",
		HostCheckConfigurationSha256: digestDockerBytes(hostContent), EngineProfile: profile,
		PostgresImage: host.PostgresImage, RedisImage: host.RedisImage}
	for _, fact := range []struct {
		arguments []string
		target    *string
	}{
		{arguments: []string{"version", "--format", "{{.Server.Version}}"}, target: &audit.ServerVersion},
		{arguments: []string{"info", "--format", "{{.CgroupVersion}}"}, target: &audit.CgroupVersion},
		{arguments: []string{"info", "--format", "{{json .SecurityOptions}}"}},
		{arguments: []string{"image", "inspect", "--format", "{{.Id}}", host.PostgresImage}, target: &audit.PostgresImageId},
		{arguments: []string{"image", "inspect", "--format", "{{.Id}}", host.RedisImage}, target: &audit.RedisImageId},
	} {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		content, err := query(ctx, fact.arguments)
		if err != nil {
			return nil, err
		}
		if fact.target == nil {
			var options []string
			if json.Unmarshal(content, &options) != nil || options == nil {
				return nil, errors.New("private Docker security options are not a complete string list")
			}
			audit.SecurityOptions = bytes.Clone(bytes.TrimSpace(content))
		} else {
			*fact.target = strings.TrimRight(string(content), "\n")
			if *fact.target == "" || strings.ContainsAny(*fact.target, "\x00\r\n") {
				return nil, errors.New("private Docker host metadata is missing or malformed")
			}
		}
	}
	if !dockerProbeImageDigest(audit.PostgresImageId) || !dockerProbeImageDigest(audit.RedisImageId) {
		return nil, errors.New("private Docker host audit received a non-digest image identity")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return audit, nil
}
