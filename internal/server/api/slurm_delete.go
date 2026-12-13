package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// deleteSlurmCluster answers DELETE /slurm/clusters/{uuid}. An entry with
// nodes is kept (SLURM_CLUSTER_HAS_NODES): the nodes' agents belong to the
// cluster's health check, and deleting the nodes of a cluster that still runs
// it only brings them back. After the agents were uninstalled
// (docs/how-to/connect-slurm-nodes.md) the nodes are offline for good, and
// with_offline_nodes=true deletes the entry together with them, provided none
// is online, none has instances and no deployment names one
// (SLURM_CLUSTER_NODES_ONLINE, SLURM_CLUSTER_NODES_HAVE_INSTANCES,
// SLURM_CLUSTER_NODES_IN_USE); the entry's DTO says which beforehand
// (delete_with_nodes_blocker).
func (a *apiHandlers) deleteSlurmCluster(w http.ResponseWriter, r *http.Request) {
	withNodes := false
	if values, present := r.URL.Query()["with_offline_nodes"]; present {
		var err error
		if len(values) != 1 {
			slurmInvalid(w, "with_offline_nodes", "must be a single boolean")
			return
		}
		if withNodes, err = strconv.ParseBool(values[0]); err != nil {
			slurmInvalid(w, "with_offline_nodes", "must be a single boolean")
			return
		}
	}
	uuid := chi.URLParam(r, "uuid")
	// What the server remembered of the entry's list goes with it.
	gone, lookup := a.d.Store.SlurmClusterByUUID(uuid)
	if errors.Is(lookup, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, lookup)
		return
	}
	if lookup != nil {
		writeErr(w, http.StatusInternalServerError, lookup)
		return
	}
	if withNodes {
		a.deleteSlurmClusterWithNodes(w, r, *gone)
		return
	}
	switch err := a.d.Store.DeleteSlurmCluster(a.audit(r), uuid); {
	case err == nil:
		a.slurm.Forget(gone.ID)
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case writeInUse(w, r, err):
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
}

// refuseSlurmDeleteBlockers answers the request and returns true when
// something keeps the entry c from being deleted with its nodes: an agent
// is online or a node has instances (SlurmClusterDeleteBlockers).
func (a *apiHandlers) refuseSlurmDeleteBlockers(w http.ResponseWriter, c store.SlurmCluster) bool {
	blockers, err := a.d.Store.SlurmClusterDeleteBlockers(c.ID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return true
	}
	switch b := blockers[c.ID]; {
	case b.Online > 0:
		writeProductError(w, http.StatusConflict, messages.ErrorSlurmClusterNodesOnline,
			"agents of the cluster are still connected: uninstall them first", map[string]any{"count": b.Online})
		return true
	case b.Instances > 0:
		writeProductError(w, http.StatusConflict, messages.ErrorSlurmClusterNodesHaveInstances,
			"some nodes of the cluster have instances: stop their deployments first", map[string]any{"count": b.Instances})
		return true
	}
	return false
}

// deleteSlurmClusterWithNodes deletes the entry c with its nodes, refusing
// when some cannot go: an agent is online, a node has instances, or a
// deployment names a node. Nothing is deleted then. Otherwise the nodes, the
// entry and its token go in one write, with an event on the entry and one
// on each node.
func (a *apiHandlers) deleteSlurmClusterWithNodes(w http.ResponseWriter, r *http.Request, c store.SlurmCluster) {
	if a.refuseSlurmDeleteBlockers(w, c) {
		return
	}
	// A node a deployment names is not deleted (GWKS-558): the write
	// refuses the whole deletion and says which deployments, naming only
	// the caller's tenant's (ADR 0099 decision 7). The nodes go as the
	// caller deletes them; the server forgets each when it is announced
	// deleted (ADR 0138 decision 6).
	nodes, err := a.d.Store.DeleteSlurmClusterWithNodes(a.audit(r), c.UUID, requestDeleter(r))
	var refused *store.InUseError
	switch {
	case errors.As(err, &refused) && refused.Code == messages.ErrorNodeDeleteHasInstances:
		// An instance placed since the check above; the write does not look
		// at agents. The answer counts the entry's instances, as the check
		// does, or the refused node's when they cannot be read.
		count := refused.Referrers[0].Count
		if blockers, readErr := a.d.Store.SlurmClusterDeleteBlockers(c.ID); readErr == nil && blockers[c.ID].Instances > 0 {
			count = blockers[c.ID].Instances
		}
		writeProductError(w, http.StatusConflict, messages.ErrorSlurmClusterNodesHaveInstances,
			"some nodes of the cluster have instances: stop their deployments first", map[string]any{"count": count})
		return
	case writeInUse(w, r, err):
		return
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
		return
	case errors.Is(err, store.ErrCacheDeletionPending):
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.slurm.Forget(c.ID)
	if a.d.Log != nil {
		a.d.Log.Info("slurm cluster nodes deleted with their entry", "cluster", c.Name, "nodes", len(nodes))
	}
	w.WriteHeader(http.StatusNoContent)
}
