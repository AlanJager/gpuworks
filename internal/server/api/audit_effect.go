package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// A route on auditAfterEffect may answer 4xx after its effect was
// attempted. The agent refused or failed, or part of the effect was done
// before a later step stopped. That is an effect that failed, not a refusal
// (ADR 0104 decision 3), so the audit middleware records it as failed and
// appends it in its own transaction, like an ok outcome, rather than
// through the queue. The effect is attempted once the agent hub begins
// sending the request's first RPC or stream (store.NoteEffect). A handler notes it
// itself for the part of an effect that is not an RPC (a row it removes
// with the files). It wraps the reads that check a request before the
// effect in store.EffectPrecondition. On every other route the effect is
// the request's own transaction, so a 4xx is a refusal whatever the handler
// asked an agent first.

// withAuditEffect is r with a fresh effect flag, and the flag.
func withAuditEffect(r *http.Request) (*http.Request, *store.EffectFlag) {
	ctx, f := store.WithEffectFlag(r.Context())
	return r.WithContext(ctx), f
}
