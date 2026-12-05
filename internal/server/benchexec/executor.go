package benchexec

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Deps is what the executor needs from the server.
type Deps struct {
	Store *store.Store
	// Secretbox decrypts a run's stored endpoint key.
	Secretbox *auth.Secretbox
	// ArtifactDir is where server executions write per-request detail.
	ArtifactDir string
	// MetricsIngest, when set, receives process samples for the TSDB.
	MetricsIngest func(node string, samples []proto.MetricSample)
	// Transport is the guarded outbound transport external load goes through.
	Transport func() http.RoundTripper
	// LoopbackURL is the address this server reaches its own gateway on.
	LoopbackURL func() string
}

// Executor executes server-origin runs.
type Executor struct {
	d Deps
}

// New builds the executor.
func New(d Deps) *Executor {
	if d.Transport == nil {
		d.Transport = func() http.RoundTripper { return http.DefaultTransport }
	}
	return &Executor{d: d}
}
