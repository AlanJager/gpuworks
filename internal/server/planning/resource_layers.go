package planning

import (
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// SiteResourceDefault is the site's stored default container limit per card
// as the resolver takes it.
func SiteResourceDefault(policy store.ContainerResourcePolicy) deploy.SiteResourceDefault {
	return deploy.SiteResourceDefault{CPUPerCardMillis: policy.CPUPerCardMillis, MemoryPerCardBytes: policy.MemoryPerCardBytes}
}

// ResourceLayers are the layers req's container limits resolve from (ADR
// 0121): the deployment's own, its template snapshot's, and the site
// default.
func (req LaunchRequest) ResourceLayers() deploy.ResourceLayers {
	return deploy.ResourceLayers{Deployment: req.Source.Resources, Template: req.Selection.ResourceLayer(), Site: req.SiteResources}
}
