package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	// nodeLogFollowWait is the wait before the next stream after one ended.
	nodeLogFollowWait = 30 * time.Second
	// nodeLogFollowWaitMax bounds that wait while streams keep ending
	// quickly: it doubles with each quick end in a row.
	nodeLogFollowWaitMax = 10 * time.Minute
	// nodeLogQuickEnd: a stream that ends (or cannot be opened) sooner than
	// this after it opened is a quick end, whatever its exit status.
	// journalctl -f that cannot watch the journal (no inotify instance left)
	// shows the recent entries and exits 0.
	nodeLogQuickEnd = time.Minute
	// nodeLogQuickEnds in a row are recorded as proto.ErrorNodeLogFollowBroken.
	nodeLogQuickEnds = 3
	// endDetailMax bounds what is kept of a stream's standard error.
	endDetailMax = 400
)

// nodeLogStreamEnd is how one node-log stream ended: the entries it carried
// and the cursor the source closed it with ("" when it gave none: it was
// killed, or showed nothing).
type nodeLogStreamEnd struct {
	lines  int
	cursor string
}

// next is where the stream after one that started at p and ended at `at`
// with end starts: after the cursor the source gave; else, when the stream
// carried entries, at its end; else (it showed nothing) where p was, with a
// cursor that showed nothing replaced by the time it was learned at, so a
// cursor the journal no longer takes is not tried forever. No start repeats
// an entry an earlier stream carried.
func (p NodeLogPosition) next(end nodeLogStreamEnd, at time.Time) NodeLogPosition {
	switch {
	case end.cursor != "":
		return NodeLogPosition{Cursor: end.cursor, at: at}
	case end.lines > 0:
		return NodeLogPosition{Since: at}
	case p.Cursor != "":
		return NodeLogPosition{Since: p.at}
	default:
		return p
	}
}

// nodeLogFollower keeps a node-log stream open for the agent's lifetime. A
// stream that ends (journal rotation, a journald restart) is followed by the
// next from where it ended, after a wait that grows while streams keep
// ending quickly and starts over once one stays open. Streams that keep
// ending quickly are recorded once, with their code, and once more when a
// stream stays open again. Only run's goroutine touches its state.
type nodeLogFollower struct {
	source NodeLogSource
	units  []string
	log    *slog.Logger
	// ship consumes one stream (NodeRuntime.followNodeLogs).
	ship func(ctx context.Context, rc io.ReadCloser, lastingAfter time.Duration, lasting func()) nodeLogStreamEnd
	// quickEnd and sleep replace nodeLogQuickEnd and the wait in tests.
	quickEnd time.Duration
	sleep    func(ctx context.Context, d time.Duration)

	pos      NodeLogPosition
	quick    int  // quick ends in a row
	recorded bool // the quick ends are on record and no stream has lasted since
}

func (f *nodeLogFollower) run(ctx context.Context) {
	quickEnd := f.quickEnd
	if quickEnd <= 0 {
		quickEnd = nodeLogQuickEnd
	}
	for {
		opened := time.Now()
		rc, err := f.source.Stream(ctx, f.units, f.pos)
		if errors.Is(err, ErrNoNodeLogs) {
			f.log.Info("node logs are not followed: the node has no journalctl", "err", err)
			return
		}
		detail := ""
		if err != nil {
			detail = err.Error()
		} else {
			end := f.ship(ctx, rc, quickEnd, f.lasted)
			_ = rc.Close()
			if d, ok := rc.(interface{ EndDetail() string }); ok {
				detail = d.EndDetail()
			}
			f.pos = f.pos.next(end, time.Now())
		}
		if ctx.Err() != nil {
			return
		}
		wait := f.ended(time.Since(opened) < quickEnd, detail)
		if f.sleep != nil {
			f.sleep(ctx, wait)
		} else {
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// lasted is called once a stream has stayed open for the quick-end time.
func (f *nodeLogFollower) lasted() {
	f.quick = 0
	if f.recorded {
		f.recorded = false
		f.log.Info("node log follow is back: the stream stays open", "code", proto.ErrorNodeLogFollowBroken)
	}
}

// ended counts a stream's end and returns the wait before the next stream.
func (f *nodeLogFollower) ended(quick bool, detail string) time.Duration {
	if !quick {
		f.quick = 0
		return nodeLogFollowWait
	}
	f.quick++
	wait := nodeLogFollowWaitMax
	if shift := f.quick - 1; shift < 16 && nodeLogFollowWait<<shift < nodeLogFollowWaitMax {
		wait = nodeLogFollowWait << shift
	}
	if f.quick >= nodeLogQuickEnds && !f.recorded {
		f.recorded = true
		f.log.Warn("node log follow keeps ending right after it starts; node logs are not shipped meanwhile",
			"code", proto.ErrorNodeLogFollowBroken, "restarts", f.quick, "next_follow_in", wait, "detail", detail)
	}
	return wait
}

// endDetail keeps the first endDetailMax bytes a command wrote to its
// standard error.
type endDetail struct {
	mu  sync.Mutex
	buf []byte
}

func (d *endDetail) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if room := endDetailMax - len(d.buf); room > 0 {
		d.buf = append(d.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (d *endDetail) String() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.TrimSpace(string(d.buf))
}
