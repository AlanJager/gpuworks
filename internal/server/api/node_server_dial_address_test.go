package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// An administrator changes where the server dials a server_dial node: a bare
// host takes the agent's listen port, a host:port is kept as a port mapping,
// and the server redials the node at once. Members cannot, an agent_dial node
// has no such address, and a missing or unusable address changes nothing.
func TestPutNodeServerDialAddress(t *testing.T) {
	st, signer, admin := monitorTestToken(t)
	member, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "member", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	dialed, _, err := st.CreateNodePending("dialed", "server_dial")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeServerDialListen(dialed.UUID, "0.0.0.0:19090"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeServerDialAddress(dialed.UUID, "10.0.0.5:19090"); err != nil {
		t.Fatal(err)
	}
	dialing, _, err := st.CreateNodePending("dialing", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	var redialed []string
	router := Router(Deps{Store: st, AuthSigner: signer, NodeSync: nodeSyncCallbacks{redial: func(uuid string) { redialed = append(redialed, uuid) }}})
	put := func(token, uuid, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/nodes/"+uuid+"/server-dial-address", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	stored := func() string {
		t.Helper()
		n, err := st.NodeByUUID(dialed.UUID)
		if err != nil {
			t.Fatal(err)
		}
		return n.ServerDialAddress
	}
	code := func(rec *httptest.ResponseRecorder) string {
		t.Helper()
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
		{"anonymous", "", dialed.UUID, `{"host_address":"10.0.0.6"}`, http.StatusUnauthorized, ""},
		{"member", member, dialed.UUID, `{"host_address":"10.0.0.6"}`, http.StatusForbidden, ""},
		{"missing node", admin, "no-such-node", `{"host_address":"10.0.0.6"}`, http.StatusNotFound, ""},
		{"agent dials", admin, dialing.UUID, `{"host_address":"10.0.0.6"}`, http.StatusConflict, ErrorServerDialAddressNotApplicable},
		{"empty", admin, dialed.UUID, `{"host_address":"  "}`, http.StatusBadRequest, ErrorHostAddressRequired},
		{"absent", admin, dialed.UUID, `{}`, http.StatusBadRequest, ErrorHostAddressRequired},
		{"invalid", admin, dialed.UUID, `{"host_address":"10.0.0.6:99999"}`, http.StatusBadRequest, ErrorHostAddressInvalid},
		{"not json", admin, dialed.UUID, `host`, http.StatusBadRequest, ""},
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
	if got := stored(); got != "10.0.0.5:19090" {
		t.Fatalf("rejected requests changed the address to %q", got)
	}
	if len(redialed) != 0 {
		t.Fatalf("rejected requests redialed %v", redialed)
	}

	for _, tc := range []struct{ host, want string }{
		{" 10.0.0.6 ", "10.0.0.6:19090"},
		{"203.0.113.7:40123", "203.0.113.7:40123"},
		{"gpu-7.example.com", "gpu-7.example.com:19090"},
	} {
		rec := put(admin, dialed.UUID, `{"host_address":"`+tc.host+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("host %q: status = %d: %s", tc.host, rec.Code, rec.Body.String())
		}
		var wire map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
			t.Fatal(err)
		}
		if wire["server_dial_address"] != tc.want || wire["server_dial_address_editable"] != true {
			t.Fatalf("host %q: response address = %v editable = %v, want %q", tc.host, wire["server_dial_address"], wire["server_dial_address_editable"], tc.want)
		}
		if _, leaked := wire["token"]; leaked {
			t.Fatalf("response carries the node token: %s", rec.Body.String())
		}
		if got := stored(); got != tc.want {
			t.Fatalf("host %q: stored = %q, want %q", tc.host, got, tc.want)
		}
	}
	if len(redialed) != 3 || redialed[0] != dialed.UUID {
		t.Fatalf("redialed = %v, want the node after each save", redialed)
	}
}

// Only a node the server dials offers its address for editing.
func TestNodeDTOServerDialAddressEditable(t *testing.T) {
	st, _, _ := monitorTestToken(t)
	dialed, _, err := st.CreateNodePending("dialed-dto", "server_dial")
	if err != nil {
		t.Fatal(err)
	}
	dialing, _, err := st.CreateNodePending("dialing-dto", "agent_dial")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		uuid string
		want bool
	}{{dialed.UUID, true}, {dialing.UUID, false}} {
		n, err := st.NodeByUUID(tc.uuid)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(toNodeDTO(n))
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		if got, present := wire["server_dial_address_editable"]; (got == true) != tc.want || present != tc.want {
			t.Fatalf("%s: server_dial_address_editable = %v (present %v), want %v", n.ConnectMode, got, present, tc.want)
		}
	}
}
