//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// batchFileFixture is three native members after their first material pass,
// with a switch that makes a member's enrollment listener drop every request
// unanswered (a stopped member) and one that makes a member short of disk.
type batchFileFixture struct {
	*candidateGrantFixture
	ctx  context.Context
	mu   sync.Mutex
	down [3]bool
	full [3]bool
}

func newBatchFileFixture(t *testing.T) *batchFileFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	t.Cleanup(cancel)
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	b := &batchFileFixture{candidateGrantFixture: f, ctx: ctx}
	publishSetupManifests(t, len(f.bundles), b.pass)
	f.mu.Lock()
	f.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
		b.mu.Lock()
		down := b.down[index]
		b.mu.Unlock()
		if down {
			panic(http.ErrAbortHandler)
		}
		return false
	}
	f.mu.Unlock()
	disk := materialReceiverDisk
	materialReceiverDisk = func(dir string) (int64, int64, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i, bundle := range f.bundles {
			if b.full[i] && strings.HasPrefix(dir, bundle.dataDir) {
				// 1 GiB free of 100 GiB: under the default reserve of 10 GiB.
				return 1 << 30, 100 << 30, nil
			}
		}
		// The test machine's own disk does not decide the case: 90 GiB free
		// of 100 GiB, well over the reserve.
		return 90 << 30, 100 << 30, nil
	}
	t.Cleanup(func() { materialReceiverDisk = disk })
	return b
}

func (b *batchFileFixture) pass(i int) error {
	return replicateRequiredMaterials(b.ctx, b.bundles[i].dataDir, b.stores[i], b.bundles[i], "", true, enrollmentNativeLog())
}

func (b *batchFileFixture) set(flags *[3]bool, i int, on bool) {
	b.mu.Lock()
	flags[i] = on
	b.mu.Unlock()
}

// write puts content at member i's batch-files/<id> and answers its path and
// digest.
func (b *batchFileFixture) write(t *testing.T, i int, id string, content []byte) (string, string) {
	t.Helper()
	dir := filepath.Join(b.bundles[i].dataDir, batchFileDirectory)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id)
	if err := os.WriteFile(path, content, 0o640); err != nil {
		t.Fatal(err)
	}
	return path, tokenizerDigestOf(content)
}

func (b *batchFileFixture) canonical(i int, digest string) string {
	return filepath.Join(b.bundles[i].dataDir, "material-replicas", digest[:2], digest)
}

func (b *batchFileFixture) member(i int) uint64 { return b.databases[i].ID }

// GWKS-797, ADR 0120 decision 1.1 on three native members: an upload is held
// by a majority before its row is committed. A member short of disk refuses
// its copy with MATERIAL_RECEIVER_FULL and is not counted; with it full and
// another member stopped no majority holds the file and the hold fails, with
// no receipt for either. Before this change nothing copied a batch file: it
// stayed on the member that took the upload.
func TestNativeABatchFileIsHeldByAMajorityBeforeItIsCommitted(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	content := []byte(`{"custom_id":"a","method":"POST","url":"/v1/chat/completions","body":{}}` + "\n")
	path, digest := b.write(t, 0, "file-000000000000000000000001", content)
	size := int64(len(content))

	b.set(&b.full, 2, true)
	if err := holdMaterialOnMajority(ctx, b.bundles[0].dataDir, b.stores[0], b.bundles[0], digest, path, size, enrollmentNativeLog()); err != nil {
		t.Fatalf("hold with members 0 and 1 able to take it: %v", err)
	}
	for i, want := range []bool{true, true, false} {
		_, err := os.Stat(b.canonical(i, digest))
		if (err == nil) != want {
			t.Fatalf("member %d holds a copy = %v, want %v", i, err == nil, want)
		}
	}
	if ok, err := b.stores[0].HasMaterialRemoteReceipt(ctx, digest, b.member(1), size); err != nil || !ok {
		t.Fatalf("receipt for member 1 = %v, %v", ok, err)
	}
	if ok, err := b.stores[0].HasMaterialRemoteReceipt(ctx, digest, b.member(2), size); err != nil || ok {
		t.Fatalf("receipt for the full member 2 = %v, %v", ok, err)
	}
	// The full member's refusal carries its code.
	client, err := memberMaterialClient(b.bundles[0], b.bundles[2].info.PublicURL, b.keys[2])
	if err != nil {
		t.Fatal(err)
	}
	_, err = sendMaterialReplicaChecked(ctx, client, b.bundles[2].info.PublicURL, b.canonical(0, digest), digest, b.member(2), true)
	client.CloseIdleConnections()
	if code := materialManifestRefusalCode(err); code != messages.ErrorMaterialReceiverFull {
		t.Fatalf("full member's refusal = %v (code %q), want %s", err, code, messages.ErrorMaterialReceiverFull)
	}

	// Member 1 stopped and member 2 full: only member 0 holds a new file.
	other := []byte(`{"custom_id":"b","method":"POST","url":"/v1/chat/completions","body":{}}` + "\n")
	otherPath, otherDigest := b.write(t, 0, "file-000000000000000000000002", other)
	b.set(&b.down, 1, true)
	err = holdMaterialOnMajority(ctx, b.bundles[0].dataDir, b.stores[0], b.bundles[0], otherDigest, otherPath, int64(len(other)), enrollmentNativeLog())
	if err == nil || !strings.Contains(err.Error(), "1 of 3 members hold the file, 2 needed") {
		t.Fatalf("hold without a majority = %v", err)
	}
	for _, i := range []int{1, 2} {
		if ok, err := b.stores[0].HasMaterialRemoteReceipt(ctx, otherDigest, b.member(i), int64(len(other))); err != nil || ok {
			t.Fatalf("receipt for member %d after a failed hold = %v, %v", i, ok, err)
		}
	}
}

// GWKS-797, ADR 0120 decision 1.3: a member that lacks a batch file's bytes
// fetches them from a member the receipts or copies name, checked against the
// digest. A holder whose copy is gone (a receipt is only a hint) is skipped
// for the next; with every holder stopped the fetch reports that no reachable
// member holds the file and how many it tried, and nothing is written.
func TestNativeAMemberFetchesABatchFileFromTheNextHolder(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	content := []byte(strings.Repeat(`{"custom_id":"x","method":"POST","url":"/v1/embeddings","body":{}}`+"\n", 50))
	path, digest := b.write(t, 0, "file-000000000000000000000003", content)
	size := int64(len(content))
	b.set(&b.full, 2, true)
	if err := holdMaterialOnMajority(ctx, b.bundles[0].dataDir, b.stores[0], b.bundles[0], digest, path, size, enrollmentNativeLog()); err != nil {
		t.Fatal(err)
	}
	b.set(&b.full, 2, false)
	target := filepath.Join(t.TempDir(), "input")
	// Member 0 lost its copy: member 2 skips it for member 1.
	if err := os.Remove(b.canonical(0, digest)); err != nil {
		t.Fatal(err)
	}
	if err := fetchMaterialToPath(ctx, b.bundles[2].dataDir, b.stores[2], b.bundles[2], digest, size, target); err != nil {
		t.Fatalf("fetch with member 0's copy gone: %v", err)
	}
	if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("fetched bytes = %d bytes, %v", len(got), err)
	}
	if _, err := os.Stat(b.canonical(2, digest)); err != nil {
		t.Fatalf("member 2 kept no copy of what it fetched: %v", err)
	}
	holders, err := b.stores[0].MaterialHoldersWithPrefix(ctx, digest)
	if err != nil || !slices.ContainsFunc(holders, func(h store.MaterialHolder) bool { return h.MemberID == b.member(2) }) {
		t.Fatalf("member 2 is not a holder after its fetch: %v, %v", holders, err)
	}
	// Its own copy answers the next fetch without asking anyone.
	b.set(&b.down, 0, true)
	b.set(&b.down, 1, true)
	again := filepath.Join(t.TempDir(), "again")
	if err := fetchMaterialToPath(ctx, b.bundles[2].dataDir, b.stores[2], b.bundles[2], digest, size, again); err != nil {
		t.Fatalf("fetch from member 2's own copy: %v", err)
	}
	// Without its copy and with every holder stopped: not held, nothing written.
	if err := os.Remove(b.canonical(2, digest)); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	err = fetchMaterialToPath(ctx, b.bundles[2].dataDir, b.stores[2], b.bundles[2], digest, size, missing)
	if !errors.Is(err, errMaterialNotHeld) {
		t.Fatalf("fetch with every holder stopped = %v, want not held", err)
	}
	// The batch service is told how many holders were tried, both stopped
	// members: it answers 503 BATCH_FILE_MEMBER_UNAVAILABLE, not a lost file.
	var notHeld *batch.NotHeldError
	if converted := materialFetchError(err); !errors.Is(converted, batch.ErrNotHeld) || !errors.As(converted, &notHeld) || notHeld.Tried != 2 {
		t.Fatalf("fetch error for the batch service = %#v, want not held after 2 members tried", converted)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed fetch wrote the target: %v", err)
	}
}

// GWKS-797, ADR 0120 decision 1.2 and implementation step 3: a batch file
// committed once members 0 and 1 hold it is pending on member 2, not a
// missing file: member 2's self-check, pass and readiness proof all stand.
// Member 0's pass then brings the file to member 2's batch-files.
func TestNativeABatchFileAMemberLacksIsPendingUntilAPassBringsIt(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	published := make([]string, len(b.bundles))
	for i := range b.bundles {
		record, err := b.stores[i].MaterialManifestBySource(ctx, int64(b.member(i)))
		if err != nil {
			t.Fatal(err)
		}
		published[i] = record.Digest
	}
	id := "file-000000000000000000000004"
	content := []byte(`{"custom_id":"p","method":"POST","url":"/v1/embeddings","body":{}}` + "\n")
	path, digest := b.write(t, 0, id, content)
	b.set(&b.full, 2, true)
	if err := holdMaterialOnMajority(ctx, b.bundles[0].dataDir, b.stores[0], b.bundles[0], digest, path, int64(len(content)), enrollmentNativeLog()); err != nil {
		t.Fatal(err)
	}
	b.set(&b.full, 2, false)
	if err := b.stores[0].InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{ID: id, Purpose: store.BatchFilePurposeInput, Filename: "in.jsonl", Bytes: int64(len(content)), Lines: 1, SHA256: digest}); err != nil {
		t.Fatal(err)
	}
	inventory, err := InspectRequiredMaterials(ctx, b.bundles[2].dataDir, b.stores[2])
	if err != nil {
		t.Fatalf("inventory of a member without the file: %v", err)
	}
	if !slices.Contains(inventory.Pending, batchFileDirectory+"/"+id) {
		t.Fatalf("pending = %v, want the batch file", inventory.Pending)
	}
	sourceID, sourceKey, expected, members, err := materialSenderMembers(ctx, b.stores[2], b.bundles[2])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checkMaterialReplicationRestart(ctx, b.bundles[2].dataDir, b.stores[2], b.bundles[2], sourceID, sourceKey, expected, members, nil); err != nil {
		t.Fatalf("member 2 self-check on an unreceived batch file: %v", err)
	}
	if err := replicateRequiredMaterials(ctx, b.bundles[2].dataDir, b.stores[2], b.bundles[2], published[2], false, enrollmentNativeLog()); err != nil {
		t.Fatalf("member 2 pass on an unreceived batch file closes=%v: %v", materialReplicationFailureInvalidates(err), err)
	}
	if ok, err := checkJoinedStoreMaterialReadiness(ctx, b.stores[2], b.bundles[2], b.member(2), Config{DataDir: b.bundles[2].dataDir}); err != nil || !ok {
		t.Fatalf("member 2 lost its readiness proof: ready=%v err=%v", ok, err)
	}
	inventory, err = InspectRequiredMaterials(ctx, b.bundles[0].dataDir, b.stores[0])
	if err != nil || !slices.ContainsFunc(inventory.Files, func(f MaterialFile) bool { return f.Class == MaterialBatchFile && f.SHA256 == digest }) {
		t.Fatalf("inventory of the member with the file: %v", err)
	}
	if err := b.pass(0); err != nil {
		t.Fatalf("pass of the member with the file: %v", err)
	}
	for i := range b.bundles {
		got, err := os.ReadFile(filepath.Join(b.bundles[i].dataDir, batchFileDirectory, id))
		if err != nil || !bytes.Equal(got, content) {
			t.Fatalf("member %d batch file after the pass: %v", i, err)
		}
	}
}

// GWKS-797, ADR 0120 decision 1 (existing rows): a file written before the
// digest was recorded is taken over by the member whose disk has it, once a
// majority holds it; a second member with the same bytes finds it taken.
func TestNativeAMemberTakesOverABatchFileWithoutADigest(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	id := "file-000000000000000000000005"
	content := []byte(`{"custom_id":"o","method":"POST","url":"/v1/embeddings","body":{}}` + "\n")
	b.write(t, 0, id, content)
	_, digest := b.write(t, 1, id, content)
	if err := b.stores[0].InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{ID: id, Purpose: store.BatchFilePurposeInput, Filename: "old.jsonl", Bytes: int64(len(content)), Lines: 1}); err != nil {
		t.Fatal(err)
	}
	member := func(i int) *App {
		return &App{cfg: Config{DataDir: b.bundles[i].dataDir}, store: b.stores[i], log: enrollmentNativeLog()}
	}
	first := member(0)
	first.takeOverBatchFiles(ctx, b.bundles[0])
	row, err := b.stores[1].InTenant(store.DefaultTenantID).GetBatchFile(id)
	if err != nil || row.SHA256 != digest {
		t.Fatalf("row after the takeover = %+v, %v", row, err)
	}
	if !first.batchFilesTakenOver.Load() {
		t.Fatal("the takeover is not done after every file was taken over")
	}
	if _, err := os.Stat(b.canonical(1, digest)); err != nil {
		t.Fatalf("the takeover did not reach a majority: %v", err)
	}
	second := member(1)
	second.takeOverBatchFiles(ctx, b.bundles[1])
	if !second.batchFilesTakenOver.Load() {
		t.Fatal("a member whose files are taken over by another is not done")
	}
	if won, err := b.stores[1].TakeOverBatchFileDigest(ctx, id, strings.Repeat("f", 64)); err != nil || won {
		t.Fatalf("a second takeover of the same file = %v, %v", won, err)
	}
}
