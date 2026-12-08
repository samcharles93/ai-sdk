package codemode

import (
	"sync"
	"time"
)

// callRecorder tracks every nested tool call a script makes, in call order. It
// is written from worker goroutines and read when the execution ends.
type callRecorder struct {
	mu    sync.Mutex
	calls []Call
	// done marks calls that already reported a status, indexed like calls.
	done    []bool
	started int
}

func newCallRecorder() *callRecorder { return &callRecorder{} }

// begin reserves a slot for a tool and returns its index. The slot is counted
// at start rather than at completion, so the cap counts calls in flight too and
// a script can't queue a thousand parallel calls past it.
//
// The call is recorded as cancelled until it completes, so an execution that
// ends early reports the truth without extra bookkeeping.
func (r *callRecorder) begin(spec ToolSpec, limit int) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if limit > 0 && r.started >= limit {
		return -1, false
	}
	r.calls = append(r.calls, Call{
		Name:       spec.Name,
		Identifier: ToIdentifier(spec.Name),
		Status:     CallCancelled,
	})
	r.done = append(r.done, false)
	r.started++
	return len(r.calls) - 1, true
}

// complete records a call's outcome and returns the finished call, or false
// when the call was already reported.
func (r *callRecorder) complete(idx int, status CallStatus, took time.Duration, errMsg string) (Call, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if idx < 0 || idx >= len(r.calls) || r.done[idx] {
		return Call{}, false
	}
	r.done[idx] = true
	r.calls[idx].Status = status
	r.calls[idx].Duration = took
	r.calls[idx].Error = errMsg
	return r.calls[idx], true
}

// snapshot returns a copy of the call list. Calls that never reported an
// outcome stay marked cancelled.
func (r *callRecorder) snapshot(final bool) []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Call, len(r.calls))
	copy(out, r.calls)
	if final {
		for i := range out {
			if !r.done[i] {
				out[i].Status = CallCancelled
			}
		}
	}
	return out
}
