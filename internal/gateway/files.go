package gateway

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/chewe-ai/chewe/internal/attach"
	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/tools"
)

// FileTools lets the agent send files from its workspace to the person it
// is talking with (a report it wrote, a chart, a file it was sent earlier).
func (g *Gateway) FileTools() []tools.Tool {
	type sendArgs struct {
		Path    string `json:"path"`
		Caption string `json:"caption"`
	}
	return []tools.Tool{
		tools.New("send_file",
			"Send a file from your workspace to the person you are talking with, as an attachment. "+
				"Write it first (e.g. with workspace_write), then send it. Files people sent you are under attachments/. "+
				"`path` is relative to the workspace root.",
			`{"type":"object","properties":{"path":{"type":"string"},"caption":{"type":"string","description":"short message sent with the file"}},"required":["path"]}`,
			tools.RiskOwner,
			func(ctx context.Context, c tools.Caller, a sendArgs) (string, error) {
				f, err := g.readWorkspaceFile(a.Path)
				if err != nil {
					return "", err
				}
				to := channel.Target{Channel: c.Channel, ChatID: c.ChatID, ThreadID: c.ThreadID}
				ch := g.channel(c.Channel)
				if ch == nil {
					return "", fmt.Errorf("not in a conversation that can receive files")
				}
				fs, ok := ch.(channel.FileSender)
				if !ok {
					return "", fmt.Errorf("%s can't receive files; tell the person where it is: %s", c.Channel, f.Path)
				}
				if err := fs.SendFile(ctx, to, f, a.Caption); err != nil {
					return "", err
				}
				return fmt.Sprintf("sent %s (%s)", f.Name, attach.Size(int64(len(f.Data)))), nil
			}),
	}
}

func (g *Gateway) readWorkspaceFile(rel string) (channel.OutFile, error) {
	root := g.brain.Workspace().Root
	rel = filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	ws, err := os.OpenRoot(root)
	if err != nil {
		return channel.OutFile{}, err
	}
	defer ws.Close()
	st, err := ws.Stat(rel) // os.Root refuses paths that leave the workspace
	if err != nil {
		return channel.OutFile{}, fmt.Errorf("no such file in the workspace: %s", filepath.ToSlash(rel))
	}
	if st.IsDir() {
		return channel.OutFile{}, fmt.Errorf("%s is a folder", filepath.ToSlash(rel))
	}
	if st.Size() > channel.MaxAttachmentBytes {
		return channel.OutFile{}, fmt.Errorf("%s is too large to send (%s; limit %s)", rel, attach.Size(st.Size()), attach.Size(channel.MaxAttachmentBytes))
	}
	data, err := ws.ReadFile(rel)
	if err != nil {
		return channel.OutFile{}, err
	}
	mt, _, _ := strings.Cut(mime.TypeByExtension(filepath.Ext(rel)), ";")
	if mt == "" {
		mt = http.DetectContentType(data)
	}
	return channel.OutFile{Name: filepath.Base(rel), Path: filepath.Join(root, rel), MediaType: mt, Data: data}, nil
}
