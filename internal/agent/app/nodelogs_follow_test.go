package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// revertingJournalctl puts a journalctl first on PATH that behaves as the
// real one (checked against systemd 255) does when it cannot watch the
// journal (no inotify instance left): it writes "Insufficient watch
// descriptors available. Reverting to -n." to its standard error, shows up
// to 10 entries and exits 0. Which 10, and what closes the output
// (--show-cursor), as the real one:
//
//   - no position: the last 10; the cursor of the last entry shown;
//
//   - --after-cursor: the first 10 after the cursor, and the cursor of the
//     last of them; with nothing after it, "-- No entries --" and the cursor
//     it was given; exit 1 "Failed to seek to cursor" for a cursor that is
//     not one;
//
//   - --since: the last 10 at or after that time;
//
//   - no entry at all: "-- No entries --" and no cursor.
//
//   - --since takes the follower's "@<unix seconds>.<microseconds>".
//
// With JOURNAL_FOLLOWS=1 in its environment it is a journalctl that can
// watch the journal: it shows every entry from the position (not ten: -f
// with --since or --after-cursor shows them all, plain -f the last 10),
// writes nothing to its standard error, and stays until it is killed, so it
// prints no cursor.
//
// With JOURNAL_REFUSES_SINCE=1 it refuses --since as a journalctl that does
// not take the follower's time format would: a message on its standard
// error, nothing on its output, exit 1.
//
// The journal is the returned file, one entry a line, "<unix microseconds>
// <text>"; an entry's cursor is "s=<its line number>". calls records each
// argv.
func revertingJournalctl(t *testing.T) (journal, calls string) {
	t.Helper()
	dir := t.TempDir()
	journal, calls = filepath.Join(dir, "journal"), filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$@" >> '` + calls + `'
after=""; since=""
while [ $# -gt 0 ]; do
  case "$1" in
    --after-cursor) after="$2"; shift ;;
    --since) since="$2"; shift ;;
  esac
  shift
done
total=$(wc -l < '` + journal + `')
if [ "$JOURNAL_FOLLOWS" = 1 ]; then
  first=$(( total - 9 ))
  [ "$first" -lt 1 ] && first=1
  case "$after" in
    "") ;;
    s=[0-9]*) first=$(( ${after#s=} + 1 )) ;;
    *) echo "Failed to seek to cursor: Invalid argument" >&2; exit 1 ;;
  esac
  if [ -n "$since" ]; then
    s=${since#@}
    usec=$(( ${s%.*} * 1000000 + 1${s##*.} - 1000000 ))
    first=$(awk -v u="$usec" '$1 >= u { print NR; found = 1; exit } END { if (!found) print NR + 1 }' '` + journal + `')
  fi
  [ "$first" -le "$total" ] && sed -n "${first},${total}p" '` + journal + `' | cut -d' ' -f2-
  exec sleep 3600
fi
if [ "$JOURNAL_REFUSES_SINCE" = 1 ] && [ -n "$since" ]; then
  echo "Failed to parse timestamp: $since" >&2
  exit 1
fi
echo "Insufficient watch descriptors available. Reverting to -n." >&2
if [ -n "$after" ]; then
  case "$after" in
    s=[0-9]*) first=$(( ${after#s=} + 1 )) ;;
    *) echo "Failed to seek to cursor: Invalid argument" >&2; exit 1 ;;
  esac
  last=$(( first + 9 ))
  [ "$last" -gt "$total" ] && last=$total
  if [ "$first" -gt "$total" ]; then
    echo "-- No entries --"
    echo "-- cursor: $after"
    exit 0
  fi
else
  first=1
  if [ -n "$since" ]; then
    s=${since#@}
    usec=$(( ${s%.*} * 1000000 + 1${s##*.} - 1000000 ))
    first=$(awk -v u="$usec" '$1 >= u { print NR; found = 1; exit } END { if (!found) print NR + 1 }' '` + journal + `')
  fi
  last=$total
  [ $(( last - first )) -ge 10 ] && first=$(( last - 9 ))
  if [ "$first" -gt "$total" ]; then
    echo "-- No entries --"
    exit 0
  fi
fi
sed -n "${first},${last}p" '` + journal + `' | cut -d' ' -f2-
echo "-- cursor: s=${last}"
`
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return journal, calls
}

// appendJournal adds alerts from..to to the journal, written now.
func appendJournal(t *testing.T, journal string, from, to int) {
	t.Helper()
	f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := from; i <= to; i++ {
		fmt.Fprintf(f, "%d dockerd[1]: level=warning msg=\"alert %d\"\n", time.Now().UnixMicro(), i)
	}
}

func alerts(from, to int) string {
	var want []string
	for i := from; i <= to; i++ {
		want = append(want, fmt.Sprintf("dockerd[1]: level=warning msg=\"alert %d\"", i))
	}
	return strings.Join(want, "\n")
}

// followerFor is a node runtime's node-log follower over source, with the
// lines it ships and its log records. wait is called in place of each wait
// between streams.
func followerFor(t *testing.T, source NodeLogSource, wait func(ctx context.Context, d time.Duration)) (f *nodeLogFollower, shipped func() []string, records *bytes.Buffer) {
	t.Helper()
	records = &bytes.Buffer{}
	n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, t.TempDir(), "none", metricsOnlyProber{}, nil)
	lines := make(chan string, 4096)
	n.Bind(func(kind string, body any) error {
		if kind == proto.TLogs {
			for _, l := range body.(proto.LogBatch).Lines {
				lines <- l.Line
			}
		}
		return nil
	})
	f = &nodeLogFollower{source: source, units: []string{"docker"}, log: slog.New(slog.NewTextHandler(records, nil)), ship: n.followNodeLogs, sleep: wait}
	f.positionFile = filepath.Join(t.TempDir(), nodeLogPositionFile)
	return f, func() []string {
		var out []string
		for {
			select {
			case l := <-lines:
				out = append(out, l)
			default:
				return out
			}
		}
	}, records
}

// A journalctl that keeps ending right after it starts is started again from
// the cursor it ended with: the alerts it showed are shipped once, new ones
// as they come (ten a start, which is all it shows), and none of
// journalctl's own closing lines. A start with nothing new ends with the
// cursor it was given, and the next goes on from there.
func TestNodeLogFollowShipsEachAlertOnceAcrossRestarts(t *testing.T) {
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 12)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
		round++
		switch round {
		case 1:
			appendJournal(t, journal, 13, 27) // fifteen: more than one start shows
		case 3: // nothing new before the fourth start
		case 4:
			appendJournal(t, journal, 28, 28)
		case 5:
			cancel()
		}
	})
	f.run(ctx)

	if got := strings.Join(shipped(), "\n"); got != alerts(3, 28) { // the first start shows the last 10 of 12
		t.Fatalf("shipped:\n%s\nwant each alert once:\n%s", got, alerts(3, 28))
	}
	argv := journalctlCalls(t, calls)
	wantArgv := []string{
		"-f -p warning --merge --show-cursor -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=12 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=22 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=27 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=27 -u docker",
	}
	if strings.Join(argv, "\n") != strings.Join(wantArgv, "\n") {
		t.Fatalf("journalctl ran\n%s\nwant\n%s", strings.Join(argv, "\n"), strings.Join(wantArgv, "\n"))
	}
}

// The follower keeps its position in a file of its own in the agent's state
// directory, so an agent that restarts goes on from where it was instead of
// shipping the last 10 alerts again: from the cursor a stream ended with,
// or, for a stream that was cut with the agent (journalctl is killed and
// prints no cursor), from the time of the cut.
func TestNodeLogFollowGoesOnFromItsPositionAfterAnAgentRestart(t *testing.T) {
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 4)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	start := func(rounds int, during func(round int)) []string {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		round := 0
		f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
			round++
			if during != nil {
				during(round)
			}
			if round == rounds {
				cancel()
			}
		})
		f.positionFile = positionFile
		f.run(ctx)
		return shipped()
	}

	if got := strings.Join(start(1, nil), "\n"); got != alerts(1, 4) {
		t.Fatalf("the first agent shipped:\n%s", got)
	}
	// The agent restarts; two alerts arrived meanwhile.
	appendJournal(t, journal, 5, 6)
	if got := strings.Join(start(1, nil), "\n"); got != alerts(5, 6) {
		t.Fatalf("after a restart the agent shipped:\n%s\nwant only what is new:\n%s", got, alerts(5, 6))
	}
	argv := journalctlCalls(t, calls)
	if len(argv) != 2 || argv[1] != "-f -p warning --merge --show-cursor --after-cursor s=4 -u docker" {
		t.Fatalf("journalctl ran %q, want the second from the first's cursor", argv)
	}
	info, err := os.Stat(positionFile)
	if err != nil || info.Size() > nodeLogPositionMax || info.Mode().Perm() != 0o600 {
		t.Fatalf("position file: %v, %+v", err, info)
	}
	if left, _ := filepath.Glob(positionFile + "*"); len(left) != 1 {
		t.Fatalf("files left beside the position: %v", left)
	}
}

// A stream that follows for long ends only when it is cut: with the agent,
// or with journalctl itself. It prints no cursor then, so the position kept
// for the next agent is the time up to which lines were shipped.
func TestNodeLogFollowKeepsTheTimeOfAStreamThatWasCut(t *testing.T) {
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := &endingSource{open: func(int) (string, time.Duration, error) {
		return "dockerd[1]: level=warning msg=\"alert 1\"\n", time.Hour, nil
	}}
	f, shipped, _ := followerFor(t, source, func(context.Context, time.Duration) {})
	f.positionFile = positionFile
	done := make(chan struct{})
	before := time.Now()
	go func() { f.run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(shipped()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	next := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	next.loadPosition()
	if next.pos.Cursor != "" || next.pos.Since.Before(before) || next.pos.Since.After(time.Now()) {
		t.Fatalf("position after a cut stream = %+v, want the time of the cut", next.pos)
	}
}

// A position file that is damaged, too large or not the follower's own
// starts the follow as a first one; a cursor in it that journalctl refuses
// (exit 1) is replaced by the time the position was learned at, so it is not
// tried forever.
func TestNodeLogFollowSurvivesABadPositionFile(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":  "\x00\x01 garbage",
		"too large": `{"cursor":"` + strings.Repeat("s", nodeLogPositionMax) + `"}`,
		"empty":     "",
	} {
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		if err := os.WriteFile(positionFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		f := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		f.loadPosition()
		if f.pos != (NodeLogPosition{}) {
			t.Errorf("%s: position %+v, want a first stream's", name, f.pos)
		}
	}

	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 3)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	learned := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	saved := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil)), pos: NodeLogPosition{Cursor: "garbage", at: learned}}
	saved.savePosition()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
		if round++; round == 2 {
			cancel()
		}
	})
	f.positionFile = positionFile
	f.run(ctx)
	argv := journalctlCalls(t, calls)
	if len(argv) != 2 || !strings.Contains(argv[0], "--after-cursor garbage") ||
		!strings.Contains(argv[1], fmt.Sprintf("--since @%d.%06d", learned.Unix(), learned.Nanosecond()/1000)) {
		t.Fatalf("journalctl ran %q, want the refused cursor replaced by its time", argv)
	}
	if got := strings.Join(shipped(), "\n"); got != alerts(1, 3) {
		t.Fatalf("shipped:\n%s\nwant the alerts since that time, once", got)
	}
}

// endingSource is a node-log source whose streams end as the test says.
type endingSource struct {
	// open returns the nth stream (from 0): its lines, how long it stays
	// open, and an error in place of a stream.
	open func(n int) (lines string, stay time.Duration, err error)
	from []NodeLogPosition
}

func (s *endingSource) Stream(ctx context.Context, _ []string, from NodeLogPosition) (io.ReadCloser, error) {
	n := len(s.from)
	s.from = append(s.from, from)
	lines, stay, err := s.open(n)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, lines)
		select {
		case <-ctx.Done():
		case <-time.After(stay):
		}
		_ = pw.Close()
	}()
	return pr, nil
}

// Streams that keep ending quickly (or failing to open) wait longer each
// time up to the cap and are recorded once with their code; a stream that
// stays open is recorded as the follow being back and starts the wait over.
func TestNodeLogFollowBacksOffAndRecordsQuickEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const lastingStream = 8
	source := &endingSource{open: func(n int) (string, time.Duration, error) {
		switch {
		case n == 1:
			return "", 0, errors.New("journalctl: fork failed")
		case n == lastingStream:
			return "", 2400 * time.Millisecond, nil
		}
		return "", 0, nil
	}}
	var waits []time.Duration
	f, _, records := followerFor(t, source, func(_ context.Context, d time.Duration) {
		waits = append(waits, d)
		if len(waits) == lastingStream+3 {
			cancel()
		}
	})
	f.quickEnd = 2 * time.Second
	f.run(ctx)

	want := []time.Duration{
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute,
		30 * time.Second, // the stream that stayed open
		30 * time.Second, time.Minute,
	}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Fatalf("waits between streams = %v, want %v", waits, want)
	}
	log := records.String()
	if n := strings.Count(log, "level=WARN"); n != 1 {
		t.Fatalf("%d warnings, want the quick ends recorded once:\n%s", n, log)
	}
	if !strings.Contains(log, "code="+nodeLogFollowBrokenCode) || !strings.Contains(log, "restarts=3") || !strings.Contains(log, "next_follow_in=2m0s") {
		t.Fatalf("the record lacks its code, count or next wait:\n%s", log)
	}
	if n := strings.Count(log, "node log follow is back"); n != 1 {
		t.Fatalf("%d recovery records, want 1:\n%s", n, log)
	}
}

// A stream's end is recorded with what journalctl wrote to its standard
// error, although it exits 0.
func TestNodeLogFollowRecordsWhyJournalctlEnded(t *testing.T) {
	journal, _ := revertingJournalctl(t)
	appendJournal(t, journal, 1, 2)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, _, records := followerFor(t, journald{}, func(context.Context, time.Duration) {
		if round++; round == 3 {
			cancel()
		}
		appendJournal(t, journal, 2+round, 2+round)
	})
	f.run(ctx)
	if log := records.String(); !strings.Contains(log, "Insufficient watch descriptors available. Reverting to -n.") || !strings.Contains(log, "code="+nodeLogFollowBrokenCode) {
		t.Fatalf("the record does not carry journalctl's standard error:\n%s", log)
	}
}

// A node without journalctl has no node logs: the follower stops, and does
// not look for journalctl again.
func TestNodeLogFollowStopsOnANodeWithoutJournalctl(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := exec.LookPath("journalctl"); err == nil {
		t.Skip("journalctl is found without PATH")
	}
	f, _, records := followerFor(t, journald{}, func(context.Context, time.Duration) {
		t.Error("the follower waited to try again")
	})
	done := make(chan struct{})
	go func() { f.run(t.Context()); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the follower did not stop")
	}
	if !strings.Contains(records.String(), "node logs are not followed") {
		t.Fatalf("the stop is not recorded:\n%s", records.String())
	}
}

// A stream that starts from a time names it to journalctl as seconds since
// the epoch with microseconds; one from a cursor names the cursor; the first
// names neither.
func TestJournalctlArgsNameThePosition(t *testing.T) {
	// A time in the hour a clock is set back for (01:30 happens twice in
	// Europe/Berlin on 2026-10-25): seconds since the epoch name it once.
	since := time.Unix(1792978200, 123456000)
	for _, c := range []struct {
		from NodeLogPosition
		want string
	}{
		{NodeLogPosition{}, "-f -p warning --merge --show-cursor -u docker"},
		{NodeLogPosition{Cursor: "s=1;i=2"}, "-f -p warning --merge --show-cursor --after-cursor s=1;i=2 -u docker"},
		{NodeLogPosition{Since: since}, "-f -p warning --merge --show-cursor --since @1792978200.123456 -u docker"},
	} {
		if got := strings.Join(journalctlArgs([]string{"docker"}, c.from), " "); got != c.want {
			t.Errorf("journalctlArgs(%+v) = %q, want %q", c.from, got, c.want)
		}
	}
}

// Where the next stream starts, by how the last one ended.
func TestNodeLogPositionAfterAStream(t *testing.T) {
	learned, end := time.Unix(1000, 0), time.Unix(2000, 0)
	cases := []struct {
		name string
		from NodeLogPosition
		end  nodeLogStreamEnd
		want NodeLogPosition
	}{
		{"a cursor is where the next starts", NodeLogPosition{}, nodeLogStreamEnd{lines: 10, cursor: "s=10"}, NodeLogPosition{Cursor: "s=10", at: end}},
		{"entries and no cursor (killed): from its end", NodeLogPosition{Cursor: "s=10", at: learned}, nodeLogStreamEnd{lines: 3}, NodeLogPosition{Since: end}},
		{"nothing after a cursor: from when the cursor was learned", NodeLogPosition{Cursor: "s=10", at: learned}, nodeLogStreamEnd{}, NodeLogPosition{Since: learned}},
		{"nothing after a time: the same time", NodeLogPosition{Since: learned}, nodeLogStreamEnd{}, NodeLogPosition{Since: learned}},
		{"nothing at all: still the first stream", NodeLogPosition{}, nodeLogStreamEnd{}, NodeLogPosition{}},
	}
	for _, c := range cases {
		if got := c.from.next(c.end, end); got != c.want {
			t.Errorf("%s: next = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A journalctl that follows is killed with its agent and prints no cursor.
// Killed hard, the agent runs none of its own end-of-stream steps either:
// what the next agent finds is what the follower saved while the stream
// went on, the time up to which it had shipped. It starts there and ships
// what came after, not the alerts already shipped.
func TestNodeLogFollowSavesItsPositionWhileAStreamGoesOn(t *testing.T) {
	t.Setenv("JOURNAL_FOLLOWS", "1")
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 3)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)

	// The first agent: its follower's stream goes on, and the agent is
	// killed, which here is a follower whose position is frozen as the
	// kill found it (nothing it does after is kept).
	ctx, cancel := context.WithCancel(t.Context())
	first, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {})
	first.positionFile = positionFile
	first.saveEvery = time.Millisecond
	done := make(chan struct{})
	go func() { first.run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(shipped()) < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	var killed []byte
	for time.Now().Before(deadline) {
		if killed, _ = os.ReadFile(positionFile); len(killed) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(killed) == 0 {
		t.Fatal("no position was saved while the stream went on")
	}
	time.Sleep(5 * time.Millisecond) // the alerts after the kill are later than the saved time
	appendJournal(t, journal, 4, 5)
	cancel()
	<-done
	if err := os.WriteFile(positionFile, killed, 0o600); err != nil { // undo the graceful end's save
		t.Fatal(err)
	}

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	next, shippedNext, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {})
	next.positionFile = positionFile
	done2 := make(chan struct{})
	go func() { next.run(ctx2); close(done2) }()
	var got []string
	for len(got) < 2 && time.Now().Before(deadline) {
		got = append(got, shippedNext()...)
		time.Sleep(20 * time.Millisecond)
	}
	cancel2()
	<-done2
	if strings.Join(got, "\n") != alerts(4, 5) {
		t.Fatalf("the next agent shipped:\n%s\nwant what came after the saved time:\n%s", strings.Join(got, "\n"), alerts(4, 5))
	}
	if argv := journalctlCalls(t, calls); len(argv) != 2 || !strings.Contains(argv[1], "--since @") {
		t.Fatalf("journalctl ran %q, want the second from the saved time", argv)
	}
}

// The position file is the follower's own: it is written by creating a new
// file beside it and renaming that over it, and read only when it is a
// regular file. A symbolic link planted at its name, or at a temporary
// name, is neither written through nor read through.
func TestNodeLogPositionFileDoesNotFollowSymlinks(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, planted := range []string{nodeLogPositionFile, nodeLogPositionFile + ".tmp"} {
		dir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte(`{"cursor":"s=planted"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, planted)); err != nil {
			t.Fatal(err)
		}
		positionFile := filepath.Join(dir, nodeLogPositionFile)

		reader := &nodeLogFollower{positionFile: positionFile, log: quiet}
		reader.loadPosition()
		if reader.pos != (NodeLogPosition{}) {
			t.Fatalf("link at %s: a position was read through a symbolic link: %+v", planted, reader.pos)
		}

		writer := &nodeLogFollower{positionFile: positionFile, log: quiet, pos: NodeLogPosition{Cursor: "s=7", at: time.Now()}}
		writer.savePosition()
		if got, _ := os.ReadFile(victim); string(got) != `{"cursor":"s=planted"}` {
			t.Fatalf("link at %s: saving wrote through the link: %q", planted, got)
		}
		info, err := os.Lstat(positionFile)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("link at %s: the position file after a save: %v %v", planted, info, err)
		}
		reader = &nodeLogFollower{positionFile: positionFile, log: quiet}
		reader.loadPosition()
		if reader.pos.Cursor != "s=7" {
			t.Fatalf("link at %s: position read back = %+v", planted, reader.pos)
		}
	}
}

// A saved cursor that cannot be a journal cursor (a control character, a
// length no cursor has) is not loaded. And a position the stream cannot
// start with at all is dropped, in memory and in the file, so the next
// stream starts as a first one instead of failing the same way for good.
func TestNodeLogFollowDropsAPositionItCannotStartWith(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, cursor := range map[string]string{
		"a NUL":            "s=1\x00i=2",
		"a newline":        "s=1\ni=2",
		"an escape":        "s=1\x1b[0m",
		"longer than any":  "s=" + strings.Repeat("a", nodeLogCursorMax),
		"a leading hyphen": "--user",
		"not ASCII":        "s=\u00e9",
	} {
		positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
		data, err := json.Marshal(savedNodeLogPosition{Cursor: cursor, SinceUS: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(positionFile, data, 0o600); err != nil {
			t.Fatal(err)
		}
		f := &nodeLogFollower{positionFile: positionFile, log: quiet}
		f.loadPosition()
		if f.pos != (NodeLogPosition{}) {
			t.Errorf("a cursor with %s was loaded: %+v", name, f.pos)
		}
	}

	// A position the process cannot be started with (exec refuses an
	// argument with a NUL), however it got into memory.
	revertingJournalctl(t)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, _, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
		if round++; round == 2 {
			cancel()
		}
	})
	f.positionFile = positionFile
	f.pos = NodeLogPosition{Cursor: "s=1\x00", at: time.Now()}
	f.savePosition()
	source := &recordingSource{NodeLogSource: journald{}}
	f.source = source
	f.loaded = true // keep the position given above
	f.run(ctx)
	if len(source.from) != 2 || source.from[0].Cursor != "s=1\x00" || source.from[1] != (NodeLogPosition{}) {
		t.Fatalf("streams started from %+v, want the unusable position dropped after one failure", source.from)
	}
	left := &nodeLogFollower{positionFile: positionFile, log: quiet}
	left.loadPosition()
	if left.pos.Cursor != "" {
		t.Fatalf("the unusable position is still in the file: %+v", left.pos)
	}
}

type recordingSource struct {
	NodeLogSource
	from []NodeLogPosition
}

func (s *recordingSource) Stream(ctx context.Context, units []string, from NodeLogPosition) (io.ReadCloser, error) {
	s.from = append(s.from, from)
	return s.NodeLogSource.Stream(ctx, units, from)
}

// A state directory that cannot be written is said once, not at every save,
// and said again only after a save has worked in between.
func TestNodeLogPositionSaveFailureIsLoggedOnce(t *testing.T) {
	var records bytes.Buffer
	missing := filepath.Join(t.TempDir(), "gone", nodeLogPositionFile)
	f := &nodeLogFollower{positionFile: missing, log: slog.New(slog.NewTextHandler(&records, nil)), pos: NodeLogPosition{Cursor: "s=1"}}
	for i := 0; i < 5; i++ {
		f.savePosition()
	}
	if n := strings.Count(records.String(), "node log position not saved"); n != 1 {
		t.Fatalf("%d records for five failed saves, want 1:\n%s", n, records.String())
	}
	if err := os.MkdirAll(filepath.Dir(missing), 0o755); err != nil {
		t.Fatal(err)
	}
	f.savePosition()
	if err := os.RemoveAll(filepath.Dir(missing)); err != nil {
		t.Fatal(err)
	}
	f.savePosition()
	if n := strings.Count(records.String(), "node log position not saved"); n != 2 {
		t.Fatalf("%d records, want a second one after a save had worked:\n%s", n, records.String())
	}
}

// A journalctl that says nothing at all for a position, three starts in a
// row (it does not take the time format: only systemd 255 was checked), does
// not keep node logs off for good: the position is dropped and the next
// start is a first one. A journalctl that answers, even with nothing new,
// keeps its position.
func TestNodeLogFollowDropsAPositionJournalctlStaysSilentOn(t *testing.T) {
	t.Setenv("JOURNAL_REFUSES_SINCE", "1")
	journal, calls := revertingJournalctl(t)
	appendJournal(t, journal, 1, 2)
	positionFile := filepath.Join(t.TempDir(), nodeLogPositionFile)
	writer := &nodeLogFollower{positionFile: positionFile, log: slog.New(slog.NewTextHandler(io.Discard, nil)), pos: NodeLogPosition{Since: time.Now().Add(-time.Hour)}}
	writer.savePosition()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	round := 0
	f, shipped, _ := followerFor(t, journald{}, func(context.Context, time.Duration) {
		if round++; round == nodeLogQuickEnds+3 {
			cancel()
		}
	})
	f.positionFile = positionFile
	f.run(ctx)
	argv := journalctlCalls(t, calls)
	if len(argv) != nodeLogQuickEnds+3 {
		t.Fatalf("journalctl ran %d times: %q", len(argv), argv)
	}
	for i, call := range argv {
		switch {
		case i < nodeLogQuickEnds && !strings.Contains(call, "--since @"):
			t.Fatalf("start %d: %q, want the saved time", i, call)
		case i == nodeLogQuickEnds && call != "-f -p warning --merge --show-cursor -u docker":
			t.Fatalf("start %d: %q, want a first stream's after %d silent ones", i, call, nodeLogQuickEnds)
		case i > nodeLogQuickEnds && !strings.Contains(call, "--after-cursor s=2"):
			// Nothing new: journalctl answers with the cursor, which is kept.
			t.Fatalf("start %d: %q, want the cursor kept", i, call)
		}
	}
	if got := strings.Join(shipped(), "\n"); got != alerts(1, 2) {
		t.Fatalf("shipped:\n%s", got)
	}
}
