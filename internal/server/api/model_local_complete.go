package api

import (
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// lacksMetadata reports a model whose source was never read: registered
// offline, or while the management node could not reach it.
func lacksMetadata(m *store.Model) bool {
	return m.Meta == "" || m.WeightBytes == 0
}

// localCopyCompletion is what a registered model lacks and the copy being
// registered on a node fills in: config.json and README as the directory has
// them, and its size - an offline cluster's Hugging Face model can then be
// sized and estimated. What the model already has is never overwritten. A
// Hugging Face model registered without a commit is pinned to the one the
// directory was downloaded at, when it is the model's only copy
// (store.PinModelRevision). The store fills it in the registration's
// transaction (store.RegisterModelFileCompleting); the directory was
// inspected on the node before it.
func localCopyCompletion(m *store.Model, in modelmetadata.DirInspection) store.ModelFileCompletion {
	var c store.ModelFileCompletion
	if m.Source == "huggingface" {
		c.Revision = in.Revision
	}
	if !lacksMetadata(m) {
		return c
	}
	local := modelDirFromReport(in.Report).model(m.Source, m.SourceID, m.Revision, m.Name, in.SizeBytes)
	c.Fill = func(current *store.Model) bool {
		changed := false
		fill := func(have *string, want string) {
			if *have == "" && want != "" {
				*have, changed = want, true
			}
		}
		fill(&current.Meta, local.Meta)
		fill(&current.Arch, local.Arch)
		fill(&current.Dtype, local.Dtype)
		fill(&current.Precision, local.Precision)
		fill(&current.README, local.README)
		if current.ContextLength == 0 && local.ContextLength > 0 {
			current.ContextLength, changed = local.ContextLength, true
		}
		if current.WeightBytes == 0 && local.WeightBytes > 0 {
			current.WeightBytes, changed = local.WeightBytes, true
		}
		return changed
	}
	return c
}
