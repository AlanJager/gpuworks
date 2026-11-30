package api

import (
	"net/http"
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// deploymentReferenceParams are the params of a deletion refused because
// deployments keep the thing (MODEL_IN_USE, NODE_IN_USE): which deployments,
// and whether they can all go with it (every one stopped and running
// nothing). The console lists them and offers the deletion of both only
// when deletable_with_deployments says so.
func deploymentReferenceParams(refs []store.DeploymentReference, allIdle bool) map[string]any {
	params := deploymentReferenceList(refs)
	params["deletable_with_deployments"] = allIdle
	return params
}

// deploymentReferenceList is the deployments a refusal names, as params
// deployments [{id, name, state, instances}] and count, for a refusal that
// offers no deletion together with them (SLURM_CLUSTER_NODES_IN_USE).
func deploymentReferenceList(refs []store.DeploymentReference) map[string]any {
	deployments := make([]map[string]any, len(refs))
	for i, ref := range refs {
		deployments[i] = map[string]any{"id": ref.ID, "name": ref.Name, "state": string(ref.State), "instances": ref.Instances}
	}
	return map[string]any{"deployments": deployments, "count": len(deployments)}
}

// releaseDeletedDeploymentDirs releases the managed directories of
// deployments deleted together with what they referenced, the way a force
// delete's go: they ran nothing, so only those directories are left
// (ADR 0077).
func (a *apiHandlers) releaseDeletedDeploymentDirs(deleted []store.DeploymentReference) {
	releaser, ok := a.d.NodeSync.(interface{ ReleaseDeploymentDirs(uint) int })
	if !ok {
		return
	}
	for _, dep := range deleted {
		if deploy.SnapshotDeclaresManagedDirs(dep.CatalogSelectionSnapshot) {
			releaser.ReleaseDeploymentDirs(dep.ID)
		}
	}
}

// singleBoolQuery reads an optional boolean query parameter given at most
// once; anything else is answered 400 FIELD_INVALID and ok is false.
func singleBoolQuery(w http.ResponseWriter, r *http.Request, name string) (value, ok bool) {
	values, present := r.URL.Query()[name]
	if !present {
		return false, true
	}
	var err error
	if len(values) != 1 {
		err = strconv.ErrSyntax
	} else {
		value, err = strconv.ParseBool(values[0])
	}
	if err != nil {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, name+" must be a boolean", map[string]any{"field": name, "detail": "boolean"})
		return false, false
	}
	return value, true
}
