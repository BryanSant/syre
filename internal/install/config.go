package install

import (
	"fmt"

	"github.com/pelletier/go-toml/v2"

	"github.com/BryanSant/syre/internal/config"
)

const configHeader = "# syred worker config written by `syred install`.\n" +
	"# It can hold agent account settings: keep it readable only by you.\n"

// MarshalWorkerConfig renders cfg as TOML with only the fields that were set. Unset
// fields are left out (not written as zero values) so `syred run` still applies its
// defaults to them, e.g. the hostname as the worker name.
func MarshalWorkerConfig(cfg config.WorkerConfig) ([]byte, error) {
	out, err := toml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return append([]byte(configHeader), out...), nil
}

// ParseWorkerConfig parses a persisted config without applying defaults.
func ParseWorkerConfig(data []byte) (config.WorkerConfig, error) {
	var cfg config.WorkerConfig
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse worker config: %w", err)
	}
	return cfg, nil
}
