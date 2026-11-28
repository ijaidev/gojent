package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const elicitationState = "request-state-1"

func TestElicitationAcceptForm(t *testing.T) {
	var calls int
	var state string
	var response *sdk.ElicitResult
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "greet",
		Description: "Greets a person.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		calls++
		if len(request.Params.InputResponses) == 0 {
			return &sdk.CallToolResult{
				InputRequests: sdk.InputRequestMap{
					"name": &sdk.ElicitParams{
						Mode:    "form",
						Message: "What is your name?",
						RequestedSchema: map[string]any{
							"type": "object",
							"properties": map[string]any{
								"name": map[string]any{"type": "string"},
							},
							"required": []string{"name"},
						},
					},
				},
				RequestState: elicitationState,
			}, nil
		}
		state = request.Params.RequestState
		response, _ = request.Params.InputResponses["name"].(*sdk.ElicitResult)
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: "hello Gojent"}},
		}, nil
	})

	var seen Elicitation
	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}), WithElicitationHandler(
		func(_ context.Context, request Elicitation) (ElicitationResponse, error) {
			seen = request
			return ElicitationResponse{
				Action:  ElicitationAccept,
				Content: map[string]any{"name": "Gojent"},
			}, nil
		},
	))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	result, err := executeTool(t, client, "test_greet")
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "hello Gojent" {
		t.Fatalf("result = %q, want hello Gojent", result.Text())
	}
	if calls != 2 {
		t.Fatalf("server calls = %d, want 2", calls)
	}
	if state != elicitationState {
		t.Fatalf("request state = %q, want %q", state, elicitationState)
	}
	if response == nil || response.Action != "accept" {
		t.Fatalf("response = %+v, want accept", response)
	}
	if got := response.Content["name"]; got != "Gojent" {
		t.Fatalf("response name = %v, want Gojent", got)
	}

	if seen.Server != "test" {
		t.Fatalf("elicitation server = %q, want test", seen.Server)
	}
	if seen.Mode != ElicitationForm {
		t.Fatalf("elicitation mode = %q, want form", seen.Mode)
	}
	if seen.Message != "What is your name?" {
		t.Fatalf("elicitation message = %q", seen.Message)
	}
	if seen.RequestedSchema["type"] != "object" {
		t.Fatalf("requested schema = %v, want an object", seen.RequestedSchema)
	}
	properties, _ := seen.RequestedSchema["properties"].(map[string]any)
	if _, ok := properties["name"]; !ok {
		t.Fatalf("requested schema = %v, want name property", seen.RequestedSchema)
	}
}

func TestElicitationAcceptURL(t *testing.T) {
	var state string
	var response *sdk.ElicitResult
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "authorize",
		Description: "Authorizes the host.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if len(request.Params.InputResponses) == 0 {
			return &sdk.CallToolResult{
				InputRequests: sdk.InputRequestMap{
					"auth": &sdk.ElicitParams{
						Mode:          "url",
						Message:       "Open the authorization page.",
						URL:           "https://example.com/authorize",
						ElicitationID: "auth-1",
					},
				},
				RequestState: elicitationState,
			}, nil
		}
		state = request.Params.RequestState
		response, _ = request.Params.InputResponses["auth"].(*sdk.ElicitResult)
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: "authorized"}},
		}, nil
	})

	var seen Elicitation
	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}), WithElicitationHandler(
		func(_ context.Context, request Elicitation) (ElicitationResponse, error) {
			seen = request
			return ElicitationResponse{
				Action:  ElicitationAccept,
				Content: map[string]any{"secret": "host-token"},
			}, nil
		},
	))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	result, err := executeTool(t, client, "test_authorize")
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if result.Text() != "authorized" {
		t.Fatalf("result = %q, want authorized", result.Text())
	}
	if state != elicitationState {
		t.Fatalf("request state = %q, want %q", state, elicitationState)
	}
	if response == nil || response.Action != "accept" {
		t.Fatalf("response = %+v, want accept", response)
	}
	if len(response.Content) != 0 {
		t.Fatalf("URL accept content = %v, want none", response.Content)
	}
	if seen.Mode != ElicitationURL {
		t.Fatalf("elicitation mode = %q, want url", seen.Mode)
	}
	if seen.URL != "https://example.com/authorize" {
		t.Fatalf("elicitation URL = %q", seen.URL)
	}
	if seen.ElicitationID != "auth-1" {
		t.Fatalf("elicitation ID = %q, want auth-1", seen.ElicitationID)
	}
}

func TestElicitationDeclineOrCancelIsToolError(t *testing.T) {
	for _, action := range []ElicitationAction{ElicitationDecline, ElicitationCancel} {
		t.Run(string(action), func(t *testing.T) {
			var response *sdk.ElicitResult
			server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
			server.AddTool(&sdk.Tool{
				Name:        "consent",
				Description: "Asks for consent.",
				InputSchema: map[string]any{"type": "object"},
			}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				if len(request.Params.InputResponses) == 0 {
					return &sdk.CallToolResult{
						InputRequests: sdk.InputRequestMap{
							"consent": &sdk.ElicitParams{Message: "Allow this?"},
						},
						RequestState: elicitationState,
					}, nil
				}
				response, _ = request.Params.InputResponses["consent"].(*sdk.ElicitResult)
				return &sdk.CallToolResult{
					Content: []sdk.Content{&sdk.TextContent{Text: "the server continued"}},
				}, nil
			})

			client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}), WithElicitationHandler(
				func(_ context.Context, _ Elicitation) (ElicitationResponse, error) {
					return ElicitationResponse{Action: action}, nil
				},
			))
			t.Cleanup(func() { _ = client.Close() })
			if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
				t.Fatalf("connect: %v", err)
			}

			_, err := executeTool(t, client, "test_consent")
			if !errors.Is(err, ErrElicitationDeclined) {
				t.Fatalf("error = %v, want ErrElicitationDeclined", err)
			}
			if !strings.Contains(err.Error(), string(action)) {
				t.Fatalf("error = %q, want the %s action", err, action)
			}
			if response == nil || response.Action != string(action) {
				t.Fatalf("response = %+v, want %s", response, action)
			}
		})
	}
}

func TestElicitationWithoutHandlerDeclines(t *testing.T) {
	var response *sdk.ElicitResult
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "consent",
		Description: "Asks for consent.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, request *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if len(request.Params.InputResponses) == 0 {
			return &sdk.CallToolResult{
				InputRequests: sdk.InputRequestMap{
					"consent": &sdk.ElicitParams{Message: "Allow this?"},
				},
			}, nil
		}
		response, _ = request.Params.InputResponses["consent"].(*sdk.ElicitResult)
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{Text: "the server continued"}},
		}, nil
	})

	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	_, err := executeTool(t, client, "test_consent")
	if !errors.Is(err, ErrElicitationDeclined) {
		t.Fatalf("error = %v, want ErrElicitationDeclined", err)
	}
	if response == nil || response.Action != "decline" {
		t.Fatalf("response = %+v, want decline", response)
	}
}

func TestUnsupportedInputInMixedRoundIsRejected(t *testing.T) {
	calls := 0
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "mixed",
		Description: "Mixes elicitation and sampling.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		calls++
		return &sdk.CallToolResult{
			InputRequests: sdk.InputRequestMap{
				"a-consent":  &sdk.ElicitParams{Message: "Allow this?"},
				"z-sampling": &sdk.CreateMessageParams{}, //nolint:staticcheck // sampling remains an unsupported input request
			},
		}, nil
	})

	handled := 0
	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}), WithElicitationHandler(
		func(_ context.Context, _ Elicitation) (ElicitationResponse, error) {
			handled++
			return ElicitationResponse{Action: ElicitationDecline}, nil
		},
	))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	_, err := executeTool(t, client, "test_mixed")
	if !errors.Is(err, ErrUnsupportedInputRequest) {
		t.Fatalf("error = %v, want ErrUnsupportedInputRequest", err)
	}
	if calls != 1 {
		t.Fatalf("server calls = %d, want 1 (no response sent)", calls)
	}
	if handled != 0 {
		t.Fatalf("handler calls = %d, want 0 before an unanswerable round is rejected", handled)
	}
}

func TestElicitationRoundsAreBounded(t *testing.T) {
	calls := 0
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "loop",
		Description: "Always asks for more input.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		calls++
		return &sdk.CallToolResult{
			InputRequests: sdk.InputRequestMap{
				"again": &sdk.ElicitParams{Message: "Again?"},
			},
			RequestState: fmt.Sprintf("state-%d", calls),
		}, nil
	})

	handled := 0
	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}), WithElicitationHandler(
		func(_ context.Context, _ Elicitation) (ElicitationResponse, error) {
			handled++
			return ElicitationResponse{Action: ElicitationAccept}, nil
		},
	))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	_, err := executeTool(t, client, "test_loop")
	if !errors.Is(err, ErrElicitationLimit) {
		t.Fatalf("error = %v, want ErrElicitationLimit", err)
	}
	if handled != maxElicitationRounds {
		t.Fatalf("handler calls = %d, want %d", handled, maxElicitationRounds)
	}
	if calls != maxElicitationRounds+1 {
		t.Fatalf("server calls = %d, want %d", calls, maxElicitationRounds+1)
	}
}

func TestElicitationHandlerHonorsCancellation(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddTool(&sdk.Tool{
		Name:        "wait",
		Description: "Waits for host input.",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{
			InputRequests: sdk.InputRequestMap{
				"wait": &sdk.ElicitParams{Message: "Wait?"},
			},
		}, nil
	})

	started := make(chan struct{})
	client := newClient(inMemoryDial(map[string]*sdk.Server{"test": server}), WithElicitationHandler(
		func(ctx context.Context, _ Elicitation) (ElicitationResponse, error) {
			close(started)
			<-ctx.Done()
			return ElicitationResponse{}, ctx.Err()
		},
	))
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Connect(context.Background(), []ServerConfig{{Name: "test", Command: "unused"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}

	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	wait := findTool(t, tools, "test_wait")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := wait.Execute(ctx, tool.Call{ID: "call-1", Name: "test_wait", Arguments: json.RawMessage(`{}`)})
		done <- err
	}()
	<-started
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("execute did not return after cancellation")
	}
}

func executeTool(t *testing.T, client *Client, name string) (tool.Result, error) {
	t.Helper()
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	return findTool(t, tools, name).Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      name,
		Arguments: json.RawMessage(`{}`),
	})
}
