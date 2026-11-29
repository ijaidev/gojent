package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// PromptArgument describes one argument a prompt accepts.
type PromptArgument struct {
	// Name is the argument name used in GetPrompt.
	Name string
	// Title is the human-readable title, when the server provides one.
	Title string
	// Description explains the argument.
	Description string
	// Required reports whether the server requires the argument.
	Required bool
}

// Prompt describes one MCP prompt. Prompts are user-controlled: the host lists
// and resolves them, and they never become model tools or commands.
type Prompt struct {
	// Server is the configured server name that owns the prompt.
	Server string
	// Name is the programmatic prompt name.
	Name string
	// Title is the human-readable title, when the server provides one.
	Title string
	// Description explains the prompt.
	Description string
	// Arguments lists the prompt's arguments.
	Arguments []PromptArgument
}

// PromptResult is one resolved prompt. Its messages are ordinary Gojent
// messages and can be injected into a run as host input.
type PromptResult struct {
	// Server is the configured server name that produced the prompt.
	Server string
	// Name is the requested prompt name.
	Name string
	// Description explains the prompt, when the server provides one.
	Description string
	// Messages are the prompt messages in order.
	Messages []llm.Message
}

// Prompts returns one server's complete prompt list, following pagination. The
// list is cached and refreshed when the server signals a prompts list change or
// after Reconnect.
func (c *Client) Prompts(ctx context.Context, server string) ([]Prompt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	srv, err := c.lookupServer(server)
	if err != nil {
		return nil, err
	}
	if err := srv.lifecycle.LockContext(ctx); err != nil {
		return nil, err
	}
	defer srv.lifecycle.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	srv.mu.RLock()
	if srv.promptsLoaded {
		prompts := clonePrompts(srv.prompts)
		srv.mu.RUnlock()
		return prompts, nil
	}
	sess := srv.session
	sessionCtx := srv.sessionCtx
	srv.mu.RUnlock()
	if sess == nil {
		return nil, fmt.Errorf("mcp: server %q is not connected", server)
	}
	listCtx, cancel := c.operationContext(ctx, sessionCtx)
	defer cancel()
	listCtx, cancelCatalog := withDeadline(listCtx, srv.timeouts.Catalog)
	defer cancelCatalog()

	prompts, err := listPrompts(listCtx, server, sess)
	if err != nil {
		return nil, catalogError("list prompts", err, listCtx)
	}
	srv.mu.Lock()
	if srv.session == sess {
		srv.prompts = prompts
		srv.promptsLoaded = true
	}
	srv.mu.Unlock()
	return clonePrompts(prompts), nil
}

func listPrompts(ctx context.Context, server string, sess session) ([]Prompt, error) {
	listed, err := listAll(ctx, "prompts", func(ctx context.Context, cursor string) ([]*sdk.Prompt, string, error) {
		result, err := sess.ListPrompts(ctx, &sdk.ListPromptsParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return result.Prompts, result.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}

	prompts := make([]Prompt, 0, len(listed))
	for _, item := range listed {
		if item == nil {
			return nil, errors.New("mcp: list prompts: server returned a nil prompt")
		}
		prompt := Prompt{
			Server:      server,
			Name:        item.Name,
			Title:       item.Title,
			Description: item.Description,
			Arguments:   make([]PromptArgument, 0, len(item.Arguments)),
		}
		for _, argument := range item.Arguments {
			if argument == nil {
				return nil, errors.New("mcp: list prompts: server returned a nil prompt argument")
			}
			prompt.Arguments = append(prompt.Arguments, PromptArgument{
				Name:        argument.Name,
				Title:       argument.Title,
				Description: argument.Description,
				Required:    argument.Required,
			})
		}
		prompts = append(prompts, prompt)
	}
	return prompts, nil
}

func clonePrompts(prompts []Prompt) []Prompt {
	cloned := append([]Prompt(nil), prompts...)
	for index := range cloned {
		cloned[index].Arguments = append([]PromptArgument(nil), cloned[index].Arguments...)
	}
	return cloned
}

// GetPrompt resolves one prompt with the given arguments. The server resolves
// argument templating; every message maps to a Gojent message, content is never
// dropped silently, and empty content is reported as ErrEmptyContent.
func (c *Client) GetPrompt(ctx context.Context, server, name string, arguments map[string]string) (*PromptResult, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("mcp: get prompt: name is required")
	}
	sess, sessionCtx, err := c.sessionContext(server)
	if err != nil {
		return nil, err
	}
	getCtx, cancel := c.operationContext(ctx, sessionCtx)
	defer cancel()
	result, err := sess.GetPrompt(getCtx, &sdk.GetPromptParams{
		Name:      name,
		Arguments: cloneArguments(arguments),
	})
	if err != nil {
		if ctxErr := getCtx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("mcp: get prompt %q: %w", name, ctxErr)
		}
		return nil, fmt.Errorf("mcp: get prompt %q: %w", name, err)
	}
	if result == nil {
		return nil, fmt.Errorf("mcp: get prompt %q: server returned no result", name)
	}
	messages, err := mapPromptMessages(result.Messages)
	if err != nil {
		return nil, fmt.Errorf("mcp: get prompt %q: %w", name, err)
	}
	return &PromptResult{
		Server:      server,
		Name:        name,
		Description: result.Description,
		Messages:    messages,
	}, nil
}

func cloneArguments(arguments map[string]string) map[string]string {
	if arguments == nil {
		return nil
	}
	cloned := make(map[string]string, len(arguments))
	for name, value := range arguments {
		cloned[name] = value
	}
	return cloned
}

func mapPromptMessages(items []*sdk.PromptMessage) ([]llm.Message, error) {
	messages := make([]llm.Message, 0, len(items))
	for index, item := range items {
		if item == nil {
			return nil, fmt.Errorf("prompt message %d is nil", index)
		}
		role, err := mapPromptRole(item.Role)
		if err != nil {
			return nil, fmt.Errorf("prompt message %d: %w", index, err)
		}
		parts, err := mapPromptContent(item.Content)
		if err != nil {
			return nil, fmt.Errorf("prompt message %d: %w", index, err)
		}
		messages = append(messages, llm.Message{Role: role, Content: parts})
	}
	return messages, nil
}

func mapPromptRole(role sdk.Role) (llm.Role, error) {
	switch role {
	case "user":
		return llm.RoleUser, nil
	case "assistant":
		return llm.RoleAssistant, nil
	default:
		return "", fmt.Errorf("%w: prompt role %q", ErrUnsupportedContent, role)
	}
}

func mapPromptContent(content sdk.Content) ([]llm.Part, error) {
	switch item := content.(type) {
	case *sdk.TextContent:
		if item == nil {
			return nil, errors.New("prompt content is nil text")
		}
		if item.Text == "" {
			return nil, fmt.Errorf("%w: prompt text is empty", ErrEmptyContent)
		}
		return []llm.Part{llm.NewTextPart(item.Text)}, nil
	case *sdk.ImageContent:
		if item == nil {
			return nil, errors.New("prompt content is nil image")
		}
		if strings.TrimSpace(item.MIMEType) == "" {
			return nil, fmt.Errorf("%w: image content has no MIME type", ErrUnsupportedContent)
		}
		if len(item.Data) == 0 {
			return nil, fmt.Errorf("%w: image content has no data", ErrEmptyContent)
		}
		return []llm.Part{llm.FileFromBytes(append([]byte(nil), item.Data...), item.MIMEType)}, nil
	case *sdk.AudioContent:
		if item == nil {
			return nil, errors.New("prompt content is nil audio")
		}
		if strings.TrimSpace(item.MIMEType) == "" {
			return nil, fmt.Errorf("%w: audio content has no MIME type", ErrUnsupportedContent)
		}
		if len(item.Data) == 0 {
			return nil, fmt.Errorf("%w: audio content has no data", ErrEmptyContent)
		}
		return []llm.Part{llm.FileFromBytes(append([]byte(nil), item.Data...), item.MIMEType)}, nil
	case *sdk.EmbeddedResource:
		if item == nil {
			return nil, errors.New("prompt content is nil embedded resource")
		}
		mapped, err := mapResourceContent(item.Resource)
		if err != nil {
			return nil, fmt.Errorf("embedded resource: %w", err)
		}
		return []llm.Part{mapped.Part}, nil
	case *sdk.ResourceLink:
		if item == nil {
			return nil, errors.New("prompt content is nil resource link")
		}
		text := resourceLinkText(item)
		if text == "" {
			return nil, fmt.Errorf("%w: prompt resource link is empty", ErrEmptyContent)
		}
		return []llm.Part{llm.NewTextPart(text)}, nil
	default:
		return nil, fmt.Errorf("%w: prompt content %T", ErrUnsupportedContent, content)
	}
}

// resourceLinkText keeps a link visible to the host without fetching it or
// inventing a provider file source.
func resourceLinkText(link *sdk.ResourceLink) string {
	var builder strings.Builder
	if link.Name != "" {
		builder.WriteString(link.Name)
		builder.WriteString(": ")
	}
	builder.WriteString(link.URI)
	if link.MIMEType != "" {
		builder.WriteString(" (")
		builder.WriteString(link.MIMEType)
		builder.WriteString(")")
	}
	return builder.String()
}
