package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The YAML form of a custom image import is read as strictly as the JSON
// form: a key it does not declare, a key stated twice or a value of the
// wrong type is refused with the code and path the JSON form answers with
// (#289 review). Keys files of older releases state are taken, as in JSON.
func TestImageImportReadsItsYAMLBodyStrictly(t *testing.T) {
	run := newImageImportRun(t, "image_import_yaml_strict")
	post := func(contentType, body string) (int, map[string]any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/images/import", strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer "+run.admin)
		rec := httptest.NewRecorder()
		run.router.ServeHTTP(rec, req)
		var answer map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		return rec.Code, answer
	}
	series := func(versionExtra, seriesExtra string) string {
		return "series:\n  - name: yaml-strict\n    engine: vllm\n    source: custom\n" + seriesExtra +
			"    versions:\n      - engine_version: \"1\"\n        arch: amd64\n        image_ref: example/yaml-strict:1\n        source: custom\n" + versionExtra
	}
	for _, tc := range []struct {
		name, body, code, field string
	}{
		{"unknown top-level key", series("", "") + "surprise: 1\n", ErrorRequestFieldUnknown, "surprise"},
		{"unknown key in a version", series("        tag: x\n", ""), ErrorRequestFieldUnknown, "series[0].versions[0].tag"},
		{"unknown key in a series", series("", "    nam: b\n"), ErrorRequestFieldUnknown, "series[0].nam"},
		{"key stated twice", series("", "    name: again\n"), ErrorRequestFieldDuplicate, "series[0].name"},
		{"wrong type", series("        rolling_tag: maybe\n", ""), ErrorRequestFieldType, "series[0].versions[0].rolling_tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, contentType := range []string{"application/yaml", "text/plain"} {
				status, answer := post(contentType, tc.body)
				params, _ := answer["params"].(map[string]any)
				if status != http.StatusBadRequest || answer["code"] != tc.code || params["field"] != tc.field {
					t.Fatalf("%s: = %d %v, want 400 %s on %s", contentType, status, answer, tc.code, tc.field)
				}
			}
		})
	}
	if status, answer := post("application/yaml", series("        vendors: [nvidia]\n        supported_gpus: [h100]\n        command_mode: manual\n", "    vendors: [nvidia]\n")); status != http.StatusOK {
		t.Fatalf("older YAML keys = %d %v, want them taken and not used", status, answer)
	}
	runtimeImage := "runtime_image:\n  node_uuid: \"\"\n  runtime: nerdctl\n  namespace: default\n  target_namespace: gpuworks\n  ref: example/yaml-runtime:1\n  identity: sha256:1\n"
	if status, answer := post("application/yaml", runtimeImage+strings.ReplaceAll(series("", ""), "yaml-strict", "yaml-runtime")); answer["code"] == ErrorRequestFieldUnknown {
		t.Fatalf("a runtime image selection's keys = %d %v, want them declared in YAML too", status, answer)
	}
}
