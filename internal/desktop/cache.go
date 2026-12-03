package desktop

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// BuildStamp returns a deterministic fingerprint for the current Syre installation so
// desktop WebViews detect upgrades and local dev rebuilds (where version stays "dev").
func BuildStamp(version, exePath string) string {
	if exePath != "" {
		if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
			exePath = resolved
		}
		if st, err := os.Stat(exePath); err == nil {
			return fmt.Sprintf("%s:%d:%d", version, st.Size(), st.ModTime().UnixNano())
		}
	}
	return version
}

// CacheEpochChanged reports whether stampFile is missing or holds a different stamp.
func CacheEpochChanged(stampFile, stamp string) bool {
	b, err := os.ReadFile(stampFile)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(b)) != stamp
}

// WriteCacheEpoch atomically records stamp in stampFile.
func WriteCacheEpoch(stampFile, stamp string) error {
	if err := os.MkdirAll(filepath.Dir(stampFile), 0o700); err != nil {
		return err
	}
	tmp := stampFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(stamp+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, stampFile)
}

// webView2CacheDirs are Chromium HTTP/code/GPU/ServiceWorker cache directories inside a
// WebView2 user data folder. Removing only these before CreateCoreWebView2Environment
// guarantees fresh web assets while preserving Cookies, Local Storage, and IndexedDB.
var webView2CacheDirs = []string{
	filepath.Join("EBWebView", "Default", "Cache"),
	filepath.Join("EBWebView", "Default", "Code Cache"),
	filepath.Join("EBWebView", "Default", "GPUCache"),
	filepath.Join("EBWebView", "Default", "Service Worker"),
	filepath.Join("EBWebView", "Default", "CacheStorage"),
	filepath.Join("EBWebView", "ShaderCache"),
	filepath.Join("EBWebView", "GrShaderCache"),
	filepath.Join("EBWebView", "GraphiteDawnCache"),
}

// PurgeWebView2Cache deletes cached web assets from a WebView2 user data directory while
// keeping cookies, localStorage, and other user state intact.
func PurgeWebView2Cache(userDataDir string) error {
	var firstErr error
	for _, rel := range webView2CacheDirs {
		err := os.RemoveAll(filepath.Join(userDataDir, rel))
		if err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
