package hub

import (
	"context"
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Every RPC and stream the hub sends with a request's context notes that
// the request attempted its effect (ADR 0104 decision 3): a 4xx of an
// after-effect route after that is a failed effect. A call refused before
// anything is sent (no session for the node) and a call on a precondition
// context note nothing.
//
//	go test -tags tenantguard ./internal/server/hub -run TestHubCallsNoteTheRequestsEffect
func TestHubCallsNoteTheRequestsEffect(t *testing.T) {
	session := &Session{pending: make(map[uint64]chan proto.Envelope), closed: make(chan struct{})}
	session.sendFn = func(_ string, id uint64, _ any) error {
		go session.dispatchRPCResp(proto.Envelope{ID: id, D: json.RawMessage(`{"result":{}}`)})
		return nil
	}
	h := &Hub{sessions: map[string]*Session{"node": session}}

	ctx, flag := store.WithEffectFlag(context.Background())
	if _, err := h.CallNode(ctx, "gone", proto.RPCFSStat, nil); err == nil {
		t.Fatal("a call to a node without a session succeeded")
	}
	if flag.Attempted() {
		t.Fatal("a call refused before anything was sent noted the effect")
	}
	if _, err := h.CallNode(store.EffectPrecondition(ctx), "node", proto.RPCFSStat, nil); err != nil {
		t.Fatal(err)
	}
	if flag.Attempted() {
		t.Fatal("a precondition RPC noted the effect")
	}
	if _, err := h.CallNode(ctx, "node", proto.RPCFSStat, nil); err != nil {
		t.Fatal(err)
	}
	if !flag.Attempted() {
		t.Fatal("an RPC sent for the request did not note the effect")
	}

	ctx, flag = store.WithEffectFlag(context.Background())
	if _, err := session.CallLong(ctx, proto.RPCFSStat, nil); err != nil || !flag.Attempted() {
		t.Fatalf("a long RPC: err %v, noted %v", err, flag.Attempted())
	}

	// A stream is noted when it is opened: this session's data lane is gone
	// and the session is closed, so the open fails, after the attempt.
	ctx, flag = store.WithEffectFlag(context.Background())
	closed := &Session{closed: make(chan struct{}), dataEver: true}
	close(closed.closed)
	if conn, err := closed.openStream(ctx, proto.StreamHeader{Kind: proto.StreamStorageUpload}); err == nil {
		_ = conn.Close()
		t.Fatal("a stream opened on a session without a lane")
	}
	if !flag.Attempted() {
		t.Fatal("a stream opened for the request did not note the effect")
	}
}
