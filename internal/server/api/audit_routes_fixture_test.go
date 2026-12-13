package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// The fixtures of the audit route cases: objects the cases write, and the
// dependencies that keep their requests on this machine.

// apiKey creates a key of the administrator and returns its prefix.
func (r *auditRig) apiKey(t *testing.T, name string) string {
	t.Helper()
	full, err := r.st.InTenant(store.DefaultTenantID).CreateAPIKey(name, r.adminID)
	if err != nil {
		t.Fatal(err)
	}
	return auth.PrefixOf(full)
}

// priorityClass creates an administrator's class name.
func (r *auditRig) priorityClass(t *testing.T, name string) {
	t.Helper()
	if err := r.st.CreatePriorityClass(testAudit, &store.PriorityClass{Name: name, Value: 50}); err != nil {
		t.Fatal(err)
	}
}

func priorityObject(name string) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectPriorityClass, ID: name, Name: name}
}

func settingObject(key string) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectSetting, ID: key, Name: key}
}

// storeRetention is the data retention service over the store alone: what
// the API's write reaches, without the statistics it applies to.
type storeRetention struct {
	fakeAnalytics
	st *store.Store
}

func (s *storeRetention) SetRetention(a store.Audit, in dto.DataRetention) (dto.DataRetentionView, error) {
	r := store.DefaultDataRetention(72*time.Hour, "UTC")
	r.MetricsHours, r.LogsHours, r.AuditDays = in.MetricsHours, in.LogsHours, in.AuditDays
	if r.AuditDays == 0 {
		r.AuditDays = store.DefaultAuditDays
	}
	return dto.DataRetentionView{Value: in}, s.st.SetDataRetentionAudited(a, r)
}

func withStoreRetention(_ *testing.T, d *Deps) { d.Analytics = &storeRetention{st: d.Store} }

// node registers a node named "gpu-node".
func (r *auditRig) node(t *testing.T) *store.Node {
	t.Helper()
	n, _, err := r.st.CreateNodePending("gpu-node")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// nodeObject is n as its events name it: its display name, or its hostname
// until it has one.
func nodeObject(n *store.Node) store.AuditObject {
	name := n.Name
	if name == "" {
		name = n.Hostname
	}
	return store.AuditObject{Kind: store.AuditObjectNode, ID: n.UUID, Name: name}
}

// createdID is the id of the item a create answered, as text: top-level
// "id", or "item.id".
func createdID(rec *httptest.ResponseRecorder) string {
	var out struct {
		ID   uint `json:"id"`
		Item struct {
			ID uint `json:"id"`
		} `json:"item"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.ID == 0 {
		out.ID = out.Item.ID
	}
	return fmt.Sprint(out.ID)
}

func (r *auditRig) pullCredential(t *testing.T) store.SourceCredentialView {
	c, err := r.st.PutSourceCredential(testAudit, 0, "ghcr.io", "robot", "x")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (r *auditRig) pullProxy(t *testing.T) uint {
	p, err := r.st.CreatePullProxy(testAudit, store.PullProxySpec{HTTPProxy: "http://proxy.example:3128"}, "")
	if err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func (r *auditRig) pullRule(t *testing.T) uint {
	rule, err := r.st.CreatePullSourceRule(testAudit, store.PullSourceRuleSpec{Match: "docker.io", Endpoints: []string{"m.example"}, AllowUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	return rule.ID
}

func (r *auditRig) syncGroup(t *testing.T) uint {
	g, err := r.st.CreateSyncGroup(testAudit, store.SyncGroupSpec{Name: "rack"})
	if err != nil {
		t.Fatal(err)
	}
	return g.ID
}

// createdField is the text field key of the object a create answered.
func createdField(rec *httptest.ResponseRecorder, key string) string {
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	v, _ := out[key].(string)
	return v
}

// kubeCluster creates a cluster entry through the API, with its defaults.
func (r *auditRig) kubeCluster(t *testing.T, body string) *store.KubeCluster {
	rec := r.request(http.MethodPost, "/api/v1/kube/clusters", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	out, err := r.st.KubeClusterByUUID(createdField(rec, "uuid"))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func kubeObject(c *store.KubeCluster) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectKubeCluster, ID: c.UUID, Name: c.Name}
}

// slurmCluster creates a cluster entry through the API, with its defaults.
func (r *auditRig) slurmCluster(t *testing.T) *store.SlurmCluster {
	rec := r.request(http.MethodPost, "/api/v1/slurm/clusters", `{"name":"s1","server_url":"https://gw.example:8800"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	out, err := r.st.SlurmClusterByUUID(createdField(rec, "uuid"))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func slurmObject(c *store.SlurmCluster) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectSlurmCluster, ID: c.UUID, Name: c.Name}
}

// withKubeSource adds a cloud account whose cluster c-gpu has the node
// pools np-1 and np-ppu, as the kube source tests' fake API serves them.
func withKubeSource(t *testing.T, d *Deps) {
	box, err := auth.NewSecretbox("audit-kube-source")
	if err != nil {
		t.Fatal(err)
	}
	fake := &objectAPI{objects: map[string]bool{}}
	drv := &apiClusterDriver{kubeconfig: objectAPIKubeconfig(t, fake)}
	provider.Register(drv)
	svc := provider.NewService(d.Store, box)
	if _, err := svc.Add(context.Background(), testAudit, drv.Name(), "ali", provider.Credentials{APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	d.Providers = svc
}

// aiConfigBody creates a model service named svc whose key is the sentinel.
const aiConfigBody = `{"name":"svc","preset":"custom","base_url":"https://llm.example.com/v1","api_key":"` + auditSentinel + `","model":"m"}`

func withAISecretbox(t *testing.T, d *Deps) {
	box, err := auth.NewSecretbox("audit-ai")
	if err != nil {
		t.Fatal(err)
	}
	d.AISecretbox = box
}

// aiConfig creates a model service through the API and returns its id.
func (r *auditRig) aiConfig(t *testing.T) string {
	rec := r.request(http.MethodPost, "/api/v1/ai/configs", aiConfigBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	return createdID(rec)
}

// image is a custom image version, which may be edited and deleted.
func (r *auditRig) image(t *testing.T) *store.Image {
	img, err := r.st.UpsertImage(&store.Image{Name: "runner", ImageRef: "fixture/runner:v1", Engine: "vllm", Source: "custom", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// imageSeries is the series of rig.image.
func (r *auditRig) imageSeries(t *testing.T) *store.ImageSeries {
	series, err := r.st.GetImageSeries(r.image(t).SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	return series
}

func (r *auditRig) storage(t *testing.T, row *store.Storage) *store.Storage {
	st, err := r.st.CreateStorage(testAudit, row, nil)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func storageObject(st *store.Storage) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectStorage, ID: fmt.Sprint(st.ID), Name: st.Name}
}

// registeredNode is a node whose agent registered.
func (r *auditRig) registeredNode(t *testing.T) *store.Node {
	n, err := r.st.RegisterNode("gpu-registered", store.HashToken("gpu-registered"), "gpu-registered")
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func auditNetworkBody(name string) string {
	return `{"name":"` + name + `","roles":["storage_sync"],"type":"host_ethernet","cidr":"172.25.0.0/24"}`
}

// network creates a network through the API and returns its id.
func (r *auditRig) network(t *testing.T, body string) string {
	rec := r.request(http.MethodPost, "/api/v1/networks", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	return createdID(rec)
}

// attachment attaches network id as att says and returns the attachment's id.
func (r *auditRig) attachment(t *testing.T, id string, att *store.NetworkAttachment) string {
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	att.NetworkID = uint(n)
	if att.HCAs == "" {
		att.HCAs = "[]"
	}
	out, err := r.st.CreateNetworkAttachment(testAudit, att)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(out.ID)
}

func networkObject(id, name string) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectNetwork, ID: id, Name: name}
}

func (r *auditRig) model(t *testing.T, m *store.Model) *store.Model {
	out, err := r.st.UpsertModel(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func modelObject(m *store.Model) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectModel, ID: fmt.Sprint(m.ID), Name: m.Name}
}

// withoutModelMeta answers every model metadata read with nothing, so no
// request leaves the machine.
func withoutModelMeta(_ *testing.T, d *Deps) {
	d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		return nil, errors.New("offline")
	}
}

// gpuNode is a registered node that reported one card, GPU-audit.
func (r *auditRig) gpuNode(t *testing.T) *store.Node {
	n := r.registeredNode(t)
	if err := r.st.UpdateNodeStatus(n.UUID, proto.NodeStatus{
		Sys:  proto.SysInfo{Hostname: n.Hostname, OS: "linux", Arch: "amd64", RuntimeDriver: "docker", GPUVendor: "nvidia"},
		GPUs: []proto.GPUInfo{{Index: 0, UUID: "GPU-audit", Name: "NVIDIA L20", Vendor: "nvidia", MemoryTotalBytes: 48 << 30, Healthy: true}},
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

// withAgentAnswer has every node RPC answered with answer.
func withAgentAnswer(answer string) func(*testing.T, *Deps) {
	return func(_ *testing.T, d *Deps) {
		d.CallNode = func(context.Context, string, string, any) (json.RawMessage, error) {
			return json.RawMessage(answer), nil
		}
	}
}

// userTemplate imports a user template model with the named specs and
// returns it as its events name it.
func (r *auditRig) userTemplate(t *testing.T, model string, specs ...string) store.AuditObject {
	batch := flatAPIFixture(model, specs[0])
	for _, spec := range specs[1:] {
		batch.Specs = append(batch.Specs, flatAPIFixture(model, spec).Specs[0])
	}
	if err := r.st.ImportUserInferenceCatalog(testAudit, []store.InferenceModel{batch}, true); err != nil {
		t.Fatal(err)
	}
	var row store.InferenceModel
	if err := r.st.DB().Where("model_id = ?", model).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return store.AuditObject{Kind: store.AuditObjectInferenceTemplate, ID: fmt.Sprint(row.ID), Name: model}
}

// storeTelemetry saves the export setting as the app's service does,
// without an exporter.
type storeTelemetry struct {
	fakeTelemetry
	st *store.Store
}

func (s *storeTelemetry) UpdateExport(a store.Audit, u dto.TelemetryExportUpdate) (dto.TelemetryExport, error) {
	headers := make([]store.TelemetryHeader, 0, len(u.Headers))
	for _, h := range u.Headers {
		if h.Value != nil {
			headers = append(headers, store.TelemetryHeader{Name: h.Name, Value: *h.Value})
		}
	}
	return dto.TelemetryExport{}, s.st.SetTelemetryExportAudited(a, store.TelemetryExport{Enabled: u.Enabled, Endpoint: u.Endpoint, Headers: headers})
}

func withStoreTelemetry(_ *testing.T, d *Deps) { d.Telemetry = &storeTelemetry{st: d.Store} }

// withTestProviders serves the cloud accounts of the api-test-provider
// driver, which accepts any credentials and lists no instances.
func withTestProviders(t *testing.T, d *Deps) {
	provider.Register(apiProviderTestDriver{})
	box, err := auth.NewSecretbox("audit-providers")
	if err != nil {
		t.Fatal(err)
	}
	d.Providers = provider.NewService(d.Store, box)
}

// provider adds a cloud account named cloud and returns its id.
func (r *auditRig) provider(t *testing.T) string {
	p, err := r.deps.Providers.Add(context.Background(), testAudit, "api-test-provider", "cloud", provider.Credentials{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(p.ID)
}

// benchmark is a run in state measured from the server, created as an
// internal write.
func (r *auditRig) benchmark(t *testing.T, state string) *store.BenchmarkRun {
	run, err := r.st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(testAudit, &store.BenchmarkRun{Name: "bench", TargetKind: "external", BaseURL: "http://bench.example", LoadOrigin: "server", State: state}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func benchmarkObject(run *store.BenchmarkRun) store.AuditObject {
	return store.AuditObject{Kind: store.AuditObjectBenchmark, ID: fmt.Sprint(run.ID), Name: run.Name}
}

// withBenchmarkGateway runs server benchmarks against a gateway that
// refuses every request permanently, so a run ends at once.
func withBenchmarkGateway(t *testing.T, d *Deps) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"refused","type":"invalid_request_error"}}`))
	}))
	t.Cleanup(gateway.Close)
	box, err := auth.NewSecretbox("audit-benchmark")
	if err != nil {
		t.Fatal(err)
	}
	d.AISecretbox = box
	d.Outside = OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}
	d.Server = StaticServerSettings{Loopback: gateway.URL}
	// A server-origin run takes only a tokenizer the server keeps.
	d.Benchmarks.ArtifactDir = benchmarkArtifactDir(t)
}

// withAgentUpgrades runs the agent upgrade service over two online nodes on
// an old build, with the target build's binary at hand.
func withAgentUpgrades(t *testing.T, d *Deps) {
	tr := &upgradeAPITransport{connections: map[string]agentupgrade.Connection{}}
	for _, uuid := range []string{"upgrade-a", "upgrade-b"} {
		if _, err := d.Store.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := d.Store.SetNodeAgentInfo(uuid, "old-build", ""); err != nil {
			t.Fatal(err)
		}
		if err := d.Store.UpdateNodeStatus(uuid, proto.NodeStatus{Sys: proto.SysInfo{OS: "linux", Arch: "amd64"}}); err != nil {
			t.Fatal(err)
		}
		tr.connections[uuid] = agentupgrade.Connection{SessionID: "old-" + uuid, Version: "old-build", Caps: []string{proto.CapUpgradePush}, Ready: true}
	}
	svc, err := agentupgrade.New(d.Store, agentupgrade.Config{TargetVersion: "target-build", ArtifactDir: t.TempDir(), Transport: tr, Gateway: upgradeAPIGateway{},
		BinaryAvailable: func(name string) bool { return name == "gpuworks-agent-linux-amd64" },
		ReadBinary:      func(string) ([]byte, error) { return []byte("verified-build-fixture"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	d.AgentUpgrades = AgentUpgradeHooks{Service: upgradeAPITestAdapter{service: svc}}
}

// agentUpgradeRequest previews an upgrade of every node and returns the
// request that starts it.
func (r *auditRig) agentUpgradeRequest(t *testing.T) string {
	rec := r.request(http.MethodPost, "/api/v1/agent-upgrades/preview", `{"scope":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body)
	}
	var p dto.AgentUpgradePreview
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(dto.AgentUpgradeCreateRequest{NodeUUIDs: p.NodeUUIDs, ExpectedTargetVersion: p.TargetVersion, ExpectedManifestFingerprint: p.ManifestFingerprint, IdempotencyKey: "audit-request"})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// agentUpgrade starts an upgrade batch through the API and returns its id.
func (r *auditRig) agentUpgrade(t *testing.T) string {
	rec := r.request(http.MethodPost, "/api/v1/agent-upgrades", r.agentUpgradeRequest(t))
	if rec.Code/100 != 2 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	return createdID(rec)
}

// withLocalModelAgent answers the agent's inspection of a model directory
// with a complete Qwen2 directory, as the local registration tests do.
func withLocalModelAgent(t *testing.T, d *Deps) {
	report := modelmetadata.Report{Entries: []modelmetadata.Entry{{Path: ".", Format: "transformers"}}, ConfigRaw: `{"model_type":"qwen2","architectures":["Qwen2ForCausalLM"],"torch_dtype":"float16","max_position_embeddings":4096}`, README: "readme", Tasks: []string{"text-generation"}}
	d.CallNode = func(_ context.Context, _, method string, params any) (json.RawMessage, error) {
		if method != proto.RPCModelInspectDir {
			return nil, fmt.Errorf("unexpected rpc %s", method)
		}
		return inspectionAnswer(t, "/models/Qwen2", 99, report), nil
	}
}

// withURLModels lets the server read model directories on this machine.
func withURLModels(_ *testing.T, d *Deps) {
	d.Outside = OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}
}

// withModelMeta answers every metadata read with an architecture.
func withModelMeta(_ *testing.T, d *Deps) {
	d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
		return &modelmeta.Meta{Arch: "Qwen3ForCausalLM", WeightBytes: 4096, ConfigRaw: `{"model_type":"qwen3"}`}, nil
	}
}

const auditTemplateYAML = `models:
- model_id: Acme/Flat
  display_title: Flat
  specs:
  - name: fp8-balanced
    display_name_zh_cn: Ada 及以上 · FP8
    display_name_en: Ada+ · FP8
    scenario: balanced
    engine: vllm
    image: vllm/vllm-openai:latest
    weights:
      quantization: fp8
      sources:
      - huggingface: Acme/Flat-FP8
    gpus: {vendor: nvidia, cc: ">=8.9"}
`

// templateObject is the stored template model as its events name it.
func (r *auditRig) templateObject(t *testing.T, model string) store.AuditObject {
	var row store.InferenceModel
	if err := r.st.DB().Where("model_id = ?", model).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	return store.AuditObject{Kind: store.AuditObjectInferenceTemplate, ID: fmt.Sprint(row.ID), Name: model}
}
