package cli

import (
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// A server refused by a version marker a newer build wrote logs why with
// the code and its parameters, not only the English text: an operator looks
// PLUGIN_STATE_TOO_NEW up in the documentation, and needs names the release
// to run instead.
func TestServeLogsTheCodeOfAStateTooNewRefusal(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(data, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetPluginMarker(extapi.Marker{Name: store.TenancyMarker, Version: store.TenancyMarkerVersion + 1, WrittenBy: "v99.1.0"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	_ = free.Close()
	logFile := filepath.Join(dir, "logs", "gpuworks-server.log")

	code := Run(slog.New(slog.NewTextHandler(io.Discard, nil)), []string{"serve", "--addr", addr, "--data", data,
		"--log-file", logFile, "--recovery-enabled=false"}, io.Discard, Options{})

	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read the server log: %v", err)
	}
	var exited string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, `msg="server exited"`) {
			exited = line
		}
	}
	for _, want := range []string{
		"code=" + extapi.ErrorStateTooNew,
		"params.marker=" + store.TenancyMarker,
		"params.needs=v99.1.0",
		"run v99.1.0 or newer",
	} {
		if !strings.Contains(exited, want) {
			t.Fatalf("the exit line lacks %q:\n%s\nlog:\n%s", want, exited, raw)
		}
	}
}
