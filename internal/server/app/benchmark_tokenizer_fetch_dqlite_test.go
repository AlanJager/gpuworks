//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

// tiktokenVocabulary is a two-entry tiktoken vocabulary, the format the
// import endpoint stores as .tiktoken.
var tiktokenVocabulary = []byte("YQ== 0\nYg== 1\n")

// GWKS-796 on three native members: a tiktoken vocabulary imported on one
// member was never listed by its material pass (the scan took only .json),
// so no other member ever received it. Now the pass carries it to every
// member's artifact directory like a tokenizer.json (ADR 0120 decision 2.2).
// This test fails on a tree without that decision.
func TestNativeAnImportedTiktokenReachesEveryMember(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	}
	publishSetupManifests(t, len(f.bundles), pass)
	name := "tokenizer-" + "0123456789abcdef" + ".tiktoken"
	dir := filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), tiktokenVocabulary, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := pass(0); err != nil {
		t.Fatalf("pass of the member the vocabulary was imported on: %v", err)
	}
	for i, bundle := range f.bundles {
		got, err := os.ReadFile(filepath.Join(bundle.dataDir, "benchmark-artifacts", name))
		if err != nil || !bytes.Equal(got, tiktokenVocabulary) {
			t.Fatalf("member %d imported tiktoken after the pass: %q %v", i, got, err)
		}
	}
}

// GWKS-796, ADR 0120 decision 2.3 on three native members: a tokenizer
// imported on member 0 is recorded as held there at once, and member 1,
// asked to run with it before any material pass, fetches it from member 0
// over the enrollment listener and opens its own copy. After a pass made
// members 1 and 2 holders too, a holder that lost its copy or answers other
// bytes is skipped for the next one; when no holder answers with the bytes
// the run's tokenizer is not found, and nothing is written.
func TestNativeAMemberFetchesATokenizerItHasNotReceived(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	pass := func(i int) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], "", true, enrollmentNativeLog())
	}
	publishSetupManifests(t, len(f.bundles), pass)
	files := func(i int) benchexec.TokenizerFiles {
		return benchexec.TokenizerFiles{
			Dir: filepath.Join(f.bundles[i].dataDir, "benchmark-artifacts"),
			Keep: func(ctx context.Context, digest string, raw []byte) error {
				return keepClusterBenchmarkTokenizer(ctx, f.bundles[i].dataDir, f.stores[i], digest, raw)
			},
			Fetch: func(ctx context.Context, name string) ([]byte, error) {
				return fetchClusterBenchmarkTokenizer(ctx, f.stores[i], f.bundles[i], name, enrollmentNativeLog())
			},
		}
	}

	name, err := files(0).Store(ctx, tiktokenVocabulary, ".tiktoken")
	if err != nil {
		t.Fatalf("store on member 0: %v", err)
	}
	ref := "artifact://" + name
	path, err := files(1).Path(ctx, ref)
	if err != nil {
		t.Fatalf("member 1 resolving a tokenizer only member 0 holds: %v", err)
	}
	if want := filepath.Join(files(1).Dir, name); path != want {
		t.Fatalf("member 1 resolved %q, want its own copy %q", path, want)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, tiktokenVocabulary) {
		t.Fatalf("member 1 copy = %q, %v", got, err)
	}
	// An older upload's absolute path names member 0's directory; member 2
	// resolves it by name in its own (ADR 0120 decision 2.4).
	legacy := filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts", name)
	path, err = files(2).Path(ctx, legacy)
	if err != nil || path != filepath.Join(files(2).Dir, name) {
		t.Fatalf("member 2 resolving member 0's path = %q, %v", path, err)
	}

	// Member 0's pass replicates the file; members 1 and 2 hold canonical
	// copies and receipts name them.
	if err := pass(0); err != nil {
		t.Fatalf("pass of member 0 after the import: %v", err)
	}
	digest := tokenizerDigestOf(tiktokenVocabulary)
	replica := func(i int) string {
		return filepath.Join(f.bundles[i].dataDir, "material-replicas", digest[:2], digest)
	}
	for i := range f.bundles {
		if _, err := os.Stat(replica(i)); err != nil {
			t.Fatalf("member %d holds no canonical copy after the pass: %v", i, err)
		}
	}
	// Member 0 lost its copy: member 2 skips it and fetches from member 1.
	if err := os.Remove(replica(0)); err != nil {
		t.Fatal(err)
	}
	consumer := filepath.Join(files(2).Dir, name)
	if err := os.Remove(consumer); err != nil {
		t.Fatal(err)
	}
	if path, err := files(2).Path(ctx, ref); err != nil || path != consumer {
		t.Fatalf("member 2 with member 0's copy gone = %q, %v", path, err)
	}
	// Member 1's copy now differs too: nobody answers with the bytes.
	if err := os.Chmod(replica(1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replica(1), []byte("YQ== 9\nYg== 9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(consumer); err != nil {
		t.Fatal(err)
	}
	if _, err := files(2).Path(ctx, ref); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("member 2 with no holder answering the bytes = %v, want not found", err)
	}
	if _, err := os.Stat(consumer); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused fetch wrote the file: %v", err)
	}
}

func tokenizerDigestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
