package deployment

import (
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
)

// CheckRequestPinnedParallelism refuses a request whose stated degrees do not
// use exactly the cards its placement pins (planning.CheckPinnedParallelism):
// create, evaluate and edit judge the same rule. dp is the data-parallel
// degree of the materialized launch. An automatic request's cards are the
// scheduler's pick, which it does not keep (StoredPlacement), so they pin
// nothing to judge.
func CheckRequestPinnedParallelism(req *dto.DeployRequest, dp int) error {
	if IsAutomaticPlacement(req) {
		return nil
	}
	placement, err := requestPlacement(req)
	if err != nil {
		return err
	}
	return planning.CheckPinnedParallelism(placement, max(req.NNodes, 1), dp)
}
