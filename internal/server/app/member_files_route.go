//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The member route's file paths (member_files.go,
// docs/adr/0123-member-file-stream.md):
//
//	HEAD /_member/file/<module>/<sha256>  what the member holds
//	PUT  /_member/file/<module>/<sha256>  one piece, appended at its offset
//
// Like every path on the route they are served only for a member's own
// call, to an admitted member's certificate, by the member they reach.
const memberFilePrefix = memberRoutePrefix + "file/"

const (
	// memberFileHeldHeader is how many bytes of the file the member holds;
	// memberFileCompleteHeader is "1" when it holds the whole file.
	memberFileHeldHeader     = "X-Gpuworks-File-Held"
	memberFileCompleteHeader = "X-Gpuworks-File-Complete"
	// A piece states where it goes, the file's whole size and its own
	// SHA-256.
	memberFileOffsetHeader = "X-Gpuworks-File-Offset"
	memberFileSizeHeader   = "X-Gpuworks-File-Size"
	memberFileChunkHeader  = "X-Gpuworks-File-Chunk-Sha256"
	// memberFileRefusalHeader names why a piece or the file was not kept.
	memberFileRefusalHeader = "X-Gpuworks-File-Refusal"
)

// Why a member did not keep a piece or a file. Damaged pieces and a whole
// file that does not match are worth sending again; the others are not.
const (
	memberFileChunkDamaged = "chunk_digest"
	memberFileWholeDamaged = "file_digest"
	memberFileModuleRefuse = "refused"
	memberFileTooLarge     = "too_large"
	memberFileNoRoom       = "no_space"
)

var (
	// memberFileChunk is the size of the pieces a file is sent in, and
	// memberFileChunkLimit the largest piece a member accepts.
	memberFileChunk      = 4 << 20
	memberFileChunkLimit = 16 << 20
	// memberFileReserve is the room a member keeps free beyond the rest of
	// a file it receives.
	memberFileReserve int64 = 64 << 20
	// memberFileAttempts is how many failures in a row a transfer takes
	// before it gives up; a piece the member keeps resets the count.
	memberFileAttempts = 8
	memberFileBackoff  = 500 * time.Millisecond
	// memberFileFree reports the bytes free for an unprivileged writer in
	// dir; tests replace it.
	memberFileFree = func(dir string) (int64, error) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(dir, &st); err != nil {
			return 0, err
		}
		return int64(st.Bavail) * int64(st.Bsize), nil
	}
)

// memberFileLocks keeps one piece of one file written at a time.
type memberFileLocks struct {
	mu   sync.Mutex
	busy map[string]bool
}

func (l *memberFileLocks) take(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy == nil {
		l.busy = map[string]bool{}
	}
	if l.busy[key] {
		return false
	}
	l.busy[key] = true
	return true
}

func (l *memberFileLocks) give(key string) {
	l.mu.Lock()
	delete(l.busy, key)
	l.mu.Unlock()
}

// serveFile answers a peer's HEAD or PUT on a file path.
func (f *memberForward) serveFile(w http.ResponseWriter, r *http.Request) {
	if memberCallOf(r.Context()) != memberCallOwn {
		http.NotFound(w, r)
		return
	}
	name, digest, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, memberFilePrefix), "/")
	f.mu.Lock()
	files := f.files
	f.mu.Unlock()
	var receiver MemberFileReceiver
	known := false
	if ok && files != nil && moduleName.MatchString(name) && memberFileDigest.MatchString(digest) {
		receiver, known = files(name)
	}
	if !known {
		http.Error(w, "nothing on this member receives that", http.StatusNotFound)
		return
	}
	if err := os.MkdirAll(receiver.Dir, 0o700); err != nil {
		http.Error(w, "the member cannot keep files", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch r.Method {
	case http.MethodHead:
		held, complete := memberFileHeld(receiver.Dir, digest)
		memberFileAnswerHeld(w, held, complete)
		w.WriteHeader(http.StatusOK)
	case http.MethodPut:
		f.receivePiece(w, r, name, digest, receiver)
	default:
		w.Header().Set("Allow", "HEAD, PUT")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// memberFileHeld is how many bytes of digest dir holds, and whether that is
// the whole file.
func memberFileHeld(dir, digest string) (int64, bool) {
	if info, err := os.Lstat(filepath.Join(dir, digest)); err == nil && info.Mode().IsRegular() {
		return info.Size(), true
	}
	if info, err := os.Lstat(filepath.Join(dir, digest+".part")); err == nil && info.Mode().IsRegular() {
		return info.Size(), false
	}
	return 0, false
}

func memberFileAnswerHeld(w http.ResponseWriter, held int64, complete bool) {
	w.Header().Set(memberFileHeldHeader, strconv.FormatInt(held, 10))
	if complete {
		w.Header().Set(memberFileCompleteHeader, "1")
	}
}

func refuseMemberFile(w http.ResponseWriter, status int, reason string) {
	w.Header().Set(memberFileRefusalHeader, reason)
	http.Error(w, "file not kept: "+reason, status)
}

// receivePiece appends one checked piece at the offset it names. The last
// piece makes the file whole: it is checked against its name, kept under
// it and handed to the module.
func (f *memberForward) receivePiece(w http.ResponseWriter, r *http.Request, name, digest string, receiver MemberFileReceiver) {
	offset, errOffset := strconv.ParseInt(r.Header.Get(memberFileOffsetHeader), 10, 64)
	size, errSize := strconv.ParseInt(r.Header.Get(memberFileSizeHeader), 10, 64)
	want := r.Header.Get(memberFileChunkHeader)
	if errOffset != nil || errSize != nil || offset < 0 || size <= 0 || !memberFileDigest.MatchString(want) ||
		r.ContentLength <= 0 || r.ContentLength > int64(memberFileChunkLimit) || offset+r.ContentLength > size {
		http.Error(w, "invalid file piece", http.StatusBadRequest)
		return
	}
	if size > receiver.MaxBytes {
		refuseMemberFile(w, http.StatusRequestEntityTooLarge, memberFileTooLarge)
		return
	}
	key := name + "/" + digest
	if !f.fileLocks.take(key) {
		http.Error(w, "another piece of this file is being written", http.StatusConflict)
		return
	}
	defer f.fileLocks.give(key)
	held, complete := memberFileHeld(receiver.Dir, digest)
	part := filepath.Join(receiver.Dir, digest+".part")
	switch {
	case complete:
		memberFileAnswerHeld(w, held, true)
		w.WriteHeader(http.StatusOK)
		return
	case held == size:
		// Every byte arrived before, but the member stopped before it kept
		// the file: whatever piece comes, the file is completed now.
		f.completePiece(w, r, receiver, digest, part, held)
		return
	}
	if offset != held {
		memberFileAnswerHeld(w, held, false)
		http.Error(w, "the piece does not start where the member's copy ends", http.StatusConflict)
		return
	}
	piece, err := io.ReadAll(io.LimitReader(r.Body, int64(memberFileChunkLimit)+1))
	if err != nil {
		http.Error(w, "the piece did not arrive", http.StatusBadRequest)
		return
	}
	sum := sha256.Sum256(piece)
	if int64(len(piece)) != r.ContentLength || hex.EncodeToString(sum[:]) != want {
		memberFileAnswerHeld(w, held, false)
		refuseMemberFile(w, http.StatusUnprocessableEntity, memberFileChunkDamaged)
		return
	}
	if free, err := memberFileFree(receiver.Dir); err != nil || free < size-held+memberFileReserve {
		refuseMemberFile(w, http.StatusInsufficientStorage, memberFileNoRoom)
		return
	}
	if err := appendMemberFilePiece(part, piece); err != nil {
		http.Error(w, "the piece could not be written", http.StatusServiceUnavailable)
		return
	}
	held += int64(len(piece))
	if held < size {
		memberFileAnswerHeld(w, held, false)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	f.completePiece(w, r, receiver, digest, part, held)
}

func (f *memberForward) completePiece(w http.ResponseWriter, r *http.Request, receiver MemberFileReceiver, digest, part string, held int64) {
	if reason := completeMemberFile(r.Context(), receiver, digest, part); reason != "" {
		refuseMemberFile(w, http.StatusUnprocessableEntity, reason)
		return
	}
	memberFileAnswerHeld(w, held, true)
	w.WriteHeader(http.StatusCreated)
}

func appendMemberFilePiece(part string, piece []byte) error {
	file, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(piece); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// completeMemberFile checks the whole file against its name, keeps it and
// hands it to the module; it returns why the file was not kept, or "".
func completeMemberFile(ctx context.Context, receiver MemberFileReceiver, digest, part string) string {
	got, err := memberFileSHA256(part)
	if err != nil || got != digest {
		// What is held cannot become the file: the next transfer starts over.
		_ = os.Remove(part)
		return memberFileWholeDamaged
	}
	final := filepath.Join(receiver.Dir, digest)
	if err := os.Rename(part, final); err != nil {
		_ = os.Remove(part)
		return memberFileWholeDamaged
	}
	syncDir(receiver.Dir)
	if err := receiver.Received(ctx, digest, final); err != nil {
		_ = os.Remove(final)
		return memberFileModuleRefuse
	}
	return ""
}

func memberFileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// sendMemberFile is Host.SendMemberFile on a cluster member.
func (a *App) sendMemberFile(ctx context.Context, member uint64, name, path, digest string, progress func(held, size int64)) error {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.bundle == nil {
		return ErrNotClusterMember
	}
	if runtime.forward == nil {
		return ErrMemberRouteNotReady
	}
	return runtime.forward.sendFile(ctx, member, name, path, digest, progress)
}

// sendFile streams the file at path to module name on member: it asks what
// the member holds, sends the rest piece by piece, and starts again from
// what the member holds after any failure.
func (f *memberForward) sendFile(ctx context.Context, member uint64, name, path, digest string, progress func(held, size int64)) error {
	if !moduleName.MatchString(name) || !memberFileDigest.MatchString(digest) {
		return errors.New("a member file is named by its module and its lower-case SHA-256")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	if !info.Mode().IsRegular() || size <= 0 || size > MemberFileLimit {
		return fmt.Errorf("a member file is a regular file of 1 to %d bytes", MemberFileLimit)
	}
	if got, err := memberFileSHA256(path); err != nil || got != digest {
		return fmt.Errorf("the file at %s does not match its SHA-256 %s", path, digest)
	}
	f.mu.Lock()
	configured := f.peerTLS != nil
	f.mu.Unlock()
	if !configured {
		return ErrMemberRouteNotReady
	}
	piece := make([]byte, memberFileChunk)
	failures := 0
	var last error
	fail := func(err error) error {
		last, failures = err, failures+1
		if failures >= memberFileAttempts {
			return fmt.Errorf("%w: member %d: %d attempts in a row failed, the last: %v", ErrMemberUnreachable, member, failures, last)
		}
		wait := memberFileBackoff << min(failures-1, 4)
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		held, complete, err := f.fileHeld(ctx, member, name, digest)
		if err != nil {
			if errors.Is(err, errMemberFileNoReceiver) {
				return fmt.Errorf("%w: member %d receives no files for %s", ErrMemberUnreachable, member, name)
			}
			if stop := fail(err); stop != nil {
				return stop
			}
			continue
		}
		if progress != nil {
			progress(held, size)
		}
		if complete {
			return nil
		}
		if held > size {
			return fmt.Errorf("%w: member %d holds more of %s than the file has", ErrMemberFileRefused, member, digest)
		}
		for {
			// A member that holds every byte but stopped before keeping the
			// file is sent the last piece again, which completes it.
			at := held
			if at == size {
				at = size - min(int64(len(piece)), size)
			}
			n, err := file.ReadAt(piece[:min(int64(len(piece)), size-at)], at)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			next, done, err := f.filePiece(ctx, member, name, digest, at, size, piece[:n])
			if err != nil {
				var refused *memberFileRefusal
				if errors.As(err, &refused) && !refused.again() {
					return fmt.Errorf("%w: member %d: %s", ErrMemberFileRefused, member, refused.reason)
				}
				last = err
				break
			}
			if next > held {
				failures = 0
			}
			held = next
			if progress != nil {
				progress(held, size)
			}
			if done {
				return nil
			}
		}
		if stop := fail(last); stop != nil {
			return stop
		}
	}
}

var errMemberFileNoReceiver = errors.New("the member receives no such files")

// memberFileRefusal is a member's answer that it did not keep a piece.
type memberFileRefusal struct{ reason string }

func (r *memberFileRefusal) Error() string { return "file not kept: " + r.reason }

// again reports whether sending again can succeed: a piece or a file that
// arrived damaged can, a module's refusal or a member without room cannot.
func (r *memberFileRefusal) again() bool {
	return r.reason == memberFileChunkDamaged || r.reason == memberFileWholeDamaged
}

// newFileRequest is a request on member's file path for name and digest,
// addressed to the route as it is now: a member that came back elsewhere
// is reached there.
func (f *memberForward) newFileRequest(ctx context.Context, member uint64, method, name, digest string, body io.Reader) (*http.Request, error) {
	f.mu.Lock()
	address := f.routes[member]
	f.mu.Unlock()
	if address == "" {
		return nil, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, member)
	}
	return http.NewRequestWithContext(ctx, method, "https://"+address+memberFilePrefix+name+"/"+digest, body)
}

func (f *memberForward) roundTrip(member uint64, req *http.Request) (*http.Response, error) {
	proxy := f.proxyTo(member)
	if proxy == nil {
		return nil, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, member)
	}
	return proxy.Transport.RoundTrip(req)
}

// fileHeld asks member what it holds of the file.
func (f *memberForward) fileHeld(ctx context.Context, member uint64, name, digest string) (int64, bool, error) {
	req, err := f.newFileRequest(ctx, member, http.MethodHead, name, digest, nil)
	if err != nil {
		return 0, false, err
	}
	resp, err := f.roundTrip(member, req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return 0, false, errMemberFileNoReceiver
	default:
		return 0, false, fmt.Errorf("member %d answered %d", member, resp.StatusCode)
	}
	held, err := strconv.ParseInt(resp.Header.Get(memberFileHeldHeader), 10, 64)
	if err != nil || held < 0 {
		return 0, false, fmt.Errorf("member %d did not say what it holds", member)
	}
	return held, resp.Header.Get(memberFileCompleteHeader) == "1", nil
}

// filePiece sends one piece at offset and returns what the member holds
// after it, and whether that is the whole file kept by the module.
func (f *memberForward) filePiece(ctx context.Context, member uint64, name, digest string, offset, size int64, piece []byte) (int64, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := f.pieceRequest(ctx, member, name, digest, offset, size, piece)
	if err != nil {
		return offset, false, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	held, heldErr := strconv.ParseInt(resp.Header.Get(memberFileHeldHeader), 10, 64)
	switch {
	case resp.StatusCode == http.StatusNoContent && heldErr == nil:
		return held, false, nil
	case (resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK) && resp.Header.Get(memberFileCompleteHeader) == "1":
		return size, true, nil
	case resp.StatusCode == http.StatusConflict && heldErr == nil:
		// The member's copy ends elsewhere: go on from there.
		return held, false, nil
	case resp.Header.Get(memberFileRefusalHeader) != "":
		return offset, false, &memberFileRefusal{reason: resp.Header.Get(memberFileRefusalHeader)}
	default:
		return offset, false, fmt.Errorf("member %d answered %d to a piece", member, resp.StatusCode)
	}
}

func (f *memberForward) pieceRequest(ctx context.Context, member uint64, name, digest string, offset, size int64, piece []byte) (*http.Response, error) {
	req, err := f.newFileRequest(ctx, member, http.MethodPut, name, digest, bytes.NewReader(piece))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(piece)
	req.ContentLength = int64(len(piece))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(memberFileOffsetHeader, strconv.FormatInt(offset, 10))
	req.Header.Set(memberFileSizeHeader, strconv.FormatInt(size, 10))
	req.Header.Set(memberFileChunkHeader, hex.EncodeToString(sum[:]))
	return f.roundTrip(member, req)
}
