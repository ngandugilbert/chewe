package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func tarGz(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func zipOf(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	return buf.Bytes()
}

// fakeRelease serves tag's assets and a checksums.txt listing them (sums
// overrides an asset's listed checksum).
func fakeRelease(t *testing.T, tag string, assets map[string][]byte, sums map[string]string) *httptest.Server {
	var list strings.Builder
	for name, b := range assets {
		sum := sha256.Sum256(b)
		s := hex.EncodeToString(sum[:])
		if o, ok := sums[name]; ok {
			s = o
		}
		list.WriteString(s + "  " + name + "\n")
	}
	prefix := "/" + Repo + "/releases/download/" + tag + "/"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutPrefix(r.URL.Path, prefix)
		switch {
		case !ok:
			http.NotFound(w, r)
		case name == "checksums.txt":
			_, _ = w.Write([]byte(list.String()))
		case assets[name] != nil:
			_, _ = w.Write(assets[name])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAsset(t *testing.T) {
	if a := Asset("v0.1.0-rc.3", "linux", "arm64"); a != "chewe_0.1.0-rc.3_linux_arm64.tar.gz" {
		t.Error(a)
	}
	if a := Asset("0.2.0", "windows", "amd64"); a != "chewe_0.2.0_windows_amd64.zip" {
		t.Error(a)
	}
}

func TestInstallReplacesTheBinary(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			name, archive := "chewe", tarGz(t, map[string]string{"README.md": "docs", "chewe": "NEW BINARY"})
			if goos == "windows" {
				name, archive = "chewe.exe", zipOf(t, map[string]string{"README.md": "docs", "chewe.exe": "NEW BINARY"})
			}
			srv := fakeRelease(t, "v0.2.0", map[string][]byte{Asset("v0.2.0", goos, "amd64"): archive}, nil)
			exe := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(exe, []byte("OLD BINARY"), 0o755); err != nil {
				t.Fatal(err)
			}
			var log []string
			in := &Installer{Exe: exe, GOOS: goos, GOARCH: "amd64", Base: srv.URL,
				Log: func(f string, a ...any) { log = append(log, f) }}
			got, err := in.Install(context.Background(), "0.2.0") // the v is optional
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(exe); got != exe || string(b) != "NEW BINARY" {
				t.Fatalf("installed %q at %s", b, got)
			}
			if runtime.GOOS != "windows" {
				if fi, _ := os.Stat(exe); fi.Mode().Perm()&0o111 == 0 {
					t.Errorf("not executable: %v", fi.Mode())
				}
			}
			// Nothing left behind: no temp files, and the .old copy is
			// removed when the old binary wasn't running.
			entries, _ := os.ReadDir(filepath.Dir(exe))
			if len(entries) != 1 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("leftovers: %v", names)
			}
			if !strings.Contains(strings.Join(log, "|"), "Checksum verified") {
				t.Errorf("log: %v", log)
			}
		})
	}
}

func TestInstallRefusesABadChecksum(t *testing.T) {
	asset := Asset("v0.2.0", "linux", "amd64")
	srv := fakeRelease(t, "v0.2.0", map[string][]byte{asset: tarGz(t, map[string]string{"chewe": "EVIL"})},
		map[string]string{asset: strings.Repeat("0", 64)})
	exe := filepath.Join(t.TempDir(), "chewe")
	_ = os.WriteFile(exe, []byte("OLD"), 0o755)
	_, err := (&Installer{Exe: exe, GOOS: "linux", GOARCH: "amd64", Base: srv.URL}).Install(context.Background(), "v0.2.0")
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("got %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "OLD" {
		t.Fatal("binary replaced despite a bad checksum")
	}
}

func TestInstallErrors(t *testing.T) {
	asset := Asset("v0.2.0", "linux", "amd64")
	srv := fakeRelease(t, "v0.2.0", map[string][]byte{asset: tarGz(t, map[string]string{"README.md": "no binary"})}, nil)
	exe := filepath.Join(t.TempDir(), "chewe")
	_ = os.WriteFile(exe, []byte("OLD"), 0o755)
	for _, c := range []struct {
		goarch, tag, want string
	}{
		{"riscv64", "v0.2.0", "not part of release v0.2.0"}, // no build for this platform
		{"amd64", "v0.9.9", "there is no release v0.9.9"},   // no such release
		{"amd64", "v0.2.0", "has no chewe"},                 // broken archive
	} {
		_, err := (&Installer{Exe: exe, GOOS: "linux", GOARCH: c.goarch, Base: srv.URL}).Install(context.Background(), c.tag)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: got %v, want %q", c.goarch, c.tag, err, c.want)
		}
	}
	if b, _ := os.ReadFile(exe); string(b) != "OLD" {
		t.Fatal("binary changed after a failed update")
	}
}

func TestInstallNeedsWriteAccess(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "chewe")
	_ = os.WriteFile(exe, []byte("OLD"), 0o755)
	_ = os.Chmod(dir, 0o555)
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	_, err := (&Installer{Exe: exe, GOOS: "linux", GOARCH: "amd64", Base: "http://127.0.0.1:1"}).Install(context.Background(), "v0.2.0")
	if !errors.Is(err, ErrNeedsRoot) {
		t.Fatalf("got %v", err)
	}
}

func TestChecksumFor(t *testing.T) {
	sums := []byte("aa  chewe_1_linux_amd64.tar.gz\nBB *chewe_1_windows_amd64.zip\n\nbad line\n")
	if checksumFor(sums, "chewe_1_linux_amd64.tar.gz") != "aa" || checksumFor(sums, "chewe_1_windows_amd64.zip") != "bb" ||
		checksumFor(sums, "chewe_1_darwin_amd64.tar.gz") != "" {
		t.Fatal("wrong checksum lookup")
	}
}
