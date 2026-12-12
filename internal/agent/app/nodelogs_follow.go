package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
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
	// nodeLogQuickEnds in a row are recorded with nodeLogFollowBrokenCode.
	nodeLogQuickEnds = 3
	// nodeLogFollowBrokenCode is the code of the agent's own log record of
	// a node-log follow that keeps ending right after it starts. Nothing
	// sends it to the server, so it is not one of proto's codes and has no
	// text in the console.
	nodeLogFollowBrokenCode = "NODE_LOG_FOLLOW_BROKEN"
	// nodeLogPositionFile, in the agent's state directory, holds where the
	// follower got to (nodeLogFollower.savePosition).
	nodeLogPositionFile = "node-log-position.json"
	// nodeLogPositionMax bounds that file.
	nodeLogPositionMax = 4096
	// nodeLogPositionEvery is how often, at most, a stream that goes on
	// saves the time up to which it has shipped.
	nodeLogPositionEvery = time.Minute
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
	// ship consumes one stream (NodeRuntime.followNodeLogs); it calls
	// lasting once the stream has stayed open for lastingAfter, and shipped
	// after each batch it hands on.
	ship func(ctx context.Context, rc io.ReadCloser, lastingAfter time.Duration, lasting, shipped func()) nodeLogStreamEnd
	// quickEnd and sleep replace nodeLogQuickEnd and the wait in tests.
	quickEnd time.Duration
	sleep    func(ctx context.Context, d time.Duration)
	// positionFile is the follower's own file for pos, so an agent that
	// restarts goes on from it; "" keeps the position in memory only.
	positionFile string
	savedAt      time.Time

	pos      NodeLogPosition
	quick    int  // quick ends in a row
	recorded bool // the quick ends are on record and no stream has lasted since
}

func (f *nodeLogFollower) run(ctx context.Context) {
	quickEnd := f.quickEnd
	if quickEnd <= 0 {
		quickEnd = nodeLogQuickEnd
	}
	f.loadPosition()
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
			started := f.pos
			end := f.ship(ctx, rc, quickEnd, f.lasted, f.shipped)
			_ = rc.Close()
			if d, ok := rc.(interface{ EndDetail() string }); ok {
				detail = d.EndDetail()
			}
			f.pos = started.next(end, time.Now())
			f.savePosition()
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
		f.log.Info("node log follow is back: the stream stays open", "code", nodeLogFollowBrokenCode)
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
			"code", nodeLogFollowBrokenCode, "restarts", f.quick, "next_follow_in", wait, "detail", detail)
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

// shipped is called after each batch a stream hands on. A stream that goes
// on prints no cursor until it ends, and one cut with the agent prints none
// at all, so the time up to which lines were shipped is saved, at most every
// nodeLogPositionEvery: an agent that is killed starts its next stream
// there.
func (f *nodeLogFollower) shipped() {
	now := time.Now()
	f.pos = NodeLogPosition{Since: now}
	if now.Sub(f.savedAt) >= nodeLogPositionEvery {
		f.savePosition()
	}
}

// savedNodeLogPosition is nodeLogPositionFile's content.
type savedNodeLogPosition struct {
	Cursor string `json:"cursor,omitempty"`
	// SinceUS is the position's time in Unix microseconds: Since, or for a
	// cursor the time it was learned at.
	SinceUS int64 `json:"since_us,omitempty"`
}

// savePosition writes pos to the follower's file: a temporary file beside it,
// renamed over it, so a reader never finds half a position. A failure is
// logged and the follow goes on with the position in memory.
func (f *nodeLogFollower) savePosition() {
	if f.positionFile == "" {
		return
	}
	f.savedAt = time.Now()
	saved := savedNodeLogPosition{Cursor: f.pos.Cursor}
	switch {
	case f.pos.Cursor != "" && !f.pos.at.IsZero():
		saved.SinceUS = f.pos.at.UnixMicro()
	case !f.pos.Since.IsZero():
		saved.SinceUS = f.pos.Since.UnixMicro()
	}
	data, err := json.Marshal(saved)
	if err == nil && len(data) > nodeLogPositionMax {
		err = errors.New("position larger than its file may be")
	}
	if err == nil {
		tmp := f.positionFile + ".tmp"
		if err = os.WriteFile(tmp, data, 0o600); err == nil {
			err = os.Rename(tmp, f.positionFile)
		}
		if err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err != nil {
		f.log.Warn("node log position not saved", "path", filepath.Base(f.positionFile), "err", err)
	}
}

// loadPosition reads the position an earlier agent saved. A file that is
// missing, too large or not a position leaves the follower at a first
// stream's start.
func (f *nodeLogFollower) loadPosition() {
	if f.positionFile == "" {
		return
	}
	info, err := os.Stat(f.positionFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() > nodeLogPositionMax {
		return
	}
	data, err := os.ReadFile(f.positionFile)
	var saved savedNodeLogPosition
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return
	}
	var at time.Time
	if saved.SinceUS > 0 {
		at = time.UnixMicro(saved.SinceUS)
	}
	if saved.Cursor != "" {
		f.pos = NodeLogPosition{Cursor: saved.Cursor, at: at}
	} else {
		f.pos = NodeLogPosition{Since: at}
	}
}
