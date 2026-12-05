package controller

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/secrets"
)

// SecretKeyFileName is the default master-key file, created next to the database.
const SecretKeyFileName = "syre-secret.key"

// secretKeyFile resolves where the master key lives: cfg.SecretKeyFile, else next to
// the database. It returns "" when there is no on-disk database (tests, in-memory
// stores), in which case an ephemeral key is used.
func secretKeyFile(cfg config.ControllerConfig) string {
	if cfg.SecretKeyFile != "" {
		return cfg.SecretKeyFile
	}
	if cfg.DBPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(cfg.DBPath), SecretKeyFileName)
}

// loadSecretBox loads (or creates) the master key. A key that is configured but cannot
// be loaded (unreadable, readable by other users, not a valid key, a bad
// $SYRE_SECRET_KEY) stops the hub: carrying on with another key would leave every stored
// secret unreadable and seal new ones under a key lost at the next restart. Only a
// controller with no on-disk database (and no key file configured) uses a random
// in-memory key; its secrets live only as long as its store does anyway.
func loadSecretBox(cfg config.ControllerConfig) (*secrets.Box, error) {
	path := secretKeyFile(cfg)
	if path != "" || os.Getenv(secrets.KeyEnv) != "" {
		box, err := secrets.Load(path)
		if err != nil {
			return nil, fmt.Errorf("load the secret key: %w", err)
		}
		return box, nil
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails (crypto/rand panics instead)
	return secrets.New(key)
}
