package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestResourcesAndTemplatesPaginateAndMap(t *testing.T) {
	server := newContextServer()
	client := connectContextServer(t, server)

	resources, err := client.Resources(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("resources: %v", err)
	}
	if len(resources) != 3 {
		t.Fatalf("resources = %d, want 3", len(resources))
	}
	textResource := findResource(t, resources, "test://resources/text")
	if textResource.Name != "text" || textResource.MIMEType != "text/plain" || textResource.Server != "ctx" {
		t.Fatalf("text resource = %+v", textResource)
	}
	findResource(t, resources, "test://resources/binary")
	findResource(t, resources, "test://resources/second")

	templates, err := client.ResourceTemplates(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("templates: %v", err)
	}
	if len(templates) != 2 {
		t.Fatalf("templates = %d, want 2", len(templates))
	}
	note := findTemplate(t, templates, "test://notes/{name}")
	if note.Name != "note" || note.Server != "ctx" {
		t.Fatalf("template = %+v", note)
	}
	findTemplate(t, templates, "test://tasks/{id}")

	textContents, err := client.ReadResource(context.Background(), "ctx", "test://resources/text")
	if err != nil {
		t.Fatalf("read text: %v", err)
	}
	if len(textContents) != 1 {
		t.Fatalf("text contents = %d, want 1", len(textContents))
	}
	textPart, ok := textContents[0].Part.(*llm.TextPart)
	if !ok {
		t.Fatalf("text part = %T, want *llm.TextPart", textContents[0].Part)
	}
	if textPart.Text != "hello resource" {
		t.Fatalf("text = %q", textPart.Text)
	}
	if textContents[0].URI != "test://resources/text" {
		t.Fatalf("content uri = %q", textContents[0].URI)
	}

	binaryContents, err := client.ReadResource(context.Background(), "ctx", "test://resources/binary")
	if err != nil {
		t.Fatalf("read binary: %v", err)
	}
	if len(binaryContents) != 1 {
		t.Fatalf("binary contents = %d, want 1", len(binaryContents))
	}
	filePart, ok := binaryContents[0].Part.(*llm.FilePart)
	if !ok {
		t.Fatalf("binary part = %T, want *llm.FilePart", binaryContents[0].Part)
	}
	if filePart.MIMEType != "image/png" {
		t.Fatalf("mime = %q, want image/png", filePart.MIMEType)
	}
	if len(filePart.Data) != 3 || filePart.Data[0] != 1 || filePart.Data[2] != 3 {
		t.Fatalf("data = %v", filePart.Data)
	}
}

func TestPromptsPaginateAndResolveArguments(t *testing.T) {
	server := newContextServer()
	client := connectContextServer(t, server)

	prompts, err := client.Prompts(context.Background(), "ctx")
	if err != nil {
		t.Fatalf("prompts: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("prompts = %d, want 2", len(prompts))
	}
	greet := findPrompt(t, prompts, "greet")
	if greet.Server != "ctx" {
		t.Fatalf("prompt server = %q, want ctx", greet.Server)
	}
	if len(greet.Arguments) != 1 || greet.Arguments[0].Name != "name" || !greet.Arguments[0].Required {
		t.Fatalf("arguments = %+v", greet.Arguments)
	}
	findPrompt(t, prompts, "second")

	result, err := client.GetPrompt(context.Background(), "ctx", "greet", map[string]string{"name": "Ada"})
	if err != nil {
		t.Fatalf("get prompt: %v", err)
	}
	if result.Name != "greet" || result.Server != "ctx" || result.Description != "Greets the user." {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(result.Messages))
	}
	if result.Messages[0].Role != llm.RoleUser || result.Messages[0].Text() != "Hello, Ada!" {
		t.Fatalf("first message = %+v", result.Messages[0])
	}
	if result.Messages[1].Role != llm.RoleAssistant || result.Messages[1].Text() != "Hi Ada." {
		t.Fatalf("second message = %+v", result.Messages[1])
	}
}

func TestPromptContentMapsToParts(t *testing.T) {
	result, err := mapPromptMessages([]*sdk.PromptMessage{
		{Role: "user", Content: &sdk.ImageContent{Data: []byte{1, 2}, MIMEType: "image/png"}},
		{Role: "user", Content: &sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "test://embedded", MIMEType: "text/plain", Text: "embedded"}}},
		{Role: "assistant", Content: &sdk.ResourceLink{Name: "notes", URI: "test://notes/one", MIMEType: "text/markdown"}},
	})
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if len(result) != 3 {
		t.Fatalf("messages = %d, want 3", len(result))
	}

	file, ok := result[0].Content[0].(*llm.FilePart)
	if !ok || file.MIMEType != "image/png" || len(file.Data) != 2 {
		t.Fatalf("image part = %#v", result[0].Content[0])
	}
	embedded, ok := result[1].Content[0].(*llm.TextPart)
	if !ok || embedded.Text != "embedded" {
		t.Fatalf("embedded part = %#v", result[1].Content[0])
	}
	link, ok := result[2].Content[0].(*llm.TextPart)
	if !ok || link.Text != "notes: test://notes/one (text/markdown)" {
		t.Fatalf("link part = %#v", result[2].Content[0])
	}
}

func TestUnsupportedPromptContentIsExplicit(t *testing.T) {
	_, err := mapPromptMessages([]*sdk.PromptMessage{
		{Role: "user", Content: nil},
	})
	if !errors.Is(err, ErrUnsupportedContent) {
		t.Fatalf("error = %v, want ErrUnsupportedContent", err)
	}

	_, err = mapPromptMessages([]*sdk.PromptMessage{
		{Role: "system", Content: &sdk.TextContent{Text: "unsupported role"}},
	})
	if !errors.Is(err, ErrUnsupportedContent) {
		t.Fatalf("role error = %v, want ErrUnsupportedContent", err)
	}
}

func TestEmptyResourceContentIsExplicit(t *testing.T) {
	tests := []struct {
		name    string
		content *sdk.ResourceContents
	}{
		{name: "empty text", content: &sdk.ResourceContents{URI: "test://empty", MIMEType: "text/plain"}},
		{name: "empty blob", content: &sdk.ResourceContents{URI: "test://empty", MIMEType: "image/png", Blob: []byte{}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := mapResourceContent(test.content)
			if !errors.Is(err, ErrEmptyContent) {
				t.Fatalf("error = %v, want ErrEmptyContent", err)
			}
		})
	}
}

func TestEmptyPromptContentIsExplicit(t *testing.T) {
	tests := []struct {
		name    string
		content sdk.Content
	}{
		{name: "empty text", content: &sdk.TextContent{Text: ""}},
		{name: "empty image", content: &sdk.ImageContent{Data: []byte{}, MIMEType: "image/png"}},
		{name: "empty audio", content: &sdk.AudioContent{Data: []byte{}, MIMEType: "audio/wav"}},
		{name: "empty embedded resource", content: &sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "test://empty"}}},
		{name: "empty link", content: &sdk.ResourceLink{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := mapPromptContent(test.content)
			if !errors.Is(err, ErrEmptyContent) {
				t.Fatalf("error = %v, want ErrEmptyContent", err)
			}
		})
	}
}

func TestEmptyContentThroughClientIsExplicit(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "empty-test", Version: "1"}, nil)
	server.AddResource(&sdk.Resource{URI: "test://empty", Name: "empty"}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:  request.Params.URI,
			Text: "",
		}}}, nil
	})
	server.AddPrompt(&sdk.Prompt{Name: "empty"}, func(context.Context, *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{Messages: []*sdk.PromptMessage{{
			Role:    "user",
			Content: &sdk.TextContent{Text: ""},
		}}}, nil
	})

	client := connectContextServer(t, server)
	if _, err := client.ReadResource(context.Background(), "ctx", "test://empty"); !errors.Is(err, ErrEmptyContent) {
		t.Fatalf("read error = %v, want ErrEmptyContent", err)
	}
	if _, err := client.GetPrompt(context.Background(), "ctx", "empty", nil); !errors.Is(err, ErrEmptyContent) {
		t.Fatalf("prompt error = %v, want ErrEmptyContent", err)
	}
}

func TestResourcesAndPromptsAddNoTools(t *testing.T) {
	server := newContextServer()
	client := connectContextServer(t, server)

	before, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(before); !equalStrings(got, []string{"ctx_echo"}) {
		t.Fatalf("tool names = %v, want [ctx_echo]", got)
	}

	if _, err := client.Resources(context.Background(), "ctx"); err != nil {
		t.Fatalf("resources: %v", err)
	}
	if _, err := client.ResourceTemplates(context.Background(), "ctx"); err != nil {
		t.Fatalf("templates: %v", err)
	}
	if _, err := client.ReadResource(context.Background(), "ctx", "test://resources/text"); err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := client.Prompts(context.Background(), "ctx"); err != nil {
		t.Fatalf("prompts: %v", err)
	}
	if _, err := client.GetPrompt(context.Background(), "ctx", "greet", map[string]string{"name": "Ada"}); err != nil {
		t.Fatalf("get prompt: %v", err)
	}

	after, err := client.Tools()
	if err != nil {
		t.Fatalf("tools after: %v", err)
	}
	if got := toolNames(after); !equalStrings(got, toolNames(before)) {
		t.Fatalf("tool names changed from %v to %v", toolNames(before), got)
	}
}

func TestFetchedContentInjectsWithoutChangingTools(t *testing.T) {
	server := newContextServer()
	client := connectContextServer(t, server)

	contents, err := client.ReadResource(context.Background(), "ctx", "test://resources/text")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	parts := make([]llm.Part, 0, len(contents))
	for _, content := range contents {
		parts = append(parts, content.Part)
	}
	prompt, err := client.GetPrompt(context.Background(), "ctx", "greet", map[string]string{"name": "Ada"})
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}

	messages := append([]llm.Message{llm.UserMessageWithParts(parts...)}, prompt.Messages...)
	if err := llm.ValidateTranscript(messages); err != nil {
		t.Fatalf("host transcript: %v", err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"ctx_echo"}) {
		t.Fatalf("tool names = %v, want [ctx_echo]", got)
	}
}

func newContextServer() *sdk.Server {
	server := sdk.NewServer(
		&sdk.Implementation{Name: "context-test", Version: "1"},
		&sdk.ServerOptions{PageSize: 1},
	)
	addTextTool(server, "echo", "Echo text.", echoHandler)

	server.AddResource(&sdk.Resource{
		URI:         "test://resources/text",
		Name:        "text",
		Title:       "Text",
		Description: "A text resource.",
		MIMEType:    "text/plain",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:      request.Params.URI,
			MIMEType: "text/plain",
			Text:     "hello resource",
		}}}, nil
	})
	server.AddResource(&sdk.Resource{
		URI:      "test://resources/binary",
		Name:     "binary",
		MIMEType: "image/png",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:      request.Params.URI,
			MIMEType: "image/png",
			Blob:     []byte{1, 2, 3},
		}}}, nil
	})
	server.AddResource(&sdk.Resource{
		URI:  "test://resources/second",
		Name: "second",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:  request.Params.URI,
			Text: "second",
		}}}, nil
	})

	server.AddResourceTemplate(&sdk.ResourceTemplate{
		URITemplate: "test://notes/{name}",
		Name:        "note",
		Description: "One note.",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:  request.Params.URI,
			Text: "note",
		}}}, nil
	})
	server.AddResourceTemplate(&sdk.ResourceTemplate{
		URITemplate: "test://tasks/{id}",
		Name:        "task",
		MIMEType:    "application/json",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:  request.Params.URI,
			Text: `{}`,
		}}}, nil
	})

	server.AddPrompt(&sdk.Prompt{
		Name:        "greet",
		Title:       "Greet",
		Description: "Greets the user.",
		Arguments: []*sdk.PromptArgument{{
			Name:        "name",
			Description: "Who to greet.",
			Required:    true,
		}},
	}, func(_ context.Context, request *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		name := request.Params.Arguments["name"]
		return &sdk.GetPromptResult{
			Description: "Greets the user.",
			Messages: []*sdk.PromptMessage{
				{Role: "user", Content: &sdk.TextContent{Text: "Hello, " + name + "!"}},
				{Role: "assistant", Content: &sdk.TextContent{Text: "Hi " + name + "."}},
			},
		}, nil
	})
	server.AddPrompt(&sdk.Prompt{
		Name:        "second",
		Description: "The second prompt.",
	}, func(context.Context, *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{
			Messages: []*sdk.PromptMessage{
				{Role: "user", Content: &sdk.TextContent{Text: "second"}},
			},
		}, nil
	})
	return server
}

func connectContextServer(t *testing.T, server *sdk.Server) *Client {
	t.Helper()
	client := newClient(inMemoryDial(map[string]*sdk.Server{"ctx": server}))
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	statuses, err := client.Connect(context.Background(), []ServerConfig{{Name: "ctx", Command: "unused"}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Status != StatusConnected {
		t.Fatalf("statuses = %+v", statuses)
	}
	return client
}

func findResource(t *testing.T, resources []Resource, uri string) Resource {
	t.Helper()
	for _, resource := range resources {
		if resource.URI == uri {
			return resource
		}
	}
	t.Fatalf("resource %q not found", uri)
	return Resource{}
}

func findTemplate(t *testing.T, templates []ResourceTemplate, uriTemplate string) ResourceTemplate {
	t.Helper()
	for _, template := range templates {
		if template.URITemplate == uriTemplate {
			return template
		}
	}
	t.Fatalf("template %q not found", uriTemplate)
	return ResourceTemplate{}
}

func findPrompt(t *testing.T, prompts []Prompt, name string) Prompt {
	t.Helper()
	for _, prompt := range prompts {
		if prompt.Name == name {
			return prompt
		}
	}
	t.Fatalf("prompt %q not found", name)
	return Prompt{}
}
