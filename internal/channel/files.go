package channel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// MaxAttachmentBytes is the largest file a channel downloads.
const MaxAttachmentBytes = 25 << 20

// Attachment is a file that came with a message. Fetch downloads it on
// demand: the gateway calls it only after the sender is allowed in.
type Attachment struct {
	Name      string
	MediaType string // as reported by the platform; may be empty
	Size      int64  // 0 when unknown
	Fetch     func(ctx context.Context) ([]byte, error)
}

// LocalFile is an attachment read from disk (the terminal).
func LocalFile(path string) (Attachment, error) {
	st, err := os.Stat(path)
	if err != nil {
		return Attachment{}, err
	}
	if st.IsDir() {
		return Attachment{}, fmt.Errorf("%s is a folder", filepath.Base(path))
	}
	if st.Size() > MaxAttachmentBytes {
		return Attachment{}, fmt.Errorf("%s is %d MB; the limit is %d MB", filepath.Base(path), st.Size()>>20, MaxAttachmentBytes>>20)
	}
	return Attachment{
		Name: filepath.Base(path), Size: st.Size(),
		Fetch: func(context.Context) ([]byte, error) {
			return os.ReadFile(path) // #nosec G304 -- a file the local user chose to attach
		},
	}, nil
}

// FetchURL downloads url with optional headers, refusing files over the limit.
func FetchURL(client *http.Client, url string, header http.Header) func(ctx context.Context) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	return func(ctx context.Context) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range header {
			req.Header[k] = v
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("download failed: %s", resp.Status)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, MaxAttachmentBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > MaxAttachmentBytes {
			return nil, fmt.Errorf("file is larger than %d MB", MaxAttachmentBytes>>20)
		}
		return data, nil
	}
}

// OutFile is a file the assistant sends.
type OutFile struct {
	Name      string
	Path      string // where it is on this machine
	MediaType string
	Data      []byte
}

// FileSender is implemented by channels that can deliver files.
type FileSender interface {
	SendFile(ctx context.Context, to Target, f OutFile, caption string) error
}
