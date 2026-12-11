package memberdata

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// RefScheme starts every location-free material reference:
// artifact://<content name>. The benchmark tokenizer references
// (benchrun.ArtifactTokenizerRef) are of the same form.
const RefScheme = "artifact://"

// Ref names material content wherever it is: its class, its content name,
// the SHA-256 of its bytes and their size. It never names a path on a
// member; each member that reads it resolves it to its own copy, fetching
// the bytes from a member that holds them when it has none. The row that
// keeps a reference keeps its class by being the row it is, and its digest
// and size in their own columns.
type Ref struct {
	Class Class
	// Name is the content name: the SHA-256 unless the caller named the
	// content by it some other way (Content.Name).
	Name   string
	SHA256 string
	Size   int64
}

// String is the reference as a response or a row carries it:
// artifact://<name>.
func (r Ref) String() string { return RefScheme + r.Name }

// Content is bytes a caller has on this member's disk: the file at Path,
// whose SHA-256 and size the caller took while it wrote the file, so Put
// does not read it twice. The bytes are checked against the digest when
// they enter this member's canonical copies.
type Content struct {
	Path   string
	SHA256 string
	Size   int64
	// Name is the content name the reference carries; empty means the
	// SHA-256. It must be derived from the bytes alone, so the same bytes
	// get the same name on every member, and be a plain file name.
	Name string
}

// Holder is the cluster transport Materials uses on a member of a
// control-plane cluster, given by the composition root. Nil on a single
// server, whose files are all on its own disk.
type Holder interface {
	// Hold returns once a majority of the members, this one included, hold
	// the size bytes at path, whose SHA-256 is digest. An error means they
	// do not.
	Hold(ctx context.Context, digest, path string, size int64) error
	// Fetch writes to path the size bytes whose SHA-256 is digest, from this
	// member's own copy or from a member that holds them, checked against
	// both. When nothing served them the error is one of the three outcomes
	// FetchFailed reports: *NoVerdictError, *ReadForbiddenError, or
	// ErrNotHeld when no reachable member answered with them.
	Fetch(ctx context.Context, digest string, size int64, path string) error
}

// ErrNotHeld is a Fetch that found no reachable member holding the bytes.
var ErrNotHeld = errors.New("no reachable member holds the file")

// NotHeldError is ErrNotHeld with the number of members a Fetch tried.
type NotHeldError struct {
	// Tried counts the members other than this one that may hold the bytes
	// and were tried, the ones that were not live members included.
	Tried int
	Err   error
}

func (e *NotHeldError) Error() string {
	if e.Err == nil {
		return ErrNotHeld.Error()
	}
	return ErrNotHeld.Error() + ": " + e.Err.Error()
}

// Is makes a NotHeldError an ErrNotHeld.
func (e *NotHeldError) Is(target error) bool { return target == ErrNotHeld }

func (e *NotHeldError) Unwrap() error { return e.Err }

// Materials is the one way business code makes bytes every member can read
// (KindMaterial). A caller writes the bytes on its own disk, Puts them and
// commits the row that names them only after Put returns: a row never names
// bytes a majority of the members does not hold, so any leader can read them
// after a leader change. A reader that lacks the bytes Fetches them.
type Materials struct {
	holder Holder
}

// NewMaterials answers the material handle over holder, which is nil on a
// single server.
func NewMaterials(holder Holder) *Materials { return &Materials{holder: holder} }

// Replicated reports whether other members may hold bytes this member lacks:
// false on a single server, whose files are all on its own disk.
func (m *Materials) Replicated() bool { return m != nil && m.holder != nil }

// Put answers the reference to c once a majority of the members hold its
// bytes; on a single server, at once. An error means no row may name them.
// The class must be one whose bytes are named by their content: not the
// master secret or a member identity, which are copied by their own rules.
func (m *Materials) Put(ctx context.Context, class Class, c Content) (Ref, error) {
	if !putClass(class) {
		return Ref{}, fmt.Errorf("material class %q is not put by content", class)
	}
	if !validDigest(c.SHA256) || c.Size <= 0 || c.Path == "" {
		return Ref{}, fmt.Errorf("material content needs a path, a SHA-256 and a positive size (got %q, %d bytes)", c.SHA256, c.Size)
	}
	name := c.Name
	if name == "" {
		name = c.SHA256
	}
	if strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
		return Ref{}, fmt.Errorf("material content name %q is not a plain file name", name)
	}
	ref := Ref{Class: class, Name: name, SHA256: c.SHA256, Size: c.Size}
	if !m.Replicated() {
		return ref, nil
	}
	if err := m.holder.Hold(ctx, c.SHA256, c.Path, c.Size); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// Fetch writes the bytes ref names to path, from this member's own copy or
// from a member that holds them. ErrNotHeld on a single server, which has
// no other member to ask.
func (m *Materials) Fetch(ctx context.Context, ref Ref, path string) error {
	if !putClass(ref.Class) || !validDigest(ref.SHA256) || ref.Size <= 0 {
		return fmt.Errorf("material reference %s has no class, digest or size to fetch", ref)
	}
	if !m.Replicated() {
		return ErrNotHeld
	}
	return m.holder.Fetch(ctx, ref.SHA256, ref.Size, path)
}

// putClass reports whether class is a material class whose bytes are named
// by their content: one a receiver installs (ReceiveFile).
func putClass(class Class) bool {
	receive, ok := ReceiveOf(class)
	return ok && receive == ReceiveFile
}

func validDigest(digest string) bool {
	if len(digest) != 64 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}
