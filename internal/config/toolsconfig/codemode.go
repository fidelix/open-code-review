// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package toolsconfig

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alibaba/open-code-review/internal/llm"
)

func isCodeModeExplorationTool(name string) bool {
	switch name {
	case "code_search", "file_read", "file_read_diff", "file_find":
		return true
	default:
		return false
	}
}

// WithCodeMode replaces individual read-only exploration tools present in
// definitions (code_search, file_read, file_read_diff, file_find) with a
// single execute_code tool whose description reflects the exact helpers and
// comparison-side semantics available for this run.
//
// sideSource should be "comparison", "snapshot", or "" (current tree only,
// such as scan mode). Non-exploration tools (task_done, code_comment, MCP
// tools) are preserved in order.
func WithCodeMode(definitions []llm.ToolDef, sideSource string) ([]llm.ToolDef, error) {
	if len(definitions) == 0 {
		return nil, nil
	}

	present := make(map[string]bool, 4)
	firstIdx := -1
	for i, def := range definitions {
		name := def.Function.Name
		if isCodeModeExplorationTool(name) {
			present[name] = true
			if firstIdx == -1 {
				firstIdx = i
			}
		}
	}
	if firstIdx == -1 {
		return append([]llm.ToolDef(nil), definitions...), nil
	}

	entries, err := LoadDefault()
	if err != nil {
		return nil, err
	}
	resolved, err := Resolve(entries, []string{"execute_code"})
	if err != nil {
		return nil, err
	}
	execDef, err := buildCodeModeDefinition(resolved[0].Function, present, sideSource)
	if err != nil {
		return nil, fmt.Errorf("build execute_code definition: %w", err)
	}

	out := make([]llm.ToolDef, 0, len(definitions)-len(present)+1)
	inserted := false
	for _, def := range definitions {
		name := def.Function.Name
		if name == "execute_code" {
			continue
		}
		if isCodeModeExplorationTool(name) {
			if !inserted {
				out = append(out, llm.ToolDef{Type: "function", Function: execDef})
				inserted = true
			}
			continue
		}
		out = append(out, def)
	}
	return out, nil
}

func buildCodeModeDefinition(function llm.FunctionDef, present map[string]bool, sideSource string) (llm.FunctionDef, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(function.RawDefinition, &fields); err != nil {
		return llm.FunctionDef{}, err
	}

	sideParam := ""
	if sideSource != "" {
		sideParam = ", side?"
	}

	var sb strings.Builder
	sb.WriteString("Execute a synchronous JavaScript script in a read-only sandbox to batch and filter code exploration calls before returning a compact result. Prefer batching related lookups in one script and filtering down to the relevant lines instead of issuing many separate tool rounds.\n\n")
	sb.WriteString("Available synchronous helper functions (all return string; errors throw a catchable JS Error):\n")
	if present["code_search"] {
		fmt.Fprintf(&sb, "- `code_search({ search_text, file_patterns?, case_sensitive?, use_perl_regexp?%s })` (or `code_search(search_text, opts?)`): search text/regex across files (max 100 matches).\n", sideParam)
	}
	if present["file_read"] {
		fmt.Fprintf(&sb, "- `file_read({ file_path, start_line?, end_line?%s })` (or `file_read(file_path, start_line?, end_line?%s)`): read up to 500 lines from a file.\n", sideParam, sideParam)
	}
	if present["file_read_diff"] {
		sb.WriteString("- `file_read_diff({ path_array })` (or `file_read_diff([\"a.go\", \"b.go\"])`): view unified git diffs for other changed files.\n")
	}
	if present["file_find"] {
		fmt.Fprintf(&sb, "- `file_find({ query_name, case_sensitive?%s })` (or `file_find(query_name, case_sensitive?%s)`): find matching repository paths (max 100).\n", sideParam, sideParam)
	}
	sb.WriteString("- `console.log(...)` / `print(...)`: append lines to the output.\n")

	switch sideSource {
	case "snapshot":
		sb.WriteString("\nSide parameter (`side: \"new\" | \"old\"` on code_search, file_read, file_find): omit or use \"new\" for the captured workspace snapshot (not the live working tree); use \"old\" for HEAD frozen at admission (or empty tree before the first commit).\n")
	case "comparison":
		sb.WriteString("\nSide parameter (`side: \"new\" | \"old\"` on code_search, file_read, file_find): omit or use \"new\" for the reviewed new version; use \"old\" for the frozen comparison base. For renamed files, use the path on the selected side.\n")
	}

	sb.WriteString("\nRules & limits:\n")
	sb.WriteString("- All helpers are synchronous: do NOT use `async`/`await`, `import`, or `require`.\n")
	sb.WriteString("- Top-level `return` is supported. Return a concise string or JSON-serializable object, or call `console.log(...)`.\n")
	sb.WriteString("- Limits: 30s timeout, 50 helper calls per invocation, 64 KiB output.\n")
	sb.WriteString("\nExample:\n```js\nconst hits = code_search({ search_text: \"ValidateToken\", file_patterns: [\"*.go\"] });\nconst impl = file_read({ file_path: \"internal/auth/token.go\", start_line: 40, end_line: 120 });\nreturn { hits: hits.split(\"\\n\").slice(0, 30).join(\"\\n\"), impl };\n```")

	fields["description"], _ = json.Marshal(sb.String())
	raw, err := json.Marshal(fields)
	if err != nil {
		return llm.FunctionDef{}, err
	}
	var updated llm.FunctionDef
	if err := json.Unmarshal(raw, &updated); err != nil {
		return llm.FunctionDef{}, err
	}
	updated.RawDefinition = raw
	return updated, nil
}
