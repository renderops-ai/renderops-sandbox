package agentsession

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	askUse = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"q1","name":"mcp__spawn__ask_user","input":{"question":"Which store should the cart use?","options":["Redis\nfor speed","Postgres (no new service)","Redis\nfor speed","  "]}}]},"parent_tool_use_id":null}`
	askOK  = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"q1","content":"The question is shown to the user."}]},"parent_tool_use_id":null}`
	askBad = `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"q1","content":"Permission denied","is_error":true}]},"parent_tool_use_id":null}`
)

// A question the tool accepted becomes a question event, its options cleaned
// (one line each, no blanks or repeats).
func TestDecoderTurnsAskUserIntoAQuestion(t *testing.T) {
	events, _ := decodeAll(t, lines(askUse, askOK, textLine))
	if len(events) != 2 || events[0].Type != "question" || events[0].Actor != "agent" {
		t.Fatalf("events = %+v", events)
	}
	p := events[0].Payload
	if p["text"] != "Which store should the cart use?" ||
		fmt.Sprint(p["options"]) != "[Redis for speed Postgres (no new service)]" {
		t.Fatalf("payload = %+v", p)
	}
	if events[1].Type != "message" {
		t.Fatalf("the message after the question = %+v", events[1])
	}
}

// A refused call (the tool denied or broken) asks nothing, and a turn that
// ended before the result asked nothing either.
func TestDecoderDropsAnAskUserThatDidNotRun(t *testing.T) {
	if events, _ := decodeAll(t, lines(askUse, askBad)); len(events) != 0 {
		t.Fatalf("refused call published %+v", events)
	}
	d := NewDecoder(0, decoderOpts)
	if _, err := d.Feed(0, lines(askUse), false); err != nil {
		t.Fatal(err)
	}
	d.Flush()
	for _, r := range d.Take() {
		if len(r.Events) != 0 {
			t.Fatalf("unfinished call published %+v", r.Events)
		}
	}
}

func TestQuestionBoundsItsInput(t *testing.T) {
	if question(toolInput{Question: "  "}) != nil {
		t.Fatal("an empty question was asked")
	}
	opts := []string{"a", "b", "c", "d", "e", strings.Repeat("x", 500)}
	q := question(toolInput{Question: strings.Repeat("q", 5000), Options: opts})
	// clean cuts at the limit and adds an ellipsis.
	if got := len(q.Payload["text"].(string)); got > maxQuestionBytes+len("…") {
		t.Fatalf("question is %d bytes", got)
	}
	if got := q.Payload["options"].([]any); len(got) != maxQuestionOpts || fmt.Sprint(got) != "[a b c d]" {
		t.Fatalf("options = %v", got)
	}
	long := question(toolInput{Question: "q", Options: []string{strings.Repeat("y", 500)}})
	if got := len(long.Payload["options"].([]any)[0].(string)); got > maxOptionBytes+len("…") {
		t.Fatalf("option is %d bytes", got)
	}
}

func TestMCPConfigPointsOnlyAtTheToolServer(t *testing.T) {
	p := defaultPaths(testSessionID)
	var cfg struct {
		MCPServers map[string]struct {
			Type    string
			Command string
			Args    []string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(mcpConfig(p)), &cfg); err != nil {
		t.Fatal(err)
	}
	s, ok := cfg.MCPServers["spawn"]
	if len(cfg.MCPServers) != 1 || !ok || s.Type != "stdio" || s.Command != "node" ||
		len(s.Args) != 1 || s.Args[0] != p.Base+"/tools.mjs" {
		t.Fatalf("mcp config = %+v", cfg)
	}
	var settings struct {
		Permissions struct{ Allow []string }
	}
	if err := json.Unmarshal([]byte(claudeSettings), &settings); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(settings.Permissions.Allow) != "["+askUserTool+"]" {
		t.Fatalf("settings allow %v", settings.Permissions.Allow)
	}
}

// The real tool server, run with Node: it speaks MCP over stdio (initialize,
// tools/list, tools/call) the way Claude Code drives it.
func TestToolServerSpeaksMCP(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := filepath.Join(t.TempDir(), "tools.mjs")
	if err := os.WriteFile(script, []byte(toolServer), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, script)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	out := bufio.NewScanner(stdout)
	call := func(req string) map[string]any {
		t.Helper()
		if _, err := fmt.Fprintln(stdin, req); err != nil {
			t.Fatal(err)
		}
		done := make(chan bool, 1)
		go func() { done <- out.Scan() }()
		select {
		case ok := <-done:
			if !ok {
				t.Fatalf("server closed: %v", out.Err())
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no answer to %s", req)
		}
		var resp map[string]any
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("answer %q: %v", out.Bytes(), err)
		}
		return resp
	}
	init := call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if r := init["result"].(map[string]any); r["protocolVersion"] != "2025-06-18" || r["serverInfo"].(map[string]any)["name"] != "spawn" {
		t.Fatalf("initialize = %v", init)
	}
	// A notification gets no answer; the next request's answer is the next line.
	if _, err := fmt.Fprintln(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		t.Fatal(err)
	}
	list := call(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := list["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "ask_user" {
		t.Fatalf("tools = %v", tools)
	}
	ok := call(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ask_user","arguments":{"question":"Which?","options":["A","B"]}}}`)
	if r := ok["result"].(map[string]any); r["isError"] == true || !strings.Contains(fmt.Sprint(r["content"]), "End your turn") {
		t.Fatalf("good call = %v", ok)
	}
	bad := call(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ask_user","arguments":{"question":"Which?"}}}`)
	if r := bad["result"].(map[string]any); r["isError"] != true {
		t.Fatalf("call without options = %v", bad)
	}
	if unknown := call(`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`); unknown["error"] == nil {
		t.Fatalf("unknown method = %v", unknown)
	}
}
