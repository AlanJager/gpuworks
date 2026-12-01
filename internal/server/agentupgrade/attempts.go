package agentupgrade

import (
	"context"
	"errors"
	"sync"
)

// attempts are the goroutines that carry claimed upgrades through their
// drain and transfer (ADR 0090 decisions 6 and 10): at most one per upgrade
// in this process, each on a context derived from Run's, so that Run's exit,
// a pass that settles the upgrade first, or a new claim of it ends it.
type attempts struct {
	mu     sync.Mutex
	byItem map[uint]*attempt
	wg     sync.WaitGroup
}

type attempt struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// start runs carry for the upgrade on its own goroutine. An error other
// than the context's end is logged.
func (a *attempts) start(parent context.Context, itemID uint, carry func(context.Context) error, logErr func(error)) {
	ctx, cancel := context.WithCancel(parent)
	at := &attempt{cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	if a.byItem == nil {
		a.byItem = map[uint]*attempt{}
	}
	a.byItem[itemID] = at
	a.mu.Unlock()
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer close(at.done)
		defer cancel()
		defer func() {
			a.mu.Lock()
			if a.byItem[itemID] == at {
				delete(a.byItem, itemID)
			}
			a.mu.Unlock()
		}()
		if err := carry(ctx); err != nil && !errors.Is(err, context.Canceled) {
			logErr(err)
		}
	}()
}

// cancel ends the upgrade's goroutine, if it has one, without waiting.
func (a *attempts) cancel(itemID uint) {
	a.mu.Lock()
	at := a.byItem[itemID]
	a.mu.Unlock()
	if at != nil {
		at.cancel()
	}
}

// cancelAndWait ends the upgrade's goroutine, if it has one, and waits for
// it: a claim of the upgrade then starts the only one.
func (a *attempts) cancelAndWait(itemID uint) {
	a.mu.Lock()
	at := a.byItem[itemID]
	a.mu.Unlock()
	if at != nil {
		at.cancel()
		<-at.done
	}
}

// cancelInactive ends the goroutines of upgrades a pass found no longer in
// flight: settled, or cancelled by a stop.
func (a *attempts) cancelInactive(active map[uint]bool) {
	a.mu.Lock()
	var ended []*attempt
	for id, at := range a.byItem {
		if !active[id] {
			ended = append(ended, at)
		}
	}
	a.mu.Unlock()
	for _, at := range ended {
		at.cancel()
	}
}

// stopAll ends every goroutine and waits for each one's last write.
func (a *attempts) stopAll() {
	a.mu.Lock()
	for _, at := range a.byItem {
		at.cancel()
	}
	a.mu.Unlock()
	a.wg.Wait()
}

// wait waits for every goroutine to end by itself.
func (a *attempts) wait() { a.wg.Wait() }

// running reports whether the upgrade has a goroutine here.
func (a *attempts) running(itemID uint) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byItem[itemID] != nil
}
