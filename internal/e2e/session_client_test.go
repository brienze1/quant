package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// writeFakeInteractiveClaude writes a fake interactive `claude` CLI: it prints
// a ready banner and then echoes stdin lines forever. Configured as the CLI
// binary so claude-type sessions can spawn without the real CLI.
func writeFakeInteractiveClaude(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "fake-claude-interactive.sh")
	script := `#!/bin/bash
echo "FAKE-CLAUDE-READY"
while IFS= read -r line; do
  echo "got: $line"
done
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake interactive claude: %v", err)
	}
	return path
}

// sessionClient is an MCP client whose requests carry the X-Quant-Session
// header, so the server treats them as coming from inside that session.
type sessionClient struct {
	t      *testing.T
	ctx    context.Context
	client *mcpclient.Client
}

func newSessionClient(t *testing.T, h *harness, sessionID string) *sessionClient {
	t.Helper()

	ctx := context.Background()
	url := fmt.Sprintf("http://localhost:%d/mcp", h.server.Port())

	// Real sessions authenticate with the token quant minted for them; the id
	// alone is not accepted, exactly as for a spawned claude process.
	headers := map[string]string{"X-Quant-Session": sessionID}
	if session, err := h.injector.SessionManager().GetSession(sessionID); err == nil && session != nil && session.McpToken != "" {
		headers["X-Quant-Session-Token"] = session.McpToken
	}

	client, err := mcpclient.NewStreamableHttpClient(url,
		transport.WithHTTPHeaders(headers),
	)
	if err != nil {
		t.Fatalf("NewStreamableHttpClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	if err := client.Start(ctx); err != nil {
		t.Fatalf("client.Start: %v", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "quant-e2e-session", Version: "1.0.0"}
	if _, err := client.Initialize(ctx, initReq); err != nil {
		t.Fatalf("client.Initialize: %v", err)
	}

	return &sessionClient{t: t, ctx: ctx, client: client}
}

func (c *sessionClient) call(tool string, args map[string]any) map[string]any {
	c.t.Helper()
	text := c.callRaw(tool, args, false)
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		c.t.Fatalf("tool %s: result is not a JSON object: %v\nraw: %s", tool, err, text)
	}
	return m
}

func (c *sessionClient) callRaw(tool string, args map[string]any, wantError bool) string {
	c.t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Name = tool
	if args != nil {
		req.Params.Arguments = args
	}
	res, err := c.client.CallTool(c.ctx, req)
	if err != nil {
		c.t.Fatalf("CallTool(%s) transport error: %v", tool, err)
	}
	text := firstText(c.t, res)
	if wantError && !res.IsError {
		c.t.Fatalf("tool %s expected an error result, got success: %s", tool, text)
	}
	if !wantError && res.IsError {
		c.t.Fatalf("tool %s returned error result: %s", tool, text)
	}
	return text
}

// waitForSessionOutput polls get_session_output until it contains want or the
// timeout elapses. Returns the last output and whether want was found.
func waitForSessionOutput(h *harness, sessionID, want string, timeout time.Duration) (string, bool) {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = h.callRaw("get_session_output", map[string]any{"id": sessionID, "lines": float64(0)}, false)
		if strings.Contains(last, want) {
			return last, true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last, false
}

// TestListSessionsByName covers the name filter on list_sessions: a
// case-insensitive substring match.
func TestListSessionsByName(t *testing.T) {
	t.Setenv("SHELL", "/bin/bash")
	h := newHarness(t)
	h.injector.ProcessManager().UpdateCliBinaryConfig(writeFakeInteractiveClaude(t, t.TempDir()), nil)

	repo, err := h.injector.RepoManager().OpenRepo("byname-repo", t.TempDir(), h.wsID)
	if err != nil {
		t.Fatalf("OpenRepo: %v", err)
	}

	mk := func(name string) string {
		created := h.call("create_session", map[string]any{"name": name, "sessionType": "claude", "repoId": repo.ID, "taskTag": name})
		id, _ := created["id"].(string)
		if id == "" {
			t.Fatalf("create_session %s returned no id: %v", name, created)
		}
		return id
	}
	mk("byname-other")
	widgetID := mk("team-widget")
	mk("unrelated")

	listText := h.callRaw("list_sessions", map[string]any{"name": "WIDGET"}, false)
	var arr []map[string]any
	if err := json.Unmarshal([]byte(listText), &arr); err != nil {
		t.Fatalf("list_sessions result is not a JSON array: %v\nraw: %s", err, listText)
	}
	if len(arr) != 1 {
		t.Fatalf("name filter should match exactly one session, got %d: %s", len(arr), listText)
	}
	if got, _ := arr[0]["id"].(string); got != widgetID {
		t.Fatalf("name filter returned the wrong session: %v", arr[0])
	}
}
