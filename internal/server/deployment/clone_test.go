package deployment

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// A clone keeps what the request sent - empty maps stay empty, numbers keep
// their types - and shares nothing with it, so normalizing one attempt leaves
// the next one's request untouched.
func TestCloneRequestKeepsEmptyValuesAndSharesNothing(t *testing.T) {
	healthy := true
	req := dto.DeployRequest{
		QuickParams:        map[string]any{},
		NodeRequirements:   map[string][]string{"pool": {"a"}},
		Placement:          &placement.Document{TP: degree(2), PD: &placement.PD{Roles: map[string]placement.Role{"decode": {TP: 2}}}},
		ContainerOverrides: map[string]any{},
		NodeUUIDs:          []string{},
		TokenizeEnabled:    &healthy,
	}
	clone := cloneRequest(req)
	if !reflect.DeepEqual(clone, req) {
		t.Fatalf("clone = %#v, want %#v", clone, req)
	}
	if clone.QuickParams == nil || clone.ContainerOverrides == nil || clone.NodeUUIDs == nil {
		t.Fatal("an empty value became nil")
	}
	clone.NodeRequirements["pool"][0] = "changed"
	*clone.Placement.TP = 4
	clone.Placement.PD.Roles["decode"] = placement.Role{TP: 4}
	*clone.TokenizeEnabled = false
	if req.NodeRequirements["pool"][0] != "a" || *req.Placement.TP != 2 || req.Placement.PD.Roles["decode"].TP != 2 || !*req.TokenizeEnabled {
		t.Fatal("the clone shares state with the request")
	}
}
