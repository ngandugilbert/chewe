// Package attach turns files people send into something a model can use.
//
// Every file is saved under the workspace (so the agent can refer to it
// later), then converted by type:
//
//	images      resized to at most MaxImageSide pixels, sent as images
//	PDFs        sent as documents, with their text extracted for models
//	            that can't read PDFs natively
//	text/code   inlined as text
//	other       described in a short note (name, type, size, saved path)
package attach

import (
	"bytes"
	"fmt"
	"image"
	_ "image/gif" // decode GIF
	"image/jpeg"
	"image/png"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ledongthuc/pdf"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // decode WebP

	"github.com/chewe-ai/chewe/internal/llm"
)

// Limits.
const (
	MaxFileBytes  = 25 << 20  // largest file accepted at all
	MaxImageBytes = 5 << 20   // providers' per-image limit
	MaxImageSide  = 1568      // longest side models use without downscaling
	MaxPDFBytes   = 24 << 20  // native PDF limit (base64 must fit request limits)
	MaxTextChars  = 120_000   // inline text cap
	MaxPDFText    = 120_000   // extracted PDF text cap
	maxPDFPages   = 300       // don't extract beyond this many pages
	textSniffSize = 512 << 10 // how much of a file decides "is this text"
)

// Saver stores attachments under a directory (normally <workspace>/attachments).
type Saver struct {
	Root string // absolute directory
	Now  func() time.Time
}

// File is an incoming attachment.
type File struct {
	Name      string
	MediaType string // as reported by the sender; may be empty or generic
	Data      []byte
}

// Ingest saves f and returns the parts that represent it in a message.
// It never fails outright: problems become a note the model can relay.
func (s *Saver) Ingest(f File) []llm.Part {
	name := cleanName(f.Name)
	if len(f.Data) > MaxFileBytes {
		return []llm.Part{llm.Text(fmt.Sprintf("[attachment %s (%s) was too large to receive; the limit is %s]", name, Size(int64(len(f.Data))), Size(MaxFileBytes)))}
	}
	mt := Detect(name, f.MediaType, f.Data)
	path, rel, err := s.save(name, f.Data)
	if err != nil {
		return []llm.Part{llm.Text(fmt.Sprintf("[attachment %s could not be saved: %v]", name, err))}
	}
	label := fmt.Sprintf("[attachment: %s — %s, %s — saved in the workspace as %s]", name, mt, Size(int64(len(f.Data))), rel)

	switch {
	case isImage(mt):
		data, outType, err := fitImage(f.Data, mt)
		if err != nil {
			return []llm.Part{llm.Text(label + "\n[the image could not be read: " + err.Error() + "]")}
		}
		if !bytes.Equal(data, f.Data) {
			// Keep the original on disk; send the resized copy next to it.
			resized := strings.TrimSuffix(path, filepath.Ext(path)) + ".resized" + extFor(outType)
			if err := os.WriteFile(resized, data, 0o600); err == nil {
				path = resized
			}
		}
		return []llm.Part{llm.Text(label), {Kind: llm.PartImage, MediaType: outType, Data: data, Path: path, Name: name}}

	case mt == "application/pdf":
		text, pages := pdfText(f.Data)
		p := llm.Part{Kind: llm.PartDocument, MediaType: mt, Data: f.Data, Path: path, Name: name, Text: text}
		if len(f.Data) > MaxPDFBytes {
			p.Data, p.Path = nil, "" // too big to send natively: text only
		}
		if pages > 0 {
			label = strings.TrimSuffix(label, "]") + fmt.Sprintf(", %d pages]", pages)
		}
		return []llm.Part{llm.Text(label), p}

	case isText(mt, f.Data):
		text := strings.ToValidUTF8(string(f.Data), "�")
		note := ""
		if utf8.RuneCountInString(text) > MaxTextChars {
			text = string([]rune(text)[:MaxTextChars])
			note = fmt.Sprintf("\n[truncated: showing the first %d characters; the full file is in the workspace]", MaxTextChars)
		}
		return []llm.Part{llm.Text(fmt.Sprintf("%s\n<file name=%q>\n%s\n</file>%s", label, name, text, note))}
	}
	return []llm.Part{llm.Text(label + "\n[this file type can't be read directly; it is saved in the workspace]")}
}

// Detect picks the most specific media type from the name, the sender's
// claim and the content.
func Detect(name, claimed string, data []byte) string {
	claimed = strings.ToLower(strings.TrimSpace(strings.Split(claimed, ";")[0]))
	sniffed := http.DetectContentType(data)
	sniffed = strings.Split(sniffed, ";")[0]
	byExt := ""
	if ext := strings.ToLower(filepath.Ext(name)); ext != "" {
		if t, ok := textExts[ext]; ok {
			byExt = t
		} else {
			byExt = strings.Split(mime.TypeByExtension(ext), ";")[0]
		}
	}
	// Content wins for images and PDFs (names and headers lie).
	if strings.HasPrefix(sniffed, "image/") || sniffed == "application/pdf" {
		return sniffed
	}
	for _, t := range []string{byExt, claimed} {
		if t != "" && t != "application/octet-stream" {
			return t
		}
	}
	return sniffed
}

var textExts = map[string]string{
	".md": "text/markdown", ".txt": "text/plain", ".csv": "text/csv", ".tsv": "text/tab-separated-values",
	".json": "application/json", ".yaml": "application/yaml", ".yml": "application/yaml", ".toml": "application/toml",
	".xml": "application/xml", ".html": "text/html", ".htm": "text/html", ".log": "text/plain", ".ini": "text/plain",
	".go": "text/x-go", ".py": "text/x-python", ".js": "text/javascript", ".ts": "text/x-typescript",
	".tsx": "text/x-typescript", ".jsx": "text/javascript", ".java": "text/x-java", ".c": "text/x-c", ".h": "text/x-c",
	".cpp": "text/x-c++", ".cs": "text/x-csharp", ".rs": "text/x-rust", ".rb": "text/x-ruby", ".php": "text/x-php",
	".sh": "text/x-shellscript", ".ps1": "text/x-powershell", ".sql": "application/sql", ".css": "text/css",
	".swift": "text/x-swift", ".kt": "text/x-kotlin", ".lua": "text/x-lua", ".r": "text/x-r", ".tex": "text/x-tex",
}

func isImage(mt string) bool {
	switch mt {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func isText(mt string, data []byte) bool {
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	switch mt {
	case "application/json", "application/yaml", "application/toml", "application/xml", "application/sql", "application/javascript":
		return true
	}
	// Unknown types: text if the start is valid UTF-8 without NUL bytes.
	if mt == "application/octet-stream" || mt == "" {
		head := data[:min(len(data), textSniffSize)]
		return len(head) > 0 && utf8.Valid(head) && !bytes.Contains(head, []byte{0})
	}
	return false
}

// fitImage downsizes images beyond the limits; it returns the data unchanged
// when it already fits.
func fitImage(data []byte, mt string) ([]byte, string, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	if max(cfg.Width, cfg.Height) <= MaxImageSide && len(data) <= MaxImageBytes {
		return data, mt, nil
	}
	if mt == "image/gif" && len(data) <= MaxImageBytes {
		return data, mt, nil // keep animations; size is acceptable
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", err
	}
	w, h := cfg.Width, cfg.Height
	if side := max(w, h); side > MaxImageSide {
		w, h = w*MaxImageSide/side, h*MaxImageSide/side
	}
	dst := image.NewRGBA(image.Rect(0, 0, max(1, w), max(1, h)))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)

	var buf bytes.Buffer
	if mt == "image/png" && hasAlpha(src) {
		if err := png.Encode(&buf, dst); err == nil && buf.Len() <= MaxImageBytes {
			return buf.Bytes(), "image/png", nil
		}
		buf.Reset()
	}
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85}); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/jpeg", nil
}

func hasAlpha(img image.Image) bool {
	switch img.(type) {
	case *image.NRGBA, *image.RGBA, *image.NRGBA64, *image.RGBA64, *image.Paletted:
		return true
	}
	return false
}

func extFor(mt string) string {
	switch mt {
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	}
	return ".jpg"
}

// pdfText extracts plain text (best effort; scanned PDFs have none).
func pdfText(data []byte) (text string, pages int) {
	defer func() {
		if recover() != nil { // the parser panics on some malformed files
			text = ""
		}
	}()
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", 0
	}
	pages = r.NumPage()
	var b strings.Builder
	for i := 1; i <= pages && i <= maxPDFPages && b.Len() < MaxPDFText; i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		t, err := p.GetPlainText(nil)
		if err != nil {
			continue
		}
		fmt.Fprintf(&b, "\n--- page %d ---\n%s", i, strings.TrimSpace(t))
	}
	text = strings.TrimSpace(b.String())
	if utf8.RuneCountInString(text) > MaxPDFText {
		text = string([]rune(text)[:MaxPDFText]) + "\n[text truncated]"
	}
	return text, pages
}

// save writes data to Root/YYYY-MM-DD/name (adding -2, -3… on clashes) and
// returns the absolute and workspace-relative paths.
func (s *Saver) save(name string, data []byte) (string, string, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	day := now().Format("2006-01-02")
	dir := filepath.Join(s.Root, day)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 1000; i++ {
		fn := name
		if i > 1 {
			fn = fmt.Sprintf("%s-%d%s", base, i, ext)
		}
		path := filepath.Join(dir, fn)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- name is sanitised, dir is ours
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		_, werr := f.Write(data)
		cerr := f.Close()
		if werr != nil {
			return "", "", werr
		}
		if cerr != nil {
			return "", "", cerr
		}
		return path, filepath.ToSlash(filepath.Join(filepath.Base(s.Root), day, fn)), nil
	}
	return "", "", fmt.Errorf("too many files named %s", name)
}

var unsafeChars = regexp.MustCompile(`[^\p{L}\p{N}._ -]+`)

// cleanName makes a sender-supplied file name safe to use on disk.
func cleanName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(unsafeChars.ReplaceAllString(name, "_"))
	name = strings.TrimLeft(name, ".")
	if r := []rune(name); len(r) > 100 {
		ext := filepath.Ext(name)
		name = string(r[:100-len([]rune(ext))]) + ext
	}
	if name == "" || name == "_" {
		name = "file"
	}
	return name
}

// Size formats a byte count for people.
func Size(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}
