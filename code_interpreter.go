package mosaic

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed kernels/python_kernel.txt
var pythonKernelScript string

//go:embed kernels/js_kernel.txt
var jsKernelScript string

// CodeLanguage identifies an interpreter kernel runtime.
type CodeLanguage string

const (
	CodeLanguagePython     CodeLanguage = "python"
	CodeLanguageJavaScript CodeLanguage = "javascript"

	DefaultCodeKernelDir = "/tmp/.mosaic-code-kernel"
	DefaultCodeTimeoutMs = 30_000
	outerTimeoutBufferMs = 10_000

	// CodeKernelUnavailable is the Error.Code returned when the in-sandbox
	// interpreter runtime is missing or did not answer.
	CodeKernelUnavailable = "code_kernel_unavailable"
)

var (
	codeContextIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	nonAlnumPattern      = regexp.MustCompile(`[^a-z0-9]`)
	unsafeFileCharRe     = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	pathSplitRe          = regexp.MustCompile(`[/\\]+`)
)

var codeLanguageAliases = map[string]CodeLanguage{
	"python":     CodeLanguagePython,
	"py":         CodeLanguagePython,
	"python3":    CodeLanguagePython,
	"javascript": CodeLanguageJavaScript,
	"js":         CodeLanguageJavaScript,
	"node":       CodeLanguageJavaScript,
	"nodejs":     CodeLanguageJavaScript,
}

var mimeExtensions = map[string]string{
	"image/png":        "png",
	"image/jpeg":       "jpg",
	"image/svg+xml":    "svg",
	"image/webp":       "webp",
	"image/gif":        "gif",
	"text/html":        "html",
	"text/plain":       "txt",
	"text/markdown":    "md",
	"application/json": "json",
	"application/pdf":  "pdf",
}

// CodeArtifact is a rich output artifact captured during code execution (for example a PNG chart).
type CodeArtifact struct {
	MimeType   string `json:"mime_type"`
	Format     string `json:"format"`
	DataBase64 string `json:"data_base64"`
	Name       string `json:"name,omitempty"`
	Width      *int   `json:"width,omitempty"`
	Height     *int   `json:"height,omitempty"`
}

// Data returns the decoded raw bytes of the artifact.
func (a CodeArtifact) Data() ([]byte, error) {
	return base64.StdEncoding.DecodeString(a.DataBase64)
}

// Save writes the decoded artifact bytes to path.
func (a CodeArtifact) Save(path string) error {
	raw, err := a.Data()
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// CodeOutput represents one value a cell produced, in every representation it offered.
type CodeOutput struct {
	Text         *string       `json:"text,omitempty"`
	HTML         *string       `json:"html,omitempty"`
	SVG          *string       `json:"svg,omitempty"`
	Markdown     *string       `json:"markdown,omitempty"`
	LaTeX        *string       `json:"latex,omitempty"`
	JSON         any           `json:"json,omitempty"`
	PNG          *CodeArtifact `json:"png,omitempty"`
	IsMainResult bool          `json:"is_main_result"`
	Omitted      []string      `json:"omitted,omitempty"`
}

// CodeError is a structured error raised inside the interpreter kernel.
type CodeError struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Traceback string `json:"traceback"`
}

// CodeContext describes a persistent, isolated interpreter context inside a sandbox.
type CodeContext struct {
	ID        string       `json:"id"`
	Language  CodeLanguage `json:"language"`
	Cwd       string       `json:"cwd,omitempty"`
	CreatedAt string       `json:"created_at,omitempty"`
	PID       *int         `json:"pid,omitempty"`
}

// CodeExecutionResult is the structured result from Sandbox.RunCode / CodeInterpreter.Run.
type CodeExecutionResult struct {
	Stdout           string         `json:"stdout"`
	Stderr           string         `json:"stderr"`
	Result           *string        `json:"result,omitempty"`
	Error            *CodeError     `json:"error,omitempty"`
	Artifacts        []CodeArtifact `json:"artifacts,omitempty"`
	ContextID        string         `json:"context_id"`
	Language         CodeLanguage   `json:"language"`
	ExecutionCount   int            `json:"execution_count"`
	DurationMS       float64        `json:"duration_ms"`
	Outputs          []CodeOutput   `json:"outputs,omitempty"`
	OutputsTruncated bool           `json:"outputs_truncated"`
}

// Ok reports whether execution completed without an unhandled error.
func (r *CodeExecutionResult) Ok() bool {
	return r != nil && r.Error == nil
}

func (r *CodeExecutionResult) findOutput(extract func(CodeOutput) (any, bool)) any {
	// Prefer the main result (last expression), otherwise the latest output offering it.
	for i := len(r.Outputs) - 1; i >= 0; i-- {
		if r.Outputs[i].IsMainResult {
			if val, ok := extract(r.Outputs[i]); ok {
				return val
			}
		}
	}
	for i := len(r.Outputs) - 1; i >= 0; i-- {
		if !r.Outputs[i].IsMainResult {
			if val, ok := extract(r.Outputs[i]); ok {
				return val
			}
		}
	}
	return nil
}

// HTML returns the HTML representation of the last expression, or the latest output that has it.
func (r *CodeExecutionResult) HTML() string {
	v, _ := r.findOutput(func(o CodeOutput) (any, bool) {
		if o.HTML != nil {
			return *o.HTML, true
		}
		return nil, false
	}).(string)
	return v
}

// SVG returns the SVG representation of the last expression, or the latest output that has it.
func (r *CodeExecutionResult) SVG() string {
	v, _ := r.findOutput(func(o CodeOutput) (any, bool) {
		if o.SVG != nil {
			return *o.SVG, true
		}
		return nil, false
	}).(string)
	return v
}

// Markdown returns the Markdown representation of the last expression, or the latest output that has it.
func (r *CodeExecutionResult) Markdown() string {
	v, _ := r.findOutput(func(o CodeOutput) (any, bool) {
		if o.Markdown != nil {
			return *o.Markdown, true
		}
		return nil, false
	}).(string)
	return v
}

// LaTeX returns the LaTeX representation of the last expression, or the latest output that has it.
func (r *CodeExecutionResult) LaTeX() string {
	v, _ := r.findOutput(func(o CodeOutput) (any, bool) {
		if o.LaTeX != nil {
			return *o.LaTeX, true
		}
		return nil, false
	}).(string)
	return v
}

// JSON returns the JSON representation of the last expression, or the latest output that has it.
func (r *CodeExecutionResult) JSON() any {
	return r.findOutput(func(o CodeOutput) (any, bool) {
		if o.JSON != nil {
			return o.JSON, true
		}
		return nil, false
	})
}

// Charts returns all image artifacts captured during execution.
func (r *CodeExecutionResult) Charts() []CodeArtifact {
	var charts []CodeArtifact
	for _, a := range r.Artifacts {
		if strings.HasPrefix(a.MimeType, "image/") {
			charts = append(charts, a)
		}
	}
	return charts
}

// SaveArtifacts writes all decoded artifacts to directory using sanitized,
// deduplicated filenames and returns the written file paths.
func (r *CodeExecutionResult) SaveArtifacts(directory string) ([]string, error) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, err
	}
	baseDir, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return nil, err
	}
	used := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		used[strings.ToLower(entry.Name())] = struct{}{}
	}
	var written []string
	for idx, artifact := range r.Artifacts {
		raw, err := artifact.Data()
		if err != nil {
			return written, err
		}
		baseName := sanitizeArtifactFilename(artifact, idx+1)
		for {
			filename := uniqueFilename(baseName, used)
			target := filepath.Join(baseDir, filename)
			if filepath.Dir(target) != baseDir {
				return written, fmt.Errorf("artifact filename escapes target directory: %q", filename)
			}
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if errors.Is(err, os.ErrExist) {
				continue
			}
			if err != nil {
				return written, err
			}
			_, writeErr := f.Write(raw)
			closeErr := f.Close()
			if writeErr != nil {
				return written, writeErr
			}
			if closeErr != nil {
				return written, closeErr
			}
			written = append(written, target)
			break
		}
	}
	return written, nil
}

// RunCodeOptions configures a code interpreter execution.
type RunCodeOptions struct {
	Language  string
	ContextID string
	Context   *CodeContext
	Cwd       string
	Env       map[string]string
	TimeoutMs int
	OnStdout  func(string)
	OnStderr  func(string)
}

// CreateCodeContextOptions configures a new persistent interpreter context.
type CreateCodeContextOptions struct {
	Language string
	Cwd      string
	Env      map[string]string
	Name     string
}

// CodeInterpreter provides stateful Python and JavaScript code execution inside a Sandbox.
type CodeInterpreter struct {
	sandbox   *Sandbox
	kernelDir string
	mu        sync.Mutex
	installed map[CodeLanguage]bool
	started   map[string]bool
}

// Code returns the stateful code interpreter attached to this sandbox.
func (s *Sandbox) Code() *CodeInterpreter {
	s.codeMu.Lock()
	defer s.codeMu.Unlock()
	if s.code == nil {
		s.code = &CodeInterpreter{
			sandbox:   s,
			kernelDir: DefaultCodeKernelDir,
			installed: make(map[CodeLanguage]bool),
			started:   make(map[string]bool),
		}
	}
	return s.code
}

// RunCode executes code in a persistent Python or JavaScript interpreter context.
func (s *Sandbox) RunCode(ctx context.Context, code string, options RunCodeOptions) (*CodeExecutionResult, error) {
	return s.Code().Run(ctx, code, options)
}

func normalizeCodeLanguage(language string) (CodeLanguage, error) {
	if strings.TrimSpace(language) == "" {
		return CodeLanguagePython, nil
	}
	if normalized, ok := codeLanguageAliases[strings.ToLower(strings.TrimSpace(language))]; ok {
		return normalized, nil
	}
	return "", fmt.Errorf("unsupported code interpreter language %q; expected 'python' or 'javascript'", language)
}

func validateCodeContextID(contextID string) (string, error) {
	if !codeContextIDPattern.MatchString(contextID) {
		return "", fmt.Errorf("invalid context id %q; must match %s", contextID, codeContextIDPattern.String())
	}
	return contextID, nil
}

func defaultCodeContextID(lang CodeLanguage) string {
	return "default-" + string(lang)
}

func kernelSpec(lang CodeLanguage, kernelDir string) (interpreter, scriptPath, scriptSource string) {
	if lang == CodeLanguagePython {
		return "python3", kernelDir + "/python_kernel.py", pythonKernelScript
	}
	return "node", kernelDir + "/js_kernel.cjs", jsKernelScript
}

func resolveCodeTarget(language string, contextID string, codeCtx *CodeContext) (CodeLanguage, string, error) {
	if codeCtx != nil {
		if strings.TrimSpace(language) != "" {
			requested, err := normalizeCodeLanguage(language)
			if err != nil {
				return "", "", err
			}
			if requested != codeCtx.Language {
				return "", "", fmt.Errorf("context %q uses language %q, not %q", codeCtx.ID, codeCtx.Language, requested)
			}
		}
		id, err := validateCodeContextID(codeCtx.ID)
		if err != nil {
			return "", "", err
		}
		return codeCtx.Language, id, nil
	}
	lang, err := normalizeCodeLanguage(language)
	if err != nil {
		return "", "", err
	}
	if contextID == "" {
		return lang, defaultCodeContextID(lang), nil
	}
	id, err := validateCodeContextID(contextID)
	if err != nil {
		return "", "", err
	}
	return lang, id, nil
}

func outerCodeTimeoutMs(timeoutMs int) (int, error) {
	effective := timeoutMs
	if effective == 0 {
		effective = DefaultCodeTimeoutMs
	}
	if effective < 0 {
		return 0, errors.New("timeout_ms must be a positive integer")
	}
	return effective + outerTimeoutBufferMs, nil
}

func (c *CodeInterpreter) ensureInstalled(ctx context.Context, lang CodeLanguage, force bool) (string, string, error) {
	interpreter, scriptPath, scriptSource := kernelSpec(lang, c.kernelDir)
	c.mu.Lock()
	already := c.installed[lang]
	c.mu.Unlock()
	if force || !already {
		if _, err := c.sandbox.Files().WriteString(ctx, scriptPath, scriptSource); err != nil {
			return "", "", err
		}
		c.mu.Lock()
		c.installed[lang] = true
		c.mu.Unlock()
	}
	return interpreter, scriptPath, nil
}

func (c *CodeInterpreter) invoke(
	ctx context.Context,
	lang CodeLanguage,
	contextID string,
	request map[string]any,
	timeoutMs int,
	stream *codeOutputStream,
) (map[string]any, error) {
	interpreter, scriptPath, err := c.ensureInstalled(ctx, lang, false)
	if err != nil {
		return nil, err
	}
	payloadBytes, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	outerMs, err := outerCodeTimeoutMs(timeoutMs)
	if err != nil {
		return nil, err
	}
	argv := []string{interpreter, scriptPath, "--client", contextID, "--dir", c.kernelDir, "--spill-bytes", "200000"}

	var execution *ExecutionResult
	if stream != nil {
		execution, err = c.streamExecution(ctx, lang, contextID, argv, request, outerMs, stream)
		if err != nil {
			return nil, err
		}
	} else {
		execution, err = c.sandbox.Exec(ctx, Argv(argv...), ExecOptions{
			Stdin:     string(payloadBytes),
			TimeoutMs: outerMs,
		})
		if err != nil {
			return nil, err
		}
		if isMissingKernelScript(execution, scriptPath) {
			if _, _, installErr := c.ensureInstalled(ctx, lang, true); installErr != nil {
				return nil, installErr
			}
			execution, err = c.sandbox.Exec(ctx, Argv(argv...), ExecOptions{
				Stdin:     string(payloadBytes),
				TimeoutMs: outerMs,
			})
			if err != nil {
				return nil, err
			}
		}
	}

	resp, err := parseKernelResponse(execution, lang, contextID)
	if err != nil {
		return nil, err
	}
	if replyFile, ok := resp["_reply_file"].(string); ok && replyFile != "" {
		const maxSpilledReplyBytes int64 = 64 * 1024 * 1024
		raw, readErr := c.sandbox.Files().readAll(ctx, replyFile, maxSpilledReplyBytes)
		_ = c.sandbox.Files().Remove(ctx, replyFile, false)
		if readErr != nil {
			return nil, readErr
		}
		var spilled map[string]any
		if err := json.Unmarshal(raw, &spilled); err != nil {
			return nil, fmt.Errorf("unexpected spilled kernel payload for context %q: %w", contextID, err)
		}
		return spilled, nil
	}
	return resp, nil
}

func (c *CodeInterpreter) streamExecution(
	ctx context.Context,
	lang CodeLanguage,
	contextID string,
	argv []string,
	request map[string]any,
	outerMs int,
	stream *codeOutputStream,
) (*ExecutionResult, error) {
	var execution *ExecutionResult
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.Lock()
		isStarted := c.started[contextID]
		c.mu.Unlock()
		if !isStarted {
			ping, err := c.invoke(ctx, lang, contextID, map[string]any{"op": "ping"}, 0, nil)
			if err != nil {
				return nil, err
			}
			if ok, _ := ping["ok"].(bool); !ok {
				return nil, &Error{
					Code:    CodeKernelUnavailable,
					Message: fmt.Sprintf("failed to start context %q", contextID),
				}
			}
			c.mu.Lock()
			c.started[contextID] = true
			c.mu.Unlock()
		}

		streamReq := make(map[string]any, len(request)+1)
		for k, v := range request {
			streamReq[k] = v
		}
		streamReq["stream"] = true
		reqBytes, err := json.Marshal(streamReq)
		if err != nil {
			return nil, err
		}

		streamArgv := append(append([]string(nil), argv...), "--stream", "--no-spawn")
		proc, err := c.sandbox.Processes().Start(ctx, Argv(streamArgv...), StartOptions{
			ExecOptions: ExecOptions{
				Stdin:     string(reqBytes) + "\n",
				TimeoutMs: outerMs,
			},
		})
		if err != nil {
			return nil, err
		}

		for {
			logs, err := proc.Logs(ctx)
			if err != nil {
				_ = proc.Kill(context.WithoutCancel(ctx))
				return nil, err
			}
			stream.feed(logs.Stdout, logs.Stderr)
			if logs.State == "finished" {
				// The guest log reader reads output before checking exit, so a
				// final reply chunk can arrive after the first finished state.
				for {
					tail, tailErr := proc.Logs(ctx)
					if tailErr != nil {
						return nil, tailErr
					}
					if tail.Stdout == "" && tail.Stderr == "" {
						break
					}
					stream.feed(tail.Stdout, tail.Stderr)
				}
				break
			}
			if err := c.sandbox.client.transport.sleep(ctx, 100*time.Millisecond); err != nil {
				_ = proc.Kill(context.WithoutCancel(ctx))
				return nil, err
			}
		}

		info, err := proc.Info(ctx)
		if err != nil {
			return nil, err
		}
		execution = stream.execution(c.sandbox.ID, info)
		if attempt > 0 || (!isKernelStopped(execution) && !isMissingKernelScript(execution, argv[1])) {
			break
		}
		c.mu.Lock()
		delete(c.started, contextID)
		delete(c.installed, lang)
		c.mu.Unlock()
		if _, _, err := c.ensureInstalled(ctx, lang, true); err != nil {
			return nil, err
		}
		stream.resetForRetry()
	}
	return execution, nil
}

// Run executes code in a persistent interpreter context. Variables, imports, and
// definitions persist across calls using the same context (or the default
// context for the language when omitted).
func (c *CodeInterpreter) Run(ctx context.Context, code string, options RunCodeOptions) (*CodeExecutionResult, error) {
	lang, contextID, err := resolveCodeTarget(options.Language, options.ContextID, options.Context)
	if err != nil {
		return nil, err
	}
	effectiveTimeout := options.TimeoutMs
	if effectiveTimeout == 0 {
		effectiveTimeout = DefaultCodeTimeoutMs
	}
	if effectiveTimeout < 0 {
		return nil, errors.New("timeout_ms must be a positive integer")
	}
	req := map[string]any{
		"op":         "exec",
		"language":   string(lang),
		"code":       code,
		"timeout_ms": effectiveTimeout,
	}
	if options.Cwd != "" {
		req["cwd"] = options.Cwd
	}
	if options.Env != nil {
		req["env"] = options.Env
	}
	var stream *codeOutputStream
	if options.OnStdout != nil || options.OnStderr != nil {
		stream = &codeOutputStream{
			onStdout: options.OnStdout,
			onStderr: options.OnStderr,
		}
	}
	data, err := c.invoke(ctx, lang, contextID, req, effectiveTimeout, stream)
	if err != nil {
		return nil, err
	}
	if stream != nil {
		stream.finish(data)
	}
	return buildCodeExecutionResult(data, lang, contextID), nil
}

// CreateContext creates a new isolated persistent interpreter context.
func (c *CodeInterpreter) CreateContext(ctx context.Context, options CreateCodeContextOptions) (*CodeContext, error) {
	lang, err := normalizeCodeLanguage(options.Language)
	if err != nil {
		return nil, err
	}
	var contextID string
	if options.Name != "" {
		contextID, err = validateCodeContextID(options.Name)
		if err != nil {
			return nil, err
		}
	} else {
		id, err := c.sandbox.client.transport.keyGenerator()
		if err != nil {
			return nil, err
		}
		clean := strings.ReplaceAll(id, "-", "")
		if len(clean) > 12 {
			clean = clean[:12]
		}
		contextID = "ctx-" + clean
	}
	req := map[string]any{
		"op":        "init",
		"exclusive": true,
		"language":  string(lang),
	}
	if options.Cwd != "" {
		req["cwd"] = options.Cwd
	}
	if options.Env != nil {
		req["env"] = options.Env
	}
	data, err := c.invoke(ctx, lang, contextID, req, 0, nil)
	if err != nil {
		return nil, err
	}
	if ok, _ := data["ok"].(bool); !ok {
		errMsg := "unknown error"
		if rawErr, ok := data["error"].(map[string]any); ok {
			if v, ok := rawErr["value"].(string); ok && v != "" {
				errMsg = v
			}
		}
		return nil, &Error{Message: fmt.Sprintf("failed to initialize context %q: %s", contextID, errMsg)}
	}
	out := &CodeContext{
		ID:       contextID,
		Language: lang,
	}
	if v, ok := data["cwd"].(string); ok {
		out.Cwd = v
	}
	if v, ok := data["created_at"].(string); ok {
		out.CreatedAt = v
	}
	if v, ok := data["pid"].(float64); ok {
		pid := int(v)
		out.PID = &pid
	}
	return out, nil
}

const listContextsShell = `dir="$1"
[ -d "$dir" ] || exit 0
for f in "$dir"/*.json; do
  [ -f "$f" ] || continue
  sock="${f%.json}.sock"
  [ -S "$sock" ] || continue
  cat "$f"
  printf "\n"
done
`

const deleteContextShell = `dir="$1"; id="$2"
meta="$dir/$id.json"; sock="$dir/$id.sock"
if [ -f "$meta" ]; then
  pid=$(sed -n 's/.*"pid"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$meta" | head -n 1)
  if [ -n "$pid" ]; then
    kill -TERM "$pid" 2>/dev/null || true
    i=0
    while [ "$i" -lt 20 ] && kill -0 "$pid" 2>/dev/null; do
      sleep 0.05
      i=$((i + 1))
    done
    kill -KILL "$pid" 2>/dev/null || true
  fi
fi
rm -f "$sock" "$meta"
`

// ListContexts lists active persistent interpreter contexts in this sandbox.
func (c *CodeInterpreter) ListContexts(ctx context.Context) ([]CodeContext, error) {
	execution, err := c.sandbox.Exec(ctx, Argv("sh", "-c", listContextsShell, "_", c.kernelDir), ExecOptions{})
	if err != nil {
		return nil, err
	}
	if execution.ExitCode != 0 {
		detail := strings.TrimSpace(execution.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(execution.Stdout)
		}
		return nil, &Error{Message: fmt.Sprintf("failed to list code contexts: %s", detail)}
	}
	return parseCodeContextList(execution.Stdout), nil
}

// DeleteContext stops and removes a persistent interpreter context (idempotent).
func (c *CodeInterpreter) DeleteContext(ctx context.Context, contextID string) error {
	id, err := validateCodeContextID(contextID)
	if err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.started, id)
	c.mu.Unlock()
	execution, err := c.sandbox.Exec(ctx, Argv("sh", "-c", deleteContextShell, "_", c.kernelDir, id), ExecOptions{})
	if err != nil {
		return err
	}
	if execution.ExitCode != 0 {
		detail := strings.TrimSpace(execution.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(execution.Stdout)
		}
		return &Error{Message: fmt.Sprintf("failed to delete code context %q: %s", id, detail)}
	}
	return nil
}

// RestartContext restarts an interpreter context, clearing all in-memory state.
func (c *CodeInterpreter) RestartContext(ctx context.Context, contextID string, options CreateCodeContextOptions) (*CodeContext, error) {
	lang, id, err := resolveCodeTarget(options.Language, contextID, nil)
	if err != nil {
		return nil, err
	}
	cwd := options.Cwd
	if contextID != "" && options.Language == "" {
		existing, listErr := c.ListContexts(ctx)
		if listErr != nil {
			return nil, listErr
		}
		for _, item := range existing {
			if item.ID == id {
				lang = item.Language
				if cwd == "" {
					cwd = item.Cwd
				}
				break
			}
		}
	}
	if err := c.DeleteContext(ctx, id); err != nil {
		return nil, err
	}
	return c.CreateContext(ctx, CreateCodeContextOptions{
		Language: string(lang),
		Cwd:      cwd,
		Env:      options.Env,
		Name:     id,
	})
}

// Reset terminates an interpreter session so state starts fresh on the next Run.
func (c *CodeInterpreter) Reset(ctx context.Context, language string, contextID string) error {
	_, id, err := resolveCodeTarget(language, contextID, nil)
	if err != nil {
		return err
	}
	return c.DeleteContext(ctx, id)
}

type codeOutputStream struct {
	onStdout        func(string)
	onStderr        func(string)
	deliveredStdout int
	deliveredStderr int
	partial         string
	reply           string
	stderr          string
}

func (s *codeOutputStream) resetForRetry() {
	s.partial = ""
	s.reply = ""
	s.stderr = ""
}

func (s *codeOutputStream) feed(stdoutChunk, stderrChunk string) {
	s.stderr += stderrChunk
	combined := s.partial + stdoutChunk
	lines := strings.Split(combined, "\n")
	s.partial = lines[len(lines)-1]
	for _, line := range lines[:len(lines)-1] {
		if strings.HasPrefix(line, `{"_stream"`) {
			var frame struct {
				Stream string `json:"_stream"`
				Data   string `json:"data"`
			}
			if json.Unmarshal([]byte(line), &frame) == nil {
				s.deliver(frame.Stream, frame.Data)
				continue
			}
		}
		if line != "" {
			s.reply = line
		}
	}
}

func (s *codeOutputStream) finish(data map[string]any) {
	if stdout, ok := data["stdout"].(string); ok && len(stdout) > s.deliveredStdout {
		s.deliver("stdout", stdout[s.deliveredStdout:])
	}
	if stderr, ok := data["stderr"].(string); ok && len(stderr) > s.deliveredStderr {
		s.deliver("stderr", stderr[s.deliveredStderr:])
	}
}

func (s *codeOutputStream) deliver(stream, text string) {
	if text == "" {
		return
	}
	if stream == "stdout" {
		s.deliveredStdout += len(text)
		if s.onStdout != nil {
			s.onStdout(text)
		}
	} else if stream == "stderr" {
		s.deliveredStderr += len(text)
		if s.onStderr != nil {
			s.onStderr(text)
		}
	}
}

func (s *codeOutputStream) execution(sandboxID string, info *ProcessInfo) *ExecutionResult {
	exitCode := 0
	if info.ExitCode != nil {
		exitCode = *info.ExitCode
	}
	stdout := s.reply
	if stdout == "" {
		stdout = s.partial
	}
	return &ExecutionResult{
		SandboxID:   sandboxID,
		ExecutionID: info.ID,
		Stdout:      stdout,
		Stderr:      s.stderr,
		ExitCode:    exitCode,
		Success:     exitCode == 0,
	}
}

func isMissingKernelScript(execution *ExecutionResult, scriptPath string) bool {
	if execution.ExitCode == 0 {
		return false
	}
	combined := execution.Stderr + "\n" + execution.Stdout
	return strings.Contains(combined, scriptPath) &&
		(strings.Contains(combined, "No such file or directory") ||
			strings.Contains(combined, "ENOENT") ||
			strings.Contains(combined, "Cannot find module"))
}

func isKernelStopped(execution *ExecutionResult) bool {
	return execution.ExitCode == 3 && strings.Contains(execution.Stderr, "MOSAIC_KERNEL_NOT_RUNNING")
}

func parseKernelResponse(execution *ExecutionResult, lang CodeLanguage, contextID string) (map[string]any, error) {
	if execution.ExitCode != 0 {
		detail := strings.TrimSpace(execution.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(execution.Stdout)
		}
		detailLower := strings.ToLower(detail)
		interpreter := "python3"
		template := "python-3.11"
		if lang == CodeLanguageJavaScript {
			interpreter = "node"
			template = "node-20"
		}
		missingScriptHint := strings.Contains(detailLower, "can't open file") || strings.Contains(detailLower, "cannot find module")
		missingRuntime := execution.ExitCode == 127 || (!missingScriptHint &&
			(strings.Contains(detailLower, "not found") ||
				(strings.Contains(detailLower, interpreter) &&
					(strings.Contains(detailLower, "no such file or directory") || strings.Contains(detailLower, "enoent")))))
		if missingRuntime {
			msg := fmt.Sprintf("%s is not installed in this sandbox template; create a sandbox with template=%q or template=\"base\" (includes both Python and Node.js), or install %s.", interpreter, template, interpreter)
			if detail != "" {
				msg += " (" + detail + ")"
			}
			return nil, &Error{Code: CodeKernelUnavailable, Message: msg}
		}
		msg := fmt.Sprintf("code interpreter kernel failed (exit %d) for context %q", execution.ExitCode, contextID)
		if detail != "" {
			msg += ": " + detail
		}
		return nil, &Error{Code: CodeKernelUnavailable, Message: msg}
	}
	text := strings.Trim(execution.Stdout, "\r\n")
	if text == "" {
		msg := fmt.Sprintf("code interpreter kernel returned empty output for context %q", contextID)
		if s := strings.TrimSpace(execution.Stderr); s != "" {
			msg += ": " + s
		}
		return nil, &Error{Code: CodeKernelUnavailable, Message: msg}
	}
	lines := strings.Split(text, "\n")
	line := strings.TrimRight(lines[len(lines)-1], "\r")
	var data map[string]any
	if err := json.Unmarshal([]byte(line), &data); err != nil {
		return nil, &Error{Message: fmt.Sprintf("code interpreter kernel returned invalid JSON: %v", err)}
	}
	if data == nil {
		return nil, &Error{Message: "code interpreter kernel returned a non-object JSON payload"}
	}
	return data, nil
}

func buildCodeExecutionResult(data map[string]any, lang CodeLanguage, contextID string) *CodeExecutionResult {
	var codeErr *CodeError
	if rawErr, ok := data["error"].(map[string]any); ok {
		name, _ := rawErr["name"].(string)
		if name == "" {
			name = "Error"
		}
		val, _ := rawErr["value"].(string)
		tb, _ := rawErr["traceback"].(string)
		codeErr = &CodeError{Name: name, Value: val, Traceback: tb}
	}

	var artifacts []CodeArtifact
	if rawArts, ok := data["artifacts"].([]any); ok {
		for _, raw := range rawArts {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			mime, _ := item["mime_type"].(string)
			if mime == "" {
				mime = "application/octet-stream"
			}
			format, _ := item["format"].(string)
			b64, _ := item["data_base64"].(string)
			name, _ := item["name"].(string)
			art := CodeArtifact{
				MimeType:   mime,
				Format:     format,
				DataBase64: b64,
				Name:       name,
			}
			if w, ok := item["width"].(float64); ok {
				wi := int(w)
				art.Width = &wi
			}
			if h, ok := item["height"].(float64); ok {
				hi := int(h)
				art.Height = &hi
			}
			artifacts = append(artifacts, art)
		}
	}

	var resultPtr *string
	if v, ok := data["result"].(string); ok {
		resultPtr = &v
	}
	stdout, _ := data["stdout"].(string)
	stderr, _ := data["stderr"].(string)
	execCount := 0
	if v, ok := data["execution_count"].(float64); ok {
		execCount = int(v)
	}
	durationMS, _ := data["duration_ms"].(float64)
	truncated, _ := data["outputs_truncated"].(bool)

	return &CodeExecutionResult{
		Stdout:           stdout,
		Stderr:           stderr,
		Result:           resultPtr,
		Error:            codeErr,
		Artifacts:        artifacts,
		ContextID:        contextID,
		Language:         lang,
		ExecutionCount:   execCount,
		DurationMS:       durationMS,
		Outputs:          buildCodeOutputs(data, resultPtr, artifacts),
		OutputsTruncated: truncated,
	}
}

func buildCodeOutputs(data map[string]any, result *string, artifacts []CodeArtifact) []CodeOutput {
	rawOutputs, ok := data["outputs"].([]any)
	if !ok {
		var outputs []CodeOutput
		if result != nil {
			r := *result
			outputs = append(outputs, CodeOutput{Text: &r, IsMainResult: true})
		}
		for i := range artifacts {
			a := artifacts[i]
			outputs = append(outputs, CodeOutput{PNG: &a})
		}
		return outputs
	}
	outputs := make([]CodeOutput, 0, len(rawOutputs))
	for _, raw := range rawOutputs {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		isMain, _ := item["is_main_result"].(bool)
		out := CodeOutput{
			IsMainResult: isMain,
			JSON:         item["json"],
		}
		if isMain {
			out.Text = result
		} else if s, ok := item["text"].(string); ok {
			out.Text = &s
		}
		if s, ok := item["html"].(string); ok {
			out.HTML = &s
		}
		if s, ok := item["svg"].(string); ok {
			out.SVG = &s
		}
		if s, ok := item["markdown"].(string); ok {
			out.Markdown = &s
		}
		if s, ok := item["latex"].(string); ok {
			out.LaTeX = &s
		}
		if idxFloat, ok := item["png_artifact"].(float64); ok {
			idx := int(idxFloat)
			if idx >= 0 && idx < len(artifacts) {
				a := artifacts[idx]
				out.PNG = &a
			}
		}
		if omittedRaw, ok := item["omitted"].([]any); ok {
			for _, name := range omittedRaw {
				out.Omitted = append(out.Omitted, fmt.Sprint(name))
			}
		}
		outputs = append(outputs, out)
	}
	return outputs
}

func parseCodeContextList(stdout string) []CodeContext {
	var contexts []CodeContext
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		var item struct {
			ID        string `json:"id"`
			Language  string `json:"language"`
			Cwd       string `json:"cwd"`
			CreatedAt string `json:"created_at"`
			PID       *int   `json:"pid"`
		}
		if json.Unmarshal([]byte(line), &item) != nil || item.ID == "" {
			continue
		}
		lang := CodeLanguage(item.Language)
		if lang == "" {
			lang = CodeLanguagePython
		}
		if lang != CodeLanguagePython && lang != CodeLanguageJavaScript {
			continue
		}
		contexts = append(contexts, CodeContext{
			ID:        item.ID,
			Language:  lang,
			Cwd:       item.Cwd,
			CreatedAt: item.CreatedAt,
			PID:       item.PID,
		})
	}
	return contexts
}

func artifactExtension(a CodeArtifact) string {
	fmtStr := nonAlnumPattern.ReplaceAllString(strings.ToLower(strings.TrimSpace(a.Format)), "")
	if fmtStr != "" {
		return fmtStr
	}
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(a.MimeType, ";", 2)[0]))
	if ext, ok := mimeExtensions[mime]; ok {
		return ext
	}
	return "bin"
}

func sanitizeArtifactFilename(a CodeArtifact, index int) string {
	ext := artifactExtension(a)
	fallback := fmt.Sprintf("artifact_%d.%s", index, ext)
	if ext == "" {
		fallback = fmt.Sprintf("artifact_%d", index)
	}
	if strings.TrimSpace(a.Name) == "" {
		return fallback
	}
	cleaned := strings.ReplaceAll(a.Name, "\x00", "")
	parts := pathSplitRe.Split(cleaned, -1)
	leaf := strings.TrimSpace(parts[len(parts)-1])
	leaf = unsafeFileCharRe.ReplaceAllString(leaf, "_")
	leaf = strings.TrimLeft(leaf, ".")
	if leaf == "" {
		return fallback
	}
	return leaf
}

func uniqueFilename(filename string, used map[string]struct{}) string {
	if _, exists := used[strings.ToLower(filename)]; !exists {
		used[strings.ToLower(filename)] = struct{}{}
		return filename
	}
	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	for counter := 2; ; counter++ {
		candidate := fmt.Sprintf("%s_%d%s", stem, counter, ext)
		if _, exists := used[strings.ToLower(candidate)]; !exists {
			used[strings.ToLower(candidate)] = struct{}{}
			return candidate
		}
	}
}
