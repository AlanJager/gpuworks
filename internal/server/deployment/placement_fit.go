package deployment

import (
	"encoding/json"
	"reflect"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CheckRequestPinnedParallelism refuses a request whose stated degrees do not
// fit the cards its placement pins (planning.CheckPinnedParallelism): create,
// evaluate and edit judge the same rule. dp is the data-parallel degree of
// the materialized launch. An automatic request's cards are the scheduler's
// pick, which it does not keep (StoredPlacement), so they pin nothing to
// judge.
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

// CheckEditPinnedParallelism is the rule on the pinned cards for an edit of
// stored, with launch the configuration req materializes to: judged only
// when the edit changes what the rule reads - the placement, or the launch
// configuration and arguments the data-parallel degree comes from - so an
// edit of other fields still saves a deployment stored before the rule
// (GWKS-582/589). The edit and its preview (Evaluate with a deployment id)
// decide with this one function.
func CheckEditPinnedParallelism(engine string, req *dto.DeployRequest, launch deploy.Materialized, stored *store.Deployment) error {
	if !editChangesPinnedParallelism(req, launch, stored) {
		return nil
	}
	dp, err := deploy.PlacementDataParallel(engine, launch.Quick.DP, launch.TemplateResidual, launch.UserResidual)
	if err != nil {
		return err
	}
	return CheckRequestPinnedParallelism(req, dp)
}

// editChangesPinnedParallelism reports whether an edit of stored changes
// what the rule on the pinned cards reads. A create (no stored row) always
// does.
func editChangesPinnedParallelism(req *dto.DeployRequest, launch deploy.Materialized, stored *store.Deployment) bool {
	if stored == nil {
		return true
	}
	edited := StoredPlacement(req.Placement, IsAutomaticPlacement(req) && req.NNodes <= 1)
	return !SameStoredPlacement(stored.Placement, edited) ||
		!sameJSONText(stored.QuickParams, LaunchConfigJSON(launch.Quick)) ||
		deploy.FormatArgsText(launch.UserResidual) != stored.ExtraArgs
}

// SameStoredPlacement reports whether an edited placement says what the
// stored column means: the column's own text, or the document the draft
// reads it as (planning.StoredPlacementDocument), so a row an older server
// stored with keys or values the document leaves out, sent back unchanged
// as its draft, is no change (GWKS-596).
func SameStoredPlacement(stored string, edited *placement.Document) bool {
	text := documentJSON(edited)
	if sameJSONText(stored, text) {
		return true
	}
	doc, err := planning.StoredPlacementDocument(stored)
	return err == nil && sameJSONText(documentJSON(doc), text)
}

// KeepStoredPlacement is the placement column an edit stores: the stored
// text when the edited placement says what it means (SameStoredPlacement),
// so an edit that did not touch it does not rewrite it, otherwise the
// edited document.
func KeepStoredPlacement(stored string, edited *placement.Document) string {
	if SameStoredPlacement(stored, edited) {
		return stored
	}
	if edited == nil {
		return "null"
	}
	return documentJSON(edited)
}

func documentJSON(doc *placement.Document) string {
	if doc == nil {
		return ""
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// sameJSONText compares two JSON documents by what they say; an empty or
// null document is the same as none. Text that is not JSON is compared as
// written.
func sameJSONText(a, b string) bool {
	decode := func(text string) (any, bool) {
		text = strings.TrimSpace(text)
		if text == "" || text == "null" {
			return nil, true
		}
		var out any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			return nil, false
		}
		return out, true
	}
	left, okLeft := decode(a)
	right, okRight := decode(b)
	if !okLeft || !okRight {
		return strings.TrimSpace(a) == strings.TrimSpace(b)
	}
	return reflect.DeepEqual(left, right)
}
