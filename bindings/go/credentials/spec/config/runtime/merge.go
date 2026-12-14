package runtime

import "slices"

// Merge merges the provided configs into a single config.
//
// Consumers are prepended: the consumers of a later config come before the consumers of
// an earlier config, and the order inside one config is kept. Credential lookup uses the
// first matching consumer, so a config that loads later overrides an earlier one.
// Repositories keep the order of the configs.
func Merge(configs ...*Config) *Config {
	if len(configs) == 0 {
		return nil
	}

	merged := new(Config)
	merged.Type = configs[0].Type
	merged.Repositories = make([]RepositoryConfigEntry, 0)
	merged.Consumers = make([]Consumer, 0)

	for _, config := range configs {
		merged.Repositories = append(merged.Repositories, config.Repositories...)
	}
	for _, config := range slices.Backward(configs) {
		merged.Consumers = append(merged.Consumers, config.Consumers...)
	}

	return merged
}
