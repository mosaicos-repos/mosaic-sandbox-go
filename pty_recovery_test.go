package mosaic

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPtyCreateCleansUpFailedAttachment(t *testing.T) {
	for _, cleanupFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted", true: "recoverable handle"}[cleanupFails], func(t *testing.T) {
			deleted := make(chan struct{}, 1)
			client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPost:
					_ = json.NewEncoder(w).Encode(PtyInfo{PtyID: "new-pty"})
				case http.MethodDelete:
					deleted <- struct{}{}
					if cleanupFails {
						w.WriteHeader(http.StatusBadRequest)
					} else {
						w.WriteHeader(http.StatusNoContent)
					}
				default:
					http.Error(w, "upgrade unavailable", http.StatusBadRequest)
				}
			}))
			handle, err := (&Sandbox{ID: "sb", client: client}).Pty().Create(context.Background(), PtyOptions{})
			if err == nil {
				t.Fatal("expected attachment failure")
			}
			select {
			case <-deleted:
			default:
				t.Fatal("new PTY was not deleted after attachment failed")
			}
			if cleanupFails && (handle == nil || handle.ID != "new-pty" || !strings.Contains(err.Error(), "cleanup failed")) {
				t.Fatalf("missing recoverable handle: %v, %v", handle, err)
			}
			if !cleanupFails && handle != nil {
				t.Fatal("deleted PTY should not be returned")
			}
		})
	}
}

func TestPtyUpgradeHonorsCancelWithoutDeadline(t *testing.T) {
	accepted := make(chan struct{})
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		close(accepted)
		var one [1]byte
		_, _ = conn.Read(one[:])
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (&Sandbox{ID: "sb", client: client}).Pty().Attach(ctx, "pty", true)
		done <- err
	}()
	<-accepted
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("upgrade error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled upgrade remained blocked")
	}
}

func TestPtySuccessfulUpgradeTransfersCancellationOwnership(t *testing.T) {
	client := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw := testWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		for i := 0; i < 2; i++ {
			_, data, err := testWSReadClientFrame(rw)
			if err != nil {
				return
			}
			if err := testWSWriteServerFrame(conn, true, wsOpBinary, data); err != nil {
				return
			}
		}
	}))
	connectCtx, cancelConnect := context.WithCancel(context.Background())
	defer cancelConnect()
	handle, err := (&Sandbox{ID: "sb", client: client}).Pty().Attach(connectCtx, "pty", true)
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	// Once dial returns successfully, the connection belongs to the handle;
	// cancellation of the completed dial must not close its live socket.
	cancelConnect()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, message := range []string{"first", "second"} {
		if err := handle.WriteString(ctx, message); err != nil {
			t.Fatalf("write after successful dial cancellation: %v", err)
		}
		got, err := handle.Read(ctx)
		if err != nil || string(got) != message {
			t.Fatalf("read after successful dial cancellation: %q, %v", got, err)
		}
	}
}

type notifyingWriteConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *notifyingWriteConn) Write(p []byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	return c.Conn.Write(p)
}

func TestPtyWritesAndCloseRemainBounded(t *testing.T) {
	for _, cancelWriter := range []bool{false, true} {
		t.Run(map[bool]string{false: "close interrupts write", true: "cancel interrupts write"}[cancelWriter], func(t *testing.T) {
			local, peer := net.Pipe()
			defer peer.Close()
			conn := &notifyingWriteConn{Conn: local, started: make(chan struct{})}
			ws := &wsConn{conn: conn}
			defer ws.close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- ws.sendFrame(ctx, wsOpBinary, []byte("input")) }()
			<-conn.started
			// A second writer must honor its context while waiting for the lock.
			waiting, stopWaiting := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer stopWaiting()
			if err := ws.sendFrame(waiting, wsOpText, []byte("resize")); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("waiting writer = %v", err)
			}
			if cancelWriter {
				cancel()
			} else if err := ws.close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil || (cancelWriter && !errors.Is(err, context.Canceled)) {
					t.Fatalf("blocked writer = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("writer did not stop")
			}
			if !ws.isClosed() {
				t.Fatal("interrupted frame left the connection usable")
			}
		})
	}
}

type closeObservedConn struct {
	net.Conn
	closed bool
}

func (c *closeObservedConn) Close() error {
	c.closed = true
	return c.Conn.Close()
}

func TestPtyPeerEOFClosesLocalSocket(t *testing.T) {
	local, peer := net.Pipe()
	conn := &closeObservedConn{Conn: local}
	ws := &wsConn{conn: conn}
	_ = peer.Close()
	_, _, _ = ws.recvMessage(context.Background())
	if !ws.isClosed() || !conn.closed {
		t.Fatal("local socket remained open after peer EOF")
	}
}
