package attach

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 90, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func saver(t *testing.T) *Saver {
	return &Saver{Root: t.TempDir(), Now: func() time.Time { return time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC) }}
}

func TestDetect(t *testing.T) {
	png := pngBytes(t, 2, 2)
	cases := []struct {
		name, claimed string
		data          []byte
		want          string
	}{
		{"shot.png", "", png, "image/png"},
		{"misnamed.txt", "text/plain", png, "image/png"}, // content wins for images
		{"doc.pdf", "application/octet-stream", []byte("%PDF-1.7\n..."), "application/pdf"},
		{"main.go", "", []byte("package main\n"), "text/x-go"},
		{"notes", "", []byte("just some words\n"), "text/plain"},
	}
	for _, c := range cases {
		got := Detect(c.name, c.claimed, c.data)
		if c.want == "text/x-go" {
			if !strings.HasPrefix(got, "text/") {
				t.Errorf("%s: got %q, want text/*", c.name, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestIngestImageResizesAndSaves(t *testing.T) {
	s := saver(t)
	parts := s.Ingest(File{Name: "big.png", Data: pngBytes(t, 3000, 1000)})
	if len(parts) != 2 || parts[1].Kind != llm.PartImage {
		t.Fatalf("parts: %+v", parts)
	}
	img, _, err := image.DecodeConfig(bytes.NewReader(parts[1].Data))
	if err != nil {
		t.Fatal(err)
	}
	if max(img.Width, img.Height) != MaxImageSide {
		t.Fatalf("resized to %dx%d", img.Width, img.Height)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "2026-12-03", "big.png")); err != nil {
		t.Fatalf("original not saved: %v", err)
	}
	if parts[1].Path == "" {
		t.Fatal("image part has no path to rehydrate from")
	}
	if !strings.Contains(parts[0].Text, "attachments/2026-12-03/big.png") && !strings.Contains(parts[0].Text, "2026-12-03/big.png") {
		t.Fatalf("label: %s", parts[0].Text)
	}
}

func TestIngestTextInlinesAndClashesGetNumbered(t *testing.T) {
	s := saver(t)
	a := s.Ingest(File{Name: "notes.md", Data: []byte("# Plan\nship it")})
	b := s.Ingest(File{Name: "notes.md", Data: []byte("second")})
	if len(a) != 1 || !strings.Contains(a[0].Text, "<file name=\"notes.md\">") || !strings.Contains(a[0].Text, "ship it") {
		t.Fatalf("a: %+v", a)
	}
	if !strings.Contains(b[0].Text, "notes-2.md") {
		t.Fatalf("clash not renamed: %s", b[0].Text)
	}
}

func TestIngestUnknownBinaryIsSavedWithNote(t *testing.T) {
	s := saver(t)
	parts := s.Ingest(File{Name: "blob.bin", Data: []byte{0, 1, 2, 3, 0, 0, 0xff, 0xfe}})
	if len(parts) != 1 || !strings.Contains(parts[0].Text, "can't be read directly") {
		t.Fatalf("parts: %+v", parts)
	}
}

func TestIngestBrokenPDFStillYieldsDocument(t *testing.T) {
	s := saver(t)
	parts := s.Ingest(File{Name: "x.pdf", Data: []byte("%PDF-1.4 not really a pdf")})
	if len(parts) != 2 || parts[1].Kind != llm.PartDocument || len(parts[1].Data) == 0 {
		t.Fatalf("parts: %+v", parts)
	}
	if !strings.Contains(llm.DocumentText(parts[1]), "no text could be extracted") {
		t.Fatalf("doc text: %q", llm.DocumentText(parts[1]))
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"../../etc/passwd": "passwd",
		`C:\x\report.pdf`:  "report.pdf",
		"":                 "file",
	} {
		if got := cleanName(in); got != want {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHydrateRoundTrip(t *testing.T) {
	s := saver(t)
	parts := s.Ingest(File{Name: "p.png", Data: pngBytes(t, 4, 4)})
	m := llm.Message{Role: llm.RoleUser, Parts: parts}
	stored := m.Dehydrated()
	if len(stored.Parts[1].Data) != 0 {
		t.Fatal("dehydrated message still carries bytes")
	}
	stored.Hydrate()
	if !bytes.Equal(stored.Parts[1].Data, parts[1].Data) {
		t.Fatal("hydrate did not restore the image")
	}
}
