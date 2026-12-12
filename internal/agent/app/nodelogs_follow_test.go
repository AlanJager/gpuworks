package app

import (
	"bytes"
	"context"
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
// real one does when it cannot watch the journal (no inotify instance left):
// it writes "Insufficient watch descriptors available. Reverting to -n." to
// its standard error, shows entries and exits 0. As the real one, -f without
// a position shows the last 10 entries; --after-cursor shows the entries
// after that cursor and fails (exit 1, "Failed to seek to cursor") on a
// cursor it does not know; --show-cursor ends the output with the cursor of
// the last entry shown, and with "-- No entries --" and no cursor when it
// showed none. The journal is the returned file, one entry a line; an
// entry's cursor is "s=<its line number>". calls records each argv.
func revertingJournalctl(t *testing.T) (journal, calls string) {
	t.Helper()
	dir := t.TempDir()
	journal, calls = filepath.Join(dir, "journal"), filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$@" >> '` + calls + `'
after=""
while [ $# -gt 0 ]; do
  case "$1" in
    --after-cursor) after="$2"; shift ;;
    --since) echo "this journalctl stand-in keeps no times: --since is not served" >&2; exit 2 ;;
  esac
  shift
done
echo "Insufficient watch descriptors available. Reverting to -n." >&2
total=$(wc -l < '` + journal + `')
if [ -n "$after" ]; then
  case "$after" in
    s=[0-9]*) first=$(( ${after#s=} + 1 )) ;;
    *) echo "Failed to seek to cursor: Invalid argument" >&2; exit 1 ;;
  esac
else
  first=$(( total - 9 ))
  [ "$first" -lt 1 ] && first=1
fi
if [ "$first" -gt "$total" ]; then
  echo "-- No entries --"
  exit 0
fi
sed -n "${first},${total}p" '` + journal + `'
echo "-- cursor: s=${total}"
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

func appendJournal(t *testing.T, journal string, from, to int) {
	t.Helper()
	f, err := os.OpenFile(journal, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := from; i <= to; i++ {
		fmt.Fprintf(f, "dockerd[1]: level=warning msg=\"alert %d\"\n", i)
	}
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
// as they come, and none of journalctl's own closing lines.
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
			appendJournal(t, journal, 13, 14)
		case 2: // nothing new before the third stream
		case 3:
			cancel()
		}
	})
	f.run(ctx)

	got := shipped()
	var want []string
	for i := 3; i <= 14; i++ { // the first stream shows the last 10 of 12
		want = append(want, fmt.Sprintf("dockerd[1]: level=warning msg=\"alert %d\"", i))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("shipped:\n%s\nwant each alert once:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	argv := journalctlCalls(t, calls)
	wantArgv := []string{
		"-f -p warning --merge --show-cursor -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=12 -u docker",
		"-f -p warning --merge --show-cursor --after-cursor s=14 -u docker",
	}
	if strings.Join(argv, "\n") != strings.Join(wantArgv, "\n") {
		t.Fatalf("journalctl ran %q, want %q", argv, wantArgv)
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
	if !strings.Contains(log, "code="+proto.ErrorNodeLogFollowBroken) || !strings.Contains(log, "restarts=3") || !strings.Contains(log, "next_follow_in=2m0s") {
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
	if log := records.String(); !strings.Contains(log, "Insufficient watch descriptors available. Reverting to -n.") || !strings.Contains(log, "code="+proto.ErrorNodeLogFollowBroken) {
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

// A stream that starts from a time names it to journalctl in local time with
// microseconds; one from a cursor names the cursor; the first names neither.
func TestJournalctlArgsNameThePosition(t *testing.T) {
	since := time.Date(2026, 12, 9, 15, 4, 5, 123456000, time.Local)
	for _, c := range []struct {
		from NodeLogPosition
		want string
	}{
		{NodeLogPosition{}, "-f -p warning --merge --show-cursor -u docker"},
		{NodeLogPosition{Cursor: "s=1;i=2"}, "-f -p warning --merge --show-cursor --after-cursor s=1;i=2 -u docker"},
		{NodeLogPosition{Since: since}, "-f -p warning --merge --show-cursor --since 2026-12-09 15:04:05.123456 -u docker"},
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
