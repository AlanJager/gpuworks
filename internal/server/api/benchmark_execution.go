package api

import (
	"context"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// serverBenchmarks is the server-side executor over these handlers'
// dependencies.
func (a *apiHandlers) serverBenchmarks() *benchexec.Executor {
	return benchexec.New(benchexec.Deps{
		Store: a.d.Store, Secretbox: a.d.AISecretbox,
		ArtifactDir: a.d.BenchmarkArtifactDir, MetricsIngest: a.d.MetricsIngest,
		Transport:   func() http.RoundTripper { return a.outboundTransport() },
		LoopbackURL: a.serverSettings().LoopbackURL,
	})
}

// runServerBenchmark drives a server-origin run. Its writes are not bound to
// ctx, so a canceled run still records how it ended.
func (a *apiHandlers) runServerBenchmark(ctx context.Context, run *store.BenchmarkRun) {
	a.serverBenchmarks().Execute(ctx, a.d.Store.BenchmarkExecutionWrites(context.Background()), run)
}
