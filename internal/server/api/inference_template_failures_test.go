package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestOnlineTemplatesRejectInvalidPublicationsBeforeImport(t *testing.T) {
	run := newOfficialCatalogRun(t)
	const base = "/api/v1/inference-templates/channels"
	check := func(path string, status int, code string) {
		t.Helper()
		// Each case starts with a cold index for its own publication.
		run.router = Router(run.deps)
		rec := run.do("GET", base+path, nil)
		if rec.Code != status || !strings.Contains(rec.Body.String(), code) {
			t.Fatalf("want %d/%s, got %d: %.300s", status, code, rec.Code, rec.Body.String())
		}
	}
	run.deps.Outside.Channel = &distribution.Client{NoChannel: true}
	check("", 409, ErrorUpdateNoChannel)
	source := newTestChannel(t)
	run.useChannel(source)
	check("/nightly", 404, ErrorUpdateNotPublished)
	digest := strings.Repeat("ab", 32)
	const version = "2026-10-20.abababab"
	source.publishTemplateCatalogAs([]byte("new format"), digest, inferencecatalog.PackageSchemaVersion+1, version)
	check("/nightly", 409, ErrorUpdateCatalogIncompatible)
	if countRequests(source, source.templatePath) != 0 {
		t.Fatal("downloaded incompatible bytes")
	}
	source.publishTemplateCatalogAs([]byte("not an archive"), digest, inferencecatalog.PackageSchemaVersion, version)
	check("/nightly", 400, ErrorOfficialCatalogNeedsNewerServer)
	source.replace(source.templatePath, []byte("tampered"))
	check("/nightly", 502, ErrorUpdateDownloadFailed)
	source.replace("nightly/index.json", []byte("{"))
	check("/nightly", 502, ErrorUpdateSourcesUnavailable)
	if run.upstreamDigest() != run.embedded {
		t.Fatal("browsing an invalid publication replaced the catalog")
	}
}

func TestOnlineSelectionErrorsDoNotWrite(t *testing.T) {
	run := newOfficialCatalogRun(t)
	source := newTestChannel(t)
	raw, digest := republishedCatalog(t)
	source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	run.useChannel(source)
	const endpoint = "/api/v1/inference-templates/channels/nightly"
	for _, test := range []struct {
		body   string
		status int
		code   string
	}{
		{"{", 400, ""},
		{`{"model_id":"org/no-such-model","spec_name":"a","package_digest":"gg"}`, 400, ErrorOnlineSelectionRequired},
		{`{"model_id":"org/no-such-model","spec_name":"a","package_digest":"` + digest + `"}`, 404, ErrorOnlineSpecUnavailable},
	} {
		rec := run.do("POST", endpoint, []byte(test.body))
		if rec.Code != test.status || !strings.Contains(rec.Body.String(), test.code) {
			t.Fatalf("%s: %d %.200s", test.body, rec.Code, rec.Body.String())
		}
	}
	if _, err := run.store.InferenceModelByModelID("org/no-such-model"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("selection created a model: %v", err)
	}
}

func TestTemplateExportAndCloneRefuseIncompleteOrConflictingSources(t *testing.T) {
	handler := emptyTemplateLibrary(t)
	const id = "org/example"
	row := store.InferenceModel{ModelID: id, Source: "user", Specs: []store.InferenceSpecRow{{Name: "general", Engine: "vllm", Image: "runner:v1", Quantization: "bf16", GPUs: `{"vendor":"nvidia"}`, WeightSources: `[{"provider":"huggingface","repo_id":"org/example"}]`}}}
	if err := handler.d.Store.ImportUserInferenceCatalog([]store.InferenceModel{row}, false); err != nil {
		t.Fatal(err)
	}
	export := func(model string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.exportTemplate(rec, httptest.NewRequest("GET", "/export?model_id="+model, nil))
		if rec.Code != status || rec.Header().Get("Content-Disposition") != "" {
			t.Fatalf("unexpected export %d %.140s", rec.Code, rec.Body.String())
		}
	}
	export("org/missing", 404)
	clone := func(fields string, status int, wantID string) {
		t.Helper()
		rec := httptest.NewRecorder()
		body := strings.NewReader(`{"source_model_id":"org/example"` + fields + `}`)
		handler.cloneInferenceTemplate(rec, httptest.NewRequest("POST", "/clone", body))
		if rec.Code != status {
			t.Fatalf("clone %s: %d %.280s", fields, rec.Code, rec.Body.String())
		}
		if wantID != "" {
			var result struct {
				ID    string `json:"model_id"`
				Title string `json:"display_title"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ID != wantID || result.Title != "Copy of general" {
				t.Fatalf("clone identity %+v: %v", result, err)
			}
		}
	}
	clone(`,"display_title":" Copy of general "`, 201, id+"-copy")
	clone(`,"display_title":" Copy of general "`, 201, id+"-copy-2")
	clone(`,"model_id":"org/example-copy"`, 409, "")
	clone(`,"model_id":"invalid path"`, 400, "")
	stored, err := handler.d.Store.InferenceModelByModelID(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.d.Store.DB().Model(&stored.Specs[0]).Update("assets", "{").Error; err != nil {
		t.Fatal(err)
	}
	export(id, 400)
	clone("", 500, "")
	if _, err := handler.d.Store.InferenceModelByModelID(id + "-copy-3"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("failed clone left a model")
	}
}

func TestTemplateArchiveRejectsMissingFiles(t *testing.T) {
	handler := emptyTemplateLibrary(t)
	absent := strings.Repeat("a", 64)
	for _, tc := range []struct {
		row  store.InferenceModel
		file string
	}{
		{store.InferenceModel{ModelID: "org/example", ReadmeEN: "README.en.md", PackageDigest: absent}, "README.en.md"},
		{store.InferenceModel{ModelID: "org/example", Specs: []store.InferenceSpecRow{{Name: "s", Assets: `[{"file":"assets/entry.py"}]`, PackageDigest: absent}}}, "assets/entry.py"},
	} {
		if snapshot, err := handler.collectTemplateExport(&tc.row); err == nil || snapshot != nil || !strings.Contains(err.Error(), tc.file) {
			t.Fatalf("expected missing file %q: %v", tc.file, err)
		}
	}
	// A file-backed YAML edit without the package must not create a broken spec.
	yaml := []byte("models:\n- model_id: org/example\n  source: user\n  readme_en: README.en.md\n  specs:\n  - name: s\n    engine: vllm\n    image: runner:v1\n    weights: {quantization: bf16, sources: [{huggingface: org/example}]}\n    gpus: {vendor: nvidia}\n")
	rec := httptest.NewRecorder()
	handler.importInferenceTemplates(rec, httptest.NewRequest("POST", "/import?overwrite=true", bytes.NewReader(yaml)))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "org/example") {
		t.Fatalf("unbacked file: %d %.240s", rec.Code, rec.Body.String())
	}
	handler.d.CatalogPackages = nil
	if _, _, err := handler.decodeInferenceCatalog([]byte{0x1f, 0x8b}); err == nil {
		t.Fatal("accepted an archive without storage")
	}
}

func TestTemplateChannelListingsReuseCachedIndexAndRequireAvailableStorage(t *testing.T) {
	const id = "org/portable"
	model := inferencecatalog.InferenceModel{ModelID: id, Source: "user", Specs: []inferencecatalog.InferenceSpec{{
		Name: "general", Engine: "vllm", Image: "runner:v1", GPUs: inferencecatalog.GPUSelector{Vendor: "nvidia"},
		Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: id}}},
	}}}
	tree, err := inferencecatalog.BuildPackageFS("2026-10-20T00:00:00Z", inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{model}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := inferencecatalog.PackageDigest(tree)
	if err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if err := inferencecatalog.PackPackage(&raw, tree); err != nil {
		t.Fatal(err)
	}
	source := newTestChannel(t)
	source.publishTemplateCatalog(raw.Bytes(), digest, inferencecatalog.PackageSchemaVersion)
	h := emptyTemplateLibrary(t)
	h.d.Outside = source.sources()
	h.d.Server = StaticServerSettings{Channel: "retired"}
	if _, err, _ := h.channelCache("nightly").index.Probe(t.Context(), h.d.Outside.Channel, "nightly", true, nil); err != nil {
		t.Fatal(err)
	}
	before := len(source.requested())
	rec := httptest.NewRecorder()
	h.templateChannels(rec, httptest.NewRequest("GET", "/channels", nil))
	var result dto.TemplateChannels
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.DefaultChannel != distribution.Channels[0] || len(result.Downloads) != 1 || result.Downloads[0].Channel != "nightly" || len(source.requested()) != before {
		t.Fatalf("cached channel list: %s", rec.Body)
	}
	router := chi.NewRouter()
	h.onlineTemplateRoutes(router)
	router.Get("/inference-templates/export/{digest}", h.exportInferenceTemplatePackage)
	router.Post("/inference-templates/import", h.importInferenceTemplates)
	do := func(method, path, body string, status int) {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, "/inference-templates/"+path, strings.NewReader(body)))
		if response.Code != status {
			t.Fatalf("%s %s: %d %.160s", method, path, response.Code, response.Body.String())
		}
	}
	do("GET", "channels/nightly/spec?model_id="+id+"&spec_name=general&package_digest="+digest, "", 200)
	do("GET", "export/"+strings.Repeat("1", 64), "", 404)
	files := h.d.CatalogPackages
	h.d.CatalogPackages = nil
	do("GET", "export/"+digest, "", 404)
	body := `{"model_id":"org/portable","spec_name":"general","package_digest":"` + digest + `"}`
	do("POST", "channels/nightly", body, 500)
	if _, err := h.d.Store.InferenceModelByModelID(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("storage failure created rows")
	}
	// A local upload must also fail without storing specs if publishing
	// the verified files fails. Replace the empty test directory by a file.
	root := filepath.Join(t.TempDir(), "packages")
	h.d.CatalogPackages, err = packages.New(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, nil, 0600); err != nil {
		t.Fatal(err)
	}
	do("POST", "import", raw.String(), 400)
	if _, err := h.d.Store.InferenceModelByModelID(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("unwritable package store left an imported model")
	}
	h.d.CatalogPackages = files
	db := h.d.Store.DB()
	if err := db.Exec("CREATE TRIGGER block_spec BEFORE INSERT ON inference_specs BEGIN SELECT RAISE(ABORT, 'blocked'); END").Error; err != nil {
		t.Fatal(err)
	}
	do("POST", "channels/nightly", body, 500)
	if _, err := h.d.Store.InferenceModelByModelID(id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("database failure created rows")
	}
	if err := db.Exec("DROP TRIGGER block_spec").Error; err != nil {
		t.Fatal(err)
	}
	do("POST", "channels/nightly", body, 200)
}

func TestTemplateArchiveRejectsMissingOrUnreadableComponentModels(t *testing.T) {
	// Start with an exportable primary model and its real speculative draft.
	run := newOfficialCatalogRun(t)
	h := &apiHandlers{d: run.deps}
	row, err := run.store.InferenceModelByModelID("google/gemma-4-12b-it")
	if err != nil {
		t.Fatal(err)
	}
	const draft = "google/gemma-4-12b-it-assistant"
	if _, err := selectPortableSpecs(row, "upstream", "bf16-vllm-nvidia-general-speculative-draft"); err != nil {
		t.Fatal("missing speculative fixture")
	}
	snapshot, err := h.collectTemplateExport(row)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inferencecatalog.BuildPackageArchive(snapshot.catalog, snapshot.files); err != nil {
		t.Fatal(err)
	}
	row.Specs[0].Components = strings.ReplaceAll(row.Specs[0].Components, draft, "org/missing")
	// A missing database row is reported by package validation, after collection.
	snapshot, err = h.collectTemplateExport(row)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := inferencecatalog.BuildPackageArchive(snapshot.catalog, snapshot.files); err == nil || len(data) != 0 || !strings.Contains(err.Error(), "missing original model org/missing") {
		t.Fatalf("missing draft: %v", err)
	}
	// Simulate a database read failure distinctly from a missing catalog row.
	if err := run.store.DB().Migrator().RenameTable(&store.InferenceModel{}, "unavailable_models"); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := h.collectTemplateExport(row); err == nil || snapshot != nil || !strings.Contains(err.Error(), "no such table") {
		t.Fatalf("unreadable catalog: %v", err)
	}
}
