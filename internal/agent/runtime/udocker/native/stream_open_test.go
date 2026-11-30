package native

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The download renames the blob into the layer store as soon as it is
// verified, and a small blob over a fast link is verified before a goroutine
// started for its consumer has run. startStream must hold the file open by the
// time it returns; opened later, the name is gone and the consumer silently
// never runs (seen as a sidecar pull that wrote no tar under CI load).
func TestStreamConsumerReadsABlobRenamedBeforeItRuns(t *testing.T) {
	// One P, and no yield between starting the stream and the rename: a
	// goroutine that opens the file itself is still queued when the name moves.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	dir := t.TempDir()
	payload := strings.Repeat("layer-bytes", 1024)
	tmp := filepath.Join(dir, ".blob-tmp")
	if err := os.WriteFile(tmp, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	growth := newGrowingFile(int64(len(payload)), int64(len(payload)), 1)
	growth.advance(0, int64(len(payload)))
	growth.finish(nil)

	got := make(chan string, 1)
	d := &Downloader{Stream: func(_ context.Context, _ Descriptor, r io.Reader) (func(bool), error) {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, err
		}
		got <- string(data)
		return func(bool) {}, nil
	}}
	handle := d.startStream(context.Background(), Descriptor{Digest: "sha256:x", Size: int64(len(payload))}, tmp, growth)
	if err := os.Rename(tmp, filepath.Join(dir, "sha256-x")); err != nil {
		t.Fatal(err)
	}
	handle.finish()
	select {
	case data := <-got:
		if data != payload {
			t.Fatalf("consumer read %d bytes, want %d", len(data), len(payload))
		}
	default:
		t.Fatal("the consumer never ran: the blob was renamed before startStream's goroutine opened it")
	}
}
