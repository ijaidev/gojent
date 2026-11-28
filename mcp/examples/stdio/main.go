// Command stdio demonstrates consuming a local stdio MCP server with the
// Gojent MCP client.
//
// Run it from the mcp module:
//
//	go run ./examples/stdio
//
// The command is self-contained: it launches itself in server mode, connects
// over stdio with an explicit environment allowlist, lists the server's tools,
// calls the echo tool, a tool that returns an image and a large text result, and
// a tool that asks for host input, prints the mapped results and truncation
// marker, then fetches a resource and a prompt through the host APIs.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/ijaidev/gojent/core/llm"
	"github.com/ijaidev/gojent/core/tool"
	"github.com/ijaidev/gojent/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	if os.Getenv("GOJENT_MCP_EXAMPLE_SERVER") == "1" {
		serve()
		return
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := mcp.New(mcp.WithElicitationHandler(func(_ context.Context, request mcp.Elicitation) (mcp.ElicitationResponse, error) {
		fmt.Printf("server %s asks: %s\n", request.Server, request.Message)
		if request.Mode == mcp.ElicitationForm {
			return mcp.ElicitationResponse{
				Action:  mcp.ElicitationAccept,
				Content: map[string]any{"name": "Gojent"},
			}, nil
		}
		return mcp.ElicitationResponse{Action: mcp.ElicitationDecline}, nil
	}))
	defer func() {
		if err := client.Close(); err != nil {
			log.Printf("close: %v", err)
		}
	}()

	statuses, err := client.Connect(ctx, []mcp.ServerConfig{{
		Name:           "demo",
		Command:        executable,
		Env:            []string{"GOJENT_MCP_EXAMPLE_SERVER=1"},
		MaxResultBytes: 512,
	}})
	if err != nil {
		return err
	}
	for _, status := range statuses {
		fmt.Printf("server %s: %s (%s)\n", status.Name, status.Status, status.ProtocolVersion)
		if status.Status != mcp.StatusConnected {
			if status.Err != nil {
				return status.Err
			}
			return fmt.Errorf("server %s did not connect", status.Name)
		}
	}

	tools, err := client.Tools()
	if err != nil {
		return err
	}
	fmt.Println("tools:")
	for _, candidate := range tools {
		spec := candidate.Spec()
		fmt.Printf("- %s: %s\n", spec.Name, spec.Description)
	}

	echo := findTool(tools, "demo_echo")
	if echo == nil {
		return errors.New("the demo server did not expose demo_echo")
	}
	fmt.Printf("calling %s...\n", echo.Spec().Name)
	result, err := echo.Execute(ctx, tool.Call{
		ID:        "example-call",
		Name:      echo.Spec().Name,
		Arguments: json.RawMessage(`{"text":"hello from a local stdio MCP server"}`),
	})
	if err != nil {
		return err
	}
	fmt.Printf("result: %s\n", result.Text())

	mixed := findTool(tools, "demo_mixed")
	if mixed == nil {
		return errors.New("the demo server did not expose demo_mixed")
	}
	fmt.Printf("calling %s...\n", mixed.Spec().Name)
	result, err = mixed.Execute(ctx, tool.Call{
		ID:        "example-mixed",
		Name:      mixed.Spec().Name,
		Arguments: json.RawMessage(`{}`),
	})
	if err != nil {
		return err
	}
	for _, part := range result.Content {
		switch part := part.(type) {
		case *llm.TextPart:
			fmt.Printf("text part: %d bytes\n", len(part.Text))
			if strings.Contains(part.Text, mcp.TruncationMarker) {
				fmt.Println("truncation marker present")
			}
		case *llm.FilePart:
			fmt.Printf("file part: %s (%d bytes)\n", part.MIMEType, len(part.Data))
		}
	}

	greet := findTool(tools, "demo_greet")
	if greet == nil {
		return errors.New("the demo server did not expose demo_greet")
	}
	fmt.Printf("calling %s...\n", greet.Spec().Name)
	result, err = greet.Execute(ctx, tool.Call{
		ID:        "example-elicitation-call",
		Name:      greet.Spec().Name,
		Arguments: json.RawMessage(`{}`),
	})
	if err != nil {
		return err
	}
	fmt.Printf("result: %s\n", result.Text())

	if err := printContext(ctx, client); err != nil {
		return err
	}

	afterContext, err := client.Tools()
	if err != nil {
		return err
	}
	fmt.Printf("tools after context fetch: %d\n", len(afterContext))
	return nil
}

// printContext lists and reads resources, then gets a prompt. Resources and
// prompts are host APIs; they never become model tools.
func printContext(ctx context.Context, client *mcp.Client) error {
	resources, err := client.Resources(ctx, "demo")
	if err != nil {
		return err
	}
	for _, resource := range resources {
		fmt.Printf("resource %s: %s (%s)\n", resource.Name, resource.URI, resource.MIMEType)
		contents, err := client.ReadResource(ctx, "demo", resource.URI)
		if err != nil {
			return err
		}
		for _, content := range contents {
			switch part := content.Part.(type) {
			case *llm.TextPart:
				fmt.Printf("  text: %s\n", part.Text)
			case *llm.FilePart:
				fmt.Printf("  file: %s (%d bytes)\n", part.MIMEType, len(part.Data))
			default:
				fmt.Printf("  part: %s\n", content.Part.PartType())
			}
		}
	}

	templates, err := client.ResourceTemplates(ctx, "demo")
	if err != nil {
		return err
	}
	for _, template := range templates {
		fmt.Printf("template %s: %s\n", template.Name, template.URITemplate)
	}

	prompts, err := client.Prompts(ctx, "demo")
	if err != nil {
		return err
	}
	for _, prompt := range prompts {
		fmt.Printf("prompt %s: %s\n", prompt.Name, prompt.Description)
	}
	resolved, err := client.GetPrompt(ctx, "demo", "greet", map[string]string{"name": "Gojent"})
	if err != nil {
		return err
	}
	for _, message := range resolved.Messages {
		fmt.Printf("  %s: %s\n", message.Role, message.Text())
	}
	return nil
}

func findTool(tools []tool.Tool, name string) tool.Tool {
	for _, candidate := range tools {
		if candidate.Spec().Name == name {
			return candidate
		}
	}
	return nil
}

func serve() {
	server := sdk.NewServer(&sdk.Implementation{
		Name:    "gojent-mcp-example",
		Version: "1",
	}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "echo",
		Description: "Returns the input text unchanged.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
			"required": []any{"text"},
		},
	}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		var input struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(request.Params.Arguments, &input); err != nil {
			return nil, err
		}
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: input.Text}},
		}, nil
	})
	server.AddTool(&sdk.Tool{
		Name:        "mixed",
		Description: "Returns an image followed by a large text payload.",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{
			Content: []sdk.Content{
				&sdk.ImageContent{Data: []byte{0x89, 'P', 'N', 'G'}, MIMEType: "image/png"},
				&sdk.TextContent{Text: strings.Repeat("m", 2048)},
			},
		}, nil
	})

	server.AddTool(&sdk.Tool{
		Name:        "greet",
		Description: "Asks the host for a name and greets it.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if len(request.Params.InputResponses) == 0 {
			return &sdk.CallToolResult{
				InputRequests: sdk.InputRequestMap{
					"name": &sdk.ElicitParams{
						Message: "What name should the server greet?",
						RequestedSchema: map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name": map[string]any{"type": "string", "title": "Name"},
							},
							"required": []string{"name"},
						},
					},
				},
				RequestState: "greet-name",
			}, nil
		}
		response, ok := request.Params.InputResponses["name"].(*sdk.ElicitResult)
		if !ok || response.Action != "accept" {
			return &sdk.CallToolResult{
				IsError: true,
				Content: []sdk.Content{&sdk.TextContent{Text: "no name was provided"}},
			}, nil
		}
		name, _ := response.Content["name"].(string)
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: "hello " + name}},
		}, nil
	})

	server.AddResource(&sdk.Resource{
		URI:         "demo://greeting",
		Name:        "greeting",
		Description: "A greeting from the example server.",
		MIMEType:    "text/plain",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:      request.Params.URI,
			MIMEType: "text/plain",
			Text:     "hello from a resource",
		}}}, nil
	})
	server.AddResourceTemplate(&sdk.ResourceTemplate{
		URITemplate: "demo://notes/{name}",
		Name:        "note",
		Description: "One named note.",
		MIMEType:    "text/plain",
	}, func(_ context.Context, request *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI:      request.Params.URI,
			MIMEType: "text/plain",
			Text:     "note",
		}}}, nil
	})
	server.AddPrompt(&sdk.Prompt{
		Name:        "greet",
		Description: "Greets one person.",
		Arguments: []*sdk.PromptArgument{{
			Name:     "name",
			Required: true,
		}},
	}, func(_ context.Context, request *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{
			Messages: []*sdk.PromptMessage{{
				Role:    "user",
				Content: &sdk.TextContent{Text: "Hello, " + request.Params.Arguments["name"] + "!"},
			}},
		}, nil
	})

	if err := server.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}
