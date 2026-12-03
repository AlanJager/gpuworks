package deployment

import (
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// collectEvaluationRequestErrors runs every independent request rule in order.
// Some rules also normalize defaults; keep those effects before template and
// launch resolution, even when an earlier rule already found a field error.
// editing is the deployment the draft edits, 0 for a new one.
func (s *Service) collectEvaluationRequestErrors(req *dto.DeployRequest, editing uint, errs *evaluateFieldErrors) map[string][]string {
	errs.add("replicas", ValidateEditedReplicaShape(req, s.editedDeployment(editing, req)))
	errs.add("start_timeout_sec", ValidateStartTimeout(req))
	errs.add("health_check_threshold_sec", ValidateHealthCheckThreshold(req))
	_, pdErr := s.preparePDDeployRequest(req, "")
	errs.add(fieldPDPlacement, pdErr)
	_, placementErr := planning.ParsePlacement(req.Placement)
	errs.add("placement", placementErr)
	reqs, reqsErr := requestRequirements(req)
	if !errs.add("node_requirements", reqsErr) {
		errs.add("node_requirements", s.validateRequestNodes(req, reqs))
	}
	_, strategyErr := planning.PlacementStrategyOf(req.PlacementStrategy)
	errs.add("placement_strategy", strategyErr)
	return reqs
}

// editedDeployment is the stored deployment an evaluation previews an edit
// of, when the replica rule needs it (a multi-node draft); nil otherwise, or
// when it cannot be read (the draft is then judged as a new one).
func (s *Service) editedDeployment(editing uint, req *dto.DeployRequest) *store.Deployment {
	if editing == 0 || req.NNodes <= 1 {
		return nil
	}
	dep, err := s.d.Store.GetDeployment(editing)
	if err != nil {
		return nil
	}
	return dep
}

// evaluationLaunchRequest is the DTO boundary shared by the displayed plan
// and per-card eligibility. All command/platform facts are resolved afterward
// by planning; this layer never constructs Params or command fragments.
func evaluationLaunchRequest(env evaluatePlanEnv, node *store.Node) planning.LaunchRequest {
	req := env.request
	selection := snapshotTemplateSelection(env.selection, env.response.Image)
	selection.ExtraArgs = env.templateResidual
	return planning.LaunchRequest{
		StartTimeoutSec: req.StartTimeoutSec,
		Preview:         true, AllowUnresolvedImage: true, ExcludeDeploymentID: env.excludeDeployment, Engine: env.engine.Name(), Model: env.model, Node: node,
		Selection: selection, Placement: env.placement, Quick: env.quick, ExtraArgs: env.userExtraArgs,
		Topology:   planning.DistTopology{NNodes: max(req.NNodes, 1), Role: "standalone"},
		Source:     planning.LaunchSourceFromRequest(env.response.Image, env.requestOverrides),
		ModelMount: env.modelMount, ComponentMounts: env.componentMounts,
		ServedName: env.servedName, Sleepable: req.Sleepable, PriorityScheduling: requestsPriorityScheduling(req), YieldPolicy: requestYield(req.YieldPolicy), ExplainHolders: true,
		MasterAddr: req.MasterAddr, MasterPort: req.MasterPort,
		VRAMLimitBytes: int64(req.VRAMLimitGiB * (1 << 30)), PartitionBackend: req.PartitionBackend,
		RuntimeImageCached: env.nodeImageCached, APIContract: selection.APIContract,
		ModelRules: store.SourceRules{Pinned: store.StoragePins(req.NodeRequirements)},
	}
}
