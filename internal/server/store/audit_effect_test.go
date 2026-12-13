package store

import (
	"context"
	"testing"
)

// NoteEffect runs before every RPC and stream the agent hub sends, so it
// allocates nothing, whether the context carries no flag, a request's flag
// or a precondition; it sets only a request's flag, and never through a
// precondition context.
//
//	go test -tags tenantguard ./internal/server/store -run TestNoteEffectAllocatesNothing
func TestNoteEffectAllocatesNothing(t *testing.T) {
	request, flag := WithEffectFlag(context.Background())
	precondition := EffectPrecondition(request)
	for name, ctx := range map[string]context.Context{"background": context.Background(), "precondition": precondition, "request": request} {
		if n := testing.AllocsPerRun(100, func() { NoteEffect(ctx) }); n != 0 {
			t.Fatalf("NoteEffect on a %s context allocates %v times", name, n)
		}
	}
	other, otherFlag := WithEffectFlag(context.Background())
	NoteEffect(EffectPrecondition(other))
	if otherFlag.Attempted() {
		t.Fatal("a precondition context set the flag")
	}
	if !flag.Attempted() {
		t.Fatal("the request's flag was not set")
	}
}
