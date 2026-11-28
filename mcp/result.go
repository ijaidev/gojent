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
	// while preventing multi-megabyte text floods.
	DefaultMaxResultBytes int64 = 4 << 20
	// TruncationMarker begins the text that replaces content omitted by the
	// result size limit. A marker may append details, such as the omitted
	// content type and size, before its closing bracket.
	TruncationMarker = "[mcp: result truncated"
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
// and structured content becomes structured data. Content that does not fit in
// maxBytes is truncated or omitted with an explicit marker.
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
			mapper.text(fmt.Sprintf("[mcp: unsupported tool content: %T]", content))
		}
	}

	if result.StructuredContent != nil && !mapper.truncated {
		encoded, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return mapper.result(), fmt.Errorf("%w: encode structured content: %w", tool.ErrOutputEncode, err)
		}
		if int64(len(encoded)) <= mapper.remaining {
			// When there is no unstructured content, expose the structured
			// value as bounded JSON text as well, so Parts never encodes an
			// unbounded value later.
			if len(mapper.parts) == 0 {
				mapper.parts = append(mapper.parts, llm.NewTextPart(string(encoded)))
			}
			mapper.remaining -= int64(len(encoded))
			mapper.data = result.StructuredContent
		} else {
			mapper.truncate(fmt.Sprintf("omitted structured content, %d bytes", len(encoded)))
		}
	}

	mapped := mapper.result()
	if result.IsError {
		message := strings.TrimSpace(mapped.Text())
		if message == "" {
			message = "no error text was returned"
		}
		return mapped, fmt.Errorf("%w: %s", ErrToolError, message)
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
	m.truncate("")
}

// file adds a file part only after its payload fits the budget. An oversized
// payload is never copied into a part; it becomes an explicit marker instead.
func (m *resultMapper) file(data []byte, mimeType, filename string) {
	if m.truncated {
		return
	}
	mimeType = safeMIME(mimeType)
	if len(data) == 0 {
		m.text(fmt.Sprintf("[mcp: empty %s content]", mimeType))
		return
	}
	if int64(len(data)) <= m.remaining {
		part := llm.FileFromBytes(data, mimeType)
		part.Filename = filename
		m.parts = append(m.parts, part)
		m.remaining -= int64(len(data))
		return
	}
	m.truncate(fmt.Sprintf("omitted %s content, %d bytes", mimeType, len(data)))
}

func (m *resultMapper) truncate(detail string) {
	if m.truncated {
		return
	}
	m.truncated = true
	m.remaining = 0
	marker := TruncationMarker + "]"
	if detail != "" {
		marker = TruncationMarker + ": " + detail + "]"
	}
	m.parts = append(m.parts, llm.NewTextPart(marker))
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

// safeMIME returns a MIME type that a Gojent file part accepts. Servers can
// send an empty or malformed value; file parts must still validate.
func safeMIME(mimeType string) string {
	if mimeType == "" {
		return "application/octet-stream"
	}
	if _, _, err := mime.ParseMediaType(mimeType); err != nil {
		return "application/octet-stream"
	}
	return mimeType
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
