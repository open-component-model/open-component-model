package v1

import "ocm.software/open-component-model/bindings/go/runtime"

// GetType returns the configuration's runtime type.
func (c *Config) GetType() runtime.Type { return c.Type }

// SetType sets the configuration's runtime type.
func (c *Config) SetType(t runtime.Type) { c.Type = t }

// DeepCopyTyped returns a deep copy as a runtime.Typed.
func (c *Config) DeepCopyTyped() runtime.Typed {
	if c == nil {
		return nil
	}
	out := &Config{Type: c.Type}
	if c.Plugins != nil {
		out.Plugins = make([]PluginGrants, len(c.Plugins))
		for i, pg := range c.Plugins {
			cp := PluginGrants{PluginID: pg.PluginID}
			if pg.Grants != nil {
				cp.Grants = make([]Grant, len(pg.Grants))
				for j, g := range pg.Grants {
					gc := Grant{Type: g.Type}
					if g.Identity != nil {
						gc.Identity = g.Identity.Clone()
					}
					cp.Grants[j] = gc
				}
			}
			out.Plugins[i] = cp
		}
	}
	return out
}
