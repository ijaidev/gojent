package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ijaidev/gojent/core/agent"
	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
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
	if got := deliveredResultBytes(t, result); got > DefaultMaxResultBytes {
		t.Fatalf("delivered bytes = %d, want <= %d", got, DefaultMaxResultBytes)
	}
}

func TestMapResultStructuredOnlyStaysWithinBudget(t *testing.T) {
	structured := map[string]string{"value": strings.Repeat("x", 60)}
	result, err := mapResult(&sdk.CallToolResult{StructuredContent: structured}, 128)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if !reflect.DeepEqual(result.Data, structured) {
		t.Fatalf("data = %#v, want %#v", result.Data, structured)
	}
	if got := result.Text(); got != structuredResultMarker {
		t.Fatalf("text = %q, want the fixed structured marker", got)
	}
	if got := deliveredResultBytes(t, result); got > 128 {
		t.Fatalf("delivered bytes = %d, want <= 128", got)
	}
}

func TestMapResultStructuredWithContentIsChargedOnce(t *testing.T) {
	structured := map[string]string{"value": strings.Repeat("x", 60)}
	result, err := mapResult(&sdk.CallToolResult{
		Content:           []sdk.Content{&sdk.TextContent{Text: "hi"}},
		StructuredContent: structured,
	}, 128)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if !reflect.DeepEqual(result.Data, structured) {
		t.Fatalf("data = %#v, want %#v", result.Data, structured)
	}
	if got := result.Text(); got != "hi" {
		t.Fatalf("text = %q, want only the unstructured content", got)
	}
	if got := deliveredResultBytes(t, result); got > 128 {
		t.Fatalf("delivered bytes = %d, want <= 128", got)
	}
}

func TestStructuredResultDeliveredOnceAtAgentBoundary(t *testing.T) {
	structured := map[string]string{"value": strings.Repeat("x", 60)}
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "structured",
		Description: "Returns structured content.",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{StructuredContent: structured}, nil
	})

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:           "test",
		Command:        "unused",
		MaxResultBytes: 128,
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}

	model := &sequenceModel{responses: []*llm.Response{
		callResponse("call-1", "test_structured"),
		textResponse("done"),
	}}
	host, err := agent.New(agent.Config{Name: "host", Model: model, Tools: tools})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := host.Generate(context.Background(), "call it"); err != nil {
		t.Fatalf("generate: %v", err)
	}

	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(requests))
	}
	result := findToolResult(t, requests[1].Messages, "call-1")
	var delivered int64
	for _, part := range result.Content {
		if text, ok := part.(*llm.TextPart); ok {
			delivered += int64(len(text.Text))
		}
	}
	delivered += int64(len(result.Structured))
	if delivered > 128 {
		t.Fatalf("delivered bytes = %d, want <= 128", delivered)
	}
	if len(result.Structured) == 0 {
		t.Fatal("structured data is missing from the delivered result")
	}
	if strings.Contains(result.Text(), `"value"`) {
		t.Fatalf("tool result text = %q, want no duplicate JSON", result.Text())
	}
}

func TestMapResultTruncatesTextWithinBound(t *testing.T) {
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
	if got := deliveredResultBytes(t, result); got > 8+int64(len(TruncationMarker)) {
		t.Fatalf("delivered bytes = %d, want <= %d", got, 8+int64(len(TruncationMarker)))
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
	if got := deliveredResultBytes(t, result); got > 3+int64(len(TruncationMarker)) {
		t.Fatalf("delivered bytes = %d, want <= %d", got, 3+int64(len(TruncationMarker)))
	}
}

func TestMapResultOmitsOversizedFileWithinBound(t *testing.T) {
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
	if !strings.Contains(text, "before") || !strings.Contains(text, TruncationMarker) {
		t.Fatalf("text = %q, want prior content and a truncation marker", text)
	}
	if strings.Contains(text, "image/png") {
		t.Fatalf("text = %q, must not copy the server MIME type into the marker", text)
	}
	if got := deliveredResultBytes(t, result); got > 16+int64(len(TruncationMarker)) {
		t.Fatalf("delivered bytes = %d, want <= %d", got, 16+int64(len(TruncationMarker)))
	}
}

func TestMapResultCapsServerMIME(t *testing.T) {
	hugeMIME := `image/png; a="` + strings.Repeat("A", 64<<10) + `"`

	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{&sdk.ImageContent{Data: []byte{0x89, 'P', 'N', 'G'}, MIMEType: hugeMIME}},
	}, 128)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	file, ok := result.Content[0].(*llm.FilePart)
	if !ok || file.MIMEType != "application/octet-stream" {
		t.Fatalf("file = %#v, want the bounded MIME fallback", result.Content[0])
	}
	if got := deliveredResultBytes(t, result); got > 128 {
		t.Fatalf("delivered bytes = %d, want <= 128", got)
	}

	result, err = mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{&sdk.ImageContent{Data: make([]byte, 100), MIMEType: hugeMIME}},
	}, 8)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	if len(result.Content) != 1 || result.Text() != TruncationMarker {
		t.Fatalf("result = %#v, want only the truncation marker", result.Content)
	}
	if got := deliveredResultBytes(t, result); got > 8+int64(len(TruncationMarker)) {
		t.Fatalf("delivered bytes = %d, want <= %d", got, 8+int64(len(TruncationMarker)))
	}
}

func TestMapResultCapsServerFilename(t *testing.T) {
	result, err := mapResult(&sdk.CallToolResult{
		Content: []sdk.Content{&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{
			URI:      "file:///" + strings.Repeat("n", 64<<10) + ".txt",
			MIMEType: "text/plain",
			Blob:     []byte("x"),
		}}},
	}, 512)
	if err != nil {
		t.Fatalf("map result: %v", err)
	}
	file, ok := result.Content[0].(*llm.FilePart)
	if !ok {
		t.Fatalf("result = %#v, want a file part", result.Content)
	}
	if got := len(file.Filename); got > maxFilenameBytes {
		t.Fatalf("filename = %d bytes, want <= %d", got, maxFilenameBytes)
	}
	if got := deliveredResultBytes(t, result); got > 512 {
		t.Fatalf("delivered bytes = %d, want <= 512", got)
	}
}

func TestMapResultOmitsOversizedStructuredContentWithinBound(t *testing.T) {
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
	if got := result.Text(); !strings.Contains(got, TruncationMarker) {
		t.Fatalf("text = %q, want a truncation marker", got)
	}
	if got := deliveredResultBytes(t, result); got > 16+int64(len(TruncationMarker)) {
		t.Fatalf("delivered bytes = %d, want <= %d", got, 16+int64(len(TruncationMarker)))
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

// deliveredResultBytes counts the payload the agent delivers: text parts, file
// data and metadata, and the structured data encoding.
func deliveredResultBytes(t *testing.T, result tool.Result) int64 {
	t.Helper()
	var total int64
	for _, part := range result.Content {
		switch part := part.(type) {
		case *llm.TextPart:
			total += int64(len(part.Text))
		case *llm.FilePart:
			total += int64(len(part.Data)) + int64(len(part.MIMEType)) + int64(len(part.Filename))
		}
	}
	if result.Data != nil {
		encoded, err := json.Marshal(result.Data)
		if err != nil {
			t.Fatalf("encode structured data: %v", err)
		}
		total += int64(len(encoded))
	}
	return total
}
