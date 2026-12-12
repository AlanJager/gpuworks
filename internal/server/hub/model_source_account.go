package hub

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// modelSourceAccountTail is how long the wait for a model send's answer
// outlives the copy that asked for it. A copy whose target reports it failed
// is cancelled at once; the source refuses its send as soon as its own copy
// fails, which is what made the target's receiver stop, so its answer is
// usually already on its way. It is a variable so a test can shrink it.
var modelSourceAccountTail = 5 * time.Second

// modelSendFailedPrefix starts the message of a model copy whose send
// failed; the copy's own ending and the source's late account read the same.
const modelSendFailedPrefix = "send peer model archive"

// modelSyncCallKeepingSourceAccount is callNodeForModelSync for one model
// copy, with one difference for the send it asks of the source: when the
// copy's context ends before the source answers, the caller gets the
// context's error at once, as before, and the answer is still listened for,
// for modelSourceAccountTail.
//
// That tail does one thing. If the answer is the source's refusal for a
// failure of its own copy (messages.PeerSourceRefusalCode), it is recorded
// with store.KeepModelSourceAccount, one conditional write that only changes
// the row of this attempt when its target reported it failed without a cause
// of its own (ADR 0127 decision 5). Any other answer is dropped: a dial
// error does not go on to the relay, a busy relay or a remount parks
// nothing, a late success confirms nothing. The tail runs no context of its
// own and reads nothing from the store; it holds the call's entry in the
// session and nothing else, and ends with the answer, the session, the bound
// or the hub's session work, whichever is first.
func (h *Hub) modelSyncCallKeepingSourceAccount(req proto.ModelSyncCopyRequest) modelSyncCall {
	return func(ctx context.Context, uuid, method string, params any, long bool) (json.RawMessage, error) {
		if method != proto.RPCModelSyncSend || uuid != req.SourceNodeUUID {
			return h.callNodeForModelSync(ctx, uuid, method, params, long)
		}
		s := h.session(uuid)
		if s == nil {
			return nil, nodeNotConnected(uuid)
		}
		raw, late, err := s.callLeavingAnswer(ctx, method, params)
		if late == nil {
			return raw, err
		}
		epoch, done, ok := h.sessionWork.begin()
		if !ok {
			late.forget()
			return raw, err
		}
		go func() {
			defer done()
			defer late.forget()
			timer := time.NewTimer(modelSourceAccountTail)
			defer timer.Stop()
			select {
			case env := <-late.answer:
				_, refusal := rpcAnswer(method, env)
				if code := messages.PeerSourceRefusalCode(refusal); code != "" {
					_ = h.store.KeepModelSourceAccount(req.Key, req.TransferID, boundedSendFailure(refusal), code)
				}
			case <-s.closed:
			case <-timer.C:
			case <-epoch.Done():
			}
		}()
		return raw, err
	}
}

// lateAnswer is the answer to a call whose caller left before it came: the
// call's entry is still in the session, and forget removes it.
type lateAnswer struct {
	answer <-chan proto.Envelope
	forget func()
}

// callLeavingAnswer is Session.call, except that a call whose context ends
// first leaves its entry in the session and returns it as late, with the
// context's error. The caller listens on late.answer for as long as it
// wants the answer and then calls late.forget. late is nil in every other
// case, and the entry is already removed.
func (s *Session) callLeavingAnswer(ctx context.Context, method string, params any) (json.RawMessage, *lateAnswer, error) {
	id := s.rpcSeq.Add(1)
	ch := make(chan proto.Envelope, 1)
	s.pendMu.Lock()
	s.pending[id] = ch
	s.pendMu.Unlock()
	forget := func() {
		s.pendMu.Lock()
		delete(s.pending, id)
		s.pendMu.Unlock()
	}
	if err := s.send(proto.TRPCReq, id, rpcRequest{Method: method, Params: params}); err != nil {
		forget()
		return nil, nil, err
	}
	select {
	case <-ctx.Done():
		return nil, &lateAnswer{answer: ch, forget: forget}, ctx.Err()
	case <-s.closed:
		forget()
		return nil, nil, sessionClosed(s.NodeUUID)
	case env := <-ch:
		forget()
		raw, err := rpcAnswer(method, env)
		return raw, nil, err
	}
}

// rpcAnswer reads an rpc.resp as Session.call does: its result, or the
// agent's refusal.
func rpcAnswer(method string, env proto.Envelope) (json.RawMessage, error) {
	var resp rpcResponse
	if err := json.Unmarshal(env.D, &resp); err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, remoteRPCError(method, resp.Code, resp.Error, resp.Params)
	}
	return resp.Result, nil
}

// boundedSendFailure is the row message of a model copy whose send failed
// with err, at most 480 bytes, as the controller bounds the copy's own.
func boundedSendFailure(err error) string {
	message := modelSendFailedPrefix + ": " + err.Error()
	if len(message) > 480 {
		message = message[:480]
		for !utf8.ValidString(message) {
			message = message[:len(message)-1]
		}
	}
	return message
}
