package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/langazov/gocode-go/internal/tool"
)

// This file tests the local (stdio) connect path against a *real*
// subprocess: the test binary re-execs itself with an env var that makes it
// act as a tiny MCP stdio server instead of running tests, mirroring how
// TS's tests would spawn a real local MCP server rather than mocking the
// transport.

const stdioServerEnv = "GOCODE_MCP_TEST_STDIO_SERVER"

// stdioServerCrash is the stdioServerEnv value for a server that completes
// the handshake, answers tools/list, and then exits: the crash-after-connect
// loop the reconnect backoff has to survive. stdioServerLogEnv names a file
// it appends each start's time to, so a test can see how often it was run.
const (
	stdioServerCrash  = "crash"
	stdioServerLogEnv = "GOCODE_MCP_TEST_STDIO_SERVER_LOG"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(stdioServerEnv); mode != "" {
		runTestStdioServer(mode)
		os.Exit(0)
	}
	// Isolate the data dir for the whole package: the usage store
	// (usage.go) is read on every disabled/failed connect and written on
	// every successful one, so without this the package's tests would
	// read and write the developer's real mcp-usage.json. Tests that need
	// their own store (usage round-trips) override the env per-test with
	// t.Setenv, which restores this value on exit.
	if os.Getenv("XDG_DATA_HOME") == "" {
		dir, err := os.MkdirTemp("", "gocode-mcp-test-data-")
		if err != nil {
			os.Exit(1)
		}
		defer os.RemoveAll(dir)
		os.Setenv("XDG_DATA_HOME", dir)
	}
	os.Exit(m.Run())
}

func runTestStdioServer(mode string) {
	if path := os.Getenv(stdioServerLogEnv); path != "" {
		if file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			fmt.Fprintln(file, time.Now().UnixNano())
			file.Close()
		}
	}
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-stdio-server", Version: "v0.0.1"}, nil)
	if mode == stdioServerCrash {
		// Exit only once the tool list has been served, so the client's
		// connect succeeds every time and the drop is a drop, not a failed
		// connect.
		server.AddReceivingMiddleware(func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
			return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
				result, err := next(ctx, method, req)
				if method == "tools/list" {
					go func() {
						time.Sleep(50 * time.Millisecond)
						os.Exit(0)
					}()
				}
				return result, err
			}
		})
	}
	server.AddTool(&sdkmcp.Tool{
		Name:        "add",
		Description: "adds two numbers",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"number"}}}`),
	}, func(_ context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		var args struct{ A, B float64 }
		_ = json.Unmarshal(req.Params.Arguments, &args)
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: strconv.FormatInt(int64(args.A+args.B), 10)}}}, nil
	})
	_ = server.Run(context.Background(), &sdkmcp.StdioTransport{})
}

func TestServiceConnectLocalStdioSubprocess(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	svc := NewService(t.TempDir())
	defer svc.Close()

	status := svc.Connect(context.Background(), "local", ServerConfig{
		Type:        "local",
		Command:     []string{self},
		Environment: map[string]string{stdioServerEnv: "1"},
	})
	if status.Status != "connected" {
		t.Fatalf("expected connected, got %+v", status)
	}

	registry := tool.NewRegistry()
	svc.RegisterTools(registry)
	name := ToolName("local", "add")
	got, ok := registry.Get(name)
	if !ok {
		t.Fatalf("expected tool %q registered, got %v", name, registry.Names())
	}
	out, err := got.Execute(context.Background(), map[string]any{"a": 2, "b": 3})
	if err != nil {
		t.Fatal(err)
	}
	if out != "5" {
		t.Fatalf("Execute() = %q, want %q", out, "5")
	}
}
