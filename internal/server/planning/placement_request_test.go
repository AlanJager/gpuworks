package planning

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

func degreeOf(n int) *int { return &n }

func placementProductError(t *testing.T, err error) (string, map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("err = %v, want a product error", err)
	}
	return product.Code(), product.Params()
}

// A request's number below its minimum is refused by its path, never read
// as unset the way a stored hint is (GWKS-582/589).
func TestRequestPlacementNumbersRefusesByPath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		doc   *placement.Document
		field string
		value int
	}{
		{"tp zero", &placement.Document{TP: degreeOf(0)}, "placement.tp", 0},
		{"tp negative", &placement.Document{TP: degreeOf(-2)}, "placement.tp", -2},
		{"pp zero", &placement.Document{TP: degreeOf(1), PP: degreeOf(0)}, "placement.pp", 0},
		{"negative card", &placement.Document{GPUs: []int{0, -1}}, "placement.gpus[1]", -1},
		{"negative echoed card", &placement.Document{GPUIndexes: []int{-3}}, "placement.gpu_indexes[0]", -3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, params := placementProductError(t, RequestPlacementNumbers(tc.doc))
			if code != messages.ErrorPlacementNumberInvalid || params["field"] != tc.field || params["value"] != tc.value {
				t.Fatalf("code %s params %v, want %s on %s = %d", code, params, messages.ErrorPlacementNumberInvalid, tc.field, tc.value)
			}
			if _, err := ParsePlacement(tc.doc); err == nil {
				t.Fatal("ParsePlacement read the request as if it were valid")
			}
		})
	}
	for _, doc := range []*placement.Document{nil, {}, {TP: degreeOf(1), PP: degreeOf(1), GPUs: []int{0}}} {
		if err := RequestPlacementNumbers(doc); err != nil {
			t.Fatalf("%+v: %v", doc, err)
		}
	}
}

// The typed document reads as the stored text does: the same degrees and
// cards, and only "gpus" is the operator's choice.
func TestParsePlacementReadsTheRequestDocumentAsTheStoredText(t *testing.T) {
	for _, tc := range []struct {
		doc  *placement.Document
		text string
	}{
		{&placement.Document{GPUs: []int{1, 2}, TP: degreeOf(2), PP: degreeOf(1)}, `{"gpus":[1,2],"tp":2,"pp":1}`},
		{&placement.Document{GPUIndexes: []int{3}, TP: degreeOf(1)}, `{"gpu_indexes":[3],"tp":1}`},
		{&placement.Document{Units: []placement.Unit{{NodeUUID: "a", Followers: []placement.Rank{{NodeUUID: "b"}}}}}, `{"units":[{"node_uuid":"a","followers":[{"node_uuid":"b"}]}]}`},
		{&placement.Document{PD: &placement.PD{Mode: " vllm-nixl ", Roles: map[string]placement.Role{"decode": {TP: 1, Units: []placement.Unit{{NodeUUID: " n1 "}}}}}}, `{"pd":{"mode":" vllm-nixl ","roles":{"decode":{"tp":1,"units":[{"node_uuid":" n1 "}]}}}}`},
	} {
		typed, err := ParsePlacement(tc.doc)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := ParsePlacement(tc.text)
		if err != nil {
			t.Fatal(err)
		}
		if typed.TP != stored.TP || typed.PP != stored.PP || typed.OperatorPinned() != stored.OperatorPinned() ||
			len(typed.GPUIndexes) != len(stored.GPUIndexes) || len(typed.Units) != len(stored.Units) || (typed.PD == nil) != (stored.PD == nil) {
			t.Fatalf("%s: typed %+v, stored %+v", tc.text, typed, stored)
		}
		if typed.PD != nil && (typed.PD.Mode != stored.PD.Mode || typed.PD.Roles["decode"].Units[0].NodeUUID != stored.PD.Roles["decode"].Units[0].NodeUUID) {
			t.Fatalf("%s: pd typed %+v, stored %+v", tc.text, typed.PD, stored.PD)
		}
	}
	// Reading a request does not write into it.
	doc := &placement.Document{PD: &placement.PD{Mode: " m ", Roles: map[string]placement.Role{"decode": {Units: []placement.Unit{{NodeUUID: " n "}}}}}}
	if _, err := ParsePlacement(doc); err != nil {
		t.Fatal(err)
	}
	if doc.PD.Mode != " m " || doc.PD.Roles["decode"].Units[0].NodeUUID != " n " {
		t.Fatalf("the request's document was normalized in place: %+v", doc.PD)
	}
}

// The draft reads a stored placement as its document: what readers use,
// with the card list's spelling kept and keys no reader uses left out.
func TestStoredPlacementDocument(t *testing.T) {
	for _, tc := range []struct {
		stored string
		want   *placement.Document
	}{
		{"", nil},
		{"null", nil},
		{`{}`, nil},
		{`{"mode":"manual","node_uuid":"n","tp":2,"gpus":[0,1]}`, &placement.Document{TP: degreeOf(2), GPUs: []int{0, 1}}},
		{`{"gpu_indexes":[3],"tp":"x","pp":0}`, &placement.Document{GPUIndexes: []int{3}}},
		{`{"units":[{"node_uuid":"a"}],"tp":2,"pp":2}`, &placement.Document{TP: degreeOf(2), PP: degreeOf(2), Units: []placement.Unit{{NodeUUID: "a"}}}},
	} {
		got, err := StoredPlacementDocument(tc.stored)
		if err != nil {
			t.Fatalf("%s: %v", tc.stored, err)
		}
		if (got == nil) != (tc.want == nil) {
			t.Fatalf("%s: got %+v, want %+v", tc.stored, got, tc.want)
		}
		if got == nil {
			continue
		}
		if placement.Degree(got.TP) != placement.Degree(tc.want.TP) || placement.Degree(got.PP) != placement.Degree(tc.want.PP) ||
			len(got.GPUs) != len(tc.want.GPUs) || len(got.GPUIndexes) != len(tc.want.GPUIndexes) || len(got.Units) != len(tc.want.Units) {
			t.Fatalf("%s: got %+v, want %+v", tc.stored, got, tc.want)
		}
	}
	if _, err := StoredPlacementDocument(`{"node_labels":{"pool":"a"}}`); err == nil {
		t.Fatal("a stored selector read as a placement")
	}
}
