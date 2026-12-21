// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alibaba/open-code-review/internal/llm"
)

func TestParseFlags_CodeMode(t *testing.T) {
	revDefault, err := parseReviewFlags(nil)
	if err != nil {
		t.Fatalf("parseReviewFlags default: %v", err)
	}
	if !revDefault.codeMode {
		t.Fatal("review --code-mode should default to true")
	}

	revDisabled, err := parseReviewFlags([]string{"--code-mode=false"})
	if err != nil {
		t.Fatalf("parseReviewFlags --code-mode=false: %v", err)
	}
	if revDisabled.codeMode {
		t.Fatal("review --code-mode=false should set codeMode=false")
	}

	scanDefault, err := parseScanFlags(nil)
	if err != nil {
		t.Fatalf("parseScanFlags default: %v", err)
	}
	if !scanDefault.codeMode {
		t.Fatal("scan --code-mode should default to true")
	}

	scanDisabled, err := parseScanFlags([]string{"--code-mode=false"})
	if err != nil {
		t.Fatalf("parseScanFlags --code-mode=false: %v", err)
	}
	if scanDisabled.codeMode {
		t.Fatal("scan --code-mode=false should set codeMode=false")
	}
}

func TestReviewCodeModeEndToEnd(t *testing.T) {
	repo, _ := initRepoWithCommit(t, "base")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n\nfunc Value() int {\n\treturn 1\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "helper.go"), []byte("package app\n\nfunc Helper() int {\n\treturn 42\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	retryTestGit(t, repo, "add", "app.go", "helper.go")
	retryTestGit(t, repo, "commit", "-qm", "initial")

	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n\nfunc Value() int {\n\treturn Helper() + 99\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	retryTestGit(t, repo, "add", "app.go")
	retryTestGit(t, repo, "commit", "-qm", "update value")

	var round atomic.Int32
	var seenToolResult string
	startFakeLLM(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var req struct {
			System any `json:"system"`
			Tools  []struct {
				Name string `json:"name"`
			} `json:"tools"`
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("unmarshal request: %v", err)
			return
		}

		var toolNames []string
		for _, td := range req.Tools {
			toolNames = append(toolNames, td.Name)
		}
		wantTools := []string{"task_done", "code_comment", "execute_code"}
		if !reflect.DeepEqual(toolNames, wantTools) {
			t.Errorf("request tools = %v, want %v", toolNames, wantTools)
		}
		if !bytes.Contains(body, []byte("## Code Mode")) {
			t.Error("expected Code Mode guidance in system prompt")
		}

		w.Header().Set("Content-Type", "application/json")
		switch round.Add(1) {
		case 1:
			script := `
const oldApp = file_read({ file_path: "app.go", side: "old" });
const newApp = file_read({ file_path: "app.go", side: "new" });
const found = file_find({ query_name: "helper" });
const hits = code_search({ search_text: "Helper" });
const diff = file_read_diff({ path_array: ["app.go"] });
return JSON.stringify({
  hasOld: oldApp.indexOf("return 1") >= 0,
  hasNew: newApp.indexOf("return Helper() + 99") >= 0,
  hasHelperFile: found.indexOf("helper.go") >= 0,
  hasSearchHit: hits.indexOf("helper.go") >= 0,
  hasDiff: diff.indexOf("+	return Helper() + 99") >= 0
});
`
			inputJSON, _ := json.Marshal(map[string]any{"code": script})
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[{"type":"tool_use","id":"tu_exec","name":"execute_code","input":` + string(inputJSON) + `}],"stop_reason":"tool_use","usage":{"input_tokens":50,"output_tokens":30}}`))
		default:
			seenToolResult = string(body)
			_, _ = w.Write([]byte(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-test","content":[{"type":"tool_use","id":"tu_done","name":"task_done","input":{"state":"DONE"}}],"stop_reason":"tool_use","usage":{"input_tokens":60,"output_tokens":10}}`))
		}
	}))

	stdoutJSON, stderr, err := runReviewCapturingBoth(t, repo, "json", "--effort", "low", "--no-filter")
	if err != nil {
		t.Fatalf("review --code-mode failed: %v\nstderr: %s", err, stderr)
	}

	if round.Load() != 2 {
		t.Fatalf("expected 2 LLM rounds, got %d", round.Load())
	}
	for _, want := range []string{`"hasOld":true`, `"hasNew":true`, `"hasHelperFile":true`, `"hasSearchHit":true`, `"hasDiff":true`} {
		if !strings.Contains(seenToolResult, want) && !strings.Contains(seenToolResult, strings.ReplaceAll(want, `"`, `\"`)) {
			t.Errorf("round 2 request missing execute_code result %s; body=%s", want, seenToolResult)
		}
	}

	var report struct {
		ToolCalls struct {
			Total  int64            `json:"total"`
			ByTool map[string]int64 `json:"by_tool"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal([]byte(stdoutJSON), &report); err != nil {
		t.Fatalf("unmarshal stdout JSON: %v\n%s", err, stdoutJSON)
	}
	if report.ToolCalls.ByTool["execute_code"] != 1 {
		t.Fatalf("tool_calls = %+v, want execute_code=1", report.ToolCalls)
	}
}

func TestScanCodeModeEndToEnd(t *testing.T) {
	freshOCRHome(t)
	var round atomic.Int32
	var toolResult string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var names []string
		for _, def := range req.Tools {
			names = append(names, def.Function.Name)
		}
		wantNames := []string{"task_done", "code_comment", "execute_code"}
		if !reflect.DeepEqual(names, wantNames) {
			t.Errorf("scan tools = %v, want %v", names, wantNames)
		}

		w.Header().Set("Content-Type", "application/json")
		switch round.Add(1) {
		case 1:
			argsJSON, _ := json.Marshal(map[string]any{
				"code": `return JSON.stringify({ hasDiff: typeof file_read_diff !== "undefined", content: file_read("main.go") });`,
			})
			argsStr, _ := json.Marshal(string(argsJSON))
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"execute_code","arguments":` + string(argsStr) + `}}]},"finish_reason":"tool_calls"}]}`))
		default:
			for _, m := range req.Messages {
				if m.Role == "tool" && m.ToolCallID == "c1" {
					toolResult, _ = m.Content.(string)
				}
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"done","type":"function","function":{"name":"task_done","arguments":"{\"state\":\"DONE\"}"}}]},"finish_reason":"tool_calls"}]}`))
		}
	}))
	defer server.Close()
	t.Setenv("OCR_LLM_URL", server.URL+"/v1/chat/completions")
	t.Setenv("OCR_LLM_TOKEN", "test-token")
	t.Setenv("OCR_LLM_MODEL", "test-model")
	t.Setenv("OCR_LLM_PROTOCOL", "openai")
	t.Setenv("OCR_USE_ANTHROPIC", "false")

	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, err := parseScanFlags([]string{
		"--repo", repoDir, "--path", "main.go", "--concurrency", "1",
		"--no-plan", "--no-dedup", "--no-summary", "--format", "json", "--audience", "agent",
	})
	if err != nil {
		t.Fatalf("parseScanFlags: %v", err)
	}
	if err := executeScanContext(t.Context(), opts); err != nil {
		t.Fatalf("executeScanContext: %v", err)
	}
	if !strings.Contains(toolResult, `"hasDiff":false`) || !strings.Contains(toolResult, "func main()") {
		t.Fatalf("unexpected scan execute_code tool result: %q", toolResult)
	}
}
