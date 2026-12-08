package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/deployment"
)

// getDeploymentExample answers GET /deployments/{id}/example: the request
// that calls the deployment, as curl and Python snippets
// (deployment.RequestExample). ?base_url= names the origin the snippets
// send to, the address the caller reaches the platform at.
func (a *apiHandlers) getDeploymentExample(w http.ResponseWriter, r *http.Request) {
	dep, err := a.d.Store.GetDeployment(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	model, err := a.d.Store.GetModel(dep.ModelID)
	if err != nil {
		model = nil
	}
	example, err := deployment.RequestExample(dep, model, r.URL.Query().Get("base_url"))
	if err != nil {
		writeUseCaseErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, example)
}
