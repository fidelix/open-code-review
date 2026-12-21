// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package toolsconfig

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alibaba/open-code-review/internal/llm"
)

func TestWithCodeMode_ReviewComparisonAndSnapshot(t *testing.T) {
	entries, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	base, err := Resolve(entries, []string{"task_done", "code_comment", "code_search", "file_read", "file_read_diff", "file_find"})
	if err != nil {
		t.Fatal(err)
	}
	base = append(base, llm.ToolDef{
		Type: "function",
		Function: llm.FunctionDef{
			Name:        "mcp_custom_tool",
			Description: "Custom MCP tool",
			Parameters:  map[string]any{"type": "object"},
		},
	})
	before, _ := json.Marshal(base)

	for _, tc := range []struct {
		sideSource  string
		wantSnippet string
	}{
		{"comparison", "frozen comparison base"},
		{"snapshot", "captured workspace snapshot"},
	} {
		t.Run(tc.sideSource, func(t *testing.T) {
			got, err := WithCodeMode(base, tc.sideSource)
			if err != nil {
				t.Fatalf("WithCodeMode: %v", err)
			}
			wantNames := []string{"task_done", "code_comment", "execute_code", "mcp_custom_tool"}
			var gotNames []string
			for _, d := range got {
				gotNames = append(gotNames, d.Function.Name)
			}
			if !reflect.DeepEqual(gotNames, wantNames) {
				t.Fatalf("names = %v, want %v", gotNames, wantNames)
			}
			execDef := got[2].Function
			for _, snippet := range []string{"code_search", "file_read", "file_read_diff", "file_find", "side?", tc.wantSnippet} {
				if !strings.Contains(execDef.Description, snippet) {
					t.Errorf("execute_code description missing %q", snippet)
				}
			}
			var raw llm.FunctionDef
			if err := json.Unmarshal(execDef.RawDefinition, &raw); err != nil {
				t.Fatalf("unmarshal RawDefinition: %v", err)
			}
			if raw.Description != execDef.Description || raw.Name != "execute_code" {
				t.Fatalf("RawDefinition disagrees with parsed FunctionDef")
			}
		})
	}

	after, _ := json.Marshal(base)
	if !bytes.Equal(before, after) {
		t.Fatal("WithCodeMode mutated input definitions")
	}
}

func TestWithCodeMode_ScanOmitsDiffAndSide(t *testing.T) {
	entries, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	base, err := Resolve(entries, []string{"task_done", "code_comment", "code_search", "file_read", "file_find"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := WithCodeMode(base, "")
	if err != nil {
		t.Fatalf("WithCodeMode: %v", err)
	}
	if len(got) != 3 || got[2].Function.Name != "execute_code" {
		t.Fatalf("unexpected tools: %+v", got)
	}
	desc := got[2].Function.Description
	if strings.Contains(desc, "file_read_diff") {
		t.Errorf("scan execute_code should not advertise file_read_diff: %s", desc)
	}
	if strings.Contains(desc, "side?") {
		t.Errorf("scan execute_code should not advertise side parameter: %s", desc)
	}
}

func TestWithCodeMode_EdgeCases(t *testing.T) {
	if got, err := WithCodeMode(nil, "comparison"); got != nil || err != nil {
		t.Fatalf("nil input = %v, %v; want nil, nil", got, err)
	}

	entries, err := LoadDefault()
	if err != nil {
		t.Fatal(err)
	}
	noExplore, err := Resolve(entries, []string{"task_done", "code_comment"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := WithCodeMode(noExplore, "comparison")
	if err != nil {
		t.Fatalf("WithCodeMode noExplore: %v", err)
	}
	if !reflect.DeepEqual(got, noExplore) {
		t.Fatalf("definitions without exploration tools should remain unchanged")
	}

	// Deduplicates existing execute_code if already present.
	withExisting, err := Resolve(entries, []string{"task_done", "execute_code", "file_read"})
	if err != nil {
		t.Fatal(err)
	}
	deduped, err := WithCodeMode(withExisting, "")
	if err != nil {
		t.Fatalf("WithCodeMode withExisting: %v", err)
	}
	if len(deduped) != 2 || deduped[0].Function.Name != "task_done" || deduped[1].Function.Name != "execute_code" {
		t.Fatalf("unexpected deduped tools: %+v", deduped)
	}
}
