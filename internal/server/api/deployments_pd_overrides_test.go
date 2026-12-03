package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
)

func TestCreatePDStoresContainerOverrides(t *testing.T) {
	h, modelID, st := pdAPIFixture(t)
	extra := `,"container_overrides":{"env":{"GWKS550":"enabled"},"shm_bytes":4294967296,"docker_args":["--ulimit","nofile=65536:65536"],"extra_mounts":[{"host_path":"/srv/data","container_path":"/data","read_only":true}],"command_mode":"manual","cmd_display":"echo ${GPUWORKS_PD_ROLE}; exec vllm serve /model"}`
	rec := httptest.NewRecorder()
	h.createDeployment(rec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(pdBody(modelID, pdOneEach, extra))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID uint `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	dep, err := st.GetDeployment(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := deploy.DecodeContainerOverrides([]byte(dep.ContainerOverrides))
	if err != nil {
		t.Fatal(err)
	}
	if got.Env["GWKS550"] != "enabled" || got.ShmBytes != 4<<30 || len(got.DockerArgs) != 2 || len(got.ExtraMounts) != 1 || got.CommandMode != "manual" || !strings.Contains(got.CmdDisplay, "${GPUWORKS_PD_ROLE}") {
		t.Fatalf("stored container overrides = %+v", got)
	}
	if got.DockerArgs[0] != "--ulimit" || got.DockerArgs[1] != "nofile=65536:65536" || got.ExtraMounts[0].HostPath != "/srv/data" || got.ExtraMounts[0].ContainerPath != "/data" || !got.ExtraMounts[0].ReadOnly {
		t.Fatalf("stored docker arguments or mount = %+v", got)
	}
}
