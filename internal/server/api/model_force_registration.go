package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// Forced registration still asks the existing RPC to inspect the directory.
// Only a received, unclassified legacy response is overridable; a transport
// failure is not evidence that a check ran. No version or error-text matching.
func (a *apiHandlers) prepareForcedModelRegistration(ctx context.Context, nodeUUID, path string, storageID uint) (registerPathResponse, string, error) {
	out := registerPathResponse{Path: strings.TrimSpace(path)}
	if nodeUUID == "" || out.Path == "" {
		return out, "", productError(ErrorLocalModelFieldsRequired, "node_uuid and path are required", nil)
	}
	if _, err := a.d.Store.NodeByUUID(nodeUUID); err != nil {
		return out, "", err
	}
	// This long-established RPC proves the chosen directory exists and can
	// be listed, even if the model RPC/metadata extension is unsupported.
	if _, err := callNodeFSList(ctx, a.d.CallNode, nodeUUID, out.Path); err != nil {
		return out, "", err
	}
	raw, err := a.d.CallNode(ctx, nodeUUID, proto.RPCRegisterPath, map[string]any{
		"path": out.Path, "storage_id": storageID, "inspect_metadata": true, "force": true,
	})
	if cancelErr := ctx.Err(); cancelErr != nil {
		return out, "", cancelErr
	}
	if err != nil {
		var remote interface {
			error
			RemoteRPCError()
		}
		if !errors.As(err, &remote) {
			return out, "", err
		}
		return out, err.Error(), nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return registerPathResponse{Path: strings.TrimSpace(path)}, fmt.Sprintf("decode model check: %v", err), nil
	}
	if out.Path == "" {
		out.Path = strings.TrimSpace(path)
	}
	if out.Check != nil && out.Check.Failure != "" {
		return out, "", errors.New(out.Check.Failure)
	}
	var warnings []string
	if out.Check != nil && out.Check.Warning != "" {
		warnings = append(warnings, out.Check.Warning)
	}
	if out.Metadata == nil {
		warnings = append(warnings, "model check returned no metadata report")
	} else if err := out.Metadata.ValidateSingleEntry(); err != nil && len(warnings) == 0 {
		warnings = append(warnings, err.Error())
	} else if out.Check == nil {
		for _, issue := range out.Metadata.Issues {
			detail := issue.Detail
			if detail == "" {
				detail = strings.ReplaceAll(issue.Code, "_", " ")
			}
			if issue.Path != "" && issue.Path != "." {
				detail = issue.Path + ": " + detail
			}
			warnings = append(warnings, detail)
		}
	}
	return out, strings.Join(warnings, "\n"), nil
}

func (a *apiHandlers) buildForcedLocalModel(ctx context.Context, nodeUUID, path string) (localModelPreview, string, error) {
	reg, warning, err := a.prepareForcedModelRegistration(ctx, nodeUUID, path, 0)
	if err != nil {
		return localModelPreview{}, "", err
	}
	if reg.Metadata == nil {
		// Only for constructing fields: the missing-report warning remains.
		// Do not trigger the legacy fallback's second, blocking metadata read.
		reg.Metadata = &modelmetadata.Report{}
	}
	preview, err := a.localModelPreviewFromMetadata(ctx, nodeUUID, strings.TrimSpace(path), reg)
	return preview, warning, err
}
