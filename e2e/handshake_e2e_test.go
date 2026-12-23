package e2e_test

import (
	"bufio"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestAClientThatFallsBackToTheOlderHandshakeIsNotRefused sends what
// OpenCode 2 sends when the answer to its first request is slow: the newer
// `server/discover`, then the older `initialize`, to the same process.
func TestAClientThatFallsBackToTheOlderHandshakeIsNotRefused(t *testing.T) {
	w, _, laptop, _, _ := captureWorld(t)
	laptop.newCheckout("https://git.example.invalid/acme/handshake.git")
	command := exec.Command(w.binary, "mcp", "--stdio", "--auto", "--agent", "claude-code")
	command.Dir, command.Env = laptop.checkout, laptop.environment()
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.AfterFunc(30*time.Second, func() { _ = command.Process.Kill() })
	defer func() {
		deadline.Stop()
		_ = input.Close()
		_ = command.Wait()
	}()
	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}}}
{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}
`); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewReader(output)
	for range 3 {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("the server stopped: %v", err)
		}
		switch {
		case strings.Contains(line, `"id":2`) && !strings.Contains(line, `"serverInfo"`):
			t.Errorf("initialize: %s", line)
		case strings.Contains(line, `"id":3`) && !strings.Contains(line, `"get_briefing"`):
			t.Errorf("tools/list: %s", line)
		}
	}
}
