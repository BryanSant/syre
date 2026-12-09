package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/BryanSant/syre/internal/backup"
	"github.com/BryanSant/syre/internal/config"
	"github.com/BryanSant/syre/internal/controller"
	"github.com/BryanSant/syre/internal/githost/githostssh"
	"github.com/BryanSant/syre/internal/secrets"
	"github.com/BryanSant/syre/internal/transfer/broker"
)

// The hub's backup and restore (docs/design/githost.md, "Backup"): `syre backup` writes a
// consistent snapshot of the hub of this Syre home, whether it runs or not; `syre
// restore` puts one into an empty Syre home.

// hubLayout is where the hub configured by cfg keeps what a backup holds; configFile is
// its hub.toml ("" for none).
func hubLayout(cfg config.ControllerConfig, configFile string) backup.Layout {
	dir := filepath.Dir(cfg.DBPath)
	secretKey := cfg.SecretKeyFile
	if secretKey == "" {
		secretKey = filepath.Join(dir, controller.SecretKeyFileName)
	}
	hubKey := filepath.Join(dir, controller.HubKeyFileName)
	gitKey := filepath.Join(dir, githostssh.HostKeyFileName)
	// A bucket keeps its blobs itself: the backup lists none.
	blobsDir := cfg.Blobs.Dir
	if cfg.Blobs.Kind() != config.BlobBackendDisk {
		blobsDir = ""
	}
	return backup.Layout{
		DBPath: cfg.DBPath, Config: configFile, GitDir: cfg.Git.Dir, BlobsDir: blobsDir,
		Files: map[backup.Role]string{
			backup.RoleTokens:     resolveTokensFile(cfg),
			backup.RoleSecretKey:  secretKey,
			backup.RoleGrantKey:   filepath.Join(dir, broker.GrantKeyFileName),
			backup.RoleHubSSHKey:  hubKey,
			backup.RoleHubSSHPub:  hubKey + ".pub",
			backup.RoleGitHostKey: gitKey,
			backup.RoleGitHostPub: gitKey + ".pub",
		},
	}
}

func newBackupCmd() *cobra.Command {
	var configPath, out string
	var withBlobs bool
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Write a backup of this home's hub: its database, hosted repos, configuration and keys",
		Long: "Write a backup of the hub of this Syre home into one archive, syre-backup-<time>.tar.gz\n" +
			"(mode 0600): a consistent snapshot of the database (taken while the hub runs), a git\n" +
			"bundle of every repo the hub hosts, hub.toml, and the keys a restored hub needs. The\n" +
			"blob store is listed; --blobs includes its blobs (pipeline artifacts).\n\n" +
			"The archive holds the hub's secret key, its recovery key and its SSH keys: keep it as\n" +
			"you keep those. `syre restore <archive>` puts it into an empty Syre home.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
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
			if out == "" {
				if out, err = os.Getwd(); err != nil {
					return err
				}
			}
			out = absPath(out, "--out", note)
			var notes []string
			if os.Getenv(secrets.KeyEnv) != "" {
				notes = append(notes, "the secret key came from $"+secrets.KeyEnv+": it is not in this backup; restore with the same value")
			}
			if k := cfg.Blobs.Kind(); k != config.BlobBackendDisk {
				notes = append(notes, fmt.Sprintf("the blobs are in the %s bucket %s, which keeps them: the backup holds none", k, cfg.Blobs.Bucket))
			}
			path, m, err := backup.Create(cmd.Context(), hubLayout(cfg, configPath), backup.Options{OutDir: out, Blobs: withBlobs, Version: version, Notes: notes})
			if err != nil {
				return err
			}
			writeBackupSummary(cmd.OutOrStdout(), path, m)
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "The hub's TOML config (default hub.toml in the Syre home, when it exists)")
	cmd.Flags().StringVar(&out, "out", "", "Directory to write the archive into (default the current directory)")
	cmd.Flags().BoolVar(&withBlobs, "blobs", false, "Include the blob store's blobs (pipeline artifacts), not only their list")
	return cmd
}

func writeBackupSummary(w io.Writer, path string, m backup.Manifest) {
	var size int64
	if fi, err := os.Stat(path); err == nil {
		size = fi.Size()
	}
	fmt.Fprintf(w, "Backup written: %s (%d bytes)\n", path, size)
	fmt.Fprintf(w, "  %d hosted repos, %d files", len(m.Repos), len(m.Files))
	if m.Blobs.Included {
		fmt.Fprintf(w, ", %d blobs included (%d bytes)\n", m.Blobs.Count, m.Blobs.Bytes)
	} else {
		fmt.Fprintf(w, ", %d blobs listed (%d bytes; --blobs includes them)\n", m.Blobs.Count, m.Blobs.Bytes)
	}
	for _, n := range m.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
	fmt.Fprintln(w, "It holds the hub's secret key and credentials: keep it as you keep them.")
}

func newRestoreCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "restore <archive>",
		Short: "Restore a hub from a `syre backup` archive into an empty Syre home",
		Long: "Restore a hub from an archive `syre backup` wrote into this Syre home (--home), which\n" +
			"must be empty: its database, hub.toml, keys, every hosted repo (from its bundle, with\n" +
			"the refs it had) and, when the archive includes them, the blobs. The archive's\n" +
			"checksums are checked first. Then start the hub (`syre serve`, or `syre setup`).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			home, err := configDir()
			if err != nil {
				return errNoHome
			}
			archive, err := filepath.Abs(args[0])
			if err != nil {
				return err
			}
			if err := restoreHub(cmd.Context(), home, archive); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Restored %s into %s. Start the hub with `syre serve` (or `syre setup`).\n", filepath.Base(archive), home)
			return nil
		},
	}
	return cmd
}

// restoreHub restores archive into the empty Syre home.
func restoreHub(ctx context.Context, home, archive string) error {
	if err := backup.EmptyHome(home); err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(home, ".syre-restore-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }() // everything is in its place by then (or the restore failed)
	m, err := backup.Extract(ctx, archive, stage)
	if err != nil {
		return err
	}
	// The backup's hub.toml decides where things go; its relative paths are the home's.
	configFile, staged := "", m.ExtractedConfig(stage)
	if staged != "" {
		configFile = setupHubConfig(home)
	}
	cfg, err := loadServeConfigIn(staged, home)
	if err != nil {
		return fmt.Errorf("the backup's hub.toml: %w", err)
	}
	absServePaths(&cfg, func(string) {})
	if cfg.DBPath == "" {
		return errNoHome
	}
	if err := backup.Place(ctx, m, stage, hubLayout(cfg, configFile)); err != nil {
		if errors.Is(err, backup.ErrNotEmpty) {
			return err
		}
		return fmt.Errorf("%w (remove what the restore wrote into %s before trying again)", err, home)
	}
	for _, n := range m.Notes {
		fmt.Fprintf(os.Stderr, "syre: note from the backup: %s\n", n)
	}
	return nil
}
