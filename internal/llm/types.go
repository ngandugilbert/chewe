// Package llm defines the provider-neutral vocabulary every other layer speaks:
// messages made of typed parts, tool specs, requests, streamed events and
// responses. Providers translate to and from these types; nothing above the
// provider layer ever sees a vendor SDK type.
package llm

import (
	"context"
	"encoding/json"
	"os"
	"strings"
)

// Role of a message in the conversation.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// PartKind identifies the payload carried by a Part.
type PartKind string

const (
	PartText       PartKind = "text"
	PartImage      PartKind = "image"
	PartDocument   PartKind = "document" // a PDF: native where supported, else its extracted Text
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
	// PartThinking is model reasoning. Some providers require it to be sent
	// back unchanged (with its signature) on later turns; others ignore it.
	PartThinking PartKind = "thinking"
)

// Part is one block of message content. Only the fields relevant to Kind are set.
type Part struct {
	Kind PartKind `json:"kind"`

	// Text for PartText, PartThinking, and the textual body of PartToolResult.
	Text string `json:"text,omitempty"`

	// Image/document payload. Either Data+MediaType or URL. When Path is
	// set, Data is a copy of that local file: it is not stored with the
	// message and is loaded again when the conversation is read back.
	MediaType string `json:"media_type,omitempty"`
	Data      []byte `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	Path      string `json:"path,omitempty"`
	Name      string `json:"name,omitempty"` // original file name

	// Tool call (PartToolCall) and the call a result answers (PartToolResult).
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	Args       json.RawMessage `json:"args,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`

	// Thinking replay data. Signature/Redacted are opaque provider tokens;
	// Provider records who produced them so other providers can drop them.
	Signature string `json:"signature,omitempty"`
	Redacted  string `json:"redacted,omitempty"`
	Provider  string `json:"provider,omitempty"`
}

// Text builds a text part.
func Text(s string) Part { return Part{Kind: PartText, Text: s} }

// Message is a single conversational turn.
type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

// UserText is a convenience constructor for a plain user message.
func UserText(s string) Message { return Message{Role: RoleUser, Parts: []Part{Text(s)}} }

// TextContent joins every text part of the message.
func (m Message) TextContent() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Kind == PartText {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ToolCalls returns the tool-call parts of the message, in order.
func (m Message) ToolCalls() []Part {
	var out []Part
	for _, p := range m.Parts {
		if p.Kind == PartToolCall {
			out = append(out, p)
		}
	}
	return out
}

// ToolSpec describes a tool the model may call. Schema is a JSON Schema object.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// SystemBlock is one segment of the system prompt. Stable blocks are marked
// Cache so providers with prompt caching can reuse the prefix across turns.
type SystemBlock struct {
	Text  string
	Cache bool
}

// Effort is a provider-neutral reasoning-depth hint. Providers map it to
// whatever knob they have (or ignore it).
type Effort string

const (
	EffortDefault Effort = ""
	EffortLow     Effort = "low"
	EffortMedium  Effort = "medium"
	EffortHigh    Effort = "high"
	EffortMax     Effort = "max"
)

// Request is a single model call.
type Request struct {
	// Model is the provider-local model id (the router strips "provider/").
	Model     string
	System    []SystemBlock
	Messages  []Message
	Tools     []ToolSpec
	MaxTokens int
	Effort    Effort
	// ShowThinking asks providers that support it to return readable reasoning summaries.
	ShowThinking bool
	// Background marks calls the assistant makes on its own (notes,
	// titles, learning, permission checks) rather than in answer to a
	// person. Providers that bill per request can label them as such.
	Background bool
}

// StopReason says why generation ended.
type StopReason string

const (
	StopEnd       StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	StopOther     StopReason = "other"
)

// Usage counts tokens for a call.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
}

// Add accumulates another usage record.
func (u *Usage) Add(o Usage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
}

// Response is the fully assembled result of a call.
type Response struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
	Provider   string
	Model      string
}

// EventType enumerates streamed events.
type EventType string

const (
	EventTextDelta     EventType = "text_delta"
	EventThinkingDelta EventType = "thinking_delta"
	EventToolCallStart EventType = "tool_call_start"
	// EventReset tells consumers to discard partial output already streamed:
	// the router is retrying the call on the same or another model.
	EventReset EventType = "reset"
)

// Event is a streamed increment.
type Event struct {
	Type     EventType
	Text     string
	ToolName string
}

// EventFunc receives streamed events. It must not block for long.
type EventFunc func(Event)

// Provider is the contract every model backend implements.
type Provider interface {
	// Name is the configured provider name (e.g. "anthropic", "ollama").
	Name() string
	// Stream performs the call, emitting events as they arrive, and returns
	// the assembled response. Errors should be *Error where classifiable.
	Stream(ctx context.Context, req *Request, on EventFunc) (*Response, error)
}

// Hydrate loads Data for parts backed by a local file. A file that is gone
// becomes a short note, so old conversations still load.
func (m *Message) Hydrate() {
	for i := range m.Parts {
		p := &m.Parts[i]
		if p.Path == "" || len(p.Data) > 0 || (p.Kind != PartImage && p.Kind != PartDocument) {
			continue
		}
		data, err := os.ReadFile(p.Path) // #nosec G304 -- attachment saved by chewe itself
		if err != nil {
			*p = Text("[attachment " + p.Name + " is no longer available]")
			continue
		}
		p.Data = data
	}
}

// Dehydrated returns a copy without file-backed payloads, for storage.
func (m Message) Dehydrated() Message {
	out := Message{Role: m.Role, Parts: make([]Part, len(m.Parts))}
	copy(out.Parts, m.Parts)
	for i := range out.Parts {
		if out.Parts[i].Path != "" {
			out.Parts[i].Data = nil
		}
	}
	return out
}

// DocumentText renders a document part as text, for models that can't read
// the file itself.
func DocumentText(p Part) string {
	if strings.TrimSpace(p.Text) == "" {
		return "[" + p.Name + ": no text could be extracted (it may be scanned images); a model that reads PDFs natively can see it]"
	}
	return "<document name=\"" + p.Name + "\">\n" + p.Text + "\n</document>"
}
