// Package v1 defines the plugin.privileges.config.ocm.software configuration
// type: the per-user, user-authored record of which privileges are granted to
// which plugins. It is deliberately in OCM configuration (not plugin
// registration state), per ADR 0036, so a grant is a per-user trust decision
// that layers via --config and is inspectable with `ocm get config`.
package v1

import (
	"fmt"

	generic "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Version is the current version of the plugin-privileges configuration.
const Version = "v1"

// ConfigType is the type identifier for plugin-privileges configurations.
const ConfigType = "plugin.privileges.config.ocm.software"

var scheme = runtime.NewScheme()

func init() {
	scheme.MustRegisterWithAlias(&Config{},
		runtime.NewVersionedType(ConfigType, Version),
		runtime.NewUnversionedType(ConfigType),
	)
}

// Grant is one privilege granted to a plugin. Type is the privilege type (for
// example "fs:temp", "OutboundConnection", "ocm:use-credential"), following the
// codebase's "type" convention. Identity optionally scopes a with-resource
// privilege; it is a runtime.Identity, deserialized and validated by the runtime
// identity machinery. An absent Identity means the broad grant (matches any
// resource of that privilege type). Identity is ignored for fs:temp (no
// resource).
type Grant struct {
	Type     string           `json:"type"`
	Identity runtime.Identity `json:"identity,omitempty"`
}

// PluginGrants records the grants a user has made to one plugin, identified by
// its plugin ID.
type PluginGrants struct {
	// PluginID identifies the plugin these grants apply to.
	PluginID string `json:"pluginID"`
	// Grants is the set of privileges granted to the plugin.
	Grants []Grant `json:"grants"`
}

// Config is the top-level plugin-privileges configuration: a mapping from plugin
// identity to the set of granted privileges.
type Config struct {
	Type runtime.Type `json:"type"`
	// Plugins is the per-plugin grant list.
	Plugins []PluginGrants `json:"plugins,omitempty"`
}

// GrantsFor returns the grants recorded for the given plugin ID (nil if none).
func (c *Config) GrantsFor(pluginID string) []Grant {
	if c == nil {
		return nil
	}
	for _, pg := range c.Plugins {
		if pg.PluginID == pluginID {
			return pg.Grants
		}
	}
	return nil
}

// LookupConfig extracts and merges the plugin-privileges configuration from a
// central generic configuration. It returns an empty (non-nil) Config when none
// is present.
func LookupConfig(cfg *generic.Config) (*Config, error) {
	if cfg == nil {
		return &Config{}, nil
	}
	filtered, err := generic.Filter(cfg, &generic.FilterOptions{
		ConfigTypes: []runtime.Type{
			runtime.NewVersionedType(ConfigType, Version),
			runtime.NewUnversionedType(ConfigType),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to filter plugin-privileges config: %w", err)
	}
	cfgs := make([]*Config, 0, len(filtered.Configurations))
	for _, entry := range filtered.Configurations {
		var config Config
		if err := scheme.Convert(entry, &config); err != nil {
			return nil, fmt.Errorf("failed to decode plugin-privileges config: %w", err)
		}
		cfgs = append(cfgs, &config)
	}
	merged := Merge(cfgs...)
	if merged == nil {
		merged = &Config{}
	}
	return merged, nil
}

// Merge unions the per-plugin grants of the provided configs. Grants are
// allow-only and additive, so merging is a union; a later config's grants for a
// plugin are appended to earlier ones.
func Merge(configs ...*Config) *Config {
	if len(configs) == 0 {
		return nil
	}
	merged := new(Config)
	_, _ = scheme.DefaultType(merged)
	byID := map[string]int{}
	for _, config := range configs {
		for _, pg := range config.Plugins {
			if idx, ok := byID[pg.PluginID]; ok {
				merged.Plugins[idx].Grants = append(merged.Plugins[idx].Grants, pg.Grants...)
				continue
			}
			byID[pg.PluginID] = len(merged.Plugins)
			merged.Plugins = append(merged.Plugins, PluginGrants{
				PluginID: pg.PluginID,
				Grants:   append([]Grant(nil), pg.Grants...),
			})
		}
	}
	return merged
}
