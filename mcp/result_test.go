package mcp

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMapResultRichContent(t *testing.T) {
	structured := map[string]any{"ok": true, "count": float64(2)}
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{
			&sdk.TextContent{Text: "hello"},
			&sdk.ImageContent{Data: []byte{0x89, 'P', 'N', 'G'}, MIMEType: "image/png"},
			&sdk.AudioContent{Data: []byte{1, 2, 3}, MIMEType: "audio/wav"},
			&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{
				URI:      "file:///notes.txt",
				MIMEType: "text/plain",
				Text:     "embedded",
			}},
			&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{
				URI:      "file:///doc.pdf",
				MIMEType: "application/pdf",
				Blob:     []byte("%PDF"),
			}},
			&sdk.ResourceLink{URI: "file:///report.csv", Name: "report", MIMEType: "text/csv"},
		},
		StructuredContent: structured,
	}, DefaultMaxResultBytes)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}

	if got, want := len(result.Content), 6; got != want {
		t.Fatalf("parts = %d, want %d: %v", got, want, result.Text())
	}
	if got := result.Content[0].(*llm.TextPart).Text; got != "hello" {
		t.Fatalf("first text = %q, want hello", got)
	}

	files := make(map[string]*llm.FilePart)
	for _, part := range result.Content {
		if file, ok := part.(*llm.FilePart); ok {
			files[file.MIMEType] = file
		}
	}
	if len(files) != 3 {
		t.Fatalf("file parts = %d, want 3", len(files))
	}
	if got := files["image/png"].Data; !reflect.DeepEqual(got, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("image data = %v", got)
	}
	if got := files["audio/wav"].Data; !reflect.DeepEqual(got, []byte{1, 2, 3}) {
		t.Fatalf("audio data = %v", got)
	}
	if got := files["application/pdf"].Filename; got != "doc.pdf" {
		t.Fatalf("embedded filename = %q, want doc.pdf", got)
	}
	if got := result.Text(); !strings.Contains(got, "embedded") || !strings.Contains(got, "file:///report.csv") {
		t.Fatalf("text = %q, want embedded text and resource link", got)
	}
	if !reflect.DeepEqual(result.Data, structured) {
		t.Fatalf("data = %#v, want %#v", result.Data, structured)
	}
	if strings.Contains(result.Text(), TruncationMarker) {
		t.Fatalf("unexpected truncation marker: %q", result.Text())
	}
}

func TestMapResultStructuredOnly(t *testing.T) {
	structured := map[string]any{"answer": "42"}
	result, err := mapResult(&sdk.CallToolResult{StructuredContent: structured}, DefaultMaxResultBytes)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if !reflect.DeepEqual(result.Data, structured) {
		t.Fatalf("data = %#v, want %#v", result.Data, structured)
	}
	if got := result.Text(); !strings.Contains(got, `"answer":"42"`) {
		t.Fatalf("text = %q, want the bounded JSON representation", got)
	}
}

func TestMapResultTruncatesText(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{&sdk.TextContent{Text: "0123456789"}},
	}, 8)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if got, want := len(result.Content), 2; got != want {
		t.Fatalf("parts = %d, want %d", got, want)
	}
	if got := result.Content[0].(*llm.TextPart).Text; got != "01234567" {
		t.Fatalf("prefix = %q, want 01234567", got)
	}
	if got := result.Content[1].(*llm.TextPart).Text; got != TruncationMarker {
		t.Fatalf("marker = %q, want %q", got, TruncationMarker)
	}
	if got := strings.Count(result.Text(), TruncationMarker); got != 1 {
		t.Fatalf("markers = %d, want 1", got)
	}
}

func TestMapResultTruncatesAtUTF8Boundary(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{&sdk.TextContent{Text: "ééé"}},
	}, 3)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if got := result.Content[0].(*llm.TextPart).Text; got != "é" {
		t.Fatalf("prefix = %q, want é", got)
	}
	if got := result.Text(); !utf8.ValidString(got) {
		t.Fatalf("text is not valid UTF-8: %q", got)
	}
}

func TestMapResultOmitsOversizedFile(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{
			&sdk.TextContent{Text: "before"},
			&sdk.ImageContent{Data: make([]byte, 64), MIMEType: "image/png"},
		},
	}, 16)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	for _, part := range result.Content {
		if _, ok := part.(*llm.FilePart); ok {
			t.Fatal("oversized image became a file part")
		}
	}
	text := result.Text()
	if !strings.Contains(text, "before") {
		t.Fatalf("text = %q, want the content before the omission", text)
	}
	if !strings.Contains(text, "omitted image/png content, 64 bytes") {
		t.Fatalf("text = %q, want an omission detail", text)
	}
	if !strings.Contains(text, TruncationMarker) {
		t.Fatalf("text = %q, want a truncation marker", text)
	}
}

func TestMapResultOmitsOversizedStructuredContent(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		Content:           []sdk.Content{&sdk.TextContent{Text: "hi"}},
		StructuredContent: map[string]string{"value": strings.Repeat("x", 64)},
	}, 16)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if result.Data != nil {
		t.Fatalf("data = %#v, want nil for an oversized value", result.Data)
	}
	text := result.Text()
	if !strings.Contains(text, "omitted structured content") {
		t.Fatalf("text = %q, want an omission detail", text)
	}
	if !strings.Contains(text, TruncationMarker) {
		t.Fatalf("text = %q, want a truncation marker", text)
	}
}

func TestMapResultUnsupportedContentIsExplicit(t *testing.T) {
	// A nil content stands in for a future content type the adapter does not
	// know.
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{nil},
	}, DefaultMaxResultBytes)
	if !errors.Is(err, ErrUnsupportedContent) {
		t.Fatalf("error = %v, want ErrUnsupportedContent", err)
	}
	if got := result.Text(); !strings.Contains(got, "unsupported tool content") {
		t.Fatalf("text = %q, want an explicit unsupported marker", got)
	}
}

func TestMapResultToolErrorIsBounded(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		IsError: true,
		Content: []sdk.Content{&sdk.TextContent{Text: strings.Repeat("x", 512)}},
	}, 32)
	if !errors.Is(err, ErrToolError) {
		t.Fatalf("error = %v, want ErrToolError", err)
	}
	if got := len(result.Text()); got > 100 {
		t.Fatalf("result text = %d bytes, want a bounded value", got)
	}
	if got := err.Error(); len(got) >= 200 || !strings.Contains(got, TruncationMarker) {
		t.Fatalf("error = %q, want a bounded message with a marker", got)
	}
}

func TestMapResultEmptyFileIsExplicit(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{&sdk.ImageContent{MIMEType: "image/png"}},
	}, DefaultMaxResultBytes)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if got := result.Text(); !strings.Contains(got, "empty image/png content") {
		t.Fatalf("text = %q, want an explicit empty-content marker", got)
	}
}
