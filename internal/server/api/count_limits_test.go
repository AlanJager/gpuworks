package api

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// fakeCountLimits is what the app hands the API: tenant 1 limited to four
// cards (holding five after a lowered limit) and three deployments,
// answering the writes as countlimit.Counter does from those figures.
type fakeCountLimits struct {
	mu      sync.Mutex
	limited map[uint]bool
	checked []countlimit.Ask
}

func newFakeCountLimits() *fakeCountLimits { return &fakeCountLimits{limited: map[uint]bool{1: true}} }

func (f *fakeCountLimits) Limited(tenant uint) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.limited[tenant]
}

// Check refuses any card past the cards limit, which five held already
// passes, as the counter does; a write asking no card passes.
func (f *fakeCountLimits) Check(tenant uint, a countlimit.Ask) *countlimit.Refusal {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checked = append(f.checked, a)
	if tenant != 1 || a.Cards == 0 {
		return nil
	}
	return &countlimit.Refusal{Limit: countlimit.Limit{Tenant: 1, Dimension: countlimit.Cards, Max: 4,
		Notice: &countlimit.Notice{Code: "ACME_SHARE", Params: map[string]any{"plan": "basic"}}}, Used: 5, Asked: a.Cards}
}

func (f *fakeCountLimits) DeploymentsCap(tenant uint) (countlimit.Limit, bool) {
	if tenant != 1 {
		return countlimit.Limit{}, false
	}
	return countlimit.Limit{Tenant: 1, Dimension: countlimit.Deployments, Max: 3}, true
}

func countLimitsRig(t *testing.T, limits CountLimits) *dynamicRig {
	t.Helper()
	return newDynamicRig(t, nil, func(d *Deps) {
		if limits != nil {
			d.Extensions.CountLimits = limits
		}
	})
}

// Scaling up and starting a stopped deployment past the tenant's limits are
// 409 LIMIT_EXCEEDED with the figures and the owner's notice, and change
// nothing; scaling down is never refused, even over a lowered limit.
//
//	go test -tags tenantguard -run 'TestCountLimitsRefuse' ./internal/server/api/
func TestCountLimitsRefuseScaleAndStartOverTheWire(t *testing.T) {
	limits := newFakeCountLimits()
	rig := countLimitsRig(t, limits)
	dep, err := rig.st.InTenant(store.DefaultTenantID).CreateDeploymentWithRequirements(&store.Deployment{Name: "chat", ServedName: "chat", Engine: "vllm",
		Placement: `{"tp":2}`, Replicas: 2, State: store.DeployActive, OwnerAccountID: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatUint(uint64(dep.ID), 10)
	const refusal = `"code":"LIMIT_EXCEEDED","params":{"asked":2,"dimension":"cards","level":"tenant","limit":4,"notice":{"code":"ACME_SHARE","params":{"plan":"basic"}},"used":5}`
	rec := rig.do(rig.session, http.MethodPut, "/api/v1/deployments/"+id+"/replicas", `{"replicas":3}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), refusal) {
		t.Fatalf("scale up: %d %s", rec.Code, rec.Body)
	}
	if got, _ := rig.st.GetDeployment(dep.ID); got.Replicas != 2 {
		t.Fatalf("a refused scale wrote %d replicas", got.Replicas)
	}
	if rec := rig.do(rig.session, http.MethodPut, "/api/v1/deployments/"+id+"/replicas", `{"replicas":1}`); rec.Code != http.StatusOK {
		t.Fatalf("scale down over the limit: %d %s", rec.Code, rec.Body)
	}
	if err := rig.st.SetDeploymentState(dep.ID, store.DeployStopped); err != nil {
		t.Fatal(err)
	}
	rec = rig.do(rig.session, http.MethodPost, "/api/v1/deployments/"+id+"/start", "")
	if rec.Code != http.StatusConflict || codeOfBody(rec) != "LIMIT_EXCEEDED" {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	if got, _ := rig.st.GetDeployment(dep.ID); got.State != store.DeployStopped {
		t.Fatalf("a refused start left the deployment %s", got.State)
	}
}
