package api

import (
	"net/http"
	"strings"
	"testing"
)

// A key stated twice in one object is refused with its path, never read as
// its last value (GWKS-596 decision: reject duplicate keys). A request field
// is matched case-insensitively, as decoding matches it, so "tp" and "TP" are
// the same field; the keys of a map are its own and are compared exactly.
func TestDecodeJSONBodyRefusesADuplicateKeyByPath(t *testing.T) {
	for _, tc := range []struct{ name, body, field string }{
		{"top level", `{"name":"a","name":"b"}`, "name"},
		{"top level, another case", `{"name":"a","Name":"b"}`, "Name"},
		{"field without a tag", `{"Untagged":"a","untagged":"b"}`, "untagged"},
		{"in a map value", `{"roles":{"prefill":{"tp":1,"tp":2}}}`, "roles.prefill.tp"},
		{"in an array element", `{"roles":{"decode":{"units":[{"node_uuid":"a"},{"node_uuid":"a","NODE_UUID":"b"}]}}}`, "roles.decode.units[1].NODE_UUID"},
		{"a map key stated twice", `{"roles":{"prefill":{},"prefill":{}}}`, "roles.prefill"},
		{"inside an open object", `{"open":{"a":{"x":1,"x":2}}}`, "open.a.x"},
		{"inside a raw document", `{"raw":{"k":1,"k":1}}`, "raw.k"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _, ok := decodeProbe(t, tc.body, jsonBody{})
			if ok || rec.Code != http.StatusBadRequest {
				t.Fatalf("decode = %v %d %s, want 400", ok, rec.Code, rec.Body)
			}
			answer := answerOf(t, rec)
			if answer.Code != ErrorRequestFieldDuplicate || answer.Params["field"] != tc.field || !strings.Contains(answer.Error, tc.field) {
				t.Fatalf("answer %+v, want %s on %s", answer, ErrorRequestFieldDuplicate, tc.field)
			}
		})
	}
	// A map's keys differ by case and are kept apart; distinct fields pass.
	for _, body := range []string{`{"open":{"A":1,"a":2}}`, `{"roles":{"Prefill":{},"prefill":{}}}`, `{"name":"a","enabled":true}`} {
		if rec, _, ok := decodeProbe(t, body, jsonBody{}); !ok {
			t.Fatalf("%s refused: %s", body, rec.Body)
		}
	}
	// An agent's body is read leniently, duplicates included.
	if rec, _, ok := decodeProbe(t, `{"name":"a","name":"b"}`, jsonBody{FromAgent: true}); !ok {
		t.Fatalf("an agent body was refused: %s", rec.Body)
	}
}
