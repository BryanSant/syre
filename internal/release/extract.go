package release

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/atomicfile"
)

// maxBinary bounds one extracted binary.
const maxBinary = 512 << 20

// ExtractBinaries extracts the named files (base names, such as "syre" and "syred", or
// "syred.exe") from a release archive (.tar.gz or .zip) into dir, mode 0755. Only
// top-level regular files are taken; every name must be found.
func ExtractBinaries(archive, dir string, names ...string) error {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var err error
	if strings.HasSuffix(archive, ".zip") {
		err = extractZip(archive, dir, want)
	} else {
		err = extractTarGz(archive, dir, want)
	}
	if err != nil {
		return err
	}
	for n, found := range want {
		if !found {
			return fmt.Errorf("%s has no %s", filepath.Base(archive), n)
		}
	}
	return nil
}

// member returns the base name of an archive entry when it is top level (allowing a
// leading "./").
func member(name string) (string, bool) {
	name = strings.TrimPrefix(path.Clean(strings.ReplaceAll(name, "\\", "/")), "./")
	if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
		return "", false
	}
	return name, true
}

func writeMember(dir, name string, r io.Reader) error {
	dst := filepath.Join(dir, name)
	tmp := dst + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, maxBinary+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxBinary {
		err = errors.New(name + " is too large")
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := atomicfile.Replace(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func extractTarGz(archive, dir string, want map[string]bool) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("cannot unpack %s: %w", filepath.Base(archive), err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot unpack %s: %w", filepath.Base(archive), err)
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		name, ok := member(h.Name)
		if !ok {
			continue
		}
		if found, wanted := want[name]; !wanted || found {
			continue
		}
		if err := writeMember(dir, name, tr); err != nil {
			return err
		}
		want[name] = true
	}
}

func extractZip(archive, dir string, want map[string]bool) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return fmt.Errorf("cannot unpack %s: %w", filepath.Base(archive), err)
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if !zf.Mode().IsRegular() {
			continue
		}
		name, ok := member(zf.Name)
		if !ok {
			continue
		}
		if found, wanted := want[name]; !wanted || found {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		err = writeMember(dir, name, rc)
		rc.Close()
		if err != nil {
			return err
		}
		want[name] = true
	}
	return nil
}
