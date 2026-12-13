package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The audit cases of what the platform serves from: pull settings, images,
// storages, models, inference templates, the assistant's model services,
// cloud accounts and benchmark runs.
var auditCasesResources = map[string]auditCase{
	// Pull settings: platform data. A login is named by its host and a
	// proxy entry by its id alone; never a password, token or user name.
	"POST /api/v1/pull/credentials": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/credentials", `{"host":"ghcr.io","username":"robot","secret":"`+auditSentinel+`"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectPullCredential, ID: createdID(rec), Name: "ghcr.io"}
	}},
	"PUT /api/v1/pull/credentials/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.pullCredential(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/credentials/%d", c.ID), `{"host":"ghcr.io","username":"robot2","secret":"`+auditSentinel+`"}`),
			store.AuditObject{Kind: store.AuditObjectPullCredential, ID: fmt.Sprint(c.ID), Name: "ghcr.io"}
	}},
	"DELETE /api/v1/pull/credentials/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		c := rig.pullCredential(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/credentials/%d", c.ID), ""),
			store.AuditObject{Kind: store.AuditObjectPullCredential, ID: fmt.Sprint(c.ID), Name: "ghcr.io"}
	}},
	"POST /api/v1/pull/proxies": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/proxies", `{"http_proxy":"http://proxy.example:3128","username":"robot","password":"`+auditSentinel+`"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectPullProxy, ID: createdID(rec)}
	}},
	"PUT /api/v1/pull/proxies/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullProxy(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/proxies/%d", id), `{"http_proxy":"http://proxy.example:8080"}`),
			store.AuditObject{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(id)}
	}},
	"DELETE /api/v1/pull/proxies/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullProxy(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/proxies/%d", id), ""), store.AuditObject{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(id)}
	}},
	// A new order names each entry it orders (auditForms has two).
	"PUT /api/v1/pull/proxies/order": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullProxy(t)
		return rig.request(http.MethodPut, "/api/v1/pull/proxies/order", fmt.Sprintf(`{"ids":[%d]}`, id)),
			store.AuditObject{Kind: store.AuditObjectPullProxy, ID: fmt.Sprint(id)}
	}},
	"POST /api/v1/pull/source-rules": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/source-rules", `{"match":"docker.io","endpoints":["m.example"],"allow_upstream":true}`)
		return rec, store.AuditObject{Kind: store.AuditObjectPullRule, ID: createdID(rec), Name: "docker.io"}
	}},
	"PUT /api/v1/pull/source-rules/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullRule(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/source-rules/%d", id), `{"match":"ghcr.io","endpoints":["m.example"],"allow_upstream":true}`),
			store.AuditObject{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(id), Name: "ghcr.io"}
	}},
	"DELETE /api/v1/pull/source-rules/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullRule(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/source-rules/%d", id), ""),
			store.AuditObject{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(id), Name: "docker.io"}
	}},
	"PUT /api/v1/pull/source-rules/order": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.pullRule(t)
		return rig.request(http.MethodPut, "/api/v1/pull/source-rules/order", fmt.Sprintf(`{"ids":[%d]}`, id)),
			store.AuditObject{Kind: store.AuditObjectPullRule, ID: fmt.Sprint(id), Name: "docker.io"}
	}},
	"POST /api/v1/pull/sync-groups": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/pull/sync-groups", `{"name":"rack"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectSyncGroup, ID: createdID(rec), Name: "rack"}
	}},
	"PUT /api/v1/pull/sync-groups/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.syncGroup(t)
		return rig.request(http.MethodPut, fmt.Sprintf("/api/v1/pull/sync-groups/%d", id), `{"name":"rack-2"}`),
			store.AuditObject{Kind: store.AuditObjectSyncGroup, ID: fmt.Sprint(id), Name: "rack-2"}
	}},
	"DELETE /api/v1/pull/sync-groups/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.syncGroup(t)
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/pull/sync-groups/%d", id), ""),
			store.AuditObject{Kind: store.AuditObjectSyncGroup, ID: fmt.Sprint(id), Name: "rack"}
	}},
	// Model services of the assistant: platform data, named by name; never
	// the key.
	"POST /api/v1/ai/configs": {deps: withAISecretbox, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/ai/configs", aiConfigBody)
		return rec, store.AuditObject{Kind: store.AuditObjectAIConfig, ID: createdID(rec), Name: "svc"}
	}},
	"PATCH /api/v1/ai/configs/{id}": {deps: withAISecretbox, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.aiConfig(t)
		return rig.request(http.MethodPatch, "/api/v1/ai/configs/"+id, `{"name":"svc2","api_key":"`+auditSentinel+`"}`),
			store.AuditObject{Kind: store.AuditObjectAIConfig, ID: id, Name: "svc2"}
	}},
	"DELETE /api/v1/ai/configs/{id}": {deps: withAISecretbox, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.aiConfig(t)
		return rig.request(http.MethodDelete, "/api/v1/ai/configs/"+id, ""), store.AuditObject{Kind: store.AuditObjectAIConfig, ID: id, Name: "svc"}
	}},
	// Images: platform data; a version is named by its reference, a series
	// by its name.
	"PATCH /api/v1/images/versions/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		img := rig.image(t)
		// Both fields in one request: one write, one event.
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/images/versions/%d", img.ID), `{"enabled":false,"registry_sources":["https://mirror.example/runner.tar"]}`),
			store.AuditObject{Kind: store.AuditObjectImage, ID: fmt.Sprint(img.ID), Name: img.ImageRef}
	}},
	// A version whose series keeps another; the last version's deletion
	// also records its series (TestDeletionsRecordTheResourcesTheyTake).
	"DELETE /api/v1/images/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		img := rig.image(t)
		if _, err := rig.st.UpsertImage(&store.Image{Name: "runner", ImageRef: "fixture/runner:v2", Engine: "vllm", Source: "custom", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/images/%d", img.ID), ""),
			store.AuditObject{Kind: store.AuditObjectImage, ID: fmt.Sprint(img.ID), Name: img.ImageRef}
	}},
	"PATCH /api/v1/images/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		series := rig.imageSeries(t)
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/images/%d", series.ID), `{"enabled":false}`),
			store.AuditObject{Kind: store.AuditObjectImageSeries, ID: fmt.Sprint(series.ID), Name: series.Name}
	}},
	// A series with no version left; a series' versions get events of their
	// own (TestDeletionsRecordTheResourcesTheyTake).
	"DELETE /api/v1/image-series/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		series, err := rig.st.UpsertImageSeries(&store.ImageSeries{Name: "runner", Source: "custom", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/image-series/%d", series.ID), ""),
			store.AuditObject{Kind: store.AuditObjectImageSeries, ID: fmt.Sprint(series.ID), Name: series.Name}
	}},
	// Storages: platform data, named by name. The settings route names the
	// setting it changes.
	"POST /api/v1/storages": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/storages", `{"name":"nvme","type":"local","path":"/nvme/models"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectStorage, ID: createdID(rec), Name: "nvme"}
	}},
	"PATCH /api/v1/storages/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		st := rig.storage(t, &store.Storage{Name: "nvme", Type: proto.StorageLocal, Path: "/nvme/models", Enabled: true, AllNodes: true})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/storages/%d", st.ID), `{"name":"nvme-2"}`),
			store.AuditObject{Kind: store.AuditObjectStorage, ID: fmt.Sprint(st.ID), Name: "nvme-2"}
	}},
	"DELETE /api/v1/storages/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		st := rig.storage(t, &store.Storage{Name: "nvme", Type: proto.StorageLocal, Path: "/nvme/models", Enabled: true, AllNodes: true})
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/storages/%d", st.ID), ""), storageObject(st)
	}},
	"PATCH /api/v1/storages/{id}/node-overrides": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		st := rig.storage(t, &store.Storage{Name: "shared", Type: proto.StorageNFSCache, Enabled: true, AllNodes: true, Export: "nfs:/shared", CacheMaxBytes: 500})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/storages/%d/node-overrides", st.ID), `{"node_uuids":["`+n.UUID+`"],"cache_max_bytes":0}`), storageObject(st)
	}},
	"POST /api/v1/storages/{id}/cache/reconcile": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		n := rig.registeredNode(t)
		st := rig.storage(t, &store.Storage{Name: "shared", Type: proto.StorageNFSCache, Enabled: true, AllNodes: true, Export: "nfs:/shared", CacheMaxBytes: 500})
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/storages/%d/cache/reconcile", st.ID), `{"mode":"trim","node_uuids":["`+n.UUID+`"]}`), storageObject(st)
	}},
	"PATCH /api/v1/storages/settings": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		return rig.request(http.MethodPatch, "/api/v1/storages/settings", `{"reserve_free_bytes":1073741824}`), settingObject(store.SettingStoragePolicy.String())
	}},
	// Models: platform data, named by name.
	"POST /api/v1/models": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/models", `{"source":"huggingface","source_id":"Acme/Model","name":"acme-model","revision":"0123456789abcdef0123456789abcdef01234567","browser_metadata":true}`)
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "acme-model"}
	}},
	"POST /api/v1/models/quick-register": {deps: withoutModelMeta, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/models/quick-register", `{"source":"huggingface","source_id":"Acme/Quick","name":"quick"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "quick"}
	}},
	"PATCH /api/v1/models/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "local", SourceID: "shard-1", Name: "local-model"})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/models/%d", m.ID), `{"source_id":"Acme/Local"}`), modelObject(m)
	}},
	"PATCH /api/v1/models/{id}/inference-config": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodPatch, fmt.Sprintf("/api/v1/models/%d/inference-config", m.ID), `{"operations":[{"type":"openai.chat"}],"input_modalities":["text"]}`), modelObject(m)
	}},
	"DELETE /api/v1/models/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/models/%d", m.ID), ""), modelObject(m)
	}},
	"POST /api/v1/models/batch-delete": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodPost, "/api/v1/models/batch-delete", fmt.Sprintf(`{"ids":[%d]}`, m.ID)), modelObject(m)
	}},
	// Inference templates a user imported: platform data, named by model id.
	"DELETE /api/v1/inference-templates": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		obj := rig.userTemplate(t, "acme/custom", "first")
		return rig.request(http.MethodDelete, "/api/v1/inference-templates?model_id=acme%2Fcustom", ""), obj
	}},
	"DELETE /api/v1/inference-templates/spec": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		obj := rig.userTemplate(t, "acme/custom", "first", "second")
		return rig.request(http.MethodDelete, "/api/v1/inference-templates/spec?model_id=acme%2Fcustom&spec=second", ""), obj
	}},
	// Cloud accounts: platform data, named by name; never the credentials.
	"POST /api/v1/providers": {deps: withTestProviders, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/providers", `{"kind":"api-test-provider","name":"cloud","api_key":"`+auditSentinel+`"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectProvider, ID: createdID(rec), Name: "cloud"}
	}},
	"PUT /api/v1/providers/{id}": {deps: withTestProviders, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.provider(t)
		return rig.request(http.MethodPut, "/api/v1/providers/"+id, `{"name":"cloud-2","api_key":"`+auditSentinel+`"}`), store.AuditObject{Kind: store.AuditObjectProvider, ID: id, Name: "cloud-2"}
	}},
	"DELETE /api/v1/providers/{id}": {deps: withTestProviders, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		id := rig.provider(t)
		return rig.request(http.MethodDelete, "/api/v1/providers/"+id, ""), store.AuditObject{Kind: store.AuditObjectProvider, ID: id, Name: "cloud"}
	}},
	// Benchmark runs: named by name.
	"POST /api/v1/benchmarks": {deps: withBenchmarkGateway, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		node := rig.registeredNode(t)
		dep, err := rig.st.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{Name: "managed", OwnerAccountID: rig.adminID, ModelID: benchmarkChatModel(t, rig.st, "managed").ID, ServedName: "managed-model", State: "active"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rig.st.CreateInstance(&store.Instance{UUID: "managed-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning, APIPort: 31000, GPUIndexes: `[0]`}); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"name":"bench","target_kind":"instance","deployment_id":%d,"load_origin":"server","tokenizer_ref":%q,"dataset":{"kind":"random","input_tokens":8,"output_tokens":4},"mode":"grid","search":{"concurrency":[1],"isl":[8],"osl":[4],"requests_per_point_multiplier":1,"warmup_requests":1}}`, dep.ID, benchmarkArtifactTokenizer(t, rig.deps.Benchmarks.ArtifactDir))
		// The leader's executor runs the run, not the API: it stays pending.
		rec := rig.request(http.MethodPost, "/api/v1/benchmarks", body)
		return rec, store.AuditObject{Kind: store.AuditObjectBenchmark, ID: createdID(rec), Name: "bench"}
	}},
	"POST /api/v1/benchmarks/{id}/cancel": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		run := rig.benchmark(t, "pending")
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/benchmarks/%d/cancel", run.ID), ""), benchmarkObject(run)
	}},
	"DELETE /api/v1/benchmarks/{id}": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		run := rig.benchmark(t, "done")
		return rig.request(http.MethodDelete, fmt.Sprintf("/api/v1/benchmarks/%d", run.ID), ""), benchmarkObject(run)
	}},
	"POST /api/v1/models/local": {deps: withLocalModelAgent, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		if _, err := rig.st.RegisterNode("node-local", store.HashToken("t"), "local"); err != nil {
			t.Fatal(err)
		}
		rec := rig.request(http.MethodPost, "/api/v1/models/local", `{"node_uuid":"node-local","path":"/models/Qwen2","name":"Qwen Two"}`)
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "Qwen Two"}
	}},
	"POST /api/v1/models/{id}/register-path": {deps: withLocalModelAgent, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		if _, err := rig.st.RegisterNode("node-local", store.HashToken("t"), "local"); err != nil {
			t.Fatal(err)
		}
		m := rig.model(t, &store.Model{Source: "local", SourceID: "qwen2", Name: "qwen2"})
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/register-path", m.ID), `{"node_uuid":"node-local","path":"/models/Qwen2"}`), modelObject(m)
	}},
	"POST /api/v1/models/register-url": {deps: withURLModels, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/models/register-url", fmt.Sprintf(`{"source_url":%q,"source_id":"Acme/Url","name":"url-model"}`, urlModelDirectory(t)))
		return rec, store.AuditObject{Kind: store.AuditObjectModel, ID: createdID(rec), Name: "url-model"}
	}},
	"POST /api/v1/models/{id}/download/cancel": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		node, err := rig.st.RegisterNode("node-dl", store.HashToken("t"), "dl")
		if err != nil {
			t.Fatal(err)
		}
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/dl", Revision: "main", Name: "dl"})
		storageID := rig.st.DefaultLocalStorageID()
		if _, err := rig.st.PrepareModelDownload(store.FileRef{ModelID: m.ID, StorageID: storageID, NodeID: node.ID}, "acme/dl"); err != nil {
			t.Fatal(err)
		}
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/download/cancel", m.ID), fmt.Sprintf(`{"storage_id":%d,"node_uuid":%q}`, storageID, node.UUID)), modelObject(m)
	}},
	"POST /api/v1/models/{id}/metadata/refresh": {deps: withModelMeta, do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		m := rig.model(t, &store.Model{Source: "huggingface", SourceID: "acme/model", Revision: "main", Name: "model"})
		return rig.request(http.MethodPost, fmt.Sprintf("/api/v1/models/%d/metadata/refresh", m.ID), `{}`), modelObject(m)
	}},
	// Importing and cloning user templates: one event per template written.
	"POST /api/v1/inference-templates/import": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		rec := rig.request(http.MethodPost, "/api/v1/inference-templates/import", auditTemplateYAML)
		return rec, rig.templateObject(t, "acme/flat")
	}},
	"POST /api/v1/inference-templates/clone": {do: func(t *testing.T, rig *auditRig) (*httptest.ResponseRecorder, store.AuditObject) {
		if err := rig.st.ReconcileInferenceCatalog([]store.InferenceModel{flatAPIFixture("acme/org/model", "balanced")}); err != nil {
			t.Fatal(err)
		}
		rec := rig.request(http.MethodPost, "/api/v1/inference-templates/clone", `{"source_model_id":"acme/org/model","model_id":"me/editable"}`)
		return rec, rig.templateObject(t, "me/editable")
	}},
}
