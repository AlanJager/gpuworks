package store

import (
	"errors"
	"testing"
)

// RegisterModel creates a model for a new identity and refuses one a model
// already holds, naming it and leaving it as it was; UpsertModel, which
// template imports and metadata refreshes use, still refreshes it (GWKS-559).
func TestRegisterModelRefusesAnIdentityAModelHolds(t *testing.T) {
	st := newTestStore(t)
	first, err := st.RegisterModel(testAudit, &Model{Source: "huggingface", SourceID: "Org/Model", Revision: "main", Name: "kept", Arch: "Qwen3ForCausalLM"})
	if err != nil || first.ID == 0 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	for _, again := range []*Model{
		{Source: "huggingface", SourceID: "org/model", Revision: "main", Name: "other"},
		{Source: " HuggingFace ", SourceID: " ORG/MODEL ", Revision: " main ", Name: "other"},
	} {
		_, err := st.RegisterModel(testAudit, again)
		var registered *ModelRegisteredError
		if !errors.As(err, &registered) || registered.Model.ID != first.ID || registered.Model.Name != "kept" {
			t.Fatalf("again %+v = %v, want the existing model named", again, err)
		}
	}
	kept, err := st.GetModel(first.ID)
	if err != nil || kept.Name != "kept" || kept.Arch != "Qwen3ForCausalLM" {
		t.Fatalf("existing model = %+v, %v; want it unchanged", kept, err)
	}
	// Another revision or subfolder is another artifact.
	for _, other := range []*Model{
		{Source: "huggingface", SourceID: "org/model", Revision: "v2", Name: "v2"},
		{Source: "huggingface", SourceID: "org/model", Revision: "main", ArtifactSubfolder: "int4", Name: "int4"},
		{Source: "modelscope", SourceID: "org/model", Revision: "main", Name: "ms"},
	} {
		if created, err := st.RegisterModel(testAudit, other); err != nil || created.ID == first.ID {
			t.Fatalf("other %+v = %+v, %v", other, created, err)
		}
	}
	if _, err := st.RegisterModel(testAudit, &Model{Source: "huggingface", SourceID: "org/model", ArtifactSubfolder: "../escape"}); err == nil {
		t.Fatal("an invalid subfolder was registered")
	}
	refreshed, err := st.UpsertModel(&Model{Source: "huggingface", SourceID: "org/model", Revision: "main", Name: "refreshed"})
	if err != nil || refreshed.ID != first.ID || refreshed.Name != "refreshed" {
		t.Fatalf("UpsertModel = %+v, %v; want the metadata refresh it always did", refreshed, err)
	}
}
