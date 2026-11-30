package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/provider"
)

// GET /providers with a state names the entries connected on their own that
// the state keeps (the platforms page's rows beside the accounts), as the
// entry lists filter them; an account's state keeps none, and without a
// state the field is absent, every entry being a row.
func TestProviderListNamesTheStandaloneEntriesItsStateKeeps(t *testing.T) {
	n := attentionFixture(t)
	standalone := func(path string) string {
		t.Helper()
		var body map[string]json.RawMessage
		if err := json.Unmarshal(n.memberGet(path), &body); err != nil {
			t.Fatal(err)
		}
		return string(body["standalone_entries"])
	}
	for path, want := range map[string]string{
		"/api/v1/providers":                       "",
		"/api/v1/providers?state=invalid":         "[]",
		"/api/v1/providers?state=stalled":         `["slurm-stalled"]`,
		"/api/v1/providers?state=pending":         "[" + `"` + n.kubeUUID("kube-new") + `"` + "]",
		"/api/v1/providers?state=invalid,stalled": `["slurm-stalled"]`,
	} {
		if got := standalone(path); got != want {
			t.Errorf("GET %s standalone_entries = %s, want %s", path, got, want)
		}
	}
	// The entry lists' own filter agrees: the standalone ones among them.
	var kube, slurm struct {
		Items []struct {
			UUID   string          `json:"uuid"`
			Source json.RawMessage `json:"source"`
		} `json:"items"`
	}
	for path, out := range map[string]any{"/api/v1/kube/clusters?state=stalled": &kube, "/api/v1/slurm/clusters?state=stalled": &slurm} {
		if err := json.Unmarshal(n.memberGet(path), out); err != nil {
			t.Fatal(err)
		}
	}
	var own []string
	for _, entry := range append(kube.Items, slurm.Items...) {
		if len(entry.Source) == 0 {
			own = append(own, `"`+entry.UUID+`"`)
		}
	}
	if got, want := "["+strings.Join(own, ",")+"]", standalone("/api/v1/providers?state=stalled"); got != want {
		t.Fatalf("entry lists keep %s, /providers names %s", got, want)
	}
}

// The platforms page offers the states the list's filter takes, from the
// server: an account's own, then a cluster entry's.
func TestProviderKindsSendTheListStates(t *testing.T) {
	h := apiHandlers{d: Deps{Providers: provider.NewService(nil, nil)}}
	rec := httptest.NewRecorder()
	h.providerKinds(rec, httptest.NewRequest(http.MethodGet, "/api/v1/providers/kinds", nil))
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if got, want := string(body["states"]), `["valid","invalid","active","pending","stalled","revoked"]`; got != want {
		t.Fatalf("states = %s, want %s", got, want)
	}
}

// kubeUUID is the UUID the store gave the Kubernetes entry named name.
func (n *networkAPI) kubeUUID(name string) string {
	n.t.Helper()
	rows, err := n.store.KubeClusters()
	if err != nil {
		n.t.Fatal(err)
	}
	for _, c := range rows {
		if c.Name == name {
			return c.UUID
		}
	}
	n.t.Fatalf("no Kubernetes entry %s", name)
	return ""
}
