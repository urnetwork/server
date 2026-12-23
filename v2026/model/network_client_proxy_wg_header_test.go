package model

// The comment lines a hosted proxy's WireGuard config starts with, without a
// database (proxyWgConfigHeader, proxyWgConfigText).

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// The config, with a secret and without, starts with the lines that say the
// tunnel ends on URnetwork's servers and has no sealed session, then a blank
// line, then [Interface] (owner, 2026-12-14).
func TestProxyWgConfigStartsWithTheNoSealHeader(t *testing.T) {
	headerLines := []string{
		"# URnetwork WireGuard config",
		"# The tunnel ends on URnetwork's servers and has no sealed session.",
		"# Where a device can run the URnetwork app, the app is the most private path.",
	}
	clientIpv4 := Ipv4ToInt(netip.MustParseAddr("10.66.1.4"))
	for _, presharedKey := range []bool{false, true} {
		wgConfig, err := newProxyWgConfig("proxy.example", 8084, "server-key", clientIpv4, presharedKey)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(wgConfig.Config, "\n")
		if len(lines) < len(headerLines)+2 {
			t.Fatalf("the config (secret %t) has %d lines", presharedKey, len(lines))
		}
		for i, headerLine := range headerLines {
			// never quotes the config's own line, which can hold a key
			if lines[i] != headerLine {
				t.Errorf("line %d of the config (secret %t) is not %q", i+1, presharedKey, headerLine)
			}
		}
		if lines[len(headerLines)] != "" || lines[len(headerLines)+1] != "[Interface]" {
			t.Errorf("the config (secret %t) does not go on with a blank line and [Interface] after its header", presharedKey)
		}
	}
}

// The header only adds comments. Read the way wg-quick, wg(8) and the WireGuard
// apps read a config (from a '#' to the end of its line is a comment, blank
// lines are skipped, and a line outside a section or that is no key and value
// is an error), the config has the same settings as its text from [Interface]
// on, and they are the settings of a WireGuard client.
func TestProxyWgConfigHeaderOnlyAddsComments(t *testing.T) {
	type wgSetting struct {
		section string
		key     string
		value   string
	}
	// an error names a line by its number, never by its text, which can hold a
	// key
	read := func(config string) ([]wgSetting, error) {
		settings := []wgSetting{}
		section := ""
		for i, line := range strings.Split(config, "\n") {
			line, _, _ = strings.Cut(line, "#")
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = strings.ToLower(line)
				if section != "[interface]" && section != "[peer]" {
					return nil, fmt.Errorf("line %d: an unknown section", i+1)
				}
				continue
			}
			if section == "" {
				return nil, fmt.Errorf("line %d: outside a section", i+1)
			}
			key, value, found := strings.Cut(line, "=")
			if !found {
				return nil, fmt.Errorf("line %d: no key and value", i+1)
			}
			settings = append(settings, wgSetting{
				section: section,
				key:     strings.ToLower(strings.TrimSpace(key)),
				value:   strings.TrimSpace(value),
			})
		}
		return settings, nil
	}

	clientIpv4 := Ipv4ToInt(netip.MustParseAddr("10.66.1.5"))
	for _, presharedKey := range []bool{false, true} {
		wgConfig, err := newProxyWgConfig("proxy.example", 8084, "server-key", clientIpv4, presharedKey)
		if err != nil {
			t.Fatal(err)
		}
		settings, err := read(wgConfig.Config)
		if err != nil {
			t.Fatalf("the config (secret %t) does not read: %v", presharedKey, err)
		}
		lines := strings.Split(wgConfig.Config, "\n")
		interfaceLine := slices.Index(lines, "[Interface]")
		if interfaceLine < 0 {
			t.Fatalf("the config (secret %t) has no [Interface] line", presharedKey)
		}
		bodySettings, err := read(strings.Join(lines[interfaceLine:], "\n"))
		if err != nil {
			t.Fatalf("the config (secret %t) from [Interface] on does not read: %v", presharedKey, err)
		}
		if !slices.Equal(settings, bodySettings) {
			t.Errorf("the lines before [Interface] of the config (secret %t) change its settings", presharedKey)
		}

		keys := []string{}
		for _, setting := range settings {
			keys = append(keys, setting.section+" "+setting.key)
		}
		wantKeys := []string{"[interface] privatekey", "[interface] address", "[interface] dns", "[peer] publickey"}
		if presharedKey {
			wantKeys = append(wantKeys, "[peer] presharedkey")
		}
		wantKeys = append(wantKeys, "[peer] endpoint", "[peer] allowedips", "[peer] persistentkeepalive")
		if !slices.Equal(keys, wantKeys) {
			t.Errorf("the config (secret %t) has the settings %v, want %v", presharedKey, keys, wantKeys)
		}
	}
}
