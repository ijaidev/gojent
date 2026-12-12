package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxElicitationRounds bounds how many input-required results the adapter will
// answer for one tool call. The bound counts answered rounds, so a server that
// asks again after the last answer receives no further retry.
const maxElicitationRounds = 10

var (
	// ErrElicitationDeclined reports that the host declined or canceled a
	// server's input request. The tool call fails so the model sees the
	// decision, and the run continues.
	ErrElicitationDeclined = errors.New("mcp: elicitation declined")
	// ErrElicitationLimit reports that a server kept requesting input past the
	// adapter's round bound.
	ErrElicitationLimit = errors.New("mcp: elicitation round limit exceeded")
	// ErrUnsupportedInputRequest reports an input request the adapter cannot
	// answer, such as sampling or roots. The tool call fails explicitly.
	ErrUnsupportedInputRequest = errors.New("mcp: unsupported input request")
)

// ElicitationMode is how a server asks the host for input.
type ElicitationMode string

const (
	// ElicitationForm asks the host to fill a form described by a flat JSON
	// schema.
	ElicitationForm ElicitationMode = "form"
	// ElicitationURL asks the host to complete an out-of-band interaction at a
	// URL.
	ElicitationURL ElicitationMode = "url"
)

// ElicitationAction is the host's decision for an elicitation.
type ElicitationAction string

const (
	// ElicitationAccept submits the response content.
	ElicitationAccept ElicitationAction = "accept"
	// ElicitationDecline rejects the request.
	ElicitationDecline ElicitationAction = "decline"
	// ElicitationCancel dismisses the request without a decision.
	ElicitationCancel ElicitationAction = "cancel"
)

// Elicitation describes one server request for host input during a tool call.
type Elicitation struct {
	// Server is the configured server name.
	Server string
	// Mode is form or url.
	Mode ElicitationMode
	// Message is the server's prompt for the host.
	Message string
	// RequestedSchema is the flat JSON schema for a form elicitation.
	RequestedSchema map[string]any
	// URL is the host interaction URL for a URL elicitation.
	URL string
	// ElicitationID identifies a URL elicitation across completion
	// notifications. It is empty for form elicitation.
	ElicitationID string
}

// ElicitationResponse is the host's answer to an elicitation. Content is
// honored only for ElicitationAccept on form elicitation.
type ElicitationResponse struct {
	Action  ElicitationAction
	Content map[string]any
}

// ElicitationHandler asks the host for input during a tool call. It must honor
// context cancellation. A nil handler declines every request.
type ElicitationHandler func(context.Context, Elicitation) (ElicitationResponse, error)

// WithElicitationHandler configures the host handler for server input requests.
// Without it, the client advertises no elicitation capabilities and declines
// every request without blocking.
func WithElicitationHandler(handler ElicitationHandler) Option {
	return func(client *Client) {
		client.elicitationHandler = handler
	}
}

// WithElicitationModes restricts which elicitation modes the client advertises
// to MCP servers and forwards to the configured ElicitationHandler. Calling it
// with no modes disables elicitation advertisement and declines all requests.
// When omitted and WithElicitationHandler is set, both form and url modes are
// advertised.
func WithElicitationModes(modes ...ElicitationMode) Option {
	return func(client *Client) {
		client.elicitationModesSet = true
		client.elicitationForm = false
		client.elicitationURL = false
		for _, mode := range modes {
			switch mode {
			case ElicitationForm:
				client.elicitationForm = true
			case ElicitationURL:
				client.elicitationURL = true
			}
		}
	}
}

func (c *Client) elicitationModeEnabled(mode ElicitationMode) bool {
	if c.elicitationHandler == nil {
		return false
	}
	if !c.elicitationModesSet {
		return mode == ElicitationForm || mode == ElicitationURL
	}
	switch mode {
	case ElicitationForm:
		return c.elicitationForm
	case ElicitationURL:
		return c.elicitationURL
	default:
		return false
	}
}

func (c *Client) elicitationCapabilities() *sdk.ElicitationCapabilities {
	if c.elicitationHandler == nil {
		return nil
	}
	form := !c.elicitationModesSet || c.elicitationForm
	url := !c.elicitationModesSet || c.elicitationURL
	if !form && !url {
		return nil
	}
	caps := &sdk.ElicitationCapabilities{}
	if form {
		caps.Form = &sdk.FormElicitationCapabilities{}
	}
	if url {
		caps.URL = &sdk.URLElicitationCapabilities{}
	}
	return caps
}

// answerInputRequests answers one input-required round. It returns the
// responses to send with the retry and, when the host declined or canceled,
// the tool error to return after the responses are delivered. Requests are
// answered in ID order; once one is declined, the rest are declined without
// invoking the host again.
func (c *Client) answerInputRequests(ctx context.Context, serverName string, requests sdk.InputRequestMap) (responses sdk.InputResponseMap, declined, err error) {
	ids := make([]string, 0, len(requests))
	for id := range requests {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	responses = make(sdk.InputResponseMap, len(requests))

	// Validate every request before answering any of them. A mixed round is
	// unanswerable, so rejecting it must not prompt the host or send a
	// wrongly typed response.
	params := make([]*sdk.ElicitParams, len(ids))
	for index, id := range ids {
		request, ok := requests[id].(*sdk.ElicitParams)
		if !ok || request == nil {
			return nil, nil, fmt.Errorf("%w: server %q request %q (%T)", ErrUnsupportedInputRequest, serverName, id, requests[id])
		}
		params[index] = request
	}

	for index, id := range ids {
		if declined != nil {
			responses[id] = &sdk.ElicitResult{Action: string(ElicitationDecline)}
			continue
		}

		elicitation, err := mapElicitation(serverName, params[index])
		if err != nil {
			return nil, nil, fmt.Errorf("mcp: server %q request %q: %w", serverName, id, err)
		}

		response := ElicitationResponse{Action: ElicitationDecline}
		if c.elicitationModeEnabled(elicitation.Mode) {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			response, err = c.elicitationHandler(ctx, elicitation)
			if err != nil {
				return nil, nil, fmt.Errorf("mcp: server %q request %q: %w", serverName, id, err)
			}
		}

		switch response.Action {
		case ElicitationAccept:
			result := &sdk.ElicitResult{Action: "accept"}
			if elicitation.Mode == ElicitationForm {
				result.Content = response.Content
			}
			responses[id] = result
		case ElicitationDecline:
			responses[id] = &sdk.ElicitResult{Action: "decline"}
			declined = fmt.Errorf("%w: server %q request %q", ErrElicitationDeclined, serverName, id)
		case ElicitationCancel:
			responses[id] = &sdk.ElicitResult{Action: "cancel"}
			declined = fmt.Errorf("%w: server %q canceled request %q", ErrElicitationDeclined, serverName, id)
		default:
			return nil, nil, fmt.Errorf("mcp: server %q request %q: invalid elicitation action %q", serverName, id, response.Action)
		}
	}
	return responses, declined, nil
}

func mapElicitation(serverName string, params *sdk.ElicitParams) (Elicitation, error) {
	mode := ElicitationMode(params.Mode)
	if mode == "" {
		if params.URL != "" || params.ElicitationID != "" {
			mode = ElicitationURL
		} else {
			mode = ElicitationForm
		}
	}

	elicitation := Elicitation{
		Server:  serverName,
		Mode:    mode,
		Message: params.Message,
	}
	switch mode {
	case ElicitationForm:
		schema, err := elicitationSchema(params.RequestedSchema)
		if err != nil {
			return Elicitation{}, err
		}
		elicitation.RequestedSchema = schema
	case ElicitationURL:
		elicitation.URL = params.URL
		elicitation.ElicitationID = params.ElicitationID
	default:
		return Elicitation{}, fmt.Errorf("unsupported elicitation mode %q", params.Mode)
	}
	return elicitation, nil
}

func elicitationSchema(raw any) (map[string]any, error) {
	if raw == nil {
		return nil, nil
	}
	if schema, ok := raw.(map[string]any); ok {
		return cloneSchema(schema), nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("encode requested schema: %w", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(encoded, &schema); err != nil {
		return nil, fmt.Errorf("decode requested schema: %w", err)
	}
	return schema, nil
}
