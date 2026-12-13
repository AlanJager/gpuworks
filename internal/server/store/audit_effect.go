package store

import (
	"context"
	"sync/atomic"
)

// The effect of a write whose effect is outside the core database (ADR 0104
// decision 3, the routes the API lists as after-effect) is attempted when
// the server begins sending the agent its first RPC or stream for the
// request. A 4xx after that is an effect that failed, not a refusal, on any
// route. The flag below says whether that happened. The agent hub notes it
// before every RPC and stream it sends with the request's context
// (NoteEffect), and a handler notes an effect it runs itself (a node
// deletion's SSH uninstall). A service that refuses before it sends
// anything leaves the flag unset, and so does a read the handler makes on a
// precondition context (EffectPrecondition) to check the request first. A
// core route makes its checks on such a context too (a storage's probe, a
// directory's inspection), while an agent call that is itself the change
// (switching a node's accelerator) notes the effect like any other.

type effectFlagKey struct{}

type effectPreconditionKey struct{}

// EffectFlag says whether a request's effect was attempted.
type EffectFlag struct{ attempted atomic.Bool }

// Attempted reports whether the request's effect was attempted.
func (f *EffectFlag) Attempted() bool { return f.attempted.Load() }

// WithEffectFlag is ctx with a fresh effect flag, and the flag.
func WithEffectFlag(ctx context.Context) (context.Context, *EffectFlag) {
	f := &EffectFlag{}
	return context.WithValue(ctx, effectFlagKey{}, f), f
}

// NoteEffect records that the request ctx belongs to attempted its effect.
// A context without a flag, or a precondition context, is left alone. It
// allocates nothing.
func NoteEffect(ctx context.Context) {
	if ctx.Value(effectPreconditionKey{}) != nil {
		return
	}
	if f, ok := ctx.Value(effectFlagKey{}).(*EffectFlag); ok {
		f.attempted.Store(true)
	}
}

// EffectPrecondition is ctx for the RPCs a handler sends to check a request
// before its effect, which change nothing. For example, a model's files are
// deleted from a shared storage only after the other control planes'
// heartbeats on it have been read. These RPCs do not note the effect.
func EffectPrecondition(ctx context.Context) context.Context {
	return context.WithValue(ctx, effectPreconditionKey{}, true)
}
