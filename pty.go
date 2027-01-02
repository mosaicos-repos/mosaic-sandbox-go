package mosaic

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpCont   = 0x0
	wsOpText   = 0x1
	wsOpBinary = 0x2
	wsOpClose  = 0x8
	wsOpPing   = 0x9
	wsOpPong   = 0xA

	maxWSMessageBytes = 16 * 1024 * 1024
)

// PtyInfo describes an interactive PTY session inside a sandbox.
type PtyInfo struct {
	PtyID       string `json:"pty_id"`
	SandboxID   string `json:"sandbox_id"`
	Cols        int    `json:"cols"`
	Rows        int    `json:"rows"`
	Shell       string `json:"shell"`
	Cwd         string `json:"cwd"`
	State       string `json:"state"`
	PID         int    `json:"pid"`
	WSPath      string `json:"ws_path"`
	CreatedAtNS int64  `json:"created_at_ns"`
	ExitCode    *int   `json:"exit_code,omitempty"`
}

// PtyOptions configures a new interactive PTY session.
type PtyOptions struct {
	Cols      int
	Rows      int
	Shell     string
	Argv      []string
	Env       map[string]string
	Cwd       string
	User      string
	NoConnect bool
}

// PtyAPI provides interactive PTY operations on a Sandbox.
type PtyAPI struct {
	sandbox *Sandbox
}

// Pty returns the interactive PTY API for this sandbox.
func (s *Sandbox) Pty() *PtyAPI {
	return &PtyAPI{sandbox: s}
}

// Create spawns a new interactive PTY in the sandbox and connects its WebSocket
// stream unless options.NoConnect is true. If attachment fails, Create deletes
// the new PTY; if cleanup also fails, it returns the handle alongside the error
// so the caller can retry Kill.
func (p *PtyAPI) Create(ctx context.Context, options PtyOptions) (*Pty, error) {
	cols := options.Cols
	if cols <= 0 {
		cols = 80
	}
	rows := options.Rows
	if rows <= 0 {
		rows = 24
	}
	body := map[string]any{
		"cols": cols,
		"rows": rows,
	}
	if options.Shell != "" {
		body["shell"] = options.Shell
	}
	if len(options.Argv) > 0 {
		body["argv"] = options.Argv
	}
	if options.Env != nil {
		body["env"] = options.Env
	}
	if options.Cwd != "" {
		body["cwd"] = options.Cwd
	}
	if options.User != "" {
		body["user"] = options.User
	}
	var info PtyInfo
	if err := p.sandbox.call(ctx, http.MethodPost, "/pty", body, "", &info); err != nil {
		return nil, err
	}
	if info.Cols == 0 {
		info.Cols = cols
	}
	if info.Rows == 0 {
		info.Rows = rows
	}
	if info.SandboxID == "" {
		info.SandboxID = p.sandbox.ID
	}
	if info.WSPath == "" {
		info.WSPath = "/v1/sandboxes/" + url.PathEscape(p.sandbox.ID) + "/pty/" + url.PathEscape(info.PtyID) + "/ws"
	}
	if info.State == "" {
		info.State = "running"
	}
	handle := &Pty{
		ID:      info.PtyID,
		Info:    info,
		Cols:    info.Cols,
		Rows:    info.Rows,
		sandbox: p.sandbox,
	}
	if info.ExitCode != nil {
		code := *info.ExitCode
		handle.exitCode = &code
	}
	if !options.NoConnect {
		if err := handle.Connect(ctx); err != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if cleanupErr := handle.Kill(cleanupCtx); cleanupErr != nil {
				return handle, fmt.Errorf("connect PTY %q: %w (cleanup failed: %v; retry Kill with the returned handle)", handle.ID, err, cleanupErr)
			}
			return nil, fmt.Errorf("connect PTY %q (new PTY deleted): %w", handle.ID, err)
		}
	}
	return handle, nil
}

// Attach returns a handle to an existing PTY session by ID.
func (p *PtyAPI) Attach(ctx context.Context, ptyID string, connect bool) (*Pty, error) {
	if strings.TrimSpace(ptyID) == "" {
		return nil, errors.New("pty ID must not be empty")
	}
	info := PtyInfo{
		PtyID:     ptyID,
		SandboxID: p.sandbox.ID,
		Cols:      80,
		Rows:      24,
		Cwd:       "/workspace",
		State:     "running",
		WSPath:    "/v1/sandboxes/" + url.PathEscape(p.sandbox.ID) + "/pty/" + url.PathEscape(ptyID) + "/ws",
	}
	handle := &Pty{
		ID:      ptyID,
		Info:    info,
		Cols:    info.Cols,
		Rows:    info.Rows,
		sandbox: p.sandbox,
	}
	if connect {
		if err := handle.Connect(ctx); err != nil {
			return nil, err
		}
	}
	return handle, nil
}

// Pty is a handle to an interactive WebSocket PTY session inside a sandbox.
type Pty struct {
	ID       string
	Info     PtyInfo
	Cols     int
	Rows     int
	sandbox  *Sandbox
	mu       sync.Mutex
	ws       *wsConn
	exitCode *int
}

// WSURL returns the WebSocket URL for this PTY session.
func (p *Pty) WSURL() string {
	endpoint := strings.TrimRight(p.sandbox.client.Endpoint(), "/")
	var base string
	switch {
	case strings.HasPrefix(endpoint, "https://"):
		base = "wss://" + strings.TrimPrefix(endpoint, "https://")
	case strings.HasPrefix(endpoint, "http://"):
		base = "ws://" + strings.TrimPrefix(endpoint, "http://")
	default:
		base = endpoint
	}
	return base + p.Info.WSPath
}

// Connect opens the WebSocket stream for this PTY if not already connected.
func (p *Pty) Connect(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ws != nil && !p.ws.isClosed() {
		return nil
	}
	headers := http.Header{}
	if p.sandbox.client.transport.token != "" {
		headers.Set("Authorization", "Bearer "+p.sandbox.client.transport.token)
	}
	var tlsConfig *tls.Config
	if tr, ok := p.sandbox.client.transport.client.Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
		tlsConfig = tr.TLSClientConfig.Clone()
	}
	conn, err := dialWebSocket(ctx, p.WSURL(), headers, tlsConfig, p.sandbox.client.transport.credentialSource)
	if err != nil {
		return err
	}
	p.ws = conn
	return nil
}

// Reconnect closes any active WebSocket connection and establishes a new one.
func (p *Pty) Reconnect(ctx context.Context) error {
	_ = p.Close()
	return p.Connect(ctx)
}

func (p *Pty) ensureWS(ctx context.Context) (*wsConn, error) {
	p.mu.Lock()
	ws := p.ws
	p.mu.Unlock()
	if ws != nil && !ws.isClosed() {
		return ws, nil
	}
	if err := p.Connect(ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	ws = p.ws
	p.mu.Unlock()
	if ws == nil || ws.isClosed() {
		return nil, errors.New("PTY connection closed")
	}
	return ws, nil
}

// Write sends raw input bytes to the PTY over the WebSocket binary channel.
func (p *Pty) Write(ctx context.Context, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	ws, err := p.ensureWS(ctx)
	if err != nil {
		return err
	}
	return ws.sendFrame(ctx, wsOpBinary, data)
}

// WriteString sends UTF-8 text input to the PTY.
func (p *Pty) WriteString(ctx context.Context, data string) error {
	return p.Write(ctx, []byte(data))
}

// Read reads the next output chunk from the PTY. It returns io.EOF when the
// PTY exits or the WebSocket closes. Exit events update ExitCode automatically.
func (p *Pty) Read(ctx context.Context) ([]byte, error) {
	ws, err := p.ensureWS(ctx)
	if err != nil {
		return nil, err
	}
	for {
		opcode, payload, err := ws.recvMessage(ctx)
		if err != nil {
			return nil, err
		}
		if opcode == wsOpBinary {
			return payload, nil
		}
		if opcode == wsOpText {
			var event struct {
				Type     string `json:"type"`
				ExitCode *int   `json:"exit_code"`
				Signal   any    `json:"signal"`
			}
			if json.Unmarshal(payload, &event) != nil {
				continue
			}
			if event.Type == "exit" {
				p.mu.Lock()
				if event.ExitCode != nil {
					code := *event.ExitCode
					p.exitCode = &code
					p.Info.ExitCode = &code
				} else if derived, ok := exitCodeFromSignal(event.Signal); ok {
					p.exitCode = &derived
					p.Info.ExitCode = &derived
				}
				p.Info.State = "exited"
				p.mu.Unlock()
				return nil, io.EOF
			}
		}
	}
}

// Wait drains all remaining PTY output until exit/EOF and returns the collected
// bytes and exit code.
func (p *Pty) Wait(ctx context.Context) ([]byte, int, error) {
	var out []byte
	for {
		chunk, err := p.Read(ctx)
		if len(chunk) > 0 {
			out = append(out, chunk...)
		}
		if errors.Is(err, io.EOF) {
			code, ok := p.ExitCode()
			if !ok {
				return out, 0, fmt.Errorf("pty %s stream closed without exit event: %w", p.ID, io.ErrUnexpectedEOF)
			}
			return out, code, nil
		}
		if err != nil {
			return out, 0, err
		}
	}
}

// ExitCode returns the PTY exit code if an exit event has been received.
func (p *Pty) ExitCode() (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.exitCode == nil {
		return 0, false
	}
	return *p.exitCode, true
}

// Resize updates the PTY terminal dimensions, sending over the WebSocket when
// connected or falling back to POST /pty/{pty_id}/resize.
func (p *Pty) Resize(ctx context.Context, cols, rows int) error {
	p.mu.Lock()
	p.Cols = cols
	p.Rows = rows
	p.Info.Cols = cols
	p.Info.Rows = rows
	ws := p.ws
	connected := ws != nil && !ws.isClosed()
	p.mu.Unlock()
	if connected {
		frame, err := json.Marshal(map[string]any{
			"type": "resize",
			"cols": cols,
			"rows": rows,
		})
		if err != nil {
			return err
		}
		return ws.sendFrame(ctx, wsOpText, frame)
	}
	return p.sandbox.call(ctx, http.MethodPost, "/pty/"+url.PathEscape(p.ID)+"/resize", map[string]any{
		"cols": cols,
		"rows": rows,
	}, "", nil)
}

// Signal sends a signal (for example "SIGINT" or "SIGTERM") to the PTY process.
func (p *Pty) Signal(ctx context.Context, sig string) error {
	ws, err := p.ensureWS(ctx)
	if err != nil {
		return err
	}
	frame, err := json.Marshal(map[string]any{
		"type":   "signal",
		"signal": sig,
	})
	if err != nil {
		return err
	}
	return ws.sendFrame(ctx, wsOpText, frame)
}

// Kill terminates the PTY session on the server and closes the local WebSocket.
func (p *Pty) Kill(ctx context.Context) error {
	err := p.sandbox.call(ctx, http.MethodDelete, "/pty/"+url.PathEscape(p.ID), nil, "", nil)
	closeErr := p.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// Close closes the underlying WebSocket connection without killing the remote PTY.
func (p *Pty) Close() error {
	p.mu.Lock()
	ws := p.ws
	p.ws = nil
	p.mu.Unlock()
	if ws == nil {
		return nil
	}
	return ws.close()
}

var posixSignals = map[string]int{
	"SIGHUP":  1,
	"SIGINT":  2,
	"SIGQUIT": 3,
	"SIGILL":  4,
	"SIGTRAP": 5,
	"SIGABRT": 6,
	"SIGBUS":  7,
	"SIGFPE":  8,
	"SIGKILL": 9,
	"SIGUSR1": 10,
	"SIGSEGV": 11,
	"SIGUSR2": 12,
	"SIGPIPE": 13,
	"SIGALRM": 14,
	"SIGTERM": 15,
}

func exitCodeFromSignal(sig any) (int, bool) {
	switch v := sig.(type) {
	case float64:
		n := int(v)
		if n > 0 && float64(n) == v {
			return 128 + n, true
		}
	case int:
		if v > 0 {
			return 128 + v, true
		}
	case string:
		text := strings.ToUpper(strings.TrimSpace(v))
		if n, err := strconv.Atoi(text); err == nil && n > 0 {
			return 128 + n, true
		}
		if num, ok := posixSignals[text]; ok {
			return 128 + num, true
		}
	}
	return 0, false
}

// wsConn is a zero-dependency RFC 6455 WebSocket client connection.
type wsConn struct {
	conn       net.Conn
	writeOnce  sync.Once
	writeToken chan struct{}
	readMu     sync.Mutex
	buf        []byte
	fragOp     byte
	fragBuf    []byte
	closedMu   sync.Mutex
	closed     bool
}

func dialWebSocket(ctx context.Context, rawURL string, headers http.Header, tlsConfig *tls.Config, credentialSource string) (result *wsConn, resultErr error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid WebSocket URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	var useTLS bool
	var defaultPort string
	switch scheme {
	case "http", "ws":
		useTLS = false
		defaultPort = "80"
	case "https", "wss":
		useTLS = true
		defaultPort = "443"
	default:
		return nil, fmt.Errorf("unsupported WebSocket scheme %q", parsed.Scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("missing host in WebSocket URL %q", rawURL)
	}
	port := parsed.Port()
	if port == "" {
		port = defaultPort
	}
	addr := net.JoinHostPort(host, port)

	dialer := &net.Dialer{Timeout: 30 * time.Second}
	var conn net.Conn
	if useTLS {
		cfg := tlsConfig
		if cfg == nil {
			cfg = &tls.Config{MinVersion: tls.VersionTLS12}
		} else if cfg.MinVersion == 0 {
			cfg.MinVersion = tls.VersionTLS12
		}
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: cfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}

	// DialContext stops owning cancellation once the socket is established.
	// Keep the HTTP upgrade cancellable too, including cancel-only contexts.
	cancelDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = conn.Close()
	})
	var stopOnce sync.Once
	stopCancellation := func() {
		stopOnce.Do(func() {
			if !stop() {
				<-cancelDone
			}
		})
	}
	defer func() {
		stopCancellation()
		if resultErr != nil && ctx.Err() != nil {
			resultErr = ctx.Err()
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])
	sum := sha1.Sum([]byte(key + wsGUID))
	expectedAccept := base64.StdEncoding.EncodeToString(sum[:])

	path := parsed.RequestURI()
	if path == "" {
		path = "/"
	}
	hostHeader := host
	if port != defaultPort {
		hostHeader = net.JoinHostPort(host, port)
	}

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", hostHeader)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", key)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	dummyReq, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	resp, err := http.ReadResponse(br, dummyReq)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("WebSocket handshake failed: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body := readBody(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, apiError(resp.StatusCode, body, credentialSource)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		_ = conn.Close()
		return nil, errors.New("WebSocket upgrade failed: missing Upgrade: websocket header")
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("WebSocket upgrade failed: invalid Sec-WebSocket-Accept header")
	}

	// Finish cancellation ownership before handing off a live connection:
	// wait for any started callback, then reject a canceled context.
	stopCancellation()
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})

	var leftover []byte
	if n := br.Buffered(); n > 0 {
		leftover = make([]byte, n)
		_, _ = io.ReadFull(br, leftover)
	}

	return &wsConn{
		conn: conn,
		buf:  leftover,
	}, nil
}

func (w *wsConn) isClosed() bool {
	w.closedMu.Lock()
	defer w.closedMu.Unlock()
	return w.closed
}

func (w *wsConn) markClosed() bool {
	w.closedMu.Lock()
	defer w.closedMu.Unlock()
	was := w.closed
	w.closed = true
	return was
}

func encodeClientFrame(opcode byte, payload []byte) ([]byte, error) {
	length := len(payload)
	if length > maxWSMessageBytes {
		return nil, fmt.Errorf("WebSocket payload %d exceeds %d byte limit", length, maxWSMessageBytes)
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return nil, err
	}
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	offset := 2
	switch {
	case length < 126:
		hdr[1] = 0x80 | byte(length)
	case length <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(length))
		offset = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(length))
		offset = 10
	}
	copy(hdr[offset:offset+4], mask[:])
	offset += 4
	masked := make([]byte, length)
	for i, b := range payload {
		masked[i] = b ^ mask[i&3]
	}
	return append(hdr[:offset:offset], masked...), nil
}

func (w *wsConn) sendFrame(ctx context.Context, opcode byte, payload []byte) error {
	w.writeOnce.Do(func() {
		w.writeToken = make(chan struct{}, 1)
		w.writeToken <- struct{}{}
	})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.writeToken:
	}
	defer func() { w.writeToken <- struct{}{} }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.isClosed() {
		return errors.New("WebSocket is closed")
	}
	frame, err := encodeClientFrame(opcode, payload)
	if err != nil {
		return err
	}
	// An interrupted frame cannot be resumed safely. Close the socket on
	// cancellation so network I/O and any other waiter are released together.
	cancelDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = w.close()
	})
	defer func() {
		if !stop() {
			<-cancelDone
		}
	}()
	for len(frame) > 0 {
		n, err := w.conn.Write(frame)
		if err != nil {
			_ = w.close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if n == 0 {
			_ = w.close()
			return io.ErrShortWrite
		}
		frame = frame[n:]
	}
	return ctx.Err()
}

func (w *wsConn) fillAtLeast(ctx context.Context, n int) error {
	if len(w.buf) >= n {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = w.conn.SetReadDeadline(time.Unix(1, 0))
	})
	defer func() {
		if !stop() {
			<-done
			_ = w.conn.SetReadDeadline(time.Time{})
		}
	}()

	tmp := make([]byte, 4096)
	for len(w.buf) < n {
		nr, err := w.conn.Read(tmp)
		if nr > 0 {
			w.buf = append(w.buf, tmp[:nr]...)
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
	}
	return nil
}

func (w *wsConn) readOneFrame(ctx context.Context) (fin bool, opcode byte, payload []byte, err error) {
	if err := w.fillAtLeast(ctx, 2); err != nil {
		return false, 0, nil, err
	}
	b0, b1 := w.buf[0], w.buf[1]
	fin = (b0 & 0x80) != 0
	opcode = b0 & 0x0F
	masked := (b1 & 0x80) != 0
	length := uint64(b1 & 0x7F)
	offset := 2
	switch length {
	case 126:
		if err := w.fillAtLeast(ctx, offset+2); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(w.buf[offset : offset+2]))
		offset += 2
	case 127:
		if err := w.fillAtLeast(ctx, offset+8); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(w.buf[offset : offset+8])
		offset += 8
	}
	if length > maxWSMessageBytes {
		return false, 0, nil, fmt.Errorf("WebSocket frame payload %d exceeds %d byte limit", length, maxWSMessageBytes)
	}
	var maskKey [4]byte
	if masked {
		if err := w.fillAtLeast(ctx, offset+4); err != nil {
			return false, 0, nil, err
		}
		copy(maskKey[:], w.buf[offset:offset+4])
		offset += 4
	}
	total := offset + int(length)
	if err := w.fillAtLeast(ctx, total); err != nil {
		return false, 0, nil, err
	}
	payload = make([]byte, int(length))
	copy(payload, w.buf[offset:total])
	// Shift remaining buffered bytes to the front without retaining unbounded backing arrays.
	remaining := len(w.buf) - total
	if remaining == 0 {
		w.buf = w.buf[:0]
	} else {
		copy(w.buf, w.buf[total:])
		w.buf = w.buf[:remaining]
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i&3]
		}
	}
	return fin, opcode, payload, nil
}

func (w *wsConn) recvMessage(ctx context.Context) (byte, []byte, error) {
	w.readMu.Lock()
	defer w.readMu.Unlock()
	for {
		fin, opcode, payload, err := w.readOneFrame(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				_ = w.close()
				return 0, nil, io.EOF
			}
			return 0, nil, err
		}
		switch opcode {
		case wsOpPing:
			if err := w.sendFrame(ctx, wsOpPong, payload); err != nil {
				return 0, nil, err
			}
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			if !w.isClosed() {
				var closePayload [2]byte
				binary.BigEndian.PutUint16(closePayload[:], 1000)
				closeCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				_ = w.sendFrame(closeCtx, wsOpClose, closePayload[:])
				cancel()
			}
			_ = w.close()
			return 0, nil, io.EOF
		case wsOpCont:
			if w.fragOp == 0 {
				return 0, nil, errors.New("unexpected WebSocket continuation frame")
			}
			if len(w.fragBuf)+len(payload) > maxWSMessageBytes {
				return 0, nil, fmt.Errorf("WebSocket fragmented message exceeds %d byte limit", maxWSMessageBytes)
			}
			w.fragBuf = append(w.fragBuf, payload...)
			if fin {
				op := w.fragOp
				out := append([]byte(nil), w.fragBuf...)
				w.fragOp = 0
				w.fragBuf = w.fragBuf[:0]
				return op, out, nil
			}
		case wsOpText, wsOpBinary:
			if fin {
				return opcode, payload, nil
			}
			w.fragOp = opcode
			w.fragBuf = append(w.fragBuf[:0], payload...)
		default:
			return 0, nil, fmt.Errorf("unsupported WebSocket opcode: 0x%x", opcode)
		}
	}
}

func (w *wsConn) close() error {
	// Local Close must interrupt a blocked writer, rather than waiting for its
	// lock or trying to write another frame to an unresponsive peer.
	if w.markClosed() {
		return nil
	}
	return w.conn.Close()
}
