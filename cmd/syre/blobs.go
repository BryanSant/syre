package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/secrets"
)

// blobSecretKeys are the [blobs] keys of hub.toml that hold a sealed credential.
var blobSecretKeys = []string{"secret_access_key", "session_token", "service_account"}

func newBlobsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "blobs",
		Short: "The hub's blob store (docs/design/blobs.md)",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newBlobsSealCmd())
	return cmd
}

func newBlobsSealCmd() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "seal <" + strings.Join(blobSecretKeys, "|") + ">",
		Short: "Seal a blob store credential for hub.toml [blobs]",
		Long: "Read a credential of the hub's blob store on standard input (an s3 backend's secret\n" +
			"access key or session token, a gcs backend's service account JSON key) and print it\n" +
			"sealed with this home's secret key, bound to the [blobs] key it goes in. Paste the\n" +
			"line into hub.toml:\n\n" +
			"  syre blobs seal secret_access_key < key.txt\n" +
			"  [blobs]\n  secret_access_key = \"enc:v2:…\"\n\n" +
			"Only a hub with the same secret key opens it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key := args[0]
			if !slices.Contains(blobSecretKeys, key) {
				return fmt.Errorf("%q is not a sealed [blobs] key (%s)", key, strings.Join(blobSecretKeys, ", "))
			}
			note := func(string) {}
			configPath = absPath(configPath, "--config", note)
			if configPath == "" {
				configPath = defaultHubConfig()
			}
			cfg, err := loadServeConfig(configPath)
			if err != nil {
				return err
			}
			absServePaths(&cfg, note)
			if cfg.DBPath == "" {
				return errNoHome
			}
			keyFile := cfg.SecretKeyFile
			if keyFile == "" {
				keyFile = filepath.Join(filepath.Dir(cfg.DBPath), controller.SecretKeyFileName)
			}
			box, err := secrets.Load(keyFile)
			if err != nil {
				return err
			}
			value, err := readSecret(cmd.InOrStdin())
			if err != nil {
				return err
			}
			sealed, err := box.Seal(secrets.BlobStore(key), value)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s = %q\n", key, sealed)
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "The hub's TOML config (default hub.toml in the Syre home, when it exists)")
	return cmd
}

// readSecret reads a secret from r: all of it, without its last line break.
func readSecret(r io.Reader) (string, error) {
	b, err := io.ReadAll(bufio.NewReader(io.LimitReader(r, 64<<10)))
	if err != nil {
		return "", err
	}
	v := strings.TrimRight(string(b), "\r\n")
	if strings.TrimSpace(v) == "" {
		return "", errors.New("nothing to seal: pass the value on standard input")
	}
	return v, nil
}
