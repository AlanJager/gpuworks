package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A benchmark carries the dataset an import answered (BenchmarkWizard sends
// it back whole), so its create takes a body as large as the largest import
// answers: the import reads up to 5 MiB of JSONL, and a create over the
// general 1 MiB body limit is not refused as too large (GWKS-596 review B3).
func TestBenchmarkCreateTakesTheDatasetAnImportAnswers(t *testing.T) {
	st, err := store.Open("file:benchmark_body_limit?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	signer, _ := auth.NewTokenSigner("benchmark-body-limit", time.Hour)
	token, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	handler := Router(Deps{Outside: OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}, Store: st, Bus: bus.New(), AuthSigner: signer})
	call := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	// The largest import: many one-word samples just under the import's
	// limit, which is the shape that grows most when answered as JSON.
	var lines []string
	size := 0
	for size < benchmarkDatasetImportLimit-128 {
		line := fmt.Sprintf(`{"messages":[{"role":"user","content":"q%d"}]}`, len(lines))
		lines = append(lines, line)
		size += len(line) + 1
	}
	imported := call("/api/v1/benchmarks/datasets/import", strings.Join(lines, "\n"))
	if imported.Code != http.StatusOK {
		t.Fatalf("import = %d %.300s", imported.Code, imported.Body)
	}
	answer := imported.Body.Bytes()
	if len(answer) <= 1<<20 {
		t.Fatalf("the import answered %d bytes, want more than the general limit to prove anything", len(answer))
	}
	for _, dataset := range []json.RawMessage{answer} {
		body := fmt.Sprintf(`{"name":"large-dataset","deployment_id":424242,"dataset":%s}`, dataset)
		rec := call("/api/v1/benchmarks", body)
		var refusal struct {
			Code   string         `json:"code"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &refusal)
		if rec.Code == http.StatusRequestEntityTooLarge || refusal.Params["field"] == "body" {
			t.Fatalf("a create of %d bytes carrying an imported dataset = %d %.300s", len(body), rec.Code, rec.Body)
		}
	}
	// Past the limit it is refused as too large, not read.
	over := fmt.Sprintf(`{"name":"too-large","dataset":{"kind":"imported","pad":"%s"}}`, strings.Repeat("x", benchmarkCreateBodyLimit))
	if rec := call("/api/v1/benchmarks", over); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a create over the limit = %d %.200s, want 413", rec.Code, rec.Body)
	}
}

// Just over the general 1 MiB limit, the create body is read.
func TestBenchmarkCreateReadsABodyJustOverTheGeneralLimit(t *testing.T) {
	st, err := store.Open("file:benchmark_body_just_over?mode=memory&cache=shared", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := &apiHandlers{d: Deps{Store: st}}
	pad := strings.Repeat("x", (1<<20)+1024)
	body := fmt.Sprintf(`{"name":"just-over","deployment_id":424242,"dataset":{"kind":"imported","samples":[{"messages":[{"role":"user","content":%q}]}]}}`, pad)
	rec := httptest.NewRecorder()
	h.createBenchmark(rec, httptest.NewRequest(http.MethodPost, "/api/v1/benchmarks", strings.NewReader(body)))
	if rec.Code == http.StatusRequestEntityTooLarge || strings.Contains(rec.Body.String(), `"field":"body"`) {
		t.Fatalf("a create of %d bytes = %d %.300s", len(body), rec.Code, rec.Body)
	}
}
