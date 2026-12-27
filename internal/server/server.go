// Package server proxies an OpenSubsonic server and adds playback handoff.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/MattiaPun/SubOver/internal/session"
)

const (
	extensionName = "playbackHandoff"
	heartbeat     = 10 * time.Second
	maxBody       = 10 << 20
)

type Server struct {
	sessions *session.Manager
	up       *upstream
	proxy    *httputil.ReverseProxy
	done     chan struct{}
	version  string
}

func New(base *url.URL, sessions *session.Manager, version string) *Server {
	s := &Server{sessions: sessions, up: newUpstream(base), done: make(chan struct{}), version: version}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true // pass encodings through untouched
	transport.MaxIdleConnsPerHost = 32
	s.proxy = &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(base)
			p.SetXForwarded()
			p.Out.Header.Set("X-Forwarded-For", forwardedFor(p.In))
			// Keep what a TLS proxy in front of SubOver reported.
			for _, h := range []string{"X-Forwarded-Proto", "X-Forwarded-Host"} {
				if v := p.In.Header.Get(h); v != "" {
					p.Out.Header.Set(h, v)
				}
			}

			if endpoint(p.In) == "getOpenSubsonicExtensions" {
				p.Out.Header.Del("Accept-Encoding") // the body is edited below
			}
		},
		ModifyResponse: advertise,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				slog.Error("proxy request failed", "path", r.URL.Path, "error", err)
			}

			w.WriteHeader(http.StatusBadGateway)
		},
	}

	return s
}

// Close ends all event streams so that the HTTP server can shut down.
func (s *Server) Close() { close(s.done) }

func endpoint(r *http.Request) string {
	name, ok := strings.CutPrefix(r.URL.Path, "/rest/")
	if !ok {
		return ""
	}

	return strings.TrimSuffix(name, ".view")
}

func forwardedFor(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}

	if prior := r.Header.Values("X-Forwarded-For"); len(prior) > 0 {
		return strings.Join(prior, ", ") + ", " + ip
	}

	return ip
}

// advertise adds our extension to JSON getOpenSubsonicExtensions responses.
func advertise(res *http.Response) error {
	if !strings.HasSuffix(strings.TrimSuffix(res.Request.URL.Path, ".view"), "/rest/getOpenSubsonicExtensions") ||
		res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" ||
		!strings.Contains(res.Header.Get("Content-Type"), "json") {
		return nil
	}

	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	_ = res.Body.Close()
	if err != nil {
		return err
	}

	var outer, inner map[string]json.RawMessage
	var list []json.RawMessage
	if json.Unmarshal(body, &outer) == nil && json.Unmarshal(outer["subsonic-response"], &inner) == nil &&
		json.Unmarshal(inner["openSubsonicExtensions"], &list) == nil {
		list = append(list, json.RawMessage(`{"name":"`+extensionName+`","versions":[1]}`))
		inner["openSubsonicExtensions"], _ = json.Marshal(list)
		outer["subsonic-response"], _ = json.Marshal(inner)
		body, _ = json.Marshal(outer)
	}

	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

type request struct {
	*http.Request
	caller *caller
	user   *session.User
	device session.Info
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var handle func(http.ResponseWriter, *request) error
	shared := false // the endpoint also exists upstream
	switch endpoint(r) {
	case "getPlaybackSessions":
		handle = s.getSessions
	case "claimPlayback":
		handle = s.claim
	case "playbackEvents":
		handle = s.events
	case "savePlayQueueByIndex":
		handle, shared = s.saveQueue, true
	case "reportPlayback":
		handle, shared = s.report, true
	case "savePlayQueue":
		shared = true
		handle = func(http.ResponseWriter, *request) error {
			return &apiError{0, "use savePlayQueueByIndex together with deviceId"}
		}
	default:
		s.proxy.ServeHTTP(w, r)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "cannot read request body", http.StatusBadRequest)
		return
	}

	r.Body = io.NopCloser(bytes.NewReader(body))
	formErr := r.ParseForm()
	if shared && !r.Form.Has("deviceId") {
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.proxy.ServeHTTP(w, r)
		return
	}

	if formErr != nil {
		s.writeError(w, r, &apiError{0, "malformed request parameters"})
		return
	}

	req, err := s.prepare(r)
	if err == nil {
		err = handle(w, req)
	}

	if err != nil {
		s.writeError(w, r, err)
	}
}

var deviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func (s *Server) prepare(r *http.Request) (*request, error) {
	if r.Form.Get("f") != "json" {
		return nil, &apiError{0, "playback handoff requires f=json"}
	}

	id := r.Form.Get("deviceId")
	if !deviceIDPattern.MatchString(id) {
		return nil, &apiError{10, "deviceId must be 1 to 64 characters from A-Z a-z 0-9 . _ -"}
	}

	c := newCaller(s.up, r)
	c.setDevice(id)
	name, err := c.authenticate(r.Context())
	if err != nil {
		return nil, err
	}

	return &request{r, c, s.sessions.User(name), session.Info{
		ID: id, Name: label(r.Form.Get("deviceName")), Type: label(r.Form.Get("deviceType")),
	}}, nil
}

// label removes control characters, which could reach another user's terminal.
func label(s string) string {
	runes := []rune(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}

		return -1
	}, s))
	return string(runes[:min(len(runes), 64)])
}

func (r *request) int(name string) (int64, error) {
	n, err := strconv.ParseInt(r.Form.Get(name), 10, 64)
	if err != nil || n < 0 {
		return 0, &apiError{10, name + " must be a non-negative integer"}
	}

	return n, nil
}

func (r *request) epoch(name string) (int64, error) {
	n, err := r.int(name)
	if err == nil && n == 0 {
		err = &apiError{10, name + " must be positive"}
	}

	return n, err
}

func (s *Server) getSessions(w http.ResponseWriter, r *request) error {
	snap, err := r.user.Snapshot(r.device)
	if err != nil {
		return err
	}

	s.writeOK(w, map[string]any{"playbackSessions": snapshotBody(snap)})
	return nil
}

type snapshotJSON struct {
	session.Snapshot
	HeartbeatMs int64 `json:"heartbeatMs"`
}

func snapshotBody(s session.Snapshot) snapshotJSON {
	return snapshotJSON{s, heartbeat.Milliseconds()}
}

func (s *Server) saveQueue(w http.ResponseWriter, r *request) error {
	var epoch, index int64
	var position *int64
	var err error
	if r.Form.Has("epoch") {
		if epoch, err = r.epoch("epoch"); err != nil {
			return err
		}
	}

	ids := r.Form["id"]
	if len(ids) > 0 {
		if index, err = r.int("currentIndex"); err != nil {
			return err
		}

		if index >= int64(len(ids)) {
			return &apiError{10, "currentIndex is outside the queue"}
		}
	}

	if r.Form.Has("position") {
		n, err := r.int("position")
		if err != nil {
			return err
		}

		position = &n
	}

	view, err := r.user.Save(r.device, epoch, ids, int(index), position, func(pos int64) error {
		return r.caller.saveQueue(r.Context(), ids, int(index), pos)
	})
	if err != nil {
		return err
	}

	if view == nil {
		s.writeOK(w, nil)
	} else {
		s.writeOK(w, map[string]any{"playbackSession": view})
	}

	return nil
}

func (s *Server) report(w http.ResponseWriter, r *request) error {
	epoch, err := r.epoch("epoch")
	if err != nil {
		return err
	}

	position, err := r.int("positionMs")
	if err != nil {
		return err
	}

	media, mediaType, state := r.Form.Get("mediaId"), r.Form.Get("mediaType"), r.Form.Get("state")
	if media == "" || mediaType == "" {
		return &apiError{10, "mediaId and mediaType are required"}
	}

	switch state {
	case session.Starting, session.Playing, session.Paused, session.Stopped:
	default:
		return &apiError{10, "state must be starting, playing, paused or stopped"}
	}

	rate := 1.0
	if r.Form.Has("playbackRate") {
		rate, err = strconv.ParseFloat(r.Form.Get("playbackRate"), 64)
		if err != nil || math.IsNaN(rate) || rate <= 0 || rate > 100 {
			return &apiError{10, "playbackRate must be a number above 0 and at most 100"}
		}
	}

	view, applied, err := r.user.Report(r.device, epoch, media, state, position, rate)
	if err != nil {
		return err
	}

	if applied && r.caller.caps["playbackReport"] {
		params := url.Values{}
		for _, k := range []string{"mediaId", "mediaType", "positionMs", "state", "playbackRate", "ignoreScrobble"} {
			if r.Form.Has(k) {
				params.Set(k, r.Form.Get(k))
			}
		}

		// Now-playing display upstream is best effort; the session is already updated.
		if _, err := r.caller.call(r.Context(), "reportPlayback", params); err != nil {
			slog.Warn("could not forward playback report", "error", err)
		}
	}

	s.writeOK(w, map[string]any{"playbackSession": view})
	return nil
}

func (s *Server) claim(w http.ResponseWriter, r *request) error {
	from := r.Form.Get("fromDeviceId")
	if from == "" {
		return &apiError{10, "fromDeviceId is required"}
	}

	var epoch int64
	var err error
	if r.Form.Has("fromEpoch") {
		if epoch, err = r.epoch("fromEpoch"); err != nil {
			return err
		}
	}

	var entries []json.RawMessage
	var track string
	var stoppedAt int64
	view, err := r.user.Claim(r.device, from, epoch, func(ids []string, index int, position int64) (session.Resolved, error) {
		var res session.Resolved
		var err error
		track, stoppedAt = ids[index], position
		entries, res, err = r.caller.resolve(r.Context(), ids, index, position)
		return res, err
	})
	if err != nil {
		return err
	}

	slog.Info("playback moved", "from", from, "to", r.device.ID)
	if from != r.device.ID && r.caller.caps["playbackReport"] {
		// The move is done, so finish this even if the client disconnects.
		if err := r.caller.stop(context.WithoutCancel(r.Context()), from, track, stoppedAt); err != nil {
			slog.Warn("could not end now playing on the old device", "error", err)
		}
	}

	s.writeOK(w, map[string]any{"playbackSession": struct {
		session.View
		Entry []json.RawMessage `json:"entry"`
	}{view, entries}})
	return nil
}

func (s *Server) writeOK(w http.ResponseWriter, fields map[string]any) { s.write(w, "ok", fields) }

func (s *Server) write(w http.ResponseWriter, status string, fields map[string]any) {
	body := map[string]any{
		"status": status, "version": apiVersion, "type": "subover", "serverVersion": s.version, "openSubsonic": true,
	}

	for k, v := range fields {
		body[k] = v
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": body})
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	var conflict *session.Conflict
	fields := map[string]any{}
	switch {
	case errors.As(err, &ae):
	case errors.As(err, &conflict):
		ae = &apiError{0, conflict.Error()}
		fields["playbackConflict"] = conflict
	case errors.Is(err, session.ErrNoSession):
		ae = &apiError{70, err.Error()}
	case errors.Is(err, session.ErrTooManyDevices):
		ae = &apiError{0, err.Error()}
	case errors.Is(err, context.Canceled):
		return
	default:
		slog.Error("request failed", "path", r.URL.Path, "error", err)
		ae = &apiError{0, "upstream server request failed"}
	}

	fields["error"] = ae
	s.write(w, "failed", fields)
}
