package mosaic

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func testWSUpgrade(t *testing.T, w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter) {
	t.Helper()
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, `{"error":"upgrade_required"}`, http.StatusUpgradeRequired)
		return nil, nil
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("ResponseWriter does not support Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		t.Fatalf("hijack: %v", err)
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n")
	_ = rw.Flush()
	return conn, rw
}

func testWSWriteServerFrame(conn net.Conn, fin bool, opcode byte, payload []byte) error {
	var hdr []byte
	b0 := opcode & 0x0F
	if fin {
		b0 |= 0x80
	}
	hdr = append(hdr, b0)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 65535:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, 127)
		hdr = append(hdr, ext[:]...)
	}
	if _, err := conn.Write(hdr); err != nil {
		return err
	}
	if n > 0 {
		_, err := conn.Write(payload)
		return err
	}
	return nil
}

func testWSReadClientFrame(r io.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return opcode, payload, nil
}

func TestPtyCreateWriteReadResizeSignalWaitKill(t *testing.T) {
	var mu sync.Mutex
	var gotAuth string
	var gotFrames []string
	var deleted bool

	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/pty":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["cols"] != float64(120) || req["rows"] != float64(40) || req["shell"] != "/bin/bash" {
				t.Errorf("unexpected create payload: %#v", req)
			}
			_ = json.NewEncoder(w).Encode(PtyInfo{
				PtyID:     "pty-1",
				SandboxID: "sb-1",
				Cols:      120,
				Rows:      40,
				Shell:     "/bin/bash",
				Cwd:       "/workspace",
				State:     "running",
				PID:       42,
				WSPath:    "/v1/sandboxes/sb-1/pty/pty-1/ws",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb-1/pty/pty-1/ws":
			mu.Lock()
			gotAuth = r.Header.Get("Authorization")
			mu.Unlock()
			conn, rw := testWSUpgrade(t, w, r)
			if conn == nil {
				return
			}
			defer conn.Close()

			// Send a ping first; client must reply with pong automatically.
			_ = testWSWriteServerFrame(conn, true, wsOpPing, []byte("hb"))
			// Send a fragmented binary message ("hel" + "lo\n").
			_ = testWSWriteServerFrame(conn, false, wsOpBinary, []byte("hel"))
			_ = testWSWriteServerFrame(conn, true, wsOpCont, []byte("lo\n"))

			for i := 0; i < 4; i++ {
				op, data, err := testWSReadClientFrame(rw)
				if err != nil {
					return
				}
				mu.Lock()
				switch op {
				case wsOpPong:
					gotFrames = append(gotFrames, "pong:"+string(data))
				case wsOpBinary:
					gotFrames = append(gotFrames, "bin:"+string(data))
					_ = testWSWriteServerFrame(conn, true, wsOpBinary, []byte("echo:"+string(data)))
				case wsOpText:
					gotFrames = append(gotFrames, "text:"+string(data))
				}
				mu.Unlock()
			}
			_ = testWSWriteServerFrame(conn, true, wsOpText, []byte(`{"type":"exit","exit_code":7}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/sb-1/pty/pty-1":
			mu.Lock()
			deleted = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	ctx := context.Background()
	pty, err := sb.Pty().Create(ctx, PtyOptions{Cols: 120, Rows: 40, Shell: "/bin/bash"})
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()

	chunk, err := pty.Read(ctx)
	if err != nil {
		t.Fatalf("Read 1: %v", err)
	}
	if string(chunk) != "hello\n" {
		t.Fatalf("chunk 1 = %q", string(chunk))
	}

	if err := pty.WriteString(ctx, "ls\n"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if err := pty.Resize(ctx, 100, 30); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := pty.Signal(ctx, "SIGINT"); err != nil {
		t.Fatalf("Signal: %v", err)
	}

	out, code, err := pty.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(out) != "echo:ls\n" || code != 7 {
		t.Fatalf("Wait = (%q, %d)", string(out), code)
	}
	if gotCode, ok := pty.ExitCode(); !ok || gotCode != 7 {
		t.Fatalf("ExitCode = (%d, %v)", gotCode, ok)
	}

	if err := pty.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotAuth != "Bearer msk_test" {
		t.Fatalf("WS Authorization = %q", gotAuth)
	}
	if !deleted {
		t.Fatal("Kill did not call DELETE")
	}
	joined := strings.Join(gotFrames, "|")
	for _, want := range []string{"pong:hb", "bin:ls\n", `"type":"resize"`, `"type":"signal"`} {
		if !strings.Contains(joined, want) {
			t.Fatalf("frames %q missing %q", joined, want)
		}
	}
}

func TestPtyHTTPResizeFallbackAndSignalExitCode(t *testing.T) {
	var resized bool
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/pty":
			_ = json.NewEncoder(w).Encode(PtyInfo{PtyID: "pty-2", SandboxID: "sb-1", Cols: 80, Rows: 24})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/sb-1/pty/pty-2/resize":
			resized = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/sb-1/pty/pty-2/ws":
			conn, _ := testWSUpgrade(t, w, r)
			if conn == nil {
				return
			}
			defer conn.Close()
			_ = testWSWriteServerFrame(conn, true, wsOpText, []byte(`{"type":"exit","signal":"SIGTERM"}`))
		default:
			http.NotFound(w, r)
		}
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	ctx := context.Background()
	pty, err := sb.Pty().Create(ctx, PtyOptions{NoConnect: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := pty.Resize(ctx, 132, 50); err != nil {
		t.Fatal(err)
	}
	if !resized {
		t.Fatal("expected HTTP resize fallback when not connected")
	}
	_, code, err := pty.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if code != 143 {
		t.Fatalf("expected SIGTERM exit code 143, got %d", code)
	}
}

func TestPtyUpgradeErrorAndContextCancel(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/sb-1/pty/missing/ws" {
			http.Error(w, `{"error":"not_found","message":"pty gone"}`, http.StatusNotFound)
			return
		}
		if r.URL.Path == "/v1/sandboxes/sb-1/pty/hang/ws" {
			conn, _ := testWSUpgrade(t, w, r)
			if conn == nil {
				return
			}
			defer conn.Close()
			time.Sleep(500 * time.Millisecond)
			return
		}
		http.NotFound(w, r)
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	_, err := sb.Pty().Attach(context.Background(), "missing", true)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound on 404 upgrade, got %v", err)
	}

	pty, err := sb.Pty().Attach(context.Background(), "hang", true)
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()
	readCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = pty.Read(readCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
}

func TestPtyWaitUnexpectedEOFWithoutExitEvent(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sandboxes/sb-1/pty/drop/ws" {
			conn, _ := testWSUpgrade(t, w, r)
			if conn == nil {
				return
			}
			_ = testWSWriteServerFrame(conn, true, wsOpBinary, []byte("partial"))
			_ = conn.Close()
			return
		}
		http.NotFound(w, r)
	}))

	sb := &Sandbox{ID: "sb-1", client: client}
	pty, err := sb.Pty().Attach(context.Background(), "drop", true)
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()
	out, _, err := pty.Wait(context.Background())
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF, got %v", err)
	}
	if string(out) != "partial" {
		t.Fatalf("partial output = %q", string(out))
	}
}
