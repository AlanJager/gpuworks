package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

type tunnelLog struct {
	sync.Mutex
	buf bytes.Buffer
}

func (l *tunnelLog) Write(p []byte) (int, error) { l.Lock(); defer l.Unlock(); return l.buf.Write(p) }

func (l *tunnelLog) records(t *testing.T) []map[string]any {
	t.Helper()
	l.Lock()
	defer l.Unlock()
	dec := json.NewDecoder(bytes.NewReader(l.buf.Bytes()))
	var records []map[string]any
	for {
		var event map[string]any
		err := dec.Decode(&event)
		if err == io.EOF {
			return records
		}
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, event)
	}
}

func TestTunnelDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failDial bool
		response string
		level    slog.Level
		wantLog  string
	}{
		{name: "dial_refused", failDial: true, level: slog.LevelDebug, wantLog: "tunnel dial failed"},
		{name: "engine_eof", level: slog.LevelDebug, wantLog: "tunnel copy ended"},
		{name: "normal_reply", response: "reply", level: slog.LevelDebug},
		{name: "debug_off_empty_reply", level: slog.LevelInfo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newStorageStreamRig(t)
			logs := &tunnelLog{}
			rig.conn.log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: tc.level}))
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			dst := ln.Addr().String()
			if tc.failDial {
				_ = ln.Close()
			} else {
				defer ln.Close()
				go func() {
					engine, err := ln.Accept()
					if err != nil {
						return
					}
					defer engine.Close()
					_, _ = io.Copy(io.Discard, engine)
					_, _ = io.WriteString(engine, tc.response)
				}()
			}
			stream, done := rig.open(t, proto.StreamHeader{Kind: proto.StreamTunnel, Dst: dst})
			defer stream.Close()
			if err := stream.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if !tc.failDial {
				if _, err := io.WriteString(stream, "ping"); err != nil {
					t.Fatal(err)
				}
				if err := stream.CloseWrite(); err != nil {
					t.Fatal(err)
				}
			}
			body, err := io.ReadAll(stream)
			if err != nil || string(body) != tc.response {
				t.Fatalf("unexpected tunnel result: %q %v", body, err)
			}
			waitDone(t, done)
			events := logs.records(t)
			if tc.wantLog == "" {
				if len(events) != 0 {
					t.Fatalf("unexpected diagnostics: %v", events)
				}
				return
			}
			if len(events) != 1 || events[0]["msg"] != tc.wantLog || events[0]["dst"] != dst || events[0]["err"] == nil {
				t.Fatalf("unexpected diagnostics: %v", events)
			}
			event := events[0]
			if tc.failDial {
				if event["duration"] == nil {
					t.Fatal("missing dial duration")
				}
			} else if event["side"] != "engine" || event["operation"] != "read" || event["bytes"] != float64(0) || event["err"] != "EOF" {
				t.Fatalf("missing empty engine reply: %v", event)
			}
		})
	}
}

// The HTTP client leaves the upload direction open after sending Content-Length.
// The engine finishes its reply and closes first, while the agent is still reading the tunnel.
func TestTunnelDiagnosticsHTTPReplyBeforeUploadEOF(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "ping" {
			http.Error(w, "incomplete request", http.StatusBadRequest)
			return
		}
		// A close-delimited reply makes the client wait for EOF from the agent.
		w.Header().Set("Transfer-Encoding", "identity")
		_, _ = io.WriteString(w, "reply")
	}))
	defer engine.Close()

	rig := newStorageStreamRig(t)
	logs := &tunnelLog{}
	rig.conn.log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	stream, done := rig.open(t, proto.StreamHeader{Kind: proto.StreamTunnel, Dst: engine.Listener.Addr().String()})
	defer stream.Close()
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return stream, nil
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Post(engine.URL, "text/plain", strings.NewReader("ping"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || resp.ContentLength != -1 || string(body) != "reply" {
		t.Fatalf("unexpected HTTP reply: status=%d length=%d body=%q err=%v", resp.StatusCode, resp.ContentLength, body, err)
	}
	waitDone(t, done)
	if events := logs.records(t); len(events) != 0 {
		t.Fatalf("agent logged its own tunnel teardown: %v", events)
	}
}

func TestTunnelDiagnosticsIdentifyReplyWriteFailure(t *testing.T) {
	rig := newStorageStreamRig(t)
	logs := &tunnelLog{}
	rig.conn.log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	stream, done := rig.open(t, proto.StreamHeader{Kind: proto.StreamTunnel, Dst: ln.Addr().String()})
	engine, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := engine.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := stream.Reset(); err != nil {
		t.Fatal(err)
	}
	// The agent sees the reset, half-closes the engine socket, and still
	// attempts to deliver any reply. That write must name the tunnel.
	if _, err := io.Copy(io.Discard, engine); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(engine, "reply"); err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	var sawReset, sawFailedWrite bool
	events := logs.records(t)
	for _, e := range events {
		if e["msg"] != "tunnel copy ended" || e["dst"] != ln.Addr().String() || e["side"] != "tunnel" || e["err"] == nil || e["err"] == "EOF" {
			continue
		}
		switch e["operation"] {
		case "read":
			sawReset = true
		case "write":
			sawFailedWrite = true
		}
	}
	if !sawReset || !sawFailedWrite {
		t.Fatalf("missing remote reset or reply write error: %v", events)
	}
}

// A peer reset may already be pending when the upload resumes during local teardown.
func TestTunnelDiagnosticsRemoteResetDuringTeardown(t *testing.T) {
	logs := &tunnelLog{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	diag := &tunnelDiagnostics{log: log, dst: "engine-address"}
	diag.closing.Store(true)
	reset := &yamux.StreamError{Remote: true}
	diag.forward(io.Discard, iotest.ErrReader(reset), "tunnel", "engine")
	events := logs.records(t)
	if len(events) != 1 || events[0]["err"] != reset.Error() || events[0]["operation"] != "read" || events[0]["side"] != "tunnel" {
		t.Fatalf("missing remote reset: %v", events)
	}
}
