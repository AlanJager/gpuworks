package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/modelmeta"
)

// POST /models for an identity a model already holds refuses with 409 and
// names that model; the model keeps its name and metadata (GWKS-559).
func TestRegisteringAModelTwiceNamesTheExistingOneAndKeepsIt(t *testing.T) {
	var fetches atomic.Int32
	rig := newTokenRig(t, func(d *Deps) {
		d.FetchModelMeta = func(context.Context, string, string, string, string, []string) (*modelmeta.Meta, error) {
			fetches.Add(1)
			return &modelmeta.Meta{ResolvedRevision: "0123456789abcdef0123456789abcdef01234567"}, nil
		}
	})
	t.Cleanup(func() { _ = rig.st.Close() })

	first := rig.do(rig.session, http.MethodPost, "/api/v1/models", `{"source":"huggingface","source_id":"Org/Dup","revision":"main","name":"first-name"}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("first registration = %d %s", first.Code, first.Body)
	}
	var created struct {
		ID   uint   `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil || created.ID == 0 || created.Name != "first-name" {
		t.Fatalf("created = %+v (%v)", created, err)
	}
	want := fmt.Sprintf(`{"code":"MODEL_ALREADY_REGISTERED","error":"this model is already registered; open the existing model instead","params":{"id":%d,"name":"first-name"}}`, created.ID)

	// The same identity, whatever the case of the repository id, with a
	// revision asked for: refused before any remote metadata read.
	before := fetches.Load()
	again := rig.do(rig.session, http.MethodPost, "/api/v1/models", `{"source":"HuggingFace","source_id":"org/dup","revision":"main","name":"second-name"}`)
	if again.Code != http.StatusConflict || strings.TrimSpace(again.Body.String()) != want {
		t.Fatalf("second registration = %d %s\nwant %s", again.Code, again.Body, want)
	}
	if fetches.Load() != before {
		t.Fatal("a registration refused for its identity still read remote metadata")
	}

	// No revision asked for: the commit the site pins decides the identity,
	// and the insert refuses it.
	pinned := rig.do(rig.session, http.MethodPost, "/api/v1/models", `{"source":"huggingface","source_id":"org/dup","name":"pinned-name"}`)
	if pinned.Code != http.StatusCreated {
		t.Fatalf("pinned registration = %d %s", pinned.Code, pinned.Body)
	}
	var pinnedModel struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(pinned.Body.Bytes(), &pinnedModel); err != nil || pinnedModel.ID == created.ID {
		t.Fatalf("pinned = %+v (%v), want a model of its own", pinnedModel, err)
	}
	repinned := rig.do(rig.session, http.MethodPost, "/api/v1/models", `{"source":"huggingface","source_id":"org/dup","name":"overwrite"}`)
	wantPinned := fmt.Sprintf(`{"code":"MODEL_ALREADY_REGISTERED","error":"this model is already registered; open the existing model instead","params":{"id":%d,"name":"pinned-name"}}`, pinnedModel.ID)
	if repinned.Code != http.StatusConflict || strings.TrimSpace(repinned.Body.String()) != wantPinned {
		t.Fatalf("re-registration of the pinned revision = %d %s\nwant %s", repinned.Code, repinned.Body, wantPinned)
	}

	for id, name := range map[uint]string{created.ID: "first-name", pinnedModel.ID: "pinned-name"} {
		model, err := rig.st.GetModel(id)
		if err != nil || model.Name != name {
			t.Fatalf("model %d = %+v (%v), want its name %q kept", id, model, err, name)
		}
	}
	models, err := rig.st.ListModels()
	if err != nil || len(models) != 2 {
		t.Fatalf("models = %d (%v), want 2", len(models), err)
	}
	if got := rig.do("", http.MethodPost, "/api/v1/models", `{"source":"huggingface","source_id":"org/dup","revision":"main"}`); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d", got.Code)
	}
}
