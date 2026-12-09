package tasks

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"
)

// brokenReader serves what it has, then fails as a connection reset by
// receptor going away.
type brokenReader struct{ r io.Reader }

func (b *brokenReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err == io.EOF {
		return n, syscall.ECONNRESET
	}
	return n, err
}

// The streamer tells a stream that broke off before the worker's eof line
// from one the worker ended, and from a bad line in a stream that goes on.
func TestProcessWorkerStreamTellsACutStream(t *testing.T) {
	running := `{"status": "running"}` + "\n" + `{"uuid": "u1", "counter": 1, "event": "playbook_on_start", "stdout": ""}` + "\n"
	cases := []struct {
		name string
		in   io.Reader
		cut  bool
	}{
		{"the worker's end", strings.NewReader(running + `{"eof": true}`), false},
		{"the next read comes back empty", strings.NewReader(running), true},
		{"cut inside a line", strings.NewReader(running + `{"event": "runner_on_ok", "cou`), true},
		{"a reset", &brokenReader{strings.NewReader(running)}, true},
		{"cut inside the artifacts archive", strings.NewReader(running + `{"zipfile": 3000}` + "\n" + "UEsDBBQAAAAI"), true},
		{"a whole bad line", strings.NewReader(running + "Traceback (most recent call last):\n" + `{"eof": true}`), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := processWorkerStream(c.in, t.TempDir(), nil, func(runnerEvent) {}, func(string, ...any) {})
			if res.cut != c.cut {
				t.Errorf("cut = %v, want %v (%+v)", res.cut, c.cut, res)
			}
			if res.cut && res.gotEOF {
				t.Errorf("a cut stream has no eof: %+v", res)
			}
		})
	}
}

// A launch whose stream breaks off while its work goes on is left to the
// next monitor, as a shutdown would have left it: on a Kubernetes rollout
// receptor, in its own container of the task pod, exits before this task
// has had its own signal. Work that is over, or that a shutdown would not
// leave running either, ends here as before.
func TestReadWorkLeavesACutStreamToTheNextMonitor(t *testing.T) {
	// No "starting" line: the hold would record it on the lease, in a
	// database; whether the worker started is set on the hold instead.
	stream := `{"status": "running"}` + "\n" + `{"uuid": "u1", "counter": 1, "event": "playbook_on_start", "stdout": ""}` + "\n"
	running := func() (bool, error) { return true, nil }
	cases := []struct {
		name      string
		in        string
		live      func() (bool, error)
		notLeased bool
		noDetach  bool
		resuming  bool
		notStart  bool
		want      readOutcome
		reason    string
	}{
		{name: "work still running", in: stream, live: running, want: readDetached, reason: "still running"},
		{name: "receptor gone", in: stream, live: func() (bool, error) { return false, errors.New("dial unix receptor.sock: connection refused") }, want: readDetached, reason: "connection refused"},
		{name: "work over", in: stream, live: func() (bool, error) { return false, nil }, want: readDone},
		{name: "a project update", in: stream, live: running, noDetach: true, want: readDone},
		{name: "worker never started", in: stream, live: running, notStart: true, want: readDone},
		{name: "no lease", in: stream, live: running, notLeased: true, want: readDone},
		{name: "a resumed read", in: stream, live: running, resuming: true, want: readDone},
		{name: "the worker reported a cancel", in: stream + `{"status": "canceled"}` + "\n", live: running, want: readDone},
		{name: "a cancel, then a line cut off", in: stream + `{"status": "canceled"}` + "\n" + `{"event": "runner_on_ok", "cou`, live: running, want: readDone},
		{name: "a cancel, then a short archive", in: stream + `{"status": "canceled"}` + "\n" + `{"zipfile": 3000}` + "\n" + "UEsDBBQAAAAI", live: running, want: readDone},
		{name: "the worker's end", in: stream + `{"status": "successful", "rc": 0}` + "\n" + `{"eof": true}`, live: running, want: readDone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &Dispatcher{Log: slog.New(slog.DiscardHandler)}
			h := &monitorHold{d: d, jobID: 7, leased: !c.notLeased, canDetach: !c.noDetach, resuming: c.resuming}
			if !c.notStart {
				h.workerStarted.Store(true)
				h.workerStartedRecorded.Store(true)
			}
			w := workReader{r: strings.NewReader(c.in), interrupt: func() {}, stop: func() bool { return true }, live: c.live}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			sr := h.readWork(ctx, ctx, w, t.TempDir(), nil, func(runnerEvent) {}, func(string, ...any) {})
			if h.outcome != c.want {
				t.Fatalf("outcome = %v, want %v (%+v)", h.outcome, c.want, sr)
			}
			switch {
			case c.want == readDetached && (!strings.Contains(h.detachReason, "broke off") || !strings.Contains(h.detachReason, c.reason)):
				t.Errorf("detach reason %q", h.detachReason)
			case c.want == readDone && h.detachReason != "":
				t.Errorf("detach reason %q on a job that ends here", h.detachReason)
			}
		})
	}
}

// A resume counts the events it could neither find saved nor read: what
// the kubelet rotated away before the read got to it.
func TestLostEvents(t *testing.T) {
	set := func(cs ...int64) map[int64]bool {
		m := map[int64]bool{}
		for _, c := range cs {
			m[c] = true
		}
		return m
	}
	cases := []struct {
		name           string
		highest        int64
		dispatched     map[int64]bool
		saved          map[int64]bool
		missing, total int64
	}{
		{"nothing lost", 5, set(4, 5), set(1, 2, 3), 0, 5},
		{"a gap before what was read", 7, set(5, 6, 7), set(1, 2), 2, 7},
		{"a gap in what was read", 7, set(3, 6, 7), set(1, 2), 2, 7},
		// Saved by the task that read before, after this read began
		{"saved meanwhile", 7, set(3, 4, 5, 6, 7), set(1, 2, 3, 4), 0, 7},
		// What was left of the output held no event past the saved ones
		{"a gap between saved events", 0, nil, set(1, 2, 5), 2, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			missing, total := lostEvents(resumeTally{highest: c.highest, dispatched: c.dispatched}, c.saved)
			if missing != c.missing || total != c.total {
				t.Errorf("lostEvents = %d of %d, want %d of %d", missing, total, c.missing, c.total)
			}
		})
	}
	if msg := lostEventsExplanation(2, 7, "pod"); !strings.HasPrefix(msg, "2 of the job's 7 events were lost") || !strings.Contains(msg, "rotated") {
		t.Errorf("pod explanation %q", msg)
	}
	if msg := lostEventsExplanation(2, 7, "receptor"); strings.Contains(msg, "rotated") {
		t.Errorf("receptor explanation %q", msg)
	}
}

// A followed pod log is reopened after 10 seconds of silence, or sooner
// when JOB_MONITOR_STREAM_IDLE_SECONDS is shorter: a follow the kubelet
// left behind in a rotated log file moves on to the current one before
// that is rotated away as well.
func TestPodLogIdle(t *testing.T) {
	t.Setenv("JOB_MONITOR_STREAM_IDLE_SECONDS", "120")
	if got := podLogIdle(); got != 10*time.Second {
		t.Errorf("podLogIdle = %v", got)
	}
	t.Setenv("JOB_MONITOR_STREAM_IDLE_SECONDS", "4")
	if got := podLogIdle(); got != 4*time.Second {
		t.Errorf("podLogIdle = %v", got)
	}
}

// A launch that detached from its work while this process goes on leaves
// the job to the sweep, which may resume it here before the launch has
// cleaned up: the launch's cleanup leaves the resumed task registered, so
// a cancel, direct or by the cancel-flag poll, still reaches it.
func TestUnregisterLeavesATaskRegisteredAgain(t *testing.T) {
	d := &Dispatcher{}
	var launchCanceled, resumeCanceled bool
	launch := d.register(7, func() { launchCanceled = true })
	resume := d.register(7, func() { resumeCanceled = true })
	d.unregister(7, launch)
	if !d.isRunning(7) || len(d.runningIDs()) != 1 {
		t.Fatal("the launch's cleanup took the resumed task with it")
	}
	d.cancel(7)
	if !resumeCanceled || launchCanceled {
		t.Errorf("cancel reached the launch %v, the resume %v", launchCanceled, resumeCanceled)
	}
	d.unregister(7, resume)
	if d.isRunning(7) {
		t.Error("the resume's cleanup left it registered")
	}
}
