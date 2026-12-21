// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package tool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestCodeModeRegistry(t *testing.T) (*Registry, *map[string][]map[string]any) {
	t.Helper()
	var mu sync.Mutex
	recorded := make(map[string][]map[string]any)

	reg := NewRegistry()
	reg.Register(NewBuiltin(FileRead, func(_ context.Context, args map[string]any) (string, error) {
		mu.Lock()
		recorded["file_read"] = append(recorded["file_read"], args)
		mu.Unlock()
		path, _ := args["file_path"].(string)
		if path == "missing.go" {
			return "", errors.New("file not found: missing.go")
		}
		start, err := ParseFileReadLine("start_line", args["start_line"])
		if err != nil {
			return "", err
		}
		end, err := ParseFileReadLine("end_line", args["end_line"])
		if err != nil {
			return "", err
		}
		side, _ := args["side"].(string)
		return fmt.Sprintf("READ:%s:%d-%d:%s", path, start, end, side), nil
	}))
	reg.Register(NewBuiltin(CodeSearch, func(_ context.Context, args map[string]any) (string, error) {
		mu.Lock()
		recorded["code_search"] = append(recorded["code_search"], args)
		mu.Unlock()
		q, _ := args["search_text"].(string)
		side, _ := args["side"].(string)
		return fmt.Sprintf("SEARCH:%s:%v:%s", q, args["file_patterns"], side), nil
	}))
	reg.Register(NewBuiltin(FileFind, func(_ context.Context, args map[string]any) (string, error) {
		mu.Lock()
		recorded["file_find"] = append(recorded["file_find"], args)
		mu.Unlock()
		q, _ := args["query_name"].(string)
		cs, _ := args["case_sensitive"].(bool)
		side, _ := args["side"].(string)
		return fmt.Sprintf("FIND:%s:%t:%s", q, cs, side), nil
	}))
	reg.Register(NewBuiltin(FileReadDiff, func(_ context.Context, args map[string]any) (string, error) {
		mu.Lock()
		recorded["file_read_diff"] = append(recorded["file_read_diff"], args)
		mu.Unlock()
		paths, _ := args["path_array"].([]any)
		return fmt.Sprintf("DIFF:%v", paths), nil
	}))
	reg.Register(NewBuiltin(CodeComment, func(_ context.Context, _ map[string]any) (string, error) {
		return "MUTATED", nil
	}))
	return reg, &recorded
}

func TestExecuteCode_ObjectAndPositionalBindings(t *testing.T) {
	reg, _ := newTestCodeModeRegistry(t)
	provider := NewExecuteCode(reg, ReviewCodeModeTools())

	if provider.Tool() != ExecuteCode {
		t.Fatalf("Tool() = %v, want %v", provider.Tool(), ExecuteCode)
	}

	script := `
const out = [
  file_read({ file_path: "a.go", start_line: 10, end_line: 25, side: "old" }),
  file_read("b.go", 1, 5, "new"),
  code_search({ search_text: "Foo", file_patterns: ["*.go"], side: "new" }),
  code_search("Bar", { file_patterns: ["pkg/"], side: "old", search_text: "ignored" }),
  file_find({ query_name: "handler", case_sensitive: true, side: "old" }),
  file_find("util", false, "new"),
  file_read_diff({ path_array: ["a.go", "b.go"] }),
  file_read_diff(["c.go"]),
  file_read_diff("d.go"),
];
return out.join("\n");
`
	res, err := provider.Execute(context.Background(), map[string]any{"code": script})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	wantLines := []string{
		"READ:a.go:10-25:old",
		"READ:b.go:1-5:new",
		"SEARCH:Foo:[*.go]:new",
		"SEARCH:Bar:[pkg/]:old",
		"FIND:handler:true:old",
		"FIND:util:false:new",
		"DIFF:[a.go b.go]",
		"DIFF:[c.go]",
		"DIFF:[d.go]",
	}
	gotLines := strings.Split(res, "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("got %d lines (%q), want %d", len(gotLines), res, len(wantLines))
	}
	for i, want := range wantLines {
		if gotLines[i] != want {
			t.Errorf("line %d = %q, want %q", i, gotLines[i], want)
		}
	}
}

func TestExecuteCode_OutputsAndConsole(t *testing.T) {
	reg, _ := newTestCodeModeRegistry(t)
	provider := NewExecuteCode(reg, ReviewCodeModeTools())

	t.Run("expression completion value", func(t *testing.T) {
		res, err := provider.Execute(context.Background(), map[string]any{
			"code": `({ ok: true, count: 3 })`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(res, `"ok": true`) || !strings.Contains(res, `"count": 3`) {
			t.Fatalf("unexpected result: %q", res)
		}
	})

	t.Run("console and return combined", func(t *testing.T) {
		res, err := provider.Execute(context.Background(), map[string]any{
			"code": `console.log("step", 1); print("step", 2); return "done";`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		want := "step 1\nstep 2\ndone"
		if res != want {
			t.Fatalf("got %q, want %q", res, want)
		}
	})

	t.Run("console only with null/undefined", func(t *testing.T) {
		res, err := provider.Execute(context.Background(), map[string]any{
			"code": `console.warn(null, undefined, { k: "v" });`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(res, "null undefined") || !strings.Contains(res, `"k": "v"`) {
			t.Fatalf("unexpected output: %q", res)
		}
	})

	t.Run("no output message", func(t *testing.T) {
		res, err := provider.Execute(context.Background(), map[string]any{
			"code": `const x = 1 + 1;`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res != codeModeNoOutputMessage {
			t.Fatalf("got %q, want %q", res, codeModeNoOutputMessage)
		}
	})

	t.Run("circular object falls back to string", func(t *testing.T) {
		res, err := provider.Execute(context.Background(), map[string]any{
			"code": `const a = {}; a.self = a; return a;`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res != "[object Object]" {
			t.Fatalf("got %q, want [object Object]", res)
		}
	})
}

func TestExecuteCode_ReadOnlyRestrictionAndAllowedSubset(t *testing.T) {
	reg, _ := newTestCodeModeRegistry(t)
	// Even if a caller passes CodeComment or TaskDone, only read-only tools are bound.
	provider := NewExecuteCode(reg, []Tool{FileRead, CodeComment, TaskDone, FileRead})

	res, err := provider.Execute(context.Background(), map[string]any{
		"code": `return [typeof file_read, typeof code_comment, typeof task_done, typeof file_read_diff].join(",");`,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := "function,undefined,undefined,undefined"
	if res != want {
		t.Fatalf("got %q, want %q", res, want)
	}

	// Default AllowedTools when empty uses ReviewCodeModeTools.
	defaultProvider := &ExecuteCodeProvider{Registry: reg}
	res, err = defaultProvider.Execute(context.Background(), map[string]any{
		"code": `return [typeof file_read, typeof code_search, typeof file_find, typeof file_read_diff].join(",");`,
	})
	if err != nil {
		t.Fatalf("Execute default: %v", err)
	}
	if res != "function,function,function,function" {
		t.Fatalf("got %q", res)
	}

	// ScanCodeModeTools omits file_read_diff.
	scanProvider := NewExecuteCode(reg, ScanCodeModeTools())
	res, err = scanProvider.Execute(context.Background(), map[string]any{
		"code": `return [typeof file_read, typeof code_search, typeof file_find, typeof file_read_diff].join(",");`,
	})
	if err != nil {
		t.Fatalf("Execute scan: %v", err)
	}
	if res != "function,function,function,undefined" {
		t.Fatalf("got %q", res)
	}
}

func TestExecuteCode_SubToolErrorsCatchableAndUncaught(t *testing.T) {
	reg, _ := newTestCodeModeRegistry(t)
	provider := NewExecuteCode(reg, ReviewCodeModeTools())

	// Catchable in JS try/catch.
	res, err := provider.Execute(context.Background(), map[string]any{
		"code": `
try {
  file_read({ file_path: "missing.go" });
  return "unexpected";
} catch (e) {
  return "caught:" + e.message;
}
`,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(res, "caught:") || !strings.Contains(res, "missing.go") {
		t.Fatalf("unexpected caught message: %q", res)
	}

	// Uncaught bubbles out as a Go error.
	_, err = provider.Execute(context.Background(), map[string]any{
		"code": `file_read({ file_path: "missing.go" });`,
	})
	if err == nil || !strings.Contains(err.Error(), "missing.go") {
		t.Fatalf("got err=%v, want missing.go error", err)
	}
}

func TestExecuteCode_ArgumentValidationErrors(t *testing.T) {
	reg, _ := newTestCodeModeRegistry(t)
	provider := NewExecuteCode(reg, ReviewCodeModeTools())

	cases := []struct {
		name string
		code string
		want string
	}{
		{"file_read bad arg", `file_read(123)`, "file_read expects"},
		{"code_search bad first arg", `code_search(123)`, "code_search expects"},
		{"code_search bad second arg", `code_search("x", "bad")`, "second argument must be an options object"},
		{"file_find bad arg", `file_find(123)`, "file_find expects"},
		{"file_read_diff bad arg", `file_read_diff(123)`, "file_read_diff expects"},
		{"syntax error", `function ( {`, "JavaScript syntax error"},
		{"zero args helper", `file_read()`, "READ::0-0:"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := provider.Execute(context.Background(), map[string]any{"code": tc.code})
			if tc.name == "zero args helper" {
				if err != nil || res != tc.want {
					t.Fatalf("got (%q, %v), want (%q, nil)", res, err, tc.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestExecuteCode_InputValidationAndLimits(t *testing.T) {
	reg, _ := newTestCodeModeRegistry(t)

	t.Run("nil registry", func(t *testing.T) {
		p := &ExecuteCodeProvider{}
		if _, err := p.Execute(context.Background(), map[string]any{"code": "1"}); err == nil {
			t.Fatal("expected error for nil registry")
		}
	})

	p := &ExecuteCodeProvider{
		Registry:          reg,
		AllowedTools:      ReviewCodeModeTools(),
		Timeout:           50 * time.Millisecond,
		MaxSubCalls:       3,
		MaxOutputBytes:    32,
		MaxScriptBytes:    64,
		MaxConsoleEntries: 2,
	}

	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"missing code", map[string]any{}, "code is required"},
		{"non-string code", map[string]any{"code": 42}, "code must be a string"},
		{"blank code", map[string]any{"code": "   \n\t "}, "code must not be empty"},
		{"oversized code", map[string]any{"code": strings.Repeat("a", 65)}, "exceeds maximum size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := p.Execute(context.Background(), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want %q", err, tc.want)
			}
		})
	}

	t.Run("sub-call limit", func(t *testing.T) {
		_, err := p.Execute(context.Background(), map[string]any{
			"code": `for (let i = 0; i < 4; i++) { file_read("a.go"); }`,
		})
		if err == nil || !strings.Contains(err.Error(), "sub-tool call limit exceeded") {
			t.Fatalf("got err=%v, want sub-tool call limit error", err)
		}
	})

	t.Run("timeout interrupts infinite loop", func(t *testing.T) {
		_, err := p.Execute(context.Background(), map[string]any{
			"code": `while (true) {}`,
		})
		if err == nil || !strings.Contains(err.Error(), "script timed out") {
			t.Fatalf("got err=%v, want timeout error", err)
		}
	})

	t.Run("parent context cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := p.Execute(ctx, map[string]any{
			"code": `file_read("a.go")`,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got err=%v, want context.Canceled", err)
		}
	})

	t.Run("output truncated cleanly on UTF-8 boundary", func(t *testing.T) {
		// 20 3-byte UTF-8 runes = 60 bytes > 32 byte cap.
		res, err := p.Execute(context.Background(), map[string]any{
			"code": `return "\u2603".repeat(20);`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(res, "[output truncated at 32 bytes") {
			t.Fatalf("expected truncation notice, got %q", res)
		}
	})

	t.Run("console entry cap truncates cleanly", func(t *testing.T) {
		res, err := p.Execute(context.Background(), map[string]any{
			"code": `console.log("a"); console.log("b"); console.log("c");`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(res, "a\nb") || !strings.Contains(res, "[output truncated at 32 bytes") {
			t.Fatalf("unexpected console cap output: %q", res)
		}
	})

	t.Run("console byte cap truncates cleanly", func(t *testing.T) {
		res, err := p.Execute(context.Background(), map[string]any{
			"code": `console.log("x".repeat(100));`,
		})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(res, "[output truncated at 32 bytes") {
			t.Fatalf("unexpected console byte cap output: %q", res)
		}
	})
}

func TestExecuteCode_SkipsUnregisteredToolsAndRunsConcurrently(t *testing.T) {
	reg := NewRegistry()
	reg.Register(NewBuiltin(FileRead, func(_ context.Context, args map[string]any) (string, error) {
		return fmt.Sprintf("ok:%v", args["file_path"]), nil
	}))
	reg.Freeze()

	provider := NewExecuteCode(reg, ReviewCodeModeTools())

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			code := fmt.Sprintf(`return file_read("f%d.go") + ":" + typeof code_search;`, id)
			got, err := provider.Execute(context.Background(), map[string]any{"code": code})
			if err != nil {
				errs <- err
				return
			}
			want := fmt.Sprintf("ok:f%d.go:undefined", id)
			if got != want {
				errs <- fmt.Errorf("got %q, want %q", got, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
