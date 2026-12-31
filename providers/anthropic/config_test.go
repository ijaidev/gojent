package anthropic

import (
	"errors"
	"net/http"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
)

func TestToolChoiceRejectsUndeclaredTool(t *testing.T) {
	model := &Model{modelID: "claude-test", maxTokens: DefaultMaxTokens}
	request := &llm.Request{
		Messages: []llm.Message{llm.UserMessage("hi")},
		Tools: []llm.ToolDefinition{
			{Name: "lookup", Parameters: map[string]any{"type": "object"}},
		},
		ToolChoice: llm.ToolChoice{Name: "missing"},
	}
	if _, err := model.requestParams(request); !errors.Is(err, llm.ErrUnsupported) {
		t.Fatalf("err = %v, want ErrUnsupported", err)
	}
}

func TestToolChoiceWithoutTools(t *testing.T) {
	model := &Model{modelID: "claude-test", maxTokens: DefaultMaxTokens}
	base := func(choice llm.ToolChoice) *llm.Request {
		return &llm.Request{
			Messages:   []llm.Message{llm.UserMessage("hi")},
			ToolChoice: choice,
		}
	}

	for _, choice := range []llm.ToolChoice{
		{Mode: llm.ToolChoiceAuto},
		{Mode: llm.ToolChoiceNone},
		{},
	} {
		if _, err := model.requestParams(base(choice)); err != nil {
			t.Errorf("choice %+v: err = %v, want nil", choice, err)
		}
	}

	for _, choice := range []llm.ToolChoice{
		{Mode: llm.ToolChoiceMode("bogus")},
		{Mode: llm.ToolChoiceRequired},
		{Name: "lookup"},
	} {
		if _, err := model.requestParams(base(choice)); !errors.Is(err, llm.ErrUnsupported) {
			t.Errorf("choice %+v: err = %v, want ErrUnsupported", choice, err)
		}
	}
}

func TestConvertToolResultFile(t *testing.T) {
	t.Run("image", func(t *testing.T) {
		block, err := convertToolResultFile(llm.FileFromBytes([]byte("png-bytes"), "image/png"))
		if err != nil {
			t.Fatalf("convertToolResultFile: %v", err)
		}
		if block.OfImage == nil || block.OfImage.Source.OfBase64 == nil {
			t.Fatalf("block = %+v, want base64 image", block)
		}
	})

	t.Run("pdf document", func(t *testing.T) {
		block, err := convertToolResultFile(llm.FileFromBytes([]byte("%PDF-1.4"), "application/pdf"))
		if err != nil {
			t.Fatalf("convertToolResultFile: %v", err)
		}
		if block.OfDocument == nil || block.OfDocument.Source.OfBase64 == nil {
			t.Fatalf("block = %+v, want base64 PDF document", block)
		}
	})

	t.Run("text document", func(t *testing.T) {
		block, err := convertToolResultFile(llm.FileFromBytes([]byte("plain text"), "text/plain"))
		if err != nil {
			t.Fatalf("convertToolResultFile: %v", err)
		}
		if block.OfDocument == nil || block.OfDocument.Source.OfText == nil {
			t.Fatalf("block = %+v, want plain text document", block)
		}
	})

	t.Run("missing mime type", func(t *testing.T) {
		_, err := convertToolResultFile(&llm.FilePart{Data: []byte("x")})
		if !errors.Is(err, llm.ErrInvalidPart) {
			t.Fatalf("err = %v, want ErrInvalidPart", err)
		}
	})

	t.Run("unsupported mime type", func(t *testing.T) {
		_, err := convertToolResultFile(llm.FileFromBytes([]byte("x"), "application/zip"))
		if !errors.Is(err, llm.ErrUnsupportedMIMEType) {
			t.Fatalf("err = %v, want ErrUnsupportedMIMEType", err)
		}
	})

	t.Run("unsupported part", func(t *testing.T) {
		_, err := convertToolResultFile(&llm.FilePart{MIMEType: "text/plain", URL: "https://example.com/doc.txt"})
		if !errors.Is(err, llm.ErrUnsupportedPart) {
			t.Fatalf("err = %v, want ErrUnsupportedPart", err)
		}
	})
}

func TestModelID(t *testing.T) {
	model := newTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected request")
	})
	if got := model.ModelID(); got != "claude-test" {
		t.Fatalf("ModelID = %q, want claude-test", got)
	}
}
