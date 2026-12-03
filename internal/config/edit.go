package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/chewe-ai/chewe/internal/secrets"
)

// Editor changes chewe.yaml in place. It edits the YAML node tree, so the
// user's comments and layout survive, and stores secrets in the .env file
// next to it (git-ignored), referencing them from YAML as ${VAR}.
type Editor struct {
	Path string
	mu   sync.Mutex
}

// EnvPath is the .env file beside the config.
func (e *Editor) EnvPath() string { return filepath.Join(filepath.Dir(e.Path), ".env") }

// Set assigns a value at a dotted path, creating mappings as needed.
// value may be a scalar, []string, or map[string]any.
func (e *Editor) Set(path string, value any) error {
	return e.update(func(root *yaml.Node) error {
		var v yaml.Node
		if err := v.Encode(value); err != nil {
			return err
		}
		setPath(root, strings.Split(path, "."), &v)
		return nil
	})
}

// Delete removes the key at a dotted path, if present.
func (e *Editor) Delete(path string) error {
	return e.update(func(root *yaml.Node) error {
		parts := strings.Split(path, ".")
		parent := lookup(root, parts[:len(parts)-1])
		if parent == nil || parent.Kind != yaml.MappingNode {
			return nil
		}
		key := parts[len(parts)-1]
		for i := 0; i+1 < len(parent.Content); i += 2 {
			if parent.Content[i].Value == key {
				parent.Content = append(parent.Content[:i], parent.Content[i+2:]...)
				return nil
			}
		}
		return nil
	})
}

func (e *Editor) update(fn func(root *yaml.Node) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	raw, err := os.ReadFile(e.Path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var doc yaml.Node
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
	}
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: top level must be a mapping", e.Path)
	}
	if err := fn(root); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	return writeAtomic(e.Path, buf.Bytes())
}

func lookup(n *yaml.Node, path []string) *yaml.Node {
	for _, key := range path {
		if n.Kind != yaml.MappingNode {
			return nil
		}
		var next *yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				next = n.Content[i+1]
				break
			}
		}
		if next == nil {
			return nil
		}
		n = next
	}
	return n
}

func setPath(n *yaml.Node, path []string, value *yaml.Node) {
	for i, key := range path {
		last := i == len(path)-1
		// "providers: {}" becomes a block mapping once it has entries.
		n.Style &^= yaml.FlowStyle
		var child *yaml.Node
		for j := 0; j+1 < len(n.Content); j += 2 {
			if n.Content[j].Value == key {
				child = n.Content[j+1]
				if last {
					// Keep comments attached to the old value.
					value.HeadComment, value.LineComment, value.FootComment = child.HeadComment, child.LineComment, child.FootComment
					n.Content[j+1] = value
					return
				}
				break
			}
		}
		if child == nil {
			keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
			if last {
				n.Content = append(n.Content, keyNode, value)
				return
			}
			child = &yaml.Node{Kind: yaml.MappingNode}
			n.Content = append(n.Content, keyNode, child)
		}
		if child.Kind != yaml.MappingNode {
			// A scalar (e.g. "fallbacks:" left empty) becomes a mapping.
			child.Kind, child.Tag, child.Value, child.Content = yaml.MappingNode, "!!map", "", nil
		}
		n = child
	}
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// SetSecret stores KEY=value in the .env file (replacing an existing line)
// and in this process's environment.
func (e *Editor) SetSecret(key, value string) error {
	if !envName.MatchString(key) {
		return fmt.Errorf("invalid variable name %q", key)
	}
	if strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("value for %s must be a single line", key)
	}
	secrets.Hide(key) // everything setup stores in .env is a credential
	e.mu.Lock()
	defer e.mu.Unlock()
	path := e.EnvPath()
	raw, err := os.ReadFile(path) // #nosec G304 -- the .env beside the owner's config
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = []string{"# Secrets for chewe. Keep this file private (it is git-ignored)."}
	}
	entry := key + "=" + value
	found := false
	for i, l := range lines {
		k, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(l), "export "), "=")
		if ok && strings.TrimSpace(k) == key {
			if value == "" {
				lines = append(lines[:i], lines[i+1:]...)
			} else {
				lines[i] = entry
			}
			found = true
			break
		}
	}
	if !found && value != "" {
		lines = append(lines, entry)
	}
	if err := writeAtomic(path, []byte(strings.Join(lines, "\n")+"\n")); err != nil {
		return err
	}
	if value == "" {
		return os.Unsetenv(key)
	}
	return os.Setenv(key, value)
}

// writeAtomic replaces a file without ever leaving it half-written.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".chewe-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmp.Name(), 0o600)
	return os.Rename(tmp.Name(), path)
}

// Starter is written on first run: no provider yet, set up from the TUI.
const Starter = `# Chewe configuration. Most settings can be changed from the chat
# interface with /commands; edit this file for everything else.
# Secrets live in .env next to this file and are referenced as ${NAME}.

agent:
  name: Chewe
  model: ""              # chosen with /model
  background_model: ""   # used for memory and learning; empty = same as model
  max_tokens: 16384

models:
  aliases: {}
  fallbacks: {}

providers: {}            # connected with /login

channels:
  stream_edits: true
  slack:
    enabled: false
  discord:
    enabled: false

learning:
  enabled: true
`

// Bootstrap writes the starter config at path if nothing exists there yet.
// It reports whether it created the file.
func Bootstrap(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	return true, writeAtomic(path, []byte(Starter))
}

// DefaultPath picks the config file: $CHEWE_CONFIG, else ./chewe.yaml when it
// exists, else ~/.chewe/chewe.yaml.
func DefaultPath() string {
	if p := os.Getenv("CHEWE_CONFIG"); p != "" {
		return p
	}
	if _, err := os.Stat("chewe.yaml"); err == nil {
		return "chewe.yaml"
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".chewe", "chewe.yaml")
}
