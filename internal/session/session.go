// Package session tracks one playback session per device and moves sessions
// between the devices of a user. It knows nothing about HTTP.
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	Starting = "starting"
	Playing  = "playing"
	Paused   = "paused"
	Stopped  = "stopped"
)

const maxDevices = 32

var (
	ErrNoSession      = errors.New("source device has no playback to move")
	ErrTooManyDevices = errors.New("too many devices online for this user")
)

// Conflict rejects a write whose epoch is not the device's current one.
type Conflict struct {
	// Reason is "moved" (another device took this playback), "superseded"
	// (this device started a newer playback) or "unknown" (state was lost).
	Reason  string `json:"reason"`
	MovedTo string `json:"movedToDeviceId,omitempty"`
}

func (c *Conflict) Error() string { return "playback epoch rejected: " + c.Reason }

type Playback struct {
	Epoch        int64     `json:"epoch"`    // changes when a playback starts or moves
	Revision     int64     `json:"revision"` // increases on every accepted write
	UpdatedAt    time.Time `json:"updatedAt"`
	State        string    `json:"state"`
	Queue        []string  `json:"queue"`
	CurrentIndex int       `json:"currentIndex"`
	PositionMs   int64     `json:"positionMs"`
	PlaybackRate float64   `json:"playbackRate"`
}

// Moved records the last playback that was taken away from a device.
type Moved struct {
	Epoch      int64  `json:"epoch"`
	ToDeviceID string `json:"toDeviceId"`
}

type Info struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

type device struct {
	Info
	LastSeen time.Time `json:"lastSeen"`
	Playback *Playback `json:"playback,omitempty"`
	Moved    *Moved    `json:"moved,omitempty"`
	streams  int
}

// View is the client-facing form of a playback. PositionMs is current as of
// the moment the view was made.
type View struct {
	DeviceID     string    `json:"deviceId"`
	DeviceName   string    `json:"deviceName,omitempty"`
	DeviceType   string    `json:"deviceType,omitempty"`
	Online       bool      `json:"online"`
	Epoch        int64     `json:"epoch"`
	Revision     int64     `json:"revision"`
	State        string    `json:"state"`
	TrackID      string    `json:"trackId"`
	CurrentIndex int       `json:"currentIndex"`
	QueueLength  int       `json:"queueLength"`
	PositionMs   int64     `json:"positionMs"`
	PlaybackRate float64   `json:"playbackRate"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Snapshot is everything one device needs to know.
type Snapshot struct {
	DeviceID string `json:"deviceId"`
	Moved    *Moved `json:"moved,omitempty"`
	Sessions []View `json:"sessions"`
}

type Manager struct {
	timeout time.Duration
	now     func() time.Time
	mu      sync.Mutex
	users   map[string]*User
	counter int64
	dirty   atomic.Bool
}

// User holds the devices of one user.
//
// The mutex is held during upstream queue calls, so that the upstream queue and
// the sessions change in the same order. A slow upstream only delays this user.
type User struct {
	m       *Manager
	mu      sync.Mutex
	devices map[string]*device
	subs    map[chan struct{}]struct{}
}

func NewManager(timeout time.Duration, now func() time.Time) *Manager {
	return &Manager{timeout: timeout, now: now, users: map[string]*User{}}
}

func (m *Manager) User(name string) *User {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.users[name]
	if u == nil {
		u = m.newUser()
		m.users[name] = u
	}

	return u
}

func (m *Manager) newUser() *User {
	return &User{m: m, devices: map[string]*device{}, subs: map[chan struct{}]struct{}{}}
}

// next returns an increasing number. It starts at Unix milliseconds, so it
// stays ahead of values handed out before a restart.
func (m *Manager) next() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counter = max(m.counter+1, m.now().UnixMilli())
	return m.counter
}

func (u *User) online(d *device) bool {
	return d.streams > 0 || u.m.now().Sub(d.LastSeen) < u.m.timeout
}

func (u *User) touch(info Info) (*device, error) {
	d := u.devices[info.ID]
	if d == nil {
		if len(u.devices) >= maxDevices {
			var oldest *device
			for _, c := range u.devices {
				if !u.online(c) && (oldest == nil || c.LastSeen.Before(oldest.LastSeen)) {
					oldest = c
				}
			}

			if oldest == nil {
				return nil, ErrTooManyDevices
			}

			delete(u.devices, oldest.ID)
		}

		d = &device{Info: info}
		u.devices[info.ID] = d
	}

	if info.Name != "" {
		d.Name = info.Name
	}

	if info.Type != "" {
		d.Type = info.Type
	}

	d.LastSeen = u.m.now()
	u.m.dirty.Store(true)
	return d, nil
}

// position estimates where playback is now. Only the server clock is used.
// The estimate stops growing when the device has been silent for the timeout.
func (u *User) position(p *Playback) int64 {
	if p.State != Playing {
		return p.PositionMs
	}

	elapsed := min(max(u.m.now().Sub(p.UpdatedAt), 0), u.m.timeout)
	return p.PositionMs + int64(float64(elapsed.Milliseconds())*p.PlaybackRate)
}

func (u *User) view(d *device) View {
	p := d.Playback
	return View{
		DeviceID: d.ID, DeviceName: d.Name, DeviceType: d.Type, Online: u.online(d),
		Epoch: p.Epoch, Revision: p.Revision, State: p.State,
		TrackID: p.Queue[p.CurrentIndex], CurrentIndex: p.CurrentIndex, QueueLength: len(p.Queue),
		PositionMs: u.position(p), PlaybackRate: p.PlaybackRate, UpdatedAt: p.UpdatedAt,
	}
}

func (u *User) notify() {
	for ch := range u.subs {
		select {
		case ch <- struct{}{}:
		default: // a wake-up is already pending; it will read the newest state
		}
	}
}

func (u *User) othersHavePlayback(d *device) bool {
	for _, o := range u.devices {
		if o != d && o.Playback != nil {
			return true
		}
	}

	return false
}

func (d *device) check(epoch int64) error {
	switch {
	case d.Playback != nil && d.Playback.Epoch == epoch:
		return nil
	case d.Moved != nil && d.Moved.Epoch == epoch:
		return &Conflict{Reason: "moved", MovedTo: d.Moved.ToDeviceID}
	case d.Playback != nil && epoch < d.Playback.Epoch, d.Moved != nil && epoch < d.Moved.Epoch:
		return &Conflict{Reason: "superseded"}
	}

	return &Conflict{Reason: "unknown"}
}

// Save replaces the queue of a device. Epoch 0 starts a new playback. A nil
// position keeps the current position if the current track did not change.
// An empty queue ends the playback and returns a nil view. store runs before
// the change is committed; if it fails, nothing changes. It is skipped for an
// empty queue while another device has a playback, because all devices share
// the queue upstream.
func (u *User) Save(info Info, epoch int64, queue []string, index int, position *int64,
	store func(position int64) error) (*View, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d, err := u.touch(info)
	if err != nil {
		return nil, err
	}

	if epoch != 0 {
		if err := d.check(epoch); err != nil {
			return nil, err
		}
	}

	next := Playback{Epoch: epoch, State: Starting, PlaybackRate: 1, Queue: queue, CurrentIndex: index}
	if epoch != 0 {
		old := d.Playback
		next.State, next.PlaybackRate = old.State, old.PlaybackRate
		if len(queue) > 0 && old.Queue[old.CurrentIndex] == queue[index] {
			next.PositionMs = u.position(old)
		}
	}

	if position != nil {
		next.PositionMs = *position
	}

	if len(queue) > 0 || !u.othersHavePlayback(d) {
		if err := store(next.PositionMs); err != nil {
			return nil, err
		}
	}

	defer u.notify()
	if len(queue) == 0 {
		d.Playback = nil
		return nil, nil
	}

	next.Revision = u.m.next()
	if epoch == 0 {
		next.Epoch = next.Revision
	}

	next.UpdatedAt = u.m.now()
	d.Playback = &next
	v := u.view(d)
	return &v, nil
}

// Report updates position and state. applied is false when trackID is not the
// current track, which means the report is late.
func (u *User) Report(info Info, epoch int64, trackID, state string, position int64, rate float64) (v View, applied bool, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d, err := u.touch(info)
	if err != nil {
		return v, false, err
	}

	if err := d.check(epoch); err != nil {
		return v, false, err
	}

	p := d.Playback
	if p.Queue[p.CurrentIndex] != trackID {
		return u.view(d), false, nil
	}

	changed := p.State != state
	p.State, p.PositionMs, p.PlaybackRate = state, position, rate
	p.UpdatedAt, p.Revision = u.m.now(), u.m.next()
	if changed {
		u.notify()
	}

	return u.view(d), true, nil
}

// Resolved is a queue as the upstream server knows it now.
type Resolved struct {
	Queue        []string
	CurrentIndex int
	CurrentKept  bool  // false if the current track no longer exists
	DurationMs   int64 // of the current track, 0 if unknown
}

// Claim moves the playback of device from to the calling device. Ownership
// moves only if resolve succeeds. Claiming from itself renews the epoch, which
// lets a restarted client continue its own playback. If epoch is not 0, only
// the playback with that epoch is moved.
func (u *User) Claim(info Info, from string, epoch int64,
	resolve func(queue []string, index int, position int64) (Resolved, error)) (View, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d, err := u.touch(info)
	if err != nil {
		return View{}, err
	}

	src := u.devices[from]
	if src != nil && epoch != 0 {
		if err := src.check(epoch); err != nil {
			return View{}, err
		}
	}

	if src == nil || src.Playback == nil {
		return View{}, ErrNoSession
	}

	p := src.Playback
	r, err := resolve(p.Queue, p.CurrentIndex, u.position(p))
	if err != nil {
		return View{}, err
	}

	next := Playback{
		State: Paused, Queue: r.Queue, CurrentIndex: r.CurrentIndex,
		PlaybackRate: p.PlaybackRate, UpdatedAt: u.m.now(),
	}

	if p.State == Playing || p.State == Starting {
		next.State = Starting
	}

	if r.CurrentKept {
		next.PositionMs = u.position(p) // again: resolve took time
		if r.DurationMs > 0 {
			next.PositionMs = min(next.PositionMs, r.DurationMs)
		}
	}

	next.Epoch = u.m.next()
	next.Revision = next.Epoch
	if src != d {
		src.Moved = &Moved{Epoch: p.Epoch, ToDeviceID: d.ID}
		src.Playback = nil
	}

	d.Playback = &next
	u.notify()
	return u.view(d), nil
}

func (u *User) Snapshot(info Info) (Snapshot, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d, err := u.touch(info)
	if err != nil {
		return Snapshot{}, err
	}

	return u.snapshot(d), nil
}

func (u *User) snapshot(d *device) Snapshot {
	s := Snapshot{DeviceID: d.ID, Moved: d.Moved, Sessions: []View{}}
	for _, o := range u.devices {
		if o.Playback != nil {
			s.Sessions = append(s.Sessions, u.view(o))
		}
	}

	sort.Slice(s.Sessions, func(i, j int) bool { return s.Sessions[i].DeviceID < s.Sessions[j].DeviceID })
	return s
}

// Subscribe marks the device online and returns a wake-up channel. After each
// wake-up, call read for the newest state.
func (u *User) Subscribe(info Info) (wake <-chan struct{}, read func() Snapshot, cancel func(), err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	d, err := u.touch(info)
	if err != nil {
		return nil, nil, nil, err
	}

	d.streams++
	u.notify()
	ch := make(chan struct{}, 1)
	ch <- struct{}{} // the first event is the current state
	u.subs[ch] = struct{}{}
	read = func() Snapshot {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.snapshot(d)
	}

	cancel = func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		d.streams--
		d.LastSeen = u.m.now()
		delete(u.subs, ch)
		u.notify()
	}

	return ch, read, cancel, nil
}

// Load reads a state file written by SaveFile. A missing file is not an error.
func (m *Manager) Load(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	var users map[string]map[string]*device
	if err := json.Unmarshal(data, &users); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for name, devices := range users {
		u := m.newUser()
		for id, d := range devices {
			if d == nil {
				return fmt.Errorf("parse %s: empty device %q", path, id)
			}

			if p := d.Playback; p != nil {
				if p.CurrentIndex < 0 || p.CurrentIndex >= len(p.Queue) {
					return fmt.Errorf("parse %s: device %q has an invalid index", path, id)
				}

				m.counter = max(m.counter, p.Epoch, p.Revision)
			}

			if d.Moved != nil {
				m.counter = max(m.counter, d.Moved.Epoch)
			}

			u.devices[id] = d
		}

		m.users[name] = u
	}

	return nil
}

// SaveFile writes all sessions atomically. It does nothing if nothing changed
// since the last call, unless force is set.
func (m *Manager) SaveFile(path string, force bool) (err error) {
	if !m.dirty.Swap(false) && !force {
		return nil
	}

	defer func() {
		if err != nil {
			m.dirty.Store(true)
		}
	}()
	m.mu.Lock()
	users := make(map[string]*User, len(m.users))
	for name, u := range m.users {
		users[name] = u
	}

	m.mu.Unlock()

	out := make(map[string]json.RawMessage, len(users))
	for name, u := range users {
		u.mu.Lock()
		out[name], err = json.Marshal(u.devices)
		u.mu.Unlock()
		if err != nil {
			return err
		}
	}

	data, err := json.Marshal(out)
	if err != nil {
		return err
	}

	f, err := os.CreateTemp(filepath.Dir(path), ".subover-*") // mode 0600
	if err != nil {
		return err
	}

	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return err
	}

	return os.Rename(f.Name(), path)
}
