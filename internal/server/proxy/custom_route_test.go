package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// bianqueSnapshot is the catalog selection snapshot of a callable spec that
// declares the bianque service's own interface and no operation.
const bianqueSnapshot = `{"api":{"health_probe":"responds","operations":[],"routes":[` +
	`{"name":"inference","path":"/api/v4/bianque-inference"},` +
	`{"name":"inference_v1","path":"/v1/bianque-inference","upstream":"/api/v4/bianque-inference"},` +
	`{"name":"threshold","path":"/api/v4/bianque-threshold","methods":["GET","POST"]},` +
	`{"name":"files","path":"/files/*","upstream":"/data/*","methods":["GET"]}]}}`

// recordingUpstream remembers every request it gets and answers with a body
// that names a model of its own, as a service whose protocol uses the field
// for something else would.
func recordingUpstream(mu *sync.Mutex, seen *[]seenRequest) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*seen = append(*seen, seenRequest{r.Method, r.RequestURI, string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"TimeRCD","score":0.93}`)
	})
}

func callGateway(p *Proxy, apiKey, method, target, body string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range header {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	p.Handler()(rec, req)
	return rec
}

// A request on a declared route reaches the route's engine path with its
// body as the client sent it (fields named model, priority and
// kv_transfer_params included), its reply comes back as the engine sent it,
// and it is traffic: accounted and recorded, its lease given back.
func TestDeclaredRouteIsForwardedOpaqueOnBothAddresses(t *testing.T) {
	var mu sync.Mutex
	var seen []seenRequest
	p, acct, apiKey, depID, closeUpstream := newAccountingProxyFor(t, recordingUpstream(&mu, &seen),
		&store.Deployment{Engine: "callable", CatalogSelectionSnapshot: bianqueSnapshot})
	defer closeUpstream()
	var records []uxrecord.Request
	var recordsMu sync.Mutex
	p.SetRequestSink(func(r uxrecord.Request) { recordsMu.Lock(); records = append(records, r); recordsMu.Unlock() })

	body := `{"model":"xihe","model_name":"TimeRCD","priority":5,"kv_transfer_params":{"keep":true},"data":[1,2]}`
	rec := callGateway(p, apiKey, http.MethodPost, "/serve/omni/api/v4/bianque-inference?debug=1", body, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"model":"TimeRCD","score":0.93}` {
		t.Fatalf("own address = %d %s", rec.Code, rec.Body)
	}
	rec = callGateway(p, apiKey, http.MethodPost, "/v1/bianque-inference", body, map[string]string{"X-GPUWorks-Model": "omni"})
	if rec.Code != http.StatusOK || rec.Body.String() != `{"model":"TimeRCD","score":0.93}` {
		t.Fatalf("/v1 address = %d %s", rec.Code, rec.Body)
	}
	rec = callGateway(p, apiKey, http.MethodGet, "/serve/omni/files/2026/a%2Fb.csv", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("prefix route = %d %s", rec.Code, rec.Body)
	}
	want := []seenRequest{
		{http.MethodPost, "/api/v4/bianque-inference?debug=1", body},
		{http.MethodPost, "/api/v4/bianque-inference", body},
		{http.MethodGet, "/data/2026/a%2Fb.csv", ""},
	}
	mu.Lock()
	got := append([]seenRequest(nil), seen...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("upstream saw %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d reached the engine as %+v, want %+v", i, got[i], want[i])
		}
	}

	acct.mu.Lock()
	var ok2xx uint64
	if counters := acct.counters[depID]; counters != nil {
		ok2xx = counters.classTotals[class2xx]
	}
	acct.mu.Unlock()
	if ok2xx != 3 {
		t.Errorf("the route's requests were accounted as %d 2xx, want 3", ok2xx)
	}
	recordsMu.Lock()
	paths := make([]string, 0, len(records))
	for _, r := range records {
		paths = append(paths, r.Path)
	}
	recordsMu.Unlock()
	if strings.Join(paths, " ") != "/api/v4/bianque-inference /v1/bianque-inference /files/2026/a/b.csv" {
		t.Errorf("records name paths %q", paths)
	}
	if n := p.balancer.inflight("omni-instance"); n != 0 {
		t.Errorf("the replica's lease was not given back: inflight %d", n)
	}
}

// The deployment's own address exposes only what the deployment declares
// besides /v1: an undeclared path and an undeclared method are refused
// without reaching the engine, and a path that names no deployment, or
// none at all, says so.
func TestOwnAddressRefusesWhatTheDeploymentDoesNotExpose(t *testing.T) {
	var mu sync.Mutex
	var seen []seenRequest
	p, _, apiKey, _, closeUpstream := newAccountingProxyFor(t, recordingUpstream(&mu, &seen),
		&store.Deployment{Engine: "callable", CatalogSelectionSnapshot: bianqueSnapshot})
	defer closeUpstream()

	for _, c := range []struct {
		method, target string
		status         int
		code, allow    string
	}{
		{http.MethodPost, "/serve/omni/collective_rpc", http.StatusNotFound, ErrorModelRouteNotExposed, ""},
		{http.MethodPost, "/serve/omni/api/v4", http.StatusNotFound, ErrorModelRouteNotExposed, ""},
		{http.MethodDelete, "/serve/omni/api/v4/bianque-inference", http.StatusMethodNotAllowed, ErrorMethodNotAllowed, "POST"},
		{http.MethodPost, "/serve/omni/files/a", http.StatusMethodNotAllowed, ErrorMethodNotAllowed, "GET"},
		{http.MethodPost, "/serve/nobody/api/v4/bianque-inference", http.StatusNotFound, ErrorModelNotFound, ""},
		{http.MethodPost, "/serve/omni", http.StatusNotFound, ErrorRouteNotFound, ""},
		{http.MethodPost, "/serve/", http.StatusNotFound, ErrorRouteNotFound, ""},
	} {
		rec := callGateway(p, apiKey, c.method, c.target, `{"x":1}`, nil)
		var answer struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		if rec.Code != c.status || answer.Error.Code != c.code || rec.Header().Get("Allow") != c.allow {
			t.Errorf("%s %s = %d %s (Allow %q), want %d %s (Allow %q)", c.method, c.target, rec.Code, rec.Body, rec.Header().Get("Allow"), c.status, c.code, c.allow)
		}
	}
	// A route takes every method it declares.
	if rec := callGateway(p, apiKey, http.MethodGet, "/serve/omni/api/v4/bianque-threshold", "", nil); rec.Code != http.StatusOK {
		t.Errorf("GET on a GET+POST route = %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0].requestURI != "/api/v4/bianque-threshold" {
		t.Errorf("refused requests reached the engine: %+v", seen)
	}
	if n := p.balancer.inflight("omni-instance"); n != 0 {
		t.Errorf("a refusal kept the replica's lease: inflight %d", n)
	}
}

// Under its own address a deployment of a registered engine serves /v1 as
// on the shared address, with the model taken from the path: the request
// needs no model in its body and keeps the gateway's own handling.
func TestOwnAddressServesV1WithTheModelFromThePath(t *testing.T) {
	var mu sync.Mutex
	var seen []seenRequest
	p, _, apiKey, _, closeUpstream := newAccountingProxy(t, tokenizeUpstream(&mu, &seen))
	defer closeUpstream()

	rec := callGateway(p, apiKey, http.MethodPost, "/serve/omni/v1/chat/completions", `{"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("chat on the own address = %d %s", rec.Code, rec.Body)
	}
	rec = callGateway(p, apiKey, http.MethodPost, "/serve/omni/v1/tokenize", `{"prompt":"Hello world"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tokenize on the own address = %d %s", rec.Code, rec.Body)
	}
	// Outside /v1 a deployment without routes exposes nothing.
	rec = callGateway(p, apiKey, http.MethodPost, "/serve/omni/tokenize", `{"prompt":"x"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("an undeclared engine path = %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0].requestURI != "/v1/chat/completions" || seen[1].requestURI != "/tokenize" {
		t.Errorf("engine saw %+v", seen)
	}
}

// A callable engine's /v1 path that is none of the platform's speaks the
// engine's own protocol: a body field named priority or kv_transfer_params
// is the client's data there and reaches the engine unchanged. On a
// registered engine the gateway still owns them.
func TestCallableOwnProtocolKeepsFieldsTheGatewayOwnsElsewhere(t *testing.T) {
	body := `{"model":"omni","priority":5,"kv_transfer_params":{"keep":true}}`
	for _, c := range []struct {
		engine string
		want   string
	}{
		{"callable", body},
		{"vllm", `{"model":"omni","priority":0,"kv_transfer_params":null}`},
	} {
		t.Run(c.engine, func(t *testing.T) {
			var mu sync.Mutex
			var seen []seenRequest
			p, _, apiKey, _, closeUpstream := newAccountingProxyFor(t, recordingUpstream(&mu, &seen), &store.Deployment{Engine: c.engine})
			defer closeUpstream()
			rec := callGateway(p, apiKey, http.MethodPost, "/v1/tickets", body, nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("= %d %s", rec.Code, rec.Body)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 1 || seen[0].body != c.want {
				t.Errorf("engine got %+v, want body %s", seen, c.want)
			}
		})
	}
}

// A rebuild takes a deployment's compiled routes from the previous snapshot
// while its row carries the same catalog selection snapshot, and compiles
// them anew once the snapshot changes (an updated deployment).
func TestRebuildReusesTheRoutesOfAnUnchangedSnapshot(t *testing.T) {
	sentinel := inferenceapi.CompileRoutes([]inferenceapi.Route{{Name: "sentinel", Path: "/sentinel", Upstream: "/sentinel", Methods: []string{"POST"}}})
	previous := &routeSnapshot{byID: map[uint]*routeDeployment{7: {dep: &store.Deployment{ID: 7, CatalogSelectionSnapshot: bianqueSnapshot}, routes: sentinel}}}

	same := &store.Deployment{ID: 7, CatalogSelectionSnapshot: strings.Clone(bianqueSnapshot)}
	if _, ok := previous.routesFor(same).Match("/sentinel", "/sentinel"); !ok {
		t.Error("an unchanged snapshot was compiled again")
	}
	changed := &store.Deployment{ID: 7, CatalogSelectionSnapshot: `{"api":{"operations":[],"routes":[{"name":"score","path":"/score"}]}}`}
	routes := previous.routesFor(changed)
	if _, ok := routes.Match("/score", "/score"); !ok {
		t.Error("a changed snapshot's route is missing")
	}
	if _, ok := routes.Match("/sentinel", "/sentinel"); ok {
		t.Error("a changed snapshot kept the previous routes")
	}
	var none *routeSnapshot
	if _, ok := none.routesFor(same).Match("/api/v4/bianque-inference", "/api/v4/bianque-inference"); !ok {
		t.Error("the first build did not compile the routes")
	}
}
