package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// maxArchive caps a download (release archives are about 20 MB).
const maxArchive = 200 << 20

// Installer downloads a release, verifies it against the release's
// checksums.txt and puts it in place of the running binary.
type Installer struct {
	Exe    string       // the binary to replace (default: the running one)
	GOOS   string       // default runtime.GOOS
	GOARCH string       // default runtime.GOARCH
	Client *http.Client // default: 5 minute timeout
	Base   string       // default https://github.com (tests)
	Log    func(format string, args ...any)
}

func (in *Installer) logf(format string, args ...any) {
	if in.Log != nil {
		in.Log(format, args...)
	}
}

// Asset is the archive name of version tag for a platform, as the release
// pipeline names it: chewe_0.1.0_linux_amd64.tar.gz, chewe_0.1.0_windows_arm64.zip.
func Asset(tag, goos, goarch string) string {
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return "chewe_" + strings.TrimPrefix(tag, "v") + "_" + goos + "_" + goarch + ext
}

var errNotFound = errors.New("not found")

// ErrNeedsRoot means the binary's folder isn't writable by this user.
var ErrNeedsRoot = errors.New("no permission to replace the binary")

// Install puts release tag in place of the binary and returns its path.
func (in *Installer) Install(ctx context.Context, tag string) (string, error) {
	goos, goarch := cmpOr(in.GOOS, runtime.GOOS), cmpOr(in.GOARCH, runtime.GOARCH)
	exe := in.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return "", fmt.Errorf("finding the chewe binary: %w", err)
		}
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
	}
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	dir := filepath.Dir(exe)
	// Fail before downloading if we can't write there.
	probe, err := os.CreateTemp(dir, ".chewe-update-*")
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return "", fmt.Errorf("%w in %s", ErrNeedsRoot, dir)
		}
		return "", err
	}
	probe.Close()
	os.Remove(probe.Name())

	asset := Asset(tag, goos, goarch)
	base := cmpOr(in.Base, "https://github.com") + "/" + Repo + "/releases/download/" + tag + "/"
	client := in.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}

	in.logf("Downloading Chewe %s for %s/%s", tag, goos, goarch)
	sums, err := get(ctx, client, base+"checksums.txt", 1<<20)
	if errors.Is(err, errNotFound) {
		return "", fmt.Errorf("there is no release %s (see https://github.com/%s/releases)", tag, Repo)
	}
	if err != nil {
		return "", err
	}
	want := checksumFor(sums, asset)
	if want == "" {
		return "", fmt.Errorf("%s is not part of release %s (no build for %s/%s?)", asset, tag, goos, goarch)
	}
	archive, err := get(ctx, client, base+asset, maxArchive)
	if err != nil {
		return "", err
	}
	got := sha256.Sum256(archive)
	if hex.EncodeToString(got[:]) != want {
		return "", fmt.Errorf("checksum mismatch for %s: the download is corrupt or was tampered with", asset)
	}
	in.logf("Checksum verified")

	name := "chewe"
	if goos == "windows" {
		name = "chewe.exe"
	}
	bin, err := extract(archive, asset, name)
	if err != nil {
		return "", err
	}
	if err := replace(exe, bin, goos); err != nil {
		return "", err
	}
	return exe, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func get(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "chewe-update")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("downloading %s: %w", url, errNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", url, err)
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("downloading %s: larger than expected", url)
	}
	return b, nil
}

// checksumFor finds asset's sha256 in a checksums.txt ("<hex>  <name>" lines).
func checksumFor(sums []byte, asset string) string {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == asset {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

// extract returns the file called name at the top of the archive.
func extract(archive []byte, asset, name string) ([]byte, error) {
	if strings.HasSuffix(asset, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", asset, err)
		}
		for _, f := range zr.File {
			if f.Name == name {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, maxArchive))
			}
		}
		return nil, fmt.Errorf("%s has no %s", asset, name)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", asset, err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s has no %s", asset, name)
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", asset, err)
		}
		if strings.TrimPrefix(h.Name, "./") == name && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, maxArchive))
		}
	}
}

// replace swaps bin in for exe. The new file is written next to exe and
// renamed over it, so exe is never half-written. Windows can't overwrite a
// running .exe but can rename it, so the old one moves to exe.old first (and
// is cleaned up by the next update).
func replace(exe string, bin []byte, goos string) error {
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".chewe-new-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return err
	}
	if goos == "windows" {
		old := exe + ".old"
		_ = os.Remove(old) // left by an earlier update
		if err := os.Rename(exe, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("moving the old chewe aside: %w", err)
		}
		if err := os.Rename(tmpName, exe); err != nil {
			_ = os.Rename(old, exe) // put it back
			return err
		}
		_ = os.Remove(old) // works if it wasn't running
		return nil
	}
	return os.Rename(tmpName, exe)
}

// RestartService restarts the systemd service if this binary is the one it
// runs and it is running. It reports whether it did.
func RestartService(exe string) (bool, error) {
	if runtime.GOOS != "linux" || exe != "/usr/local/bin/chewe" {
		return false, nil
	}
	if _, err := os.Stat("/etc/systemd/system/chewe.service"); err != nil {
		return false, nil
	}
	if exec.Command("systemctl", "is-active", "--quiet", "chewe").Run() != nil {
		return false, nil // not running: nothing to restart
	}
	if out, err := exec.Command("systemctl", "restart", "chewe").CombinedOutput(); err != nil {
		return false, fmt.Errorf("restarting the chewe service: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
