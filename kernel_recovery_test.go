package mosaic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestJavaScriptResumedCellDeadlineResetsContext(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("kernel daemon recovery uses Linux process identity")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is not installed")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "kernel.cjs")
	if err := os.WriteFile(script, []byte(jsKernelScript), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var meta struct {
			PID int `json:"pid"`
		}
		if data, err := os.ReadFile(filepath.Join(dir, "review.json")); err == nil && json.Unmarshal(data, &meta) == nil && meta.PID > 1 {
			if process, err := os.FindProcess(meta.PID); err == nil {
				_ = process.Kill()
			}
		}
	})
	request := func(payload map[string]any) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		data, _ := json.Marshal(payload)
		command := exec.CommandContext(ctx, node, script, "--client", "review", "--dir", dir)
		command.Stdin = bytes.NewReader(data)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		output, err := command.Output()
		if err != nil {
			t.Fatalf("kernel client: %v, %s", err, stderr.String())
		}
		var result map[string]any
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("kernel response %q: %v", output, err)
		}
		return result
	}
	initial := request(map[string]any{"code": "globalThis.saved = 42; saved", "timeout_ms": 2000})
	if initial["ok"] != true {
		t.Fatalf("initial cell: %v", initial)
	}
	legacyRequest := func(payload map[string]any) map[string]any {
		t.Helper()
		conn, err := net.DialTimeout("unix", filepath.Join(dir, "review.sock"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		data, _ := json.Marshal(payload)
		if _, err := io.WriteString(conn, string(data)+"\n"); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(line, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	// Old clients do not opt into the handshake and must see a final reply.
	legacy := legacyRequest(map[string]any{"op": "exec", "language": "javascript", "code": "saved", "timeout_ms": 2000})
	if legacy["ok"] != true || legacy["result"] != "42" {
		t.Fatalf("legacy client did not receive a final reply: %v", legacy)
	}
	wrongLanguage := legacyRequest(map[string]any{"op": "exec", "language": "python", "code": "print(42)"})
	if detail, _ := wrongLanguage["error"].(map[string]any); detail["name"] != "LanguageMismatchError" {
		t.Fatalf("wrong language received a control/success frame: %v", wrongLanguage)
	}
	t.Run("legacy daemon accepts no submitted code", func(t *testing.T) {
		listener, err := net.Listen("unix", filepath.Join(dir, "legacy.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		operations := make(chan string, 4)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				line, err := bufio.NewReader(conn).ReadBytes('\n')
				if err == nil {
					var payload map[string]any
					_ = json.Unmarshal(line, &payload)
					op, _ := payload["op"].(string)
					operations <- op
					_, _ = io.WriteString(conn, "{\"ok\":true,\"language\":\"javascript\"}\n")
				}
				_ = conn.Close()
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, node, script, "--client", "legacy", "--dir", dir)
		command.Stdin = strings.NewReader(`{"code":"globalThis.changed = true","timeout_ms":1000}`)
		output, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err)
		}
		if detail, _ := result["error"].(map[string]any); detail["name"] != "KernelUpgradeRequiredError" {
			t.Fatalf("legacy daemon should require explicit restart: %v", result)
		}
		_ = listener.Close()
		<-stopped
		close(operations)
		var seen []string
		for operation := range operations {
			seen = append(seen, operation)
		}
		if len(seen) != 1 || seen[0] != "ping" {
			t.Fatalf("code was submitted before capability check: %v", seen)
		}
	})
	recoverable := request(map[string]any{"code": "await new Promise(resolve => setTimeout(resolve, 500))", "timeout_ms": 40})
	if recoverable["ok"] != false || recoverable["context_reset"] == true {
		t.Fatalf("ordinary timeout should retain context: %v", recoverable)
	}
	if detail, _ := recoverable["error"].(map[string]any); !strings.Contains(detail["value"].(string), "after 40ms") {
		t.Fatalf("configured timeout label changed: %v", recoverable)
	}
	retained := request(map[string]any{"code": "saved", "timeout_ms": 2000})
	if retained["ok"] != true || retained["result"] != "42" {
		t.Fatalf("recoverable timeout discarded bindings: %v", retained)
	}
	// Synchronous preparation consumes the same budget as the later await.
	prepared := request(map[string]any{
		"code":       "Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 350); await new Promise(resolve => setTimeout(resolve, 500))",
		"timeout_ms": 500,
	})
	if prepared["ok"] != false || prepared["context_reset"] == true {
		t.Fatalf("synchronous preparation restarted the timeout budget: %v", prepared)
	}
	// Cancel a queued request without stopping the healthy active request or
	// allowing the canceled cell to execute after that active request finishes.
	marker := filepath.Join(dir, "active")
	markerJSON, _ := json.Marshal(marker)
	firstPayload, _ := json.Marshal(map[string]any{
		"code":       "require('node:fs').writeFileSync(" + string(markerJSON) + ", 'ready'); await new Promise(resolve => setTimeout(resolve, 600)); saved",
		"timeout_ms": 2000,
	})
	firstCtx, stopFirst := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopFirst()
	first := exec.CommandContext(firstCtx, node, script, "--client", "review", "--dir", dir)
	first.Stdin = bytes.NewReader(firstPayload)
	var firstOutput, firstError bytes.Buffer
	first.Stdout, first.Stderr = &firstOutput, &firstError
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	markerDeadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(markerDeadline) {
			t.Fatal("active request did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	queued := request(map[string]any{"code": "globalThis.queuedChanged = true", "timeout_ms": 40})
	if queued["ok"] != false || queued["context_reset"] != false {
		t.Fatalf("queued timeout reset the active context: %v", queued)
	}
	if err := first.Wait(); err != nil {
		t.Fatalf("active client: %v, %s", err, firstError.String())
	}
	var active map[string]any
	if err := json.Unmarshal(firstOutput.Bytes(), &active); err != nil || active["ok"] != true || active["result"] != "42" {
		t.Fatalf("active request did not finish: %s, %v", firstOutput.String(), err)
	}
	unchanged := request(map[string]any{"code": "typeof queuedChanged + ':' + saved", "timeout_ms": 2000})
	if unchanged["ok"] != true || !strings.Contains(unchanged["result"].(string), "undefined:42") {
		t.Fatalf("canceled queued cell changed context: %v", unchanged)
	}
	// A bounded synchronous wait after await runs on the daemon's event loop.
	// The separate client must still enforce the execution deadline.
	result := request(map[string]any{
		"code":       "await Promise.resolve(); Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 650); 42",
		"timeout_ms": 80,
	})
	kernelError, _ := result["error"].(map[string]any)
	if kernelError["name"] != "TimeoutError" || result["context_reset"] != true || !strings.Contains(kernelError["value"].(string), "variables were discarded") {
		t.Fatalf("deadline/recovery response: %v", result)
	}
	fresh := request(map[string]any{"code": "typeof saved", "timeout_ms": 2000})
	if fresh["ok"] != true || !strings.Contains(fresh["result"].(string), "undefined") {
		t.Fatalf("context did not restart cleanly: %v", fresh)
	}
}
