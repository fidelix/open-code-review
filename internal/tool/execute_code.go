// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
)

const (
	defaultCodeModeTimeout        = 30 * time.Second
	defaultCodeModeMaxSubCalls    = 50
	defaultCodeModeMaxOutputBytes = 64 * 1024
	defaultCodeModeMaxScriptBytes = 64 * 1024
	defaultCodeModeMaxLogEntries  = 500
	codeModeNoOutputMessage       = "Script completed with no output. Return a value or call console.log(...) to inspect results."
)

var errCodeModeInterrupted = errors.New("script execution interrupted")

// ReviewCodeModeTools returns the read-only exploration tools exposed inside
// the code-mode sandbox for diff reviews.
func ReviewCodeModeTools() []Tool {
	return []Tool{CodeSearch, FileRead, FileReadDiff, FileFind}
}

// ScanCodeModeTools returns the read-only exploration tools exposed inside
// the code-mode sandbox for full-file scans.
func ScanCodeModeTools() []Tool {
	return []Tool{CodeSearch, FileRead, FileFind}
}

func isReadOnlyExplorationTool(t Tool) bool {
	switch t {
	case CodeSearch, FileRead, FileReadDiff, FileFind:
		return true
	default:
		return false
	}
}

// ExecuteCodeProvider executes sandboxed JavaScript with bindings to
// read-only exploration tools from Registry. Each invocation runs in a fresh
// pure-Go JavaScript VM with wall-clock, sub-call, and output-byte limits.
type ExecuteCodeProvider struct {
	Registry          *Registry
	AllowedTools      []Tool
	Timeout           time.Duration
	MaxSubCalls       int
	MaxOutputBytes    int
	MaxScriptBytes    int
	MaxConsoleEntries int
}

// NewExecuteCode creates an ExecuteCodeProvider backed by reg and restricted
// to the read-only subset of allowed.
func NewExecuteCode(reg *Registry, allowed []Tool) *ExecuteCodeProvider {
	return &ExecuteCodeProvider{
		Registry:     reg,
		AllowedTools: append([]Tool(nil), allowed...),
	}
}

func (p *ExecuteCodeProvider) Tool() Tool { return ExecuteCode }

func (p *ExecuteCodeProvider) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return defaultCodeModeTimeout
}

func (p *ExecuteCodeProvider) maxSubCalls() int {
	if p.MaxSubCalls > 0 {
		return p.MaxSubCalls
	}
	return defaultCodeModeMaxSubCalls
}

func (p *ExecuteCodeProvider) maxOutputBytes() int {
	if p.MaxOutputBytes > 0 {
		return p.MaxOutputBytes
	}
	return defaultCodeModeMaxOutputBytes
}

func (p *ExecuteCodeProvider) maxScriptBytes() int {
	if p.MaxScriptBytes > 0 {
		return p.MaxScriptBytes
	}
	return defaultCodeModeMaxScriptBytes
}

func (p *ExecuteCodeProvider) maxConsoleEntries() int {
	if p.MaxConsoleEntries > 0 {
		return p.MaxConsoleEntries
	}
	return defaultCodeModeMaxLogEntries
}

func (p *ExecuteCodeProvider) allowedTools() []Tool {
	candidates := p.AllowedTools
	if len(candidates) == 0 {
		candidates = ReviewCodeModeTools()
	}
	out := make([]Tool, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, t := range candidates {
		// Enforce the read-only allowlist here so misconfiguration can never
		// expose mutation or completion tools inside the script sandbox.
		if !isReadOnlyExplorationTool(t) || seen[t.Name()] {
			continue
		}
		seen[t.Name()] = true
		out = append(out, t)
	}
	return out
}

func (p *ExecuteCodeProvider) Execute(ctx context.Context, args map[string]any) (string, error) {
	if p.Registry == nil {
		return "", fmt.Errorf("execute_code registry is not configured")
	}

	rawCode, ok := args["code"]
	if !ok || rawCode == nil {
		return "", fmt.Errorf("code is required")
	}
	code, ok := rawCode.(string)
	if !ok {
		return "", fmt.Errorf("code must be a string")
	}
	if strings.TrimSpace(code) == "" {
		return "", fmt.Errorf("code must not be empty")
	}
	if maxBytes := p.maxScriptBytes(); len(code) > maxBytes {
		return "", fmt.Errorf("code exceeds maximum size of %d bytes", maxBytes)
	}

	program, err := compileCodeModeScript(code)
	if err != nil {
		return "", fmt.Errorf("JavaScript syntax error: %w", err)
	}

	timeout := p.timeout()
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	vm := goja.New()
	logs := &codeModeLogBuffer{
		maxBytes:   p.maxOutputBytes(),
		maxEntries: p.maxConsoleEntries(),
	}
	bindCodeModeConsole(vm, logs)

	var subCalls atomic.Int64
	maxSubCalls := int64(p.maxSubCalls())
	for _, t := range p.allowedTools() {
		provider, exists := p.Registry.Get(t.Name())
		if !exists {
			continue
		}
		bindCodeModeTool(vm, execCtx, t, provider, &subCalls, maxSubCalls)
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-execCtx.Done():
			vm.Interrupt(errCodeModeInterrupted)
		case <-done:
		}
	}()

	val, runErr := vm.RunProgram(program)
	close(done)
	wg.Wait()

	if runErr != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("script timed out after %s; simplify the script or reduce work per call", timeout)
		}
		var interrupted *goja.InterruptedError
		if errors.As(runErr, &interrupted) {
			return "", fmt.Errorf("script execution interrupted")
		}
		return "", fmt.Errorf("JavaScript error: %s", formatJSException(runErr))
	}

	return formatCodeModeOutput(logs, val, p.maxOutputBytes()), nil
}

// compileCodeModeScript compiles code as a standard script first so trailing
// expression values work, falling back to an IIFE wrapper when the model uses
// top-level return statements.
func compileCodeModeScript(code string) (*goja.Program, error) {
	prog, err := goja.Compile("code.js", code, false)
	if err == nil {
		return prog, nil
	}
	wrapped := "(function() {\n" + code + "\n})()"
	if wrappedProg, wrappedErr := goja.Compile("code.js", wrapped, false); wrappedErr == nil {
		return wrappedProg, nil
	}
	return nil, err
}

type codeModeLogBuffer struct {
	lines      strings.Builder
	entries    int
	maxBytes   int
	maxEntries int
	truncated  bool
}

func (b *codeModeLogBuffer) appendLine(line string) {
	if b.truncated {
		return
	}
	if b.entries >= b.maxEntries {
		b.truncated = true
		return
	}
	// Allow one extra byte margin beyond maxBytes so formatCodeModeOutput
	// reliably detects and annotates truncation at the exact byte boundary.
	needed := len(line)
	if b.lines.Len() > 0 {
		needed++
	}
	if b.lines.Len()+needed > b.maxBytes+1 {
		if b.lines.Len() > 0 {
			b.lines.WriteByte('\n')
		}
		remaining := b.maxBytes + 1 - b.lines.Len()
		if remaining > 0 {
			if remaining > len(line) {
				remaining = len(line)
			}
			b.lines.WriteString(line[:remaining])
		}
		b.truncated = true
		return
	}
	if b.lines.Len() > 0 {
		b.lines.WriteByte('\n')
	}
	b.lines.WriteString(line)
	b.entries++
}

func bindCodeModeConsole(vm *goja.Runtime, logs *codeModeLogBuffer) {
	logFn := func(call goja.FunctionCall) goja.Value {
		parts := make([]string, len(call.Arguments))
		for i, arg := range call.Arguments {
			parts[i] = formatJSValue(arg)
		}
		logs.appendLine(strings.Join(parts, " "))
		return goja.Undefined()
	}
	consoleObj := vm.NewObject()
	_ = consoleObj.Set("log", logFn)
	_ = consoleObj.Set("warn", logFn)
	_ = consoleObj.Set("error", logFn)
	_ = consoleObj.Set("info", logFn)
	_ = vm.Set("console", consoleObj)
	_ = vm.Set("print", logFn)
}

func bindCodeModeTool(
	vm *goja.Runtime,
	ctx context.Context,
	t Tool,
	provider Provider,
	subCalls *atomic.Int64,
	maxSubCalls int64,
) {
	_ = vm.Set(t.Name(), func(call goja.FunctionCall) goja.Value {
		if err := ctx.Err(); err != nil {
			vm.Interrupt(errCodeModeInterrupted)
			panic(vm.NewGoError(err))
		}
		if subCalls.Add(1) > maxSubCalls {
			panic(vm.NewGoError(fmt.Errorf("sub-tool call limit exceeded (max %d calls per execute_code invocation)", maxSubCalls)))
		}
		toolArgs, err := parseCodeModeToolArgs(t, call.Arguments)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		res, err := provider.Execute(ctx, toolArgs)
		if err != nil {
			if ctx.Err() != nil {
				vm.Interrupt(errCodeModeInterrupted)
			}
			panic(vm.NewGoError(err))
		}
		return vm.ToValue(res)
	})
}

func parseCodeModeToolArgs(t Tool, jsArgs []goja.Value) (map[string]any, error) {
	if len(jsArgs) == 0 || goja.IsUndefined(jsArgs[0]) || goja.IsNull(jsArgs[0]) {
		return map[string]any{}, nil
	}

	first := jsArgs[0].Export()
	if m, ok := first.(map[string]any); ok {
		return normalizeExportedMap(m), nil
	}

	// Accept common positional shorthands in addition to the canonical object
	// signature so minor argument-style drift does not waste an LLM round.
	switch t {
	case FileRead:
		path, ok := first.(string)
		if !ok {
			return nil, fmt.Errorf("file_read expects an options object or (file_path, start_line?, end_line?, side?)")
		}
		out := map[string]any{"file_path": path}
		if len(jsArgs) > 1 && !goja.IsUndefined(jsArgs[1]) && !goja.IsNull(jsArgs[1]) {
			out["start_line"] = normalizeExportedValue(jsArgs[1].Export())
		}
		if len(jsArgs) > 2 && !goja.IsUndefined(jsArgs[2]) && !goja.IsNull(jsArgs[2]) {
			out["end_line"] = normalizeExportedValue(jsArgs[2].Export())
		}
		if len(jsArgs) > 3 && !goja.IsUndefined(jsArgs[3]) && !goja.IsNull(jsArgs[3]) {
			out["side"] = normalizeExportedValue(jsArgs[3].Export())
		}
		return out, nil

	case CodeSearch:
		searchText, ok := first.(string)
		if !ok {
			return nil, fmt.Errorf("code_search expects an options object or (search_text, options?)")
		}
		out := map[string]any{"search_text": searchText}
		if len(jsArgs) > 1 && !goja.IsUndefined(jsArgs[1]) && !goja.IsNull(jsArgs[1]) {
			opts, ok := jsArgs[1].Export().(map[string]any)
			if !ok {
				return nil, fmt.Errorf("code_search second argument must be an options object")
			}
			for k, v := range normalizeExportedMap(opts) {
				if k != "search_text" {
					out[k] = v
				}
			}
		}
		return out, nil

	case FileFind:
		query, ok := first.(string)
		if !ok {
			return nil, fmt.Errorf("file_find expects an options object or (query_name, case_sensitive?, side?)")
		}
		out := map[string]any{"query_name": query}
		if len(jsArgs) > 1 && !goja.IsUndefined(jsArgs[1]) && !goja.IsNull(jsArgs[1]) {
			out["case_sensitive"] = normalizeExportedValue(jsArgs[1].Export())
		}
		if len(jsArgs) > 2 && !goja.IsUndefined(jsArgs[2]) && !goja.IsNull(jsArgs[2]) {
			out["side"] = normalizeExportedValue(jsArgs[2].Export())
		}
		return out, nil

	case FileReadDiff:
		switch v := first.(type) {
		case string:
			return map[string]any{"path_array": []any{v}}, nil
		case []any:
			return map[string]any{"path_array": normalizeExportedSlice(v)}, nil
		default:
			return nil, fmt.Errorf("file_read_diff expects {path_array: [...]}, an array of paths, or a single path")
		}

	default:
		return nil, fmt.Errorf("%s expects an options object", t.Name())
	}
}

// normalizeExportedMap converts int64 values exported by goja into float64
// so downstream tool providers (which expect encoding/json-decoded types such
// as float64 for JSON numbers) behave identically to direct JSON tool calls.
func normalizeExportedMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeExportedValue(v)
	}
	return out
}

func normalizeExportedSlice(s []any) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = normalizeExportedValue(v)
	}
	return out
}

func normalizeExportedValue(v any) any {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case map[string]any:
		return normalizeExportedMap(x)
	case []any:
		return normalizeExportedSlice(x)
	default:
		return v
	}
}

func formatJSValue(val goja.Value) string {
	if val == nil || goja.IsUndefined(val) {
		return "undefined"
	}
	if goja.IsNull(val) {
		return "null"
	}
	exported := val.Export()
	switch v := exported.(type) {
	case string:
		return v
	case map[string]any, []any:
		if encoded, err := json.MarshalIndent(v, "", "  "); err == nil {
			return string(encoded)
		}
	}
	return val.String()
}

func formatCodeModeOutput(logs *codeModeLogBuffer, val goja.Value, maxBytes int) string {
	logText := logs.lines.String()
	hasVal := val != nil && !goja.IsUndefined(val) && !goja.IsNull(val)
	valText := ""
	if hasVal {
		valText = formatJSValue(val)
	}

	var combined string
	switch {
	case logText != "" && hasVal:
		combined = logText + "\n" + valText
	case logText != "":
		combined = logText
	case hasVal:
		combined = valText
	default:
		return codeModeNoOutputMessage
	}

	return capCodeModeOutput(combined, maxBytes, logs.truncated)
}

func capCodeModeOutput(s string, maxBytes int, alreadyTruncated bool) string {
	if !alreadyTruncated && len(s) <= maxBytes {
		return s
	}
	cut := len(s)
	if cut > maxBytes {
		cut = maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
	}
	return fmt.Sprintf("%s\n... [output truncated at %d bytes; filter or narrow your script output]", s[:cut], maxBytes)
}

func formatJSException(err error) string {
	var jsErr *goja.Exception
	if errors.As(err, &jsErr) {
		return strings.TrimSpace(jsErr.Value().String())
	}
	return strings.TrimSpace(err.Error())
}
