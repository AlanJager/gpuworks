package deployment

import (
	"bytes"
	"encoding/json"

	"gpuworks.ai/gpuworks/internal/server/placement"
)

// degree is a stated parallel degree for a test's placement document.
func degree(n int) *int { return &n }

// statedTPPP is the degrees a placement document states, 0 for unstated.
func statedTPPP(doc *placement.Document) (int, int) {
	if doc == nil {
		return 0, 0
	}
	return placement.Degree(doc.TP), placement.Degree(doc.PP)
}

// placementOf is a placement written as the JSON object a client sends,
// decoded into the request's document. It panics on a shape the document
// does not take: a test's literal is wrong, not the code under test.
func placementOf(document map[string]any) *placement.Document {
	encoded, err := json.Marshal(document)
	if err != nil {
		panic(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var out placement.Document
	if err := decoder.Decode(&out); err != nil {
		panic(err)
	}
	return &out
}
