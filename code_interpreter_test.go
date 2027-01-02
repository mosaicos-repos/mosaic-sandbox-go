package mosaic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCodeInterpreterRunRichOutputsAndArtifacts(t *testing.T) {
	var mu sync.Mutex
	writes := make(map[string]string)
	var execCount int

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			var req struct {
				Path          string `json:"path"`
				ContentBase64 string `json:"content_base64"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			raw, _ := base64.StdEncoding.DecodeString(req.ContentBase64)
			mu.Lock()
			writes[req.Path] = string(raw)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"size": len(raw)})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/exec":
			var req struct {
				Argv  []string `json:"argv"`
				Stdin string   `json:"stdin"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			var kreq map[string]any
			_ = json.Unmarshal([]byte(req.Stdin), &kreq)
			mu.Lock()
			execCount++
			n := execCount
			mu.Unlock()

			reply := map[string]any{
				"stdout":          "hello world\n",
				"stderr":          "",
				"result":          "42",
				"execution_count": n,
				"duration_ms":     12.5,
				"artifacts": []map[string]any{
					{
						"mime_type":   "image/png",
						"format":      "png",
						"data_base64": pngB64,
						"name":        "../escape/chart.png",
						"width":       640,
						"height":      480,
					},
				},
				"outputs": []map[string]any{
					{
						"is_main_result": true,
						"html":           "<b>42</b>",
						"markdown":       "**42**",
						"json":           map[string]any{"answer": 42},
						"png_artifact":   0,
					},
				},
			}
			line, _ := json.Marshal(reply)
			_ = json.NewEncoder(w).Encode(ExecutionResult{
				SandboxID: "sb-1",
				Stdout:    string(line) + "\n",
				ExitCode:  0,
				Success:   true,
			})
		default:
			http.NotFound(w, r)
		}
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	ctx := context.Background()
	res, err := sb.RunCode(ctx, "x = 42\nprint('hello world')\nx", RunCodeOptions{Language: "py"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ok() || res.Stdout != "hello world\n" || res.Result == nil || *res.Result != "42" {
		t.Fatalf("unexpected result: %#v", res)
	}
	if res.Language != CodeLanguagePython || res.ContextID != "default-python" {
		t.Fatalf("lang/ctx = %q / %q", res.Language, res.ContextID)
	}
	if res.HTML() != "<b>42</b>" || res.Markdown() != "**42**" || len(res.Charts()) != 1 {
		t.Fatalf("rich outputs mismatch: html=%q md=%q charts=%d", res.HTML(), res.Markdown(), len(res.Charts()))
	}

	// Second call should reuse installed kernel script without re-uploading it.
	_, err = sb.RunCode(ctx, "x + 1", RunCodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := writes[DefaultCodeKernelDir+"/python_kernel.py"]; !ok {
		t.Fatalf("expected python kernel script write, got %v", writes)
	}

	// SaveArtifacts must sanitize traversal names and deduplicate across repeated saves.
	dir := t.TempDir()
	paths1, err := res.SaveArtifacts(dir)
	if err != nil || len(paths1) != 1 || filepath.Base(paths1[0]) != "chart.png" {
		t.Fatalf("SaveArtifacts 1 = (%v, %v)", paths1, err)
	}
	paths2, err := res.SaveArtifacts(dir)
	if err != nil || len(paths2) != 1 || filepath.Base(paths2[0]) != "chart_2.png" {
		t.Fatalf("SaveArtifacts 2 = (%v, %v)", paths2, err)
	}
	savedBytes, err := os.ReadFile(paths1[0])
	if err != nil || string(savedBytes) != string(pngBytes) {
		t.Fatalf("saved artifact bytes mismatch: %q, %v", string(savedBytes), err)
	}
}

func TestCodeInterpreterStreamingAndSpill(t *testing.T) {
	var logCalls int
	var removedReplyFile string
	spilledPayload := `{"stdout":"part1\npart2\n","stderr":"warn\n","result":"done","execution_count":1}`

	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			_ = json.NewEncoder(w).Encode(map[string]any{"size": 10})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/exec":
			// Ping before streaming
			_ = json.NewEncoder(w).Encode(ExecutionResult{
				SandboxID: "sb-1",
				Stdout:    `{"ok":true}` + "\n",
				ExitCode:  0,
				Success:   true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/processes":
			_ = json.NewEncoder(w).Encode(ProcessInfo{ID: "proc-1", SandboxID: "sb-1", State: "running"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb-1/processes/proc-1/logs":
			logCalls++
			switch logCalls {
			case 1:
				_ = json.NewEncoder(w).Encode(ProcessLogs{
					ProcessID:        "proc-1",
					Stdout:           `{"_stream":"stdout","data":"part1\n"}` + "\n",
					NextStdoutOffset: 38,
					State:            "running",
				})
			case 2:
				// First finished poll before final reply flushes.
				_ = json.NewEncoder(w).Encode(ProcessLogs{
					ProcessID:        "proc-1",
					Stdout:           "",
					NextStdoutOffset: 38,
					State:            "finished",
				})
			case 3:
				// Final reply arrives on drain poll after finished state.
				_ = json.NewEncoder(w).Encode(ProcessLogs{
					ProcessID:        "proc-1",
					Stdout:           `{"_reply_file":"/tmp/.mosaic-code-kernel/reply-1.json"}` + "\n",
					NextStdoutOffset: 94,
					State:            "finished",
				})
			default:
				_ = json.NewEncoder(w).Encode(ProcessLogs{
					ProcessID:        "proc-1",
					NextStdoutOffset: 94,
					State:            "finished",
				})
			}
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb-1/processes/proc-1":
			zero := 0
			_ = json.NewEncoder(w).Encode(ProcessInfo{ID: "proc-1", SandboxID: "sb-1", State: "finished", ExitCode: &zero})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			mid := len(spilledPayload) / 2
			if r.URL.Query().Get("offset") == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"content_base64": base64.StdEncoding.EncodeToString([]byte(spilledPayload[:mid])),
					"eof":            false,
					"version":        "v1",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"content_base64": base64.StdEncoding.EncodeToString([]byte(spilledPayload[mid:])),
				"eof":            true,
				"version":        "v1",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			removedReplyFile = r.URL.Query().Get("path")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	var streamedOut, streamedErr []string
	res, err := sb.RunCode(context.Background(), "console.log('part1')", RunCodeOptions{
		Language: "js",
		OnStdout: func(s string) { streamedOut = append(streamedOut, s) },
		OnStderr: func(s string) { streamedErr = append(streamedErr, s) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Language != CodeLanguageJavaScript || res.Result == nil || *res.Result != "done" {
		t.Fatalf("unexpected streaming result: %#v", res)
	}
	if strings.Join(streamedOut, "") != "part1\npart2\n" {
		t.Fatalf("streamed stdout = %#v", streamedOut)
	}
	if strings.Join(streamedErr, "") != "warn\n" {
		t.Fatalf("streamed stderr = %#v", streamedErr)
	}
	if removedReplyFile != "/tmp/.mosaic-code-kernel/reply-1.json" {
		t.Fatalf("expected spilled reply file removal, got %q", removedReplyFile)
	}
}

func TestCodeInterpreterContextsAndErrors(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/v1/sandboxes/sb-1/files/content":
			_ = json.NewEncoder(w).Encode(map[string]any{"size": 10})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/exec":
			var req struct {
				Argv  []string `json:"argv"`
				Stdin string   `json:"stdin"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Argv) >= 2 && req.Argv[0] == "sh" {
				if strings.Contains(req.Argv[2], "cat \"$f\"") {
					_ = json.NewEncoder(w).Encode(ExecutionResult{
						Stdout:   `{"id":"analytics","language":"python","cwd":"/workspace","pid":99}` + "\n",
						ExitCode: 0,
						Success:  true,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(ExecutionResult{ExitCode: 0, Success: true})
				return
			}
			if strings.Contains(req.Stdin, `"missing-runtime"`) {
				_ = json.NewEncoder(w).Encode(ExecutionResult{
					Stderr:   "node: not found",
					ExitCode: 127,
					Success:  false,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(ExecutionResult{
				Stdout:   `{"ok":true,"cwd":"/app","created_at":"2027-01-01T00:00:00Z","pid":123}` + "\n",
				ExitCode: 0,
				Success:  true,
			})
		default:
			http.NotFound(w, r)
		}
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	ctx := context.Background()

	codeCtx, err := sb.Code().CreateContext(ctx, CreateCodeContextOptions{Language: "python", Name: "analytics", Cwd: "/app"})
	if err != nil {
		t.Fatal(err)
	}
	if codeCtx.ID != "analytics" || codeCtx.Cwd != "/app" || codeCtx.PID == nil || *codeCtx.PID != 123 {
		t.Fatalf("CreateContext = %#v", codeCtx)
	}

	contexts, err := sb.Code().ListContexts(ctx)
	if err != nil || len(contexts) != 1 || contexts[0].ID != "analytics" {
		t.Fatalf("ListContexts = (%#v, %v)", contexts, err)
	}

	if err := sb.Code().DeleteContext(ctx, "analytics"); err != nil {
		t.Fatal(err)
	}

	// Missing runtime produces structured CodeKernelUnavailable error.
	_, err = sb.RunCode(ctx, "missing-runtime", RunCodeOptions{Language: "javascript"})
	var apiErr *Error
	if err == nil || !strings.Contains(err.Error(), "node is not installed") {
		t.Fatalf("expected missing runtime error, got %v", err)
	}
	if !AsError(err, &apiErr) || apiErr.Code != CodeKernelUnavailable {
		t.Fatalf("expected CodeKernelUnavailable, got %#v", err)
	}

	// Invalid context ID rejected client-side.
	if _, err := sb.Code().CreateContext(ctx, CreateCodeContextOptions{Name: "../bad"}); err == nil {
		t.Fatal("expected invalid context ID error")
	}
}

func AsError(err error, target **Error) bool {
	if e, ok := err.(*Error); ok {
		*target = e
		return true
	}
	return false
}
