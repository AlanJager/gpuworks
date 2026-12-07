package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestDirectoryRemovalRechecksOperatorFilesBeforeDeleting(t *testing.T) {
	for _, target := range []string{"node", "storage"} {
		for _, tc := range []struct {
			name, acquisition, state string
			inspect, remove          bool
			inspectErr               error
		}{
			{"incomplete registered directory keeps files", proto.ModelAcquireRegistered, proto.MFRegistered, true, false, nil},
			{"incomplete imported directory keeps files", proto.ModelAcquireImported, proto.MFPresent, true, false, nil},
			{"complete directory is removed", proto.ModelAcquireRegistered, proto.MFRegistered, true, true, nil},
			{"download skips inspection", proto.ModelAcquireDownload, proto.MFPresent, false, true, nil},
			{"copy skips inspection", proto.ModelAcquireCopy, proto.MFPresent, false, true, nil},
			{"absent operator row skips inspection", proto.ModelAcquireImported, proto.MFAbsent, false, true, nil},
			{"older agent removes files", proto.ModelAcquireImported, proto.MFPresent, true, true, proto.UnknownRPCMethod(proto.RPCModelInspectDir)},
			{"inspection error keeps record", proto.ModelAcquireRegistered, proto.MFRegistered, true, false, errors.New("inspection unavailable")},
		} {
			t.Run(target+"/"+tc.name, func(t *testing.T) {
				r := newSaveToRig(t)
				file := &store.ModelFile{ModelID: r.model.ID, NodeID: r.node.ID, StorageID: r.st.DefaultLocalStorageID(), Path: "/models/custom", State: tc.state, Acquisition: tc.acquisition}
				host := file.Path
				inspectParams := map[string]any{"path": host}
				removal := proto.RPCModelEvict
				var removeParams any = map[string]string{"path": host}
				url := fmt.Sprintf("/api/v1/models/%d/nodes/%s", r.model.ID, r.node.UUID)
				var wantCalls []string
				if target == "storage" {
					r.nfsState(t, proto.StorageStateReady, true)
					file.NodeID, file.StorageID, file.Path = 0, r.nfs.ID, "custom"
					host = r.nfs.Path + "/custom"
					inspectParams = map[string]any{"storage_id": r.nfs.ID, "path": host}
					removal = proto.RPCStorageRemove
					removeParams = proto.StorageRemoveParams{StorageID: r.nfs.ID, RelPath: file.Path}
					url = fmt.Sprintf("/api/v1/models/%d/storages/%d", r.model.ID, r.nfs.ID)
					wantCalls = append(wantCalls, proto.RPCStoragePeers)
				}
				if tc.inspect {
					wantCalls = append(wantCalls, proto.RPCModelInspectDir)
				}
				if tc.remove {
					wantCalls = append(wantCalls, removal)
				}
				row, err := r.st.UpsertModelFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var calls []string
				router, token := modelEvictionRouter(t, r.st, func(_ context.Context, uuid, method string, params any) (json.RawMessage, error) {
					calls = append(calls, method)
					if uuid != r.node.UUID {
						t.Fatalf("RPC %s sent to %s", method, uuid)
					}
					switch method {
					case proto.RPCStoragePeers:
						if target != "storage" || params.(proto.StoragePeersParams).StorageID != r.nfs.ID {
							t.Fatalf("unexpected storage peers request: %+v", params)
						}
						return json.RawMessage(`{"peers":[]}`), nil
					case proto.RPCModelInspectDir:
						if !tc.inspect || !reflect.DeepEqual(params, inspectParams) {
							t.Fatalf("unexpected inspect request: %+v", params)
						}
						if tc.inspectErr != nil {
							return nil, tc.inspectErr
						}
						report := unverifiedReport
						if tc.remove {
							report = recognizedReport
						}
						return inspectionAnswer(t, host, 4096, report), nil
					case removal:
						if !tc.remove || !reflect.DeepEqual(params, removeParams) {
							t.Fatalf("unexpected %s request: %+v", method, params)
						}
						return json.RawMessage(`{}`), nil
					default:
						t.Fatalf("unexpected RPC %s", method)
						return nil, proto.UnknownRPCMethod(method)
					}
				})
				w := modelEvictionRequest(t, router, token, url)
				if !reflect.DeepEqual(calls, wantCalls) {
					t.Fatalf("RPCs = %v, want %v (response %d %s)", calls, wantCalls, w.Code, w.Body)
				}
				got, err := r.st.ModelFileAt(store.FileRef{ModelID: row.ModelID, NodeID: row.NodeID, StorageID: row.StorageID})
				if tc.inspectErr != nil && !tc.remove {
					if w.Code != http.StatusConflict || err != nil || got.ID != row.ID || got.State != row.State || got.Path != row.Path {
						t.Fatalf("inspection error: response %d %s, row %+v, err %v", w.Code, w.Body, got, err)
					}
					return
				}
				if w.Code != http.StatusOK || !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("removal: response %d %s, row %+v, err %v", w.Code, w.Body, got, err)
				}
				var body map[string]json.RawMessage
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				kept, present := body["files_kept"]
				if tc.remove && present || !tc.remove && string(kept) != "true" {
					t.Fatalf("remove=%v, files_kept=%s", tc.remove, kept)
				}
			})
		}
	}
}

func TestDeleteModelInStorageWithoutAMountPathKeepsTheImportedRow(t *testing.T) {
	r := newSaveToRig(t)
	if err := r.st.ApplyStorageStatus(r.node.ID, proto.StorageStatusReport{Storages: []proto.StorageStatus{
		{ID: r.nfs.ID, State: proto.StorageStateReady, Writable: true},
	}}); err != nil {
		t.Fatal(err)
	}
	row, err := r.st.UpsertModelFile(&store.ModelFile{ModelID: r.model.ID, StorageID: r.nfs.ID,
		Path: "custom", State: proto.MFPresent, Acquisition: proto.ModelAcquireImported})
	if err != nil {
		t.Fatal(err)
	}
	router, token := modelEvictionRouter(t, r.st, func(_ context.Context, node, method string, params any) (json.RawMessage, error) {
		if node != r.node.UUID || method != proto.RPCStoragePeers || params.(proto.StoragePeersParams).StorageID != r.nfs.ID {
			t.Fatalf("unexpected call to %s: %s %+v", node, method, params)
		}
		return json.RawMessage(`{"peers":[]}`), nil
	})
	w := modelEvictionRequest(t, router, token, fmt.Sprintf("/api/v1/models/%d/storages/%d", r.model.ID, r.nfs.ID))
	var refusal struct {
		Code   string
		Params map[string]string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil || w.Code != http.StatusConflict ||
		refusal.Code != ErrorStorageUnavailableOnNode || refusal.Params["node"] != r.node.UUID || refusal.Params["storage"] != r.nfs.Name {
		t.Fatalf("missing mount: %d %s (%v)", w.Code, w.Body, err)
	}
	if _, err := r.st.ModelFileByID(row.ID); err != nil {
		t.Fatal(err)
	}
}
