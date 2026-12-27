package session

import (
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func ok(int64) error { return nil }

func keep(q []string, i int, _ int64) (Resolved, error) {
	return Resolved{Queue: q, CurrentIndex: i, CurrentKept: true, DurationMs: 200_000}, nil
}

func reason(t *testing.T, err error) string {
	t.Helper()
	var c *Conflict
	if !errors.As(err, &c) {
		t.Fatalf("want conflict, got %v", err)
	}
	return c.Reason
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func setup() (*clock, *Manager, *User) {
	c := &clock{time.UnixMilli(1_800_000_000_000)}
	m := NewManager(30*time.Second, c.now)
	return c, m, m.User("alice")
}

var a, b = Info{ID: "a"}, Info{ID: "b"}

func TestMoveBackAndForthRejectsEveryOldEpoch(t *testing.T) {
	c, _, u := setup()
	a1 := must[*View](t)(u.Save(a, 0, []string{"x", "y"}, 1, nil, ok))
	if _, _, err := u.Report(a, a1.Epoch, "y", Playing, 50_000, 1); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(4 * time.Second)
	b1 := must[View](t)(u.Claim(b, "a", 0, keep))
	if b1.PositionMs != 54_000 || b1.TrackID != "y" || b1.State != Starting {
		t.Fatalf("bad claim: %+v", b1)
	}
	_, _, err := u.Report(a, a1.Epoch, "y", Playing, 55_000, 1)
	if got := reason(t, err); got != "moved" {
		t.Fatal(got)
	}
	a2 := must[View](t)(u.Claim(a, "b", 0, keep))
	// The case deviceId alone cannot catch: a is owner again, the write is old.
	_, err = u.Save(a, a1.Epoch, []string{"old"}, 0, nil, ok)
	if got := reason(t, err); got != "moved" && got != "superseded" {
		t.Fatal(got)
	}
	if _, _, err := u.Report(a, a2.Epoch, "y", Playing, 56_000, 1); err != nil {
		t.Fatal(err)
	}
}

func TestDevicesPlayIndependently(t *testing.T) {
	_, _, u := setup()
	av := must[*View](t)(u.Save(a, 0, []string{"x"}, 0, nil, ok))
	must[*View](t)(u.Save(b, 0, []string{"z"}, 0, nil, ok))
	if _, _, err := u.Report(a, av.Epoch, "x", Playing, 1, 1); err != nil {
		t.Fatal(err)
	}
	s := must[Snapshot](t)(u.Snapshot(a))
	if len(s.Sessions) != 2 || s.Moved != nil {
		t.Fatalf("%+v", s)
	}
}

func TestPosition(t *testing.T) {
	c, _, u := setup()
	v := must[*View](t)(u.Save(a, 0, []string{"x", "y"}, 0, nil, ok))
	if _, _, err := u.Report(a, v.Epoch, "x", Playing, 1000, 1); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Hour)
	if v = must[*View](t)(u.Save(a, v.Epoch, []string{"x", "y", "z"}, 0, nil, ok)); v.PositionMs != 31_000 {
		t.Fatalf("queue edit must keep position, capped at timeout: %d", v.PositionMs)
	}
	if v = must[*View](t)(u.Save(a, v.Epoch, []string{"x", "y"}, 1, nil, ok)); v.PositionMs != 0 {
		t.Fatalf("new track must start at 0: %d", v.PositionMs)
	}
	late, applied, err := u.Report(a, v.Epoch, "x", Playing, 99_000, 1)
	if err != nil || applied || late.PositionMs != 0 {
		t.Fatalf("late report applied: %+v %v", late, err)
	}
	got := must[View](t)(u.Claim(b, "a", 0, func(q []string, i int, _ int64) (Resolved, error) {
		return Resolved{Queue: []string{"x"}, CurrentIndex: 0}, nil
	}))
	if got.PositionMs != 0 || got.TrackID != "x" {
		t.Fatalf("deleted track: %+v", got)
	}
}

func TestFailedUpstreamChangesNothing(t *testing.T) {
	_, _, u := setup()
	v := must[*View](t)(u.Save(a, 0, []string{"x"}, 0, nil, ok))
	down := errors.New("down")
	if _, err := u.Claim(b, "a", 0, func([]string, int, int64) (Resolved, error) { return Resolved{}, down }); err != down {
		t.Fatal(err)
	}
	if _, err := u.Save(a, v.Epoch, []string{"q"}, 0, nil, func(int64) error { return down }); err != down {
		t.Fatal(err)
	}
	if got, applied, err := u.Report(a, v.Epoch, "x", Playing, 5, 1); err != nil || !applied || got.TrackID != "x" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestClaimMovesOnlyTheExpectedPlayback(t *testing.T) {
	_, _, u := setup()
	seen := must[*View](t)(u.Save(a, 0, []string{"x"}, 0, nil, ok))
	now := must[*View](t)(u.Save(a, 0, []string{"y"}, 0, nil, ok))
	_, err := u.Claim(b, "a", seen.Epoch, keep)
	if got := reason(t, err); got != "superseded" {
		t.Fatal(got)
	}
	if s := must[Snapshot](t)(u.Snapshot(a)); len(s.Sessions) != 1 || s.Sessions[0].Epoch != now.Epoch || s.Moved != nil {
		t.Fatalf("rejected claim changed something: %+v", s)
	}
	if v := must[View](t)(u.Claim(b, "a", now.Epoch, keep)); v.TrackID != "y" {
		t.Fatalf("%+v", v)
	}
	_, err = u.Claim(b, "a", now.Epoch, keep) // retry after a lost response
	if got := reason(t, err); got != "moved" {
		t.Fatal(got)
	}
}

func TestEndingKeepsSharedQueueOfOtherDevices(t *testing.T) {
	_, _, u := setup()
	stored := 0
	store := func(int64) error { stored++; return nil }
	av := must[*View](t)(u.Save(a, 0, []string{"x"}, 0, nil, ok))
	bv := must[*View](t)(u.Save(b, 0, []string{"y"}, 0, nil, ok))
	must[*View](t)(u.Save(a, av.Epoch, nil, 0, nil, store))
	if s := must[Snapshot](t)(u.Snapshot(a)); stored != 0 || len(s.Sessions) != 1 {
		t.Fatalf("stored %d, %+v", stored, s)
	}
	must[*View](t)(u.Save(b, bv.Epoch, nil, 0, nil, store))
	if stored != 1 {
		t.Fatal("the last device must clear the queue")
	}
}

func TestConcurrentClaimsLeaveOneOwner(t *testing.T) {
	_, _, u := setup()
	must[*View](t)(u.Save(a, 0, []string{"x"}, 0, nil, ok))
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 20 {
		wg.Go(func() {
			if _, err := u.Claim(Info{ID: strconv.Itoa(i)}, "a", 0, keep); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			} else if err != ErrNoSession {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if s, _ := u.Snapshot(a); won != 1 || len(s.Sessions) != 1 || s.Moved == nil {
		t.Fatalf("won %d, %+v", won, s)
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	c, m, u := setup()
	path := filepath.Join(t.TempDir(), "state.json")
	old := must[*View](t)(u.Save(a, 0, []string{"x"}, 0, nil, ok))
	moved := must[View](t)(u.Claim(b, "a", 0, keep))
	if err := m.SaveFile(path, false); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(-time.Hour) // clock moved back across the restart
	m = NewManager(30*time.Second, c.now)
	if err := m.Load(path); err != nil {
		t.Fatal(err)
	}
	u = m.User("alice")
	_, _, err := u.Report(a, old.Epoch, "x", Playing, 1, 1)
	if got := reason(t, err); got != "moved" {
		t.Fatal(got)
	}
	v, _, err := u.Report(b, moved.Epoch, "x", Playing, 1, 1)
	if err != nil || v.Revision <= moved.Revision {
		t.Fatalf("%+v %v", v, err)
	}
	_, _, err = NewManager(time.Second, c.now).User("alice").Report(a, old.Epoch, "x", Playing, 1, 1)
	if got := reason(t, err); got != "unknown" {
		t.Fatal(got)
	}
}

func TestDeviceLimit(t *testing.T) {
	c, _, u := setup()
	for i := range maxDevices {
		must[Snapshot](t)(u.Snapshot(Info{ID: strconv.Itoa(i)}))
	}
	if _, err := u.Snapshot(a); err != ErrTooManyDevices {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Minute)
	must[Snapshot](t)(u.Snapshot(a))
}
