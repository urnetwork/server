package searchsignerhost

// The block's config, searchsigner.yml in the env's config: whether the signer signs at all, which search engines it
// pays and how much a day, and when its payer's float is low.
//
//	signing_enabled: true
//	engines:
//	  brave: {enabled: true, day_max_usd: 100}
//	  parallel: {enabled: false}
//	float_low_usd: 25
//
// No file, or one that doesn't turn signing on, signs nothing. An engine that engines leaves out, or turns off, is
// closed while the others are paid; without engines each is held to the program's own caps, as one without day_max_usd
// is. The program's cap for all engines together stands above whatever is written here. A file with a key or an engine
// this build doesn't know, a value of another kind, or a key with nothing behind it, as engines is once each line under
// it is commented out, turns signing off and the log says so: a misspelled or emptied engine must not stay open.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/urnetwork/glog"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/searchsigner"

	"github.com/urnetwork/server"
)

// The block's config file: an identifier.
const HostConfigFileName = "searchsigner.yml"

// The file's keys.
type hostConfigFile struct {
	SigningEnabled bool                         `yaml:"signing_enabled"`
	Engines        map[string]*hostConfigEngine `yaml:"engines"`
	FloatLowUsd    *uint64                      `yaml:"float_low_usd"`
}

type hostConfigEngine struct {
	Enabled   bool    `yaml:"enabled"`
	DayMaxUsd *uint64 `yaml:"day_max_usd"`
}

// The most whole US dollars a figure may name, so none overflows the asset's units: no day pays near it.
const hostConfigUsdMax = 1_000_000

// settings with what the block's config says, a copy: signing off where there is no file or it doesn't read, which the
// log then says.
func HostConfigSettings(settings *searchsigner.SearchSignerSettings) *searchsigner.SearchSignerSettings {
	off := *settings
	off.Enabled = false
	resource, err := server.Config.SimpleResource(HostConfigFileName)
	if err != nil {
		if !errors.Is(err, server.ErrResourceNotFound) || errors.Is(err, server.ErrResourceUnavailable) {
			glog.Errorf("[searchsigner]nothing is signed: %s could not be read: %v\n", HostConfigFileName, err)
			return &off
		}
		glog.Infof("[searchsigner]nothing is signed: this env has no %s\n", HostConfigFileName)
		return &off
	}
	data, err := resource.BytesE()
	if err != nil {
		glog.Errorf("[searchsigner]nothing is signed: %s could not be read: %v\n", HostConfigFileName, err)
		return &off
	}
	read, err := parseHostConfig(data, settings)
	if err != nil {
		glog.Errorf("[searchsigner]nothing is signed: %s: %v\n", HostConfigFileName, err)
		return &off
	}
	return read
}

// settings with what data says, a copy, or what is wrong with data.
func parseHostConfig(data []byte, settings *searchsigner.SearchSignerSettings) (*searchsigner.SearchSignerSettings, error) {
	file := &hostConfigFile{}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(file); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("it holds more than one document")
	}
	// decoding reads a key with no value as one that isn't there, which would leave the program's caps in its place
	document := &yaml.Node{}
	if err := yaml.Unmarshal(data, document); err != nil {
		return nil, err
	}
	if key := hostConfigEmptyKey(document); key != "" {
		return nil, fmt.Errorf("%s has no value: write one, or take the key out", key)
	}
	// the asset's units in a dollar
	webSearch := settings.WebSearch
	if webSearch == nil {
		webSearch = sidecar.DefaultWebSearchSettings()
	}
	units := func(name string, usd uint64) (uint64, error) {
		if hostConfigUsdMax < usd {
			return 0, fmt.Errorf("%s is at most %d", name, hostConfigUsdMax)
		}
		return usd * 1_000_000_000 / uint64(webSearch.AssetUnitNanoUsd), nil
	}
	read := *settings
	read.Enabled = file.SigningEnabled
	if file.Engines != nil {
		read.SearchEngines = map[string]*searchsigner.SearchSignerSearchEngineSettings{}
		for name, engine := range file.Engines {
			if !slices.Contains(sidecar.WebSearchEngines, name) {
				return nil, fmt.Errorf("engines names %q, which is no search engine of this build", name)
			}
			if engine == nil || !engine.Enabled {
				continue
			}
			engineSettings := &searchsigner.SearchSignerSearchEngineSettings{DayMaxValue: settings.DayMaxValue}
			if engine.DayMaxUsd != nil {
				value, err := units(name+"'s day_max_usd", *engine.DayMaxUsd)
				if err != nil {
					return nil, err
				}
				if value == 0 {
					return nil, fmt.Errorf("%s's day_max_usd is 0: write enabled: false to close it", name)
				}
				engineSettings.DayMaxValue = value
			}
			read.SearchEngines[name] = engineSettings
		}
	}
	if file.FloatLowUsd != nil {
		value, err := units("float_low_usd", *file.FloatLowUsd)
		if err != nil {
			return nil, err
		}
		read.FloatLowAmount = value
	}
	return &read, nil
}

// The first key in node whose value is null, or "" where each has one.
func hostConfigEmptyKey(node *yaml.Node) string {
	if node.Kind == yaml.AliasNode {
		return hostConfigEmptyKey(node.Alias)
	}
	for index, child := range node.Content {
		if node.Kind == yaml.MappingNode && index%2 == 1 {
			value := child
			for value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			if value.ShortTag() == "!!null" {
				return node.Content[index-1].Value
			}
		}
		if key := hostConfigEmptyKey(child); key != "" {
			return key
		}
	}
	return ""
}
