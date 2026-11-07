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

type modelCheckResponseError string

func (e modelCheckResponseError) Error() string   { return string(e) }
func (e modelCheckResponseError) RemoteRPCError() {}

func TestForceRegistrationAcrossManualEntrypoints(t *testing.T) {
	for _, scenario := range []struct {
		name, response string
		err            error
		blocked        bool
	}{
		{"unknown", `{"metadata":{}}`, nil, false},
		{"empty", "", modelCheckResponseError("model directory holds no files"), false},
		{"unfinished", "", modelCheckResponseError("unfinished download: model.part"), false},
		{"multiple entries", `{"metadata":{"entries":[{"path":"first"},{"path":"second"}]}}`, nil, false},
		{"component", `{"metadata":{"component":true}}`, nil, false},
		{"missing weights", `{"metadata":{"entries":[{"path":".","incomplete":true,"missing":["missing.safetensors"]}]}}`, nil, false},
		{"no report", `{}`, nil, false},
		{"invalid response", `{`, nil, false},
		{"old agent", "", modelCheckResponseError("unsupported check"), false},
		{"unknown old failure", "", modelCheckResponseError("unclassified cause"), false},
		{"no failure details", "", modelCheckResponseError(""), false},
		{"access issue", `{"metadata":{"issues":[{"path":"config.json","code":"invalid_config","detail":"permission denied"}]}}`, nil, false},
		{"scope issue", "", modelCheckResponseError("outside metadata context"), false},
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
					if method != proto.RPCRegisterPath || params.(map[string]any)["inspect_metadata"] != true {
						t.Fatalf("wrong check: %s %v", method, params)
					}
					if _, hasForce := params.(map[string]any)["force"]; hasForce {
						t.Fatal("force policy sent to the Agent")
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
		return json.RawMessage(`{"metadata":{}}`), nil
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
		return nil, modelCheckResponseError("directory unavailable")
	}
	if _, _, err := r.h.prepareForcedModelRegistration(context.Background(), r.node.UUID, "/missing", 0); err == nil {
		t.Fatal("missing/unreadable directory accepted")
	}
	if _, err := r.h.importOne(context.Background(), r.nfs, r.node, "/mnt/models", dto.StorageImportItem{RelPath: "../escape", Force: true}); err == nil {
		t.Fatal("storage escape accepted")
	}
}

func TestForceRegistrationKeepsAvailableMetadataAndWarnings(t *testing.T) {
	for name, issues := range map[string]string{"clean": `[]`, "warning": `[{"path":"config.json","code":"unknown_task","detail":"task is unknown"}]`} {
		t.Run(name, func(t *testing.T) {
			r := newSaveToRig(t)
			r.h.d.CallNode = func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
				if method == proto.RPCFSList {
					return json.RawMessage(`{"entries":[]}`), nil
				}
				return json.RawMessage(`{"path":"/models/custom","size_bytes":123,"metadata":{"entries":[{"path":"."}],"config_raw":"{}","issues":` + issues + `}}`), nil
			}
			reg, warning, err := r.h.prepareForcedModelRegistration(context.Background(), r.node.UUID, "/models/custom", 0)
			if err != nil || reg.Metadata == nil || reg.Metadata.ConfigRaw != "{}" || reg.SizeBytes != 123 || reg.Path != "/models/custom" {
				t.Fatalf("metadata changed: %+v warning=%q err=%v", reg, warning, err)
			}
			if issues == `[]` && warning != "" || issues != `[]` && warning != "config.json: task is unknown" {
				t.Fatalf("warning=%q", warning)
			}
		})
	}
}

func TestRegistrationWithoutForceKeepsStrictResponse(t *testing.T) {
	for _, entrance := range []string{"local", "path", "storage"} {
		t.Run(entrance, func(t *testing.T) {
			r := newSaveToRig(t)
			r.nfsState(t, proto.StorageStateReady, true)
			checks := 0
			r.h.d.CallNode = func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
				if method != proto.RPCRegisterPath {
					t.Fatalf("ordinary registration added a call: %s", method)
				}
				checks++
				return nil, modelCheckResponseError("model check failed")
			}
			var responses []string
			for _, force := range []string{"", `,"force":false`} {
				body := `{"node_uuid":"gpu-a","path":"/models/custom"` + force + `}`
				id := r.model.ID
				if entrance == "storage" {
					body = `{"items":[{"rel_path":"custom"` + force + `}]}`
					id = r.nfs.ID
				}
				req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
				req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(id)}))
				w := httptest.NewRecorder()
				switch entrance {
				case "local":
					r.h.registerLocalModel(w, req)
				case "path":
					r.h.registerModelPath(w, req)
				case "storage":
					r.h.importStorageModels(w, req)
				}
				if !strings.Contains(w.Body.String(), "model check failed") || strings.Contains(w.Body.String(), "registration_warning") {
					t.Fatalf("ordinary response changed: %d %s", w.Code, w.Body.String())
				}
				responses = append(responses, fmt.Sprintf("%d %s", w.Code, w.Body.String()))
			}
			models, _ := r.st.ListModels()
			files, _ := r.st.ModelFilesInStorage(r.nfs.ID)
			if checks != 2 || responses[0] != responses[1] || len(models) != 1 || len(files) != 0 {
				t.Fatalf("default changed: checks=%d responses=%v models=%d files=%d", checks, responses, len(models), len(files))
			}
		})
	}
}

func TestStorageScanRetainsForcedRegistrationUntilDirectoryIsGone(t *testing.T) {
	r := newSaveToRig(t)
	r.nfsState(t, proto.StorageStateReady, true)
	gone := false
	checks, scans, stats := 0, 0, 0
	r.h.d.CallNode = func(_ context.Context, _, method string, params any) (json.RawMessage, error) {
		switch method {
		case proto.RPCFSList:
			return json.RawMessage(`{"entries":[]}`), nil
		case proto.RPCRegisterPath:
			checks++
			return nil, modelCheckResponseError("unrecognized model")
		case proto.RPCStorageScan:
			scans++
			if params.(proto.StorageScanParams).StorageID != r.nfs.ID {
				t.Fatalf("wrong scan: %v", params)
			}
			return json.Marshal(proto.StorageScanResult{Complete: true})
		case proto.RPCFSStat:
			stats++
			path := params.(proto.FSStatParams).Path
			if gone {
				return nil, &proto.RPCError{Code: proto.ErrorPathNotFound, Message: fmt.Sprintf("stat %s: no such file or directory", path)}
			}
			return json.Marshal(proto.FSStatResult{Path: path, Dir: true})
		default:
			t.Fatalf("unexpected call: %s", method)
			return nil, nil
		}
	}
	item, err := r.h.importOne(context.Background(), r.nfs, r.node, r.nfs.Path, dto.StorageImportItem{RelPath: "custom", Force: true})
	if err != nil || item.RegistrationWarning != "unrecognized model" {
		t.Fatalf("import=%+v err=%v", item, err)
	}
	for _, state := range []string{proto.MFPresent, proto.MFMissing} {
		gone = state == proto.MFMissing
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		req = req.WithContext(chiRouteContext(req.Context(), map[string]string{"id": fmt.Sprint(r.nfs.ID)}))
		w := httptest.NewRecorder()
		r.h.scanStorage(w, req)
		var page dto.StorageScanResult
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || w.Code != http.StatusOK || len(page.Candidates) != 0 {
			t.Fatalf("scan=%d %s err=%v", w.Code, w.Body.String(), err)
		}
		file, err := r.st.ModelFileAt(store.FileRef{ModelID: item.ModelID, StorageID: r.nfs.ID})
		if err != nil || file.State != state || file.Path != "custom" {
			t.Fatalf("file=%+v err=%v want=%s", file, err, state)
		}
	}
	if checks != 1 || scans != 2 || stats != 2 {
		t.Fatalf("checks=%d scans=%d stats=%d", checks, scans, stats)
	}
}
