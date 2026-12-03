package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// wireJSON decodes a response body for an exact comparison with a literal.
func wireJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("response is not JSON: %v: %s", err, raw)
	}
	return v
}

// The value a load script once sent (GWKS-706) and every other body that is
// not one JSON value are refused before anything is stored, so no member's
// readiness or settings list can be broken through this route.
func TestPutSettingRefusesABodyThatIsNotOneJSONValue(t *testing.T) {
	st, router, admin, viewer := settingsFencingRouter(t)
	const key = "test.ee.cluster.roll"
	for name, body := range map[string]string{
		"bare text":     "a2-roll-1733270495000",
		"empty":         "",
		"whitespace":    " \n",
		"truncated":     `{"a":`,
		"two values":    `{"a":1} {"b":2}`,
		"single quotes": `'text'`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, body, admin)
			want := wireJSON(t, []byte(`{"code":"SETTING_JSON_INVALID","error":"setting \"test.ee.cluster.roll\" is not valid JSON","params":{"setting":"test.ee.cluster.roll"}}`))
			if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(wireJSON(t, rec.Body.Bytes()), want) {
				t.Fatalf("PUT %q = %d %s, want 400 SETTING_JSON_INVALID naming the setting", body, rec.Code, rec.Body)
			}
			if stored, err := st.LookupSetting(key); err != nil || stored != "" {
				t.Fatalf("refused body stored %q (%v)", stored, err)
			}
		})
	}
	// Authorization still comes first, and the route itself is unchanged.
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, "not-json", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous PUT = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, "not-json", viewer); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer PUT = %d %s, want 403", rec.Code, rec.Body)
	}
	if rec := settingsFencingRequest(t, router, http.MethodPost, "/api/v1/settings/"+key, `true`, admin); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d %s, want 405", rec.Code, rec.Body)
	}
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key+"/extra", `true`, admin); rec.Code != http.StatusNotFound {
		t.Fatalf("PUT below a key = %d %s, want 404", rec.Code, rec.Body)
	}
	// A valid value is stored compacted: a reader comparing the stored text
	// sees the value, not the client's whitespace.
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+key, " {\"run\": 1}\n", admin); rec.Code != http.StatusOK {
		t.Fatalf("valid PUT = %d %s", rec.Code, rec.Body)
	}
	if stored := st.GetSetting(key); stored != `{"run":1}` {
		t.Fatalf("stored %q, want the compacted value", stored)
	}
}

// A key the server reads holds the type its reader decodes; the write is
// checked by that same decoder, so a value the reader would discard is
// refused instead of stored.
func TestPutSettingChecksTheTypeOfKeysTheServerReads(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	for _, tc := range []struct {
		key, refused, cause, accepted, stored string
	}{
		{"orphan_cleanup", `"yes"`, "orphan_cleanup must be a JSON boolean", ` false `, `false`},
		{"mcp.enabled", `1`, "the value must be a JSON boolean", "true\n", `true`},
		{"storage_policy", `{"reserve_free_bytes":-1}`, "reserve_free_bytes must be non-negative", `{"reserve_free_bytes":1024}`, `{"reserve_free_bytes":1024}`},
		{"control_plane", `{"name":"no id"}`, "control_plane must have an id", `{"id":"cp-1","name":"site a"}`, `{"id":"cp-1","name":"site a"}`},
		{"usage_report_last_day", `20261201`, "usage_report_last_day must be a JSON string", `"2026-12-01"`, `"2026-12-01"`},
		{"official_catalogs", `[]`, "official_catalogs must be a JSON object: json: cannot unmarshal array into Go value of type store.OfficialCatalogState", `{"seeded_build":"b1"}`, `{"seeded_build":"b1"}`},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+tc.key, tc.refused, admin)
			want := map[string]any{
				"code":   "SETTING_JSON_INVALID",
				"error":  "setting \"" + tc.key + "\" holds no valid value: " + tc.cause,
				"params": map[string]any{"setting": tc.key},
			}
			if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(wireJSON(t, rec.Body.Bytes()), any(want)) {
				t.Fatalf("PUT %s = %d %s, want 400 %v", tc.refused, rec.Code, rec.Body, want)
			}
			if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+tc.key, tc.accepted, admin); rec.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d %s", tc.accepted, rec.Code, rec.Body)
			}
			if got := st.GetSetting(store.SettingKey(tc.key)); got != tc.stored {
				t.Fatalf("stored %q, want %q", got, tc.stored)
			}
		})
	}
	// The readers agree with what was accepted.
	if !(&apiHandlers{d: Deps{Store: st}}).mcpEnabled() {
		t.Fatal("mcp.enabled stored as true with a trailing newline does not read as on")
	}
	if got := st.StoragePolicy().ReserveFreeBytes; got != 1024 {
		t.Fatalf("storage policy reserve = %d, want 1024", got)
	}
	if got := st.ControlPlaneIdentity(); got != (store.ControlPlaneIdentity{ID: "cp-1", Name: "site a"}) {
		t.Fatalf("control plane identity = %+v", got)
	}
	if day, err := st.UsageReportLastDay(); err != nil || day != "2026-12-01" {
		t.Fatalf("usage report day = %q %v", day, err)
	}
	if state, err := st.OfficialCatalogState(); err != nil || state.SeededBuild != "b1" {
		t.Fatalf("official catalog state = %+v %v", state, err)
	}
}

// The bodies the console sends (ui/src/pages/SettingsPage.tsx and
// settings/DeploymentPolicyCard.tsx, through JSON.stringify) still save.
func TestPutSettingAcceptsTheConsoleBodies(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	for _, tc := range []struct{ key, body string }{
		{"terminal", `{"enabled":true,"idle_timeout_min":15,"grace_sec":6,"max_per_node":4,"max_global":32}`},
		{"terminal", `{"enabled":false,"idle_timeout_min":1440,"grace_sec":120,"max_per_node":64,"max_global":512}`},
		{"deployment", `{"start_timeout_sec":1800}`},
		{"deployment", `{"start_timeout_sec":1800,"foreign_headroom_pct":0,"foreign_headroom_min_bytes":0}`},
		{"orphan_cleanup", `true`},
		{"orphan_cleanup", `false`},
	} {
		rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/"+tc.key, tc.body, admin)
		if rec.Code != http.StatusOK || rec.Body.String() != "{\"status\":\"saved\"}\n" {
			t.Fatalf("console PUT %s %s = %d %s", tc.key, tc.body, rec.Code, rec.Body)
		}
	}
	if got := st.GetSetting(store.SettingOrphanCleanup); got != "false" {
		t.Fatalf("orphan_cleanup stored %q", got)
	}
	if got := st.TerminalSettings(); got.Enabled || got.MaxGlobal != 512 {
		t.Fatalf("terminal policy = %+v", got)
	}
}

// One stored value that cannot be read (from an older build, a restore or a
// direct database edit) is marked in the list; the other settings are listed
// as usual and the member stays ready.
func TestGetSettingsMarksAnUnreadableValueAndListsTheRest(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	for key, value := range map[string]string{
		"test.ee.cluster.roll": "a2-roll-1733270495000",
		"orphan_cleanup":       `"yes"`,
		"operator.note":        `{"text":"kept"}`,
	} {
		if err := st.SetSetting(store.SettingKey(key), value); err != nil {
			t.Fatal(err)
		}
	}
	rec := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/settings", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /settings = %d %s, want 200", rec.Code, rec.Body)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"test.ee.cluster.roll": `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"test.ee.cluster.roll"},"message":"setting \"test.ee.cluster.roll\" is not valid JSON"}}`,
		"orphan_cleanup":       `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"orphan_cleanup"},"message":"setting \"orphan_cleanup\" holds no valid value: orphan_cleanup must be a JSON boolean"}}`,
		"operator.note":        `{"text":"kept"}`,
	} {
		if got := string(body[key]); got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
	}
	if _, ok := body["deployment"]; !ok {
		t.Error("the deployment policy is missing beside an unreadable setting")
	}
	ready := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/readyz", "", "")
	if ready.Code != http.StatusOK || ready.Body.String() != "{\"status\":\"ready\"}\n" {
		t.Fatalf("readyz beside an unreadable setting = %d %s, want 200 ready", ready.Code, ready.Body)
	}
	// Writing a valid value through the same route repairs it.
	if rec := settingsFencingRequest(t, router, http.MethodPut, "/api/v1/settings/test.ee.cluster.roll", `"a2-roll-1733270495000"`, admin); rec.Code != http.StatusOK {
		t.Fatalf("repair PUT = %d %s", rec.Code, rec.Body)
	}
	rec = settingsFencingRequest(t, router, http.MethodGet, "/api/v1/settings", "", admin)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if got := string(body["test.ee.cluster.roll"]); got != `"a2-roll-1733270495000"` {
		t.Fatalf("repaired value = %s", got)
	}
}

// A reader of one unreadable setting fails with the setting's code, not a
// bare server error.
func TestCommunityReposNameAnUnreadableCatalogSetting(t *testing.T) {
	st, router, admin, _ := settingsFencingRouter(t)
	if err := st.SetSetting(store.SettingImageCommunityCatalog, `["not","a","catalog"]`); err != nil {
		t.Fatal(err)
	}
	rec := settingsFencingRequest(t, router, http.MethodGet, "/api/v1/images/community/repos", "", admin)
	body, _ := wireJSON(t, rec.Body.Bytes()).(map[string]any)
	if rec.Code != http.StatusInternalServerError || body["code"] != "SETTING_JSON_INVALID" || !reflect.DeepEqual(body["params"], map[string]any{"setting": "image_community_catalog"}) {
		t.Fatalf("community repos = %d %s, want 500 SETTING_JSON_INVALID naming image_community_catalog", rec.Code, rec.Body)
	}
}
