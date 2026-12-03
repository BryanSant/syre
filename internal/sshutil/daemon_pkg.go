package sshutil

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/release"
)

// SyredSourceEnv controls where the hub looks for cross-platform syred binaries during
// SSH bootstrap. Setting SYRE_SYRED_SOURCE=remote skips local cross-compiled binaries
// (next to syre, dist/, bin/) so the hub exercises the syre.dev / SYRE_DOWNLOAD_URL
// download path even in a local dev tree.
const SyredSourceEnv = "SYRE_SYRED_SOURCE"

func forceRemoteSyred() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(SyredSourceEnv)), "remote")
}

// parseSyredVersion extracts the normalized version from `syred --version` output
// (e.g. "syred version 0.6.0\n" -> "0.6.0"). Returns "" if unparseable.
func parseSyredVersion(out string) string {
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "syred version "); ok {
			if v := release.Normalize(rest); v != "" {
				return v
			}
		}
	}
	return ""
}

// AcquireDaemonBinary returns the local path of a ready-to-transfer syred binary for
// rOS/rArch and a cleanup function for any temporary extracted files.
func AcquireDaemonBinary(
	ctx context.Context,
	target, rOS, rArch string,
	opts BootstrapOptions,
	notify func(stage, label, detail string),
) (binPath string, cleanup func(), err error) {
	if notify == nil {
		notify = func(string, string, string) {}
	}
	return acquireDaemonBinary(ctx, target, rOS, rArch, opts, notify)
}

// acquireDaemonBinary returns the local path of a ready-to-transfer syred binary for
// rOS/rArch and a cleanup function for any temporary extracted files.
//
// Resolution order:
//  1. Local binary (next to syre, dist/, bin/) unless SYRE_SYRED_SOURCE=remote.
//  2. Cached compressed release archive under opts.CacheDir/<version>/.
//  3. Signed release archive downloaded from https://syre.dev (or SYRE_DOWNLOAD_URL),
//     stored compressed in opts.CacheDir/<version>/ and extracted on the hub into a
//     temporary directory so the target needs no tar/gzip/unzip tools.
//
// Returned errors are written for end users; diagnostic details go to opts.Logger at Debug.
func acquireDaemonBinary(
	ctx context.Context,
	target, rOS, rArch string,
	opts BootstrapOptions,
	notify func(stage, label, detail string),
) (binPath string, cleanup func(), err error) {
	noop := func() {}
	debug := func(msg string, args ...any) {
		if opts.Logger != nil {
			opts.Logger.Debug(msg, args...)
		}
	}

	if !forceRemoteSyred() {
		if local := FindSyred(rOS, rArch); local != "" {
			debug("using local syred binary for ssh bootstrap", "target", target, "os", rOS, "arch", rArch, "path", local)
			return local, noop, nil
		}
	}

	plat := release.Platform{OS: rOS, Arch: rArch}
	if !plat.Supported() {
		return "", noop, fmt.Errorf(
			"No Syre Daemon package is available for %s (%s/%s). Syre supports Linux, macOS, and Windows on 64-bit x86 and ARM.",
			target, rOS, rArch,
		)
	}

	client := opts.ReleaseClient
	if client == nil {
		client = release.NewClient("syre-hub")
	}

	ver := ""
	if release.Updatable(opts.HubVersion) {
		ver = release.Normalize(opts.HubVersion)
	} else {
		notify("installing_daemon", "Downloading daemon", fmt.Sprintf("Checking syre.dev for Syre Daemon (%s/%s)", rOS, rArch))
		ptr, perr := client.Latest(ctx)
		if perr != nil {
			debug("fetch latest release pointer failed", "target", target, "os", rOS, "arch", rArch, "err", perr)
			return "", noop, downloadFailedErr(target, rOS, rArch)
		}
		ver = ptr.Version
	}

	cacheBase := strings.TrimSpace(opts.CacheDir)
	ephemeralCache := ""
	if cacheBase == "" {
		dir, terr := os.MkdirTemp("", "syre-release-cache-*")
		if terr != nil {
			debug("create temp release cache dir failed", "err", terr)
			return "", noop, downloadFailedErr(target, rOS, rArch)
		}
		ephemeralCache = dir
		cacheBase = dir
	}
	cleanupCache := func() {
		if ephemeralCache != "" {
			_ = os.RemoveAll(ephemeralCache)
		}
	}

	verDir := filepath.Join(cacheBase, ver)
	archivePath, aerr := ensureReleaseArchive(ctx, client, ver, plat, verDir, target, notify, opts.Logger)
	if aerr != nil {
		cleanupCache()
		return "", noop, aerr
	}

	tmpDir, terr := os.MkdirTemp("", "syre-daemon-*")
	if terr != nil {
		cleanupCache()
		debug("create temp extract dir failed", "err", terr)
		return "", noop, downloadFailedErr(target, rOS, rArch)
	}
	exeName := release.ExeName("syred", plat)
	if eerr := release.ExtractBinaries(archivePath, tmpDir, exeName); eerr != nil {
		_ = os.RemoveAll(tmpDir)
		cleanupCache()
		debug("extract syred from release archive failed", "archive", archivePath, "err", eerr)
		return "", noop, downloadFailedErr(target, rOS, rArch)
	}

	return filepath.Join(tmpDir, exeName), func() {
		_ = os.RemoveAll(tmpDir)
		cleanupCache()
	}, nil
}

// ensureReleaseArchive returns the path to a verified compressed release archive for
// (ver, plat) inside verDir, reusing a cached copy if its SHA-256 matches the signed
// SHA256SUMS on disk, or downloading it from client otherwise.
func ensureReleaseArchive(
	ctx context.Context,
	client *release.Client,
	ver string,
	plat release.Platform,
	verDir, target string,
	notify func(stage, label, detail string),
	logger *slog.Logger,
) (string, error) {
	debug := func(msg string, args ...any) {
		if logger != nil {
			logger.Debug(msg, args...)
		}
	}

	// Fast path: verified cached SHA256SUMS + verified cached archive on disk.
	if p := cachedArchivePath(client, ver, plat, verDir); p != "" {
		debug("reusing cached syred release archive", "version", ver, "platform", plat.String(), "path", p)
		return p, nil
	}

	notify("installing_daemon", "Downloading daemon", fmt.Sprintf("Downloading Syre Daemon %s for %s/%s from syre.dev", ver, plat.OS, plat.Arch))

	signed, err := client.Sums(ctx, ver)
	if err != nil {
		debug("download SHA256SUMS failed", "version", ver, "err", err)
		return "", downloadFailedErr(target, plat.OS, plat.Arch)
	}

	archiveName, wantHash, ok := pickArchive(signed.Sums, ver, plat)
	if !ok {
		debug("release has no matching archive", "version", ver, "platform", plat.String())
		return "", fmt.Errorf(
			"No Syre Daemon package is available for %s (%s/%s) in Syre %s.",
			target, plat.OS, plat.Arch, ver,
		)
	}

	archivePath := filepath.Join(verDir, archiveName)
	if got, herr := release.FileSHA256(archivePath); herr == nil && strings.EqualFold(got, wantHash) {
		writeCachedSums(verDir, signed)
		return archivePath, nil
	}

	if err := client.Download(ctx, ver, archiveName, wantHash, archivePath, nil); err != nil {
		debug("download release archive failed", "version", ver, "archive", archiveName, "err", err)
		return "", downloadFailedErr(target, plat.OS, plat.Arch)
	}
	writeCachedSums(verDir, signed)
	return archivePath, nil
}

// pickArchive prefers the slim syred-only archive when present in sums, falling back to
// the combined syre archive (so older releases on syre.dev work seamlessly).
func pickArchive(sums release.Sums, ver string, plat release.Platform) (name, hash string, ok bool) {
	for _, candidate := range []string{
		release.SyredArchiveName(ver, plat),
		release.ArchiveName(ver, plat),
	} {
		if h, exists := sums[candidate]; exists {
			return candidate, h, true
		}
	}
	return "", "", false
}

func cachedArchivePath(client *release.Client, ver string, plat release.Platform, verDir string) string {
	raw, err := os.ReadFile(filepath.Join(verDir, "SHA256SUMS"))
	if err != nil {
		return ""
	}
	sig, err := os.ReadFile(filepath.Join(verDir, "SHA256SUMS.sig"))
	if err != nil {
		return ""
	}
	sums, err := client.VerifySums(raw, string(sig))
	if err != nil {
		return ""
	}
	for _, candidate := range []string{
		release.SyredArchiveName(ver, plat),
		release.ArchiveName(ver, plat),
	} {
		want, exists := sums[candidate]
		if !exists {
			continue
		}
		p := filepath.Join(verDir, candidate)
		if got, herr := release.FileSHA256(p); herr == nil && strings.EqualFold(got, want) {
			return p
		}
	}
	return ""
}

func writeCachedSums(verDir string, signed release.Signed) {
	if err := os.MkdirAll(verDir, 0o755); err != nil {
		return
	}
	writeFileAtomic(filepath.Join(verDir, "SHA256SUMS"), signed.Raw)
	writeFileAtomic(filepath.Join(verDir, "SHA256SUMS.sig"), []byte(signed.Sig+"\n"))
}

func writeFileAtomic(dst string, data []byte) {
	tmp := dst + ".part"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
	}
}

func downloadFailedErr(target, rOS, rArch string) error {
	return fmt.Errorf(
		"Could not download the Syre Daemon for %s (%s/%s) from syre.dev. Check your internet connection and try again, or install Syre directly on %s.",
		target, rOS, rArch, target,
	)
}
