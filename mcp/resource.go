package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ijaidev/gojent/core/llm"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Resource describes one MCP resource. Resources are application-controlled:
// the host lists and reads them, and they never enter the model's tool list.
type Resource struct {
	// Server is the configured server name that owns the resource.
	Server string
	// URI identifies the resource.
	URI string
	// Name is the programmatic resource name.
	Name string
	// Title is the human-readable title, when the server provides one.
	Title string
	// Description explains the resource.
	Description string
	// MIMEType is the resource's media type, when known.
	MIMEType string
	// Size is the raw content size in bytes, when known.
	Size int64
}

// ResourceTemplate describes one MCP URI template.
type ResourceTemplate struct {
	// Server is the configured server name that owns the template.
	Server string
	// URITemplate is an RFC 6570 URI template.
	URITemplate string
	// Name is the programmatic template name.
	Name string
	// Title is the human-readable title, when the server provides one.
	Title string
	// Description explains the template.
	Description string
	// MIMEType is the media type shared by matching resources, when known.
	MIMEType string
}

// ErrEmptyContent reports MCP content with no payload. Empty content cannot be
// represented as a valid Gojent part, so it is an explicit error instead.
var ErrEmptyContent = errors.New("mcp: empty content")

// ResourceContent is one body returned by ReadResource. Text content maps to a
// text part and binary content maps to a file part with a MIME type. Empty
// content is an error rather than an invalid part.
type ResourceContent struct {
	// URI identifies the resource this content belongs to.
	URI string
	// MIMEType is the content media type, when known.
	MIMEType string
	// Part is the mapped Gojent part.
	Part llm.Part
}

// Resources returns one server's complete resource list, following pagination.
func (c *Client) Resources(ctx context.Context, server string) ([]Resource, error) {
	sess, err := c.session(server)
	if err != nil {
		return nil, err
	}
	listed, err := listAll(ctx, "resources", func(ctx context.Context, cursor string) ([]*sdk.Resource, string, error) {
		result, err := sess.ListResources(ctx, &sdk.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return result.Resources, result.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}

	resources := make([]Resource, 0, len(listed))
	for _, item := range listed {
		if item == nil {
			return nil, errors.New("mcp: list resources: server returned a nil resource")
		}
		resources = append(resources, Resource{
			Server:      server,
			URI:         item.URI,
			Name:        item.Name,
			Title:       item.Title,
			Description: item.Description,
			MIMEType:    item.MIMEType,
			Size:        item.Size,
		})
	}
	return resources, nil
}

// ResourceTemplates returns one server's complete resource template list,
// following pagination.
func (c *Client) ResourceTemplates(ctx context.Context, server string) ([]ResourceTemplate, error) {
	sess, err := c.session(server)
	if err != nil {
		return nil, err
	}
	listed, err := listAll(ctx, "resource templates", func(ctx context.Context, cursor string) ([]*sdk.ResourceTemplate, string, error) {
		result, err := sess.ListResourceTemplates(ctx, &sdk.ListResourceTemplatesParams{Cursor: cursor})
		if err != nil {
			return nil, "", err
		}
		return result.ResourceTemplates, result.NextCursor, nil
	})
	if err != nil {
		return nil, err
	}

	templates := make([]ResourceTemplate, 0, len(listed))
	for _, item := range listed {
		if item == nil {
			return nil, errors.New("mcp: list resource templates: server returned a nil template")
		}
		templates = append(templates, ResourceTemplate{
			Server:      server,
			URITemplate: item.URITemplate,
			Name:        item.Name,
			Title:       item.Title,
			Description: item.Description,
			MIMEType:    item.MIMEType,
		})
	}
	return templates, nil
}

// ReadResource reads one resource from a server. Every returned content maps to
// a text part or a file part with a MIME type; content is never dropped, and
// empty payloads are reported as ErrEmptyContent.
func (c *Client) ReadResource(ctx context.Context, server, uri string) ([]ResourceContent, error) {
	if strings.TrimSpace(uri) == "" {
		return nil, errors.New("mcp: read resource: uri is required")
	}
	sess, err := c.session(server)
	if err != nil {
		return nil, err
	}
	result, err := sess.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("mcp: read resource %q: %w", uri, ctxErr)
		}
		return nil, fmt.Errorf("mcp: read resource %q: %w", uri, err)
	}
	if result == nil {
		return nil, fmt.Errorf("mcp: read resource %q: server returned no result", uri)
	}

	contents := make([]ResourceContent, 0, len(result.Contents))
	for _, item := range result.Contents {
		content, err := mapResourceContent(item)
		if err != nil {
			return nil, fmt.Errorf("mcp: read resource %q: %w", uri, err)
		}
		contents = append(contents, content)
	}
	return contents, nil
}

func mapResourceContent(item *sdk.ResourceContents) (ResourceContent, error) {
	if item == nil {
		return ResourceContent{}, errors.New("server returned nil content")
	}
	content := ResourceContent{URI: item.URI, MIMEType: item.MIMEType}
	if item.Blob != nil {
		if len(item.Blob) == 0 {
			return ResourceContent{}, fmt.Errorf("%w: resource %q has an empty binary payload", ErrEmptyContent, item.URI)
		}
		if content.MIMEType == "" {
			content.MIMEType = "application/octet-stream"
		}
		content.Part = llm.FileFromBytes(append([]byte(nil), item.Blob...), content.MIMEType)
		return content, nil
	}
	if item.Text == "" {
		return ResourceContent{}, fmt.Errorf("%w: resource %q has empty text", ErrEmptyContent, item.URI)
	}
	content.Part = llm.NewTextPart(item.Text)
	return content, nil
}
