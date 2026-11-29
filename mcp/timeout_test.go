package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ijaidev/gojent/core/tool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const timeoutTestLimit = 20 * time.Millisecond

func TestTimeoutsResolveDefaults(t *testing.T) {
	got := (Timeouts{}).resolve()
	if got.Connect != DefaultConnectTimeout {
		t.Fatalf("connect = %v, want %v", got.Connect, DefaultConnectTimeout)
	}
	if got.Catalog != DefaultCatalogTimeout {
		t.Fatalf("catalog = %v, want %v", got.Catalog, DefaultCatalogTimeout)
	}
	if got.Call != DefaultCallTimeout {
		t.Fatalf("call = %v, want %v", got.Call, DefaultCallTimeout)
	}

	disabled := (Timeouts{Connect: -1, Catalog: -1, Call: -1}).resolve()
	if disabled.Connect != -1 || disabled.Catalog != -1 || disabled.Call != -1 {
		t.Fatalf("negative timeouts = %#v, want them preserved", disabled)
	}
}

func TestConnectDeadlineFailsOneServerAndKeepsTheOther(t *testing.T) {
	healthy := &fakeSession{list: func(context.Context) (*sdk.ListToolsResult, error) {
		return &sdk.ListToolsResult{Tools: []*sdk.Tool{{
			Name:        "echo",
			Description: "Echo text.",
			InputSchema: map[string]any{"type": "object"},
		}}}, nil
	}}
	late := &fakeSession{}
	client := newClient(func(ctx context.Context, config ServerConfig, _ notifications) (session, error) {
		if config.Name == "slow" {
			// Return a session late; Connect must still enforce the deadline
			// and close it.
			<-ctx.Done()
			return late, nil
		}
		return healthy, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{
		{Name: "slow", Command: "unused", Timeouts: Timeouts{Connect: timeoutTestLimit}},
		{Name: "fast", Command: "unused"},
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusFailed {
		t.Fatalf("slow status = %q, want failed", statuses[0].Status)
	}
	if !errors.Is(statuses[0].Err, ErrTimeout) {
		t.Fatalf("slow error = %v, want ErrTimeout", statuses[0].Err)
	}
	if !errors.Is(statuses[0].Err, context.DeadlineExceeded) {
		t.Fatalf("slow error = %v, want context.DeadlineExceeded", statuses[0].Err)
	}
	if statuses[1].Status != StatusConnected {
		t.Fatalf("fast status = %q, want connected: %v", statuses[1].Status, statuses[1].Err)
	}
	if !late.isClosed() {
		t.Fatal("session returned after the connect deadline was not closed")
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	if got := toolNames(tools); !equalStrings(got, []string{"fast_echo"}) {
		t.Fatalf("tools = %v, want [fast_echo]", got)
	}
}

func TestCatalogDeadlineClosesSession(t *testing.T) {
	sess := &fakeSession{list: func(ctx context.Context) (*sdk.ListToolsResult, error) {
		// Return a listing late; Connect must still enforce the deadline and
		// close the session.
		<-ctx.Done()
		return &sdk.ListToolsResult{}, nil
	}}
	client := newClient(func(_ context.Context, _ ServerConfig, _ notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	statuses, err := client.Connect(context.Background(), []ServerConfig{{
		Name:     "slow",
		Command:  "unused",
		Timeouts: Timeouts{Catalog: timeoutTestLimit},
	}})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if statuses[0].Status != StatusFailed {
		t.Fatalf("status = %q, want failed", statuses[0].Status)
	}
	if !errors.Is(statuses[0].Err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", statuses[0].Err)
	}
	if !errors.Is(statuses[0].Err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", statuses[0].Err)
	}
	if !sess.isClosed() {
		t.Fatal("session was not closed after the catalog deadline")
	}
	if got := sess.calls(); got != 1 {
		t.Fatalf("close calls = %d, want 1", got)
	}
}

func TestCallDeadlineAndReuse(t *testing.T) {
	var calls atomic.Int32
	sess := &fakeSession{
		list: func(context.Context) (*sdk.ListToolsResult, error) {
			return &sdk.ListToolsResult{Tools: []*sdk.Tool{{
				Name:        "slow",
				Description: "Blocks once.",
				InputSchema: map[string]any{"type": "object"},
			}}}, nil
		},
		call: func(ctx context.Context, _ *sdk.CallToolParams) (*sdk.CallToolResult, error) {
			if calls.Add(1) == 1 {
				// Return a result late; the adapter must still report a
				// timeout instead of using it.
				<-ctx.Done()
				return &sdk.CallToolResult{
					Content: []sdk.Content{&sdk.TextContent{Text: "late"}},
				}, nil
			}
			return &sdk.CallToolResult{
				Content: []sdk.Content{&sdk.TextContent{Text: "ok"}},
			}, nil
		},
	}
	client := newClient(func(_ context.Context, _ ServerConfig, _ notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:     "test",
		Command:  "unused",
		Timeouts: Timeouts{Call: timeoutTestLimit},
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	slow := findTool(t, tools, "test_slow")

	first, err := slow.Execute(context.Background(), tool.Call{
		ID:        "call-1",
		Name:      "test_slow",
		Arguments: json.RawMessage(`{}`),
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
	if len(first.Content) != 0 || first.Data != nil {
		t.Fatalf("late result = %#v, want an empty result", first)
	}

	result, err := slow.Execute(context.Background(), tool.Call{
		ID:        "call-2",
		Name:      "test_slow",
		Arguments: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("execute after timeout: %v", err)
	}
	if got := result.Text(); got != "ok" {
		t.Fatalf("result = %q, want ok", got)
	}
}

func TestCallWithExpiredCallerDeadlineMatchesTimeout(t *testing.T) {
	sess := &fakeSession{list: func(context.Context) (*sdk.ListToolsResult, error) {
		return &sdk.ListToolsResult{Tools: []*sdk.Tool{{
			Name:        "echo",
			Description: "Echo text.",
			InputSchema: map[string]any{"type": "object"},
		}}}, nil
	}}
	client := newClient(func(_ context.Context, _ ServerConfig, _ notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:    "test",
		Command: "unused",
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = findTool(t, tools, "test_echo").Execute(ctx, tool.Call{
		ID:        "call-1",
		Name:      "test_echo",
		Arguments: json.RawMessage(`{}`),
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context.DeadlineExceeded", err)
	}
}

func TestCallHonorsEarlierCallerDeadline(t *testing.T) {
	release := make(chan struct{})
	sess := &fakeSession{
		list: func(context.Context) (*sdk.ListToolsResult, error) {
			return &sdk.ListToolsResult{Tools: []*sdk.Tool{{
				Name:        "slow",
				Description: "Blocks.",
				InputSchema: map[string]any{"type": "object"},
			}}}, nil
		},
		call: func(ctx context.Context, _ *sdk.CallToolParams) (*sdk.CallToolResult, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return nil, errors.New("released by watchdog")
			}
		},
	}
	client := newClient(func(_ context.Context, _ ServerConfig, _ notifications) (session, error) {
		return sess, nil
	})
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Connect(context.Background(), []ServerConfig{{
		Name:     "test",
		Command:  "unused",
		Timeouts: Timeouts{Call: time.Hour},
	}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tools, err := client.Tools()
	if err != nil {
		t.Fatalf("tools: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeoutTestLimit)
	defer cancel()
	slowTool := findTool(t, tools, "test_slow")
	callDone := make(chan error, 1)
	go func() {
		_, err := slowTool.Execute(ctx, tool.Call{
			ID:        "call-1",
			Name:      "test_slow",
			Arguments: json.RawMessage(`{}`),
		})
		callDone <- err
	}()

	select {
	case err = <-callDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("error = %v, want ErrTimeout", err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Execute did not return after the caller deadline")
	}
}
