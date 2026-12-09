package main

import (
	"context"
	"regexp"
	"strconv"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/mcp/instructions"
)

// toolsCountRe finds the number of tools the handshake names.
var toolsCountRe = regexp.MustCompile(`Tools \((\d+)\)`)

// TestHandshake_NamesTheNumberOfTools — matrix row 97 (FR-018): the number
// in «Tools (N)» of the initialize answer is the length of tools/list of
// the production registration, and the instructions stay within 2048
// bytes.
func TestHandshake_NamesTheNumberOfTools(t *testing.T) {
	s := server.NewMCPServer("test", "0.1.0", server.WithToolCapabilities(false),
		server.WithInstructions(instructions.Initialize))
	mcpRegisterToolsFn(mcpDeps{})(s)
	c, err := client.NewInProcessClient(s)
	if err != nil {
		t.Fatalf("new in-process client: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	initReq := mcpgo.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcpgo.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcpgo.Implementation{Name: "test", Version: "1"}
	initRes, err := c.Initialize(ctx, initReq)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if n := len(initRes.Instructions); n > 2048 {
		t.Errorf("the initialize instructions are %d bytes, want at most 2048", n)
	}
	m := toolsCountRe.FindAllStringSubmatch(initRes.Instructions, -1)
	if len(m) != 1 {
		t.Fatalf("the instructions name the number of tools %d times, want once: %q", len(m), initRes.Instructions)
	}
	named, _ := strconv.Atoi(m[0][1])
	list, err := c.ListTools(ctx, mcpgo.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if named != len(list.Tools) {
		t.Errorf("the instructions say Tools (%d), tools/list has %d tools", named, len(list.Tools))
	}
}
