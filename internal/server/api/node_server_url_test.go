package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// An administrator records the server address a node's agent dials: the
// console shows it, SSH recovery reinstalls with it and the reinstall command
// names it. Members cannot; a node the server dials and a node enrolled
// without one (Kubernetes, Slurm) keep none; a missing or unusable address
// changes nothing.
func TestPutNodeServerURL(t *testing.T) {
	st, signer, admin := monitorTestToken(t)
	member, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "member", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	dialing, _, err := st.CreateNodePending("dialing", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeServerURL(dialing.UUID, "http://10.0.0.9:8800"); err != nil {
		t.Fatal(err)
	}
	selfEnrolled, _, err := st.CreateNodePending("self-enrolled", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	dialed, _, err := st.CreateNodePending("dialed", "server_dial")
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeNodeRuntime{dialed: map[string]string{dialing.UUID: "http://172.18.30.154:8800"}}
	router := Router(Deps{Store: st, AuthSigner: signer, NodeRuntime: runtime})
	put := func(token, uuid, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/nodes/"+uuid+"/server-url", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	stored := func(uuid string) string {
		t.Helper()
		n, err := st.NodeByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		return n.ServerURL
	}
	code := func(rec *httptest.ResponseRecorder) string {
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body.Code
	}

	for _, tc := range []struct {
		name, token, uuid, body string
		status                  int
		code                    string
	}{
		{"anonymous", "", dialing.UUID, `{"server_url":"http://172.18.30.154:8800"}`, http.StatusUnauthorized, ""},
		{"member", member, dialing.UUID, `{"server_url":"http://172.18.30.154:8800"}`, http.StatusForbidden, ""},
		{"missing node", admin, "no-such-node", `{"server_url":"http://172.18.30.154:8800"}`, http.StatusNotFound, ""},
		{"server dials", admin, dialed.UUID, `{"server_url":"http://172.18.30.154:8800"}`, http.StatusConflict, ErrorServerURLNotApplicable},
		{"self enrolled", admin, selfEnrolled.UUID, `{"server_url":"http://172.18.30.154:8800"}`, http.StatusConflict, ErrorServerURLNotApplicable},
		{"empty", admin, dialing.UUID, `{"server_url":" "}`, http.StatusBadRequest, ErrorServerURLRequired},
		{"no scheme", admin, dialing.UUID, `{"server_url":"172.18.30.154:8800"}`, http.StatusBadRequest, ErrorServerURLInvalid},
		{"credentials", admin, dialing.UUID, `{"server_url":"http://u:p@172.18.30.154:8800"}`, http.StatusBadRequest, ErrorServerURLInvalid},
		{"query", admin, dialing.UUID, `{"server_url":"http://172.18.30.154:8800/?token=x"}`, http.StatusBadRequest, ErrorServerURLInvalid},
		{"not json", admin, dialing.UUID, `url`, http.StatusBadRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := put(tc.token, tc.uuid, tc.body)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.code != "" && code(rec) != tc.code {
				t.Fatalf("code = %q, want %q: %s", code(rec), tc.code, rec.Body.String())
			}
		})
	}
	if got := stored(dialing.UUID); got != "http://10.0.0.9:8800" {
		t.Fatalf("rejected requests changed server_url to %q", got)
	}
	for _, n := range []string{selfEnrolled.UUID, dialed.UUID} {
		if got := stored(n); got != "" {
			t.Fatalf("node %s gained server_url %q", n, got)
		}
	}

	rec := put(admin, dialing.UUID, `{"server_url":" http://172.18.30.154:8800/ "}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("adopt: status = %d: %s", rec.Code, rec.Body.String())
	}
	var wire map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if wire["server_url"] != "http://172.18.30.154:8800" || wire["server_url_editable"] != true {
		t.Fatalf("adopt response = %s", rec.Body.String())
	}
	if _, ok := wire["agent_server_url"]; ok {
		t.Fatalf("adopted address still offered for adoption: %s", rec.Body.String())
	}
	if _, leaked := wire["token"]; leaked {
		t.Fatalf("response carries the node token: %s", rec.Body.String())
	}
	if got := stored(dialing.UUID); got != "http://172.18.30.154:8800" {
		t.Fatalf("stored = %q", got)
	}
}

// The node detail offers the address the agent dials right now only when it
// differs from the recorded one and the node keeps one; it never records it.
func TestNodeDetailOffersTheAgentServerURL(t *testing.T) {
	st, signer, admin := monitorTestToken(t)
	dialing, _, err := st.CreateNodePending("dialing-detail", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeServerURL(dialing.UUID, "http://10.0.0.9:8800"); err != nil {
		t.Fatal(err)
	}
	selfEnrolled, _, err := st.CreateNodePending("self-enrolled-detail", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeNodeRuntime{dialed: map[string]string{}}
	router := Router(Deps{Store: st, AuthSigner: signer, NodeRuntime: runtime})
	detail := func(uuid string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/"+uuid, nil)
		req.Header.Set("Authorization", "Bearer "+admin)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
		}
		var wire map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
			t.Fatal(err)
		}
		return wire
	}
	set := func(uuid, dialed string) {
		runtime.mu.Lock()
		runtime.dialed[uuid] = dialed
		runtime.mu.Unlock()
	}

	for _, tc := range []struct{ dialed, want string }{
		{"", ""},                     // offline, or an older agent
		{"http://10.0.0.9:8800", ""}, // the recorded address
		{"http://172.18.30.154:8800", "http://172.18.30.154:8800"},
	} {
		set(dialing.UUID, tc.dialed)
		wire := detail(dialing.UUID)
		got, _ := wire["agent_server_url"].(string)
		if got != tc.want || wire["server_url_editable"] != true {
			t.Fatalf("dialed %q: agent_server_url = %q editable = %v, want %q", tc.dialed, got, wire["server_url_editable"], tc.want)
		}
		if wire["server_url"] != "http://10.0.0.9:8800" {
			t.Fatalf("detail recorded the report: %v", wire["server_url"])
		}
	}
	set(selfEnrolled.UUID, "http://172.18.30.154:8800")
	wire := detail(selfEnrolled.UUID)
	if _, ok := wire["agent_server_url"]; ok {
		t.Fatalf("self-enrolled node offered an address: %v", wire)
	}
	if _, ok := wire["server_url_editable"]; ok {
		t.Fatalf("self-enrolled node is editable: %v", wire)
	}
}
