package mcp

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// DefaultMaxResultBytes bounds a mapped tool result when
	// ServerConfig.MaxResultBytes is zero. It leaves room for a typical image
	// while preventing multi-megabyte text floods. The fixed TruncationMarker
	// may follow the bounded payload.
	DefaultMaxResultBytes int64 = 4 << 20
	// TruncationMarker is the fixed text appended when content is omitted by
	// the result size limit. It is the only output allowed beyond
	// MaxResultBytes.
	TruncationMarker = "[mcp: result truncated]"
	// structuredResultMarker precedes structured data when it is the only
	// content. The fixed text prevents the agent from encoding the same value
	// as text a second time.
	structuredResultMarker = "[mcp: structured result]"
	// maxMIMETypeBytes and maxFilenameBytes bound server-provided file
	// metadata before it is charged against the result budget.
	maxMIMETypeBytes = 255
	maxFilenameBytes = 255
)

func resolveMaxResultBytes(maxBytes int64) int64 {
	if maxBytes == 0 {
		return DefaultMaxResultBytes
	}
	return maxBytes
}

// resultMapper accumulates mapped content against a byte budget. It stops
// adding content once the budget is exhausted and records one explicit marker.
type resultMapper struct {
	remaining int64
	truncated bool
	parts     []llm.Part
	data      any
}

// mapResult converts an MCP tool result into the Gojent tool result contract.
// Text becomes text parts, image and audio content become file parts, embedded
// resources become text or file parts, resource links become explicit text,
// and structured content becomes structured data. Structured content is
// delivered once: when it is the only content, a fixed marker text prevents the
// agent from also encoding it as JSON text. Content and server-provided
// metadata that do not fit in maxBytes are omitted with the fixed
// TruncationMarker, which is the only output allowed beyond the limit.
func mapResult(result *sdk.CallToolResult, maxBytes int64) (tool.Result, error) {
	if result == nil {
		return tool.Result{}, nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResultBytes
	}

	mapper := resultMapper{remaining: maxBytes}
	var unsupported error
	for _, content := range result.Content {
		switch content := content.(type) {
		case *sdk.TextContent:
			if content != nil {
				mapper.text(content.Text)
			}
		case *sdk.ImageContent:
			if content != nil {
				mapper.file(content.Data, content.MIMEType, "")
			}
		case *sdk.AudioContent:
			if content != nil {
				mapper.file(content.Data, content.MIMEType, "")
			}
		case *sdk.EmbeddedResource:
			if content != nil {
				mapper.resource(content.Resource)
			}
		case *sdk.ResourceLink:
			if content != nil {
				mapper.link(content)
			}
		default:
			if unsupported == nil {
				unsupported = fmt.Errorf("%w: %T", ErrUnsupportedContent, content)
			}
			mapper.text("[mcp: unsupported tool content]")
		}
	}

	if result.StructuredContent != nil && !mapper.truncated {
		encoded, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return mapper.result(), fmt.Errorf("%w: encode structured content: %w", tool.ErrOutputEncode, err)
		}
		charge := int64(len(encoded))
		if len(mapper.parts) == 0 {
			// A fixed marker keeps Parts from encoding the value as JSON text
			// in addition to StructuredContent. Both delivered bytes are
			// charged.
			charge += int64(len(structuredResultMarker))
		}
		if charge <= mapper.remaining {
			if len(mapper.parts) == 0 {
				mapper.parts = append(mapper.parts, llm.NewTextPart(structuredResultMarker))
			}
			mapper.remaining -= charge
			mapper.data = result.StructuredContent
		} else {
			mapper.truncate()
		}
	}

	mapped := mapper.result()
	if result.IsError {
		message := strings.TrimSpace(mapped.Text())
		if message == structuredResultMarker {
			// The marker is not error text; it only prevents duplicate
			// structured delivery.
			message = ""
		}
		if message == "" {
			message = "no error text was returned"
		}
		return mapped, fmt.Errorf("%w: %s", ErrToolError, boundErrorText(message, maxBytes))
	}
	if unsupported != nil {
		return mapped, unsupported
	}
	return mapped, nil
}

func (m *resultMapper) result() tool.Result {
	return tool.Result{Content: m.parts, Data: m.data}
}

func (m *resultMapper) resource(resource *sdk.ResourceContents) {
	if resource == nil {
		m.text("[mcp: embedded resource without contents]")
		return
	}
	wrote := false
	if resource.Text != "" {
		m.text(resource.Text)
		wrote = true
	}
	if len(resource.Blob) > 0 {
		m.file(resource.Blob, resource.MIMEType, resourceFilename(resource.URI))
		wrote = true
	}
	if !wrote {
		m.text(fmt.Sprintf("[mcp: embedded resource %q had no content]", resource.URI))
	}
}

func (m *resultMapper) link(link *sdk.ResourceLink) {
	description := fmt.Sprintf("[mcp: resource link %q", link.Name)
	if link.URI != "" {
		description += " at " + link.URI
	}
	if link.MIMEType != "" {
		description += " (" + link.MIMEType + ")"
	}
	m.text(description + "]")
}

// text adds a text part while the budget allows. A text that does not fit
// keeps its valid prefix and is followed by one truncation marker.
func (m *resultMapper) text(value string) {
	if value == "" || m.truncated {
		return
	}
	if int64(len(value)) <= m.remaining {
		m.parts = append(m.parts, llm.NewTextPart(value))
		m.remaining -= int64(len(value))
		return
	}
	if m.remaining > 0 {
		m.parts = append(m.parts, llm.NewTextPart(truncateUTF8(value, m.remaining)))
	}
	m.truncate()
}

// file adds a file part only after its payload and server-provided metadata fit
// the budget. An oversized payload is never copied into a part; it becomes the
// fixed truncation marker instead.
func (m *resultMapper) file(data []byte, mimeType, filename string) {
	if m.truncated {
		return
	}
	mimeType = safeMIME(mimeType)
	filename = safeFilename(filename)
	if len(data) == 0 {
		m.text(fmt.Sprintf("[mcp: empty %s content]", mimeType))
		return
	}
	charge := int64(len(data)) + int64(len(mimeType)) + int64(len(filename))
	if charge <= m.remaining {
		part := llm.FileFromBytes(data, mimeType)
		part.Filename = filename
		m.parts = append(m.parts, part)
		m.remaining -= charge
		return
	}
	m.truncate()
}

func (m *resultMapper) truncate() {
	if m.truncated {
		return
	}
	m.truncated = true
	m.remaining = 0
	m.parts = append(m.parts, llm.NewTextPart(TruncationMarker))
}

// truncateUTF8 returns at most limit bytes of value without splitting a UTF-8
// encoding.
func truncateUTF8(value string, limit int64) string {
	if limit <= 0 {
		return ""
	}
	if int64(len(value)) <= limit {
		return value
	}
	cut := int(limit)
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// boundErrorText keeps a server error from bypassing MaxResultBytes through the
// agent's error wrapper and JSON encoding. The limit is conservative: the
// wrapper, the marker, and escaping can add bytes around the message.
func boundErrorText(message string, maxBytes int64) string {
	limit := maxBytes / 2
	if limit <= 0 {
		return TruncationMarker
	}
	if int64(len(message)) <= limit {
		return message
	}
	return truncateUTF8(message, limit) + TruncationMarker
}

// safeMIME returns a bounded MIME type that a Gojent file part accepts. Servers
// can send an empty, malformed, or oversized value; file parts must still
// validate and metadata must stay cheap.
func safeMIME(mimeType string) string {
	if mimeType == "" || len(mimeType) > maxMIMETypeBytes {
		return "application/octet-stream"
	}
	if _, _, err := mime.ParseMediaType(mimeType); err != nil {
		return "application/octet-stream"
	}
	return mimeType
}

func safeFilename(filename string) string {
	if len(filename) <= maxFilenameBytes {
		return filename
	}
	return truncateUTF8(filename, maxFilenameBytes)
}

func resourceFilename(uri string) string {
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Path == "" {
		return ""
	}
	name := path.Base(parsed.Path)
	if name == "." || name == "/" {
		return ""
	}
	return name
}
