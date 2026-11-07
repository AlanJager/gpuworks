package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type legacyModelCheckError string

func (e legacyModelCheckError) Error() string   { return string(e) }
func (e legacyModelCheckError) RemoteRPCError() {}

func TestForceRegistrationAcrossManualEntrypoints(t *testing.T) {
	for _, scenario := range []struct {
		name, response string
		err            error
		blocked        bool
	}{
		{"unknown", `{"metadata":{},"check":{"warning":"unknown format"}}`, nil, false},
		{"empty", `{"metadata":{},"check":{"warning":"model directory holds no files"}}`, nil, false},
		{"unfinished", `{"size_bytes":7,"metadata":{},"check":{"warning":"unfinished download: model.part"}}`, nil, false},
		{"multiple entries", `{"metadata":{"entries":[{"path":"first"},{"path":"second"}]}}`, nil, false},
		{"component", `{"metadata":{"component":true}}`, nil, false},
		{"missing weights", `{"metadata":{"entries":[{"path":".","incomplete":true,"missing":["missing.safetensors"]}]}}`, nil, false},
		{"no report", `{}`, nil, false},
		{"invalid response", `{`, nil, false},
		{"old agent", "", legacyModelCheckError("unsupported check"), false},
		{"unknown old failure", "", legacyModelCheckError("unclassified cause"), false},
		{"access denied", `{"metadata":{},"check":{"warning":"missing shard","failure":"config.json: permission denied"}}`, nil, true},
		{"scope", `{"check":{"failure":"outside metadata context"}}`, nil, true},
		{"transport", "", errors.New("node disconnected"), true},
		{"cancelled", "", context.Canceled, true},
	} {
		for _, entrance := range []string{"local", "path", "storage"} {
			t.Run(scenario.name+"/"+entrance, func(t *testing.T) {
				r := newSaveToRig(t)
				checks := 0
				r.h.d.CallNode = func(_ context.Context, _, method string, params any) (json.RawMessage, error) {
					if method == proto.RPCFSList {
						return json.RawMessage(`{"path":"/models/custom","entries":[]}`), nil
					}
					if method != proto.RPCRegisterPath || params.(map[string]any)["force"] != true {
						t.Fatalf("wrong check: %s %v", method, params)
					}
					checks++
					return json.RawMessage(scenario.response), scenario.err
				}
				before, _ := r.st.ListModels()
				if entrance == "storage" {
					got, err := r.h.importOne(context.Background(), r.nfs, r.node, "/mnt/models", dto.StorageImportItem{RelPath: "custom", Force: true})
					if (err != nil) != scenario.blocked {
						t.Fatalf("got=%+v err=%v", got, err)
					}
					if !scenario.blocked && (got.ModelID == 0 || got.RegistrationWarning == "") {
						t.Fatalf("warning lost: %+v", got)
					}
				} else {
					req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"node_uuid":"gpu-a","path":"/models/custom","force":true}`))
					w := httptest.NewRecorder()
					if entrance == "local" {
						r.h.registerLocalModel(w, req)
					} else {
						req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(r.model.ID)}))
						r.h.registerModelPath(w, req)
					}
					if (w.Code >= 400) != scenario.blocked {
						t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
					}
					if !scenario.blocked && !strings.Contains(w.Body.String(), "registration_warning") {
						t.Fatalf("warning lost: %s", w.Body.String())
					}
				}
				if checks != 1 {
					t.Fatalf("force skipped/repeated detection: %d", checks)
				}
				if scenario.blocked {
					after, _ := r.st.ListModels()
					files, _ := r.st.ModelFilesForModel(r.model.ID)
					if len(before) != len(after) || len(files) != 0 {
						t.Fatal("failed registration wrote records")
					}
				}
			})
		}
	}
}

func TestForceRegistrationPreservesExistingMetadataAndIdentity(t *testing.T) {
	r := newSaveToRig(t)
	r.h.d.CallNode = func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
		if method == proto.RPCFSList {
			return json.RawMessage(`{"entries":[]}`), nil
		}
		return json.RawMessage(`{"metadata":{},"check":{"warning":"unknown model"}}`), nil
	}
	old, err := r.st.UpsertModel(&store.Model{Source: "local", SourceID: "custom", Revision: "local", Name: "existing", Meta: `{"model_type":"kept"}`, Arch: "kept", WeightBytes: 123})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		w := httptest.NewRecorder()
		r.h.registerLocalModel(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"node_uuid":"gpu-a","path":"/models/custom","force":true}`)))
		if w.Code != http.StatusCreated {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
	got, _ := r.st.GetModel(old.ID)
	files, _ := r.st.ModelFilesForModel(old.ID)
	if got.Meta != old.Meta || got.Arch != old.Arch || got.WeightBytes != old.WeightBytes || len(files) != 1 {
		t.Fatalf("metadata/identity changed: %+v %+v", got, files)
	}
}

func TestForceRegistrationKeepsBasicDirectoryChecks(t *testing.T) {
	r := newSaveToRig(t)
	r.h.d.CallNode = func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
		if method != proto.RPCFSList {
			t.Fatal("detection after a failed directory check")
		}
		return nil, legacyModelCheckError("directory unavailable")
	}
	if _, _, err := r.h.prepareForcedModelRegistration(context.Background(), r.node.UUID, "/missing", 0); err == nil {
		t.Fatal("missing/unreadable directory accepted")
	}
	if _, err := r.h.importOne(context.Background(), r.nfs, r.node, "/mnt/models", dto.StorageImportItem{RelPath: "../escape", Force: true}); err == nil {
		t.Fatal("storage escape accepted")
	}
}
