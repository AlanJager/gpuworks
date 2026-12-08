package api

import "gpuworks.ai/gpuworks/internal/server/deployment"

// CountLimits are the tenants' count limits and what each tenant holds of
// them (ADR 0102, countlimit.Counter through the app): the deployment
// writes that ask for more are judged against them.
type CountLimits interface {
	deployment.CountLimits
}
