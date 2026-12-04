//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fileModule is a module's receiver on one forwardCluster member: what it
// was handed, and an answer it can be told to give.
type fileModule struct {
	dir      string
	mu       sync.Mutex
	received []string
	refuse   error
}

func (m *fileModule) receiver(max int64) MemberFileReceiver {
	return MemberFileReceiver{Dir: m.dir, MaxBytes: max, Received: func(_ context.Context, digest, path string) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.received = append(m.received, digest+" "+path)
		return m.refuse
	}}
}

func (m *fileModule) handed() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.received...)
}

// fileCluster is a forwardCluster whose members receive files for module
// "pkg", with small pieces so a few MiB make many.
func fileCluster(t *testing.T, ids ...uint64) (*forwardCluster, map[uint64]*fileModule) {
	t.Helper()
	smallPieces(t, 64<<10)
	modules := map[uint64]*fileModule{}
	c := newForwardClusterWith(t, func(m *forwardMember) {
		module := &fileModule{dir: filepath.Join(t.TempDir(), "member-files", "pkg")}
		modules[m.id] = module
		m.forward.files = func(name string) (MemberFileReceiver, bool) {
			if name != "pkg" {
				return MemberFileReceiver{}, false
			}
			return module.receiver(64 << 20), true
		}
	}, ids...)
	return c, modules
}

// smallPieces makes the pieces chunk bytes and the retries quick for one test.
func smallPieces(t *testing.T, chunk int) {
	t.Helper()
	oldChunk, oldBackoff := memberFileChunk, memberFileBackoff
	memberFileChunk, memberFileBackoff = chunk, 5*time.Millisecond
	t.Cleanup(func() { memberFileChunk, memberFileBackoff = oldChunk, oldBackoff })
}

// randomFile writes size pseudo-random bytes to a new file and returns its
// path and SHA-256.
func randomFile(t *testing.T, size int64, seed uint64) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.New()
	source := rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)})
	buf := make([]byte, 1<<20)
	for left := size; left > 0; {
		n := min(int64(len(buf)), left)
		_, _ = source.Read(buf[:n])
		if _, err := io.MultiWriter(out, sum).Write(buf[:n]); err != nil {
			t.Fatal(err)
		}
		left -= n
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return path, hex.EncodeToString(sum.Sum(nil))
}

func sameBytes(t *testing.T, a, b string) {
	t.Helper()
	x, errX := os.ReadFile(a)
	y, errY := os.ReadFile(b)
	if errX != nil || errY != nil || !bytes.Equal(x, y) {
		t.Fatalf("%s and %s differ (%v, %v)", a, b, errX, errY)
	}
}

// pieceTap wraps a member's route to another member: it counts the bytes of
// the pieces sent and can damage pieces in transit.
type pieceTap struct {
	next    http.RoundTripper
	sent    atomic.Int64
	refused atomic.Int64
	// damage is how many of the next pieces get one byte flipped.
	damage atomic.Int64
}

func (p *pieceTap) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && req.Body != nil {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if p.damage.Add(-1) >= 0 {
			body[len(body)/2] ^= 0xff
		}
		p.sent.Add(int64(len(body)))
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	resp, err := p.next.RoundTrip(req)
	if err == nil && resp.Header.Get(memberFileRefusalHeader) != "" {
		p.refused.Add(1)
	}
	return resp, err
}

func tap(t *testing.T, from *memberForward, to uint64) *pieceTap {
	t.Helper()
	proxy := from.proxyTo(to)
	if proxy == nil {
		t.Fatalf("member %d has no route to %d", from.memberID(), to)
	}
	tapped := &pieceTap{next: proxy.Transport}
	proxy.Transport = tapped
	return tapped
}

//	GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestMemberFile'
func TestMemberFileArrivesWholeAndCheckedAndIsHandedOnce(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 3<<20+517, 1)
	var seen []int64
	if err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, func(held, _ int64) { seen = append(seen, held) }); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(modules[2].dir, digest)
	sameBytes(t, path, kept)
	if got := modules[2].handed(); len(got) != 1 || got[0] != digest+" "+kept {
		t.Fatalf("the module was handed %v", got)
	}
	if _, err := os.Stat(kept + ".part"); !os.IsNotExist(err) {
		t.Fatalf("the partial copy is left: %v", err)
	}
	if len(seen) < 3 || seen[len(seen)-1] != 3<<20+517 {
		t.Fatalf("progress = %v", seen)
	}
	// Sent again: the member says it holds the file, and nothing is sent.
	sent := tap(t, c.members[1].forward, 2)
	if err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil); err != nil || sent.sent.Load() != 0 {
		t.Fatalf("a second send = %v after %d bytes", err, sent.sent.Load())
	}
	if got := modules[2].handed(); len(got) != 1 {
		t.Fatalf("the module was handed the file %d times", len(got))
	}
}

// One piece of one file is checked against its own SHA-256 before a byte of
// it is written; a damaged piece leaves the member's copy as it was.
func TestMemberFileRefusesADamagedPieceAndKeepsWhatItHeld(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 200<<10, 2)
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// put sends piece at offset, stating the SHA-256 of stated (of piece
	// itself when stated is nil).
	put := func(offset int, piece []byte, stated []byte) *http.Response {
		t.Helper()
		if stated == nil {
			stated = piece
		}
		req, err := c.members[1].forward.newFileRequest(t.Context(), 2, http.MethodPut, "pkg", digest, bytes.NewReader(piece))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(stated)
		req.ContentLength = int64(len(piece))
		req.Header.Set(memberFileOffsetHeader, strconv.Itoa(offset))
		req.Header.Set(memberFileSizeHeader, strconv.Itoa(len(whole)))
		req.Header.Set(memberFileChunkHeader, hex.EncodeToString(sum[:]))
		resp, err := c.members[1].forward.roundTrip(2, req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := put(0, whole[:64<<10], nil); resp.StatusCode != http.StatusNoContent || resp.Header.Get(memberFileHeldHeader) != strconv.Itoa(64<<10) {
		t.Fatalf("first piece: %d held %q", resp.StatusCode, resp.Header.Get(memberFileHeldHeader))
	}
	damaged := bytes.Clone(whole[64<<10 : 128<<10])
	damaged[7] ^= 1
	resp := put(64<<10, damaged, whole[64<<10:128<<10])
	if resp.StatusCode != http.StatusUnprocessableEntity || resp.Header.Get(memberFileRefusalHeader) != memberFileChunkDamaged {
		t.Fatalf("a damaged piece: %d %q", resp.StatusCode, resp.Header.Get(memberFileRefusalHeader))
	}
	if held, complete := memberFileHeld(modules[2].dir, digest); held != 64<<10 || complete {
		t.Fatalf("after the damaged piece the member holds %d (complete %t), want the first piece only", held, complete)
	}
	// A piece that does not start where the copy ends is told where it does.
	if resp := put(128<<10, whole[128<<10:], nil); resp.StatusCode != http.StatusConflict || resp.Header.Get(memberFileHeldHeader) != strconv.Itoa(64<<10) {
		t.Fatalf("a piece past the copy: %d held %q", resp.StatusCode, resp.Header.Get(memberFileHeldHeader))
	}
	if len(modules[2].handed()) != 0 {
		t.Fatal("a file the member does not hold whole was handed to the module")
	}
}

// A piece damaged on the way is refused by the member and sent again; the
// file arrives whole.
func TestMemberFileSendsADamagedPieceAgain(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 1<<20, 3)
	tapped := tap(t, c.members[1].forward, 2)
	tapped.damage.Store(2)
	if err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil); err != nil {
		t.Fatal(err)
	}
	if tapped.refused.Load() != 2 {
		t.Fatalf("the member refused %d pieces, want the 2 damaged ones", tapped.refused.Load())
	}
	sameBytes(t, path, filepath.Join(modules[2].dir, digest))
}

// A transfer that stopped part way resumes from what the member holds.
func TestMemberFileResumesFromWhatTheMemberHolds(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 1<<20, 4)
	whole, _ := os.ReadFile(path)
	if err := os.MkdirAll(modules[2].dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modules[2].dir, digest+".part"), whole[:700<<10], 0o600); err != nil {
		t.Fatal(err)
	}
	tapped := tap(t, c.members[1].forward, 2)
	if err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil); err != nil {
		t.Fatal(err)
	}
	if got := tapped.sent.Load(); got != int64(len(whole)-700<<10) {
		t.Fatalf("sent %d bytes, want only the %d the member did not hold", got, len(whole)-700<<10)
	}
	sameBytes(t, path, filepath.Join(modules[2].dir, digest))
}

// A member that held every byte but stopped before it kept the file is sent
// the last piece again, which completes it.
func TestMemberFileCompletesACopyHeldWholeButNotKept(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 300<<10, 5)
	whole, _ := os.ReadFile(path)
	_ = os.MkdirAll(modules[2].dir, 0o700)
	if err := os.WriteFile(filepath.Join(modules[2].dir, digest+".part"), whole, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil); err != nil {
		t.Fatal(err)
	}
	sameBytes(t, path, filepath.Join(modules[2].dir, digest))
	if len(modules[2].handed()) != 1 {
		t.Fatal("the completed file was not handed to the module")
	}
}

// A copy whose bytes do not add up to the file's SHA-256 (damaged on the
// member's disk) is discarded when it is complete; the transfer starts over.
func TestMemberFileStartsOverWhenTheWholeCopyDoesNotMatch(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 300<<10, 6)
	whole, _ := os.ReadFile(path)
	bad := bytes.Clone(whole[:256<<10])
	bad[100] ^= 1
	_ = os.MkdirAll(modules[2].dir, 0o700)
	if err := os.WriteFile(filepath.Join(modules[2].dir, digest+".part"), bad, 0o600); err != nil {
		t.Fatal(err)
	}
	tapped := tap(t, c.members[1].forward, 2)
	if err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil); err != nil {
		t.Fatal(err)
	}
	if tapped.refused.Load() != 1 || tapped.sent.Load() != int64(len(whole)-len(bad)+len(whole)) {
		t.Fatalf("refused %d, sent %d bytes: want one whole-file refusal, the rest, then the whole file", tapped.refused.Load(), tapped.sent.Load())
	}
	sameBytes(t, path, filepath.Join(modules[2].dir, digest))
}

// The module's refusal, a file over the module's bound and a member with no
// room are final: the sender gets ErrMemberFileRefused and does not retry.
func TestMemberFileRefusalsThatSendingAgainDoesNotChange(t *testing.T) {
	c, modules := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 200<<10, 7)
	modules[2].refuse = errors.New("not a package")
	err := c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil)
	if !errors.Is(err, ErrMemberFileRefused) || !strings.Contains(err.Error(), memberFileModuleRefuse) || len(modules[2].handed()) != 1 {
		t.Fatalf("a refusing module: %v, handed %d times", err, len(modules[2].handed()))
	}
	if _, err := os.Stat(filepath.Join(modules[2].dir, digest)); !os.IsNotExist(err) {
		t.Fatal("a refused file is kept")
	}
	modules[2].refuse = nil

	old := memberFileFree
	memberFileFree = func(string) (int64, error) { return 1 << 20, nil }
	err = c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil)
	memberFileFree = old
	if !errors.Is(err, ErrMemberFileRefused) || !strings.Contains(err.Error(), memberFileNoRoom) {
		t.Fatalf("a member without room: %v", err)
	}

	c.members[2].forward.files = func(string) (MemberFileReceiver, bool) { return modules[2].receiver(100 << 10), true }
	err = c.members[1].forward.sendFile(t.Context(), 2, "pkg", path, digest, nil)
	if !errors.Is(err, ErrMemberFileRefused) || !strings.Contains(err.Error(), memberFileTooLarge) {
		t.Fatalf("a file over the bound: %v", err)
	}
}

func TestMemberFileFailuresBeforeAnythingIsSent(t *testing.T) {
	c, _ := fileCluster(t, 1, 2)
	path, digest := randomFile(t, 10<<10, 8)
	ctx := t.Context()
	if err := c.members[1].forward.sendFile(ctx, 2, "other", path, digest, nil); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a module the member receives nothing for = %v", err)
	}
	if err := c.members[1].forward.sendFile(ctx, 2, "pkg", path, strings.Repeat("0", 64), nil); err == nil || errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a local file that does not match its name = %v", err)
	}
	if err := c.members[1].forward.sendFile(ctx, 9, "pkg", path, digest, nil); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a member with no route = %v", err)
	}
	// A member that went away: the sender retries, then gives up.
	_ = c.members[2].forward.CloseMemberSessions(context.Background())
	if err := c.members[1].forward.sendFile(ctx, 2, "pkg", path, digest, nil); !errors.Is(err, ErrMemberUnreachable) {
		t.Fatalf("a member that is down = %v", err)
	}
	// ctx ends the attempts.
	done, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.members[1].forward.sendFile(done, 2, "pkg", path, digest, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled send = %v", err)
	}
}

// Only a member's own call reaches the file paths; a forwarded client
// request does not.
func TestMemberFilePathsAnswerOnlyAMembersOwnCall(t *testing.T) {
	c, _ := fileCluster(t, 1, 2)
	f := c.members[2].forward
	for _, kind := range []memberCall{memberCallUnknown, memberCallForwarded} {
		req, _ := http.NewRequest(http.MethodHead, "https://member"+memberFilePrefix+"pkg/"+strings.Repeat("a", 64), nil)
		w := &capturingResponse{}
		f.serveFile(w, req.WithContext(withMemberCall(req.Context(), kind)))
		if w.status != http.StatusNotFound {
			t.Fatalf("call kind %d answered %d", kind, w.status)
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "https://member"+memberFilePrefix+"pkg/"+strings.Repeat("a", 64), nil)
	w := &capturingResponse{}
	f.serveFile(w, req.WithContext(withMemberCall(req.Context(), memberCallOwn)))
	if w.status != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "HEAD, PUT" {
		t.Fatalf("GET answered %d allow %q", w.status, w.Header().Get("Allow"))
	}
	// Through a member's public listener the path is not forwarded.
	status, _, _ := forwardGet(t, c.members[1].public.URL+memberFilePrefix+"pkg/"+strings.Repeat("a", 64))
	if status != http.StatusNotFound && status != http.StatusForbidden {
		t.Fatalf("the public listener answered %d for a member file path", status)
	}
}
