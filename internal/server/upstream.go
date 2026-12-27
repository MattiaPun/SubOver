package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MattiaPun/SubOver/internal/session"
)

const apiVersion = "1.16.1"

// apiError is a Subsonic error, either ours or relayed from upstream.
type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *apiError) Error() string { return e.Message }

type queueBody struct {
	Entry []json.RawMessage `json:"entry"`
}

type upstreamResponse struct {
	Status     string    `json:"status"`
	Error      *apiError `json:"error"`
	Extensions []struct {
		Name string `json:"name"`
	} `json:"openSubsonicExtensions"`
	User struct {
		Username string `json:"username"`
	} `json:"user"`
	TokenInfo struct {
		Username string `json:"username"`
	} `json:"tokenInfo"`
	PlayQueue        queueBody `json:"playQueue"`
	PlayQueueByIndex queueBody `json:"playQueueByIndex"`
}

type upstream struct {
	base   *url.URL
	client *http.Client

	mu     sync.Mutex
	caps   map[string]bool
	capsAt time.Time
}

func newUpstream(base *url.URL) *upstream {
	return &upstream{base: base, client: &http.Client{
		Timeout: 5 * time.Second,
		// A redirect would turn POST into GET and could leak credentials.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// caller carries the identity of one client request to upstream calls.
type caller struct {
	up     *upstream
	auth   url.Values
	header http.Header
	caps   map[string]bool
}

func newCaller(up *upstream, r *http.Request) *caller {
	c := &caller{up: up, auth: url.Values{}, header: http.Header{}}
	// Single values only: duplicates could mean one user here and another upstream.
	for _, k := range []string{"u", "p", "t", "s", "jwt", "apiKey", "c", "v"} {
		if r.Form.Has(k) {
			c.auth.Set(k, r.Form.Get(k))
		}
	}

	if !c.auth.Has("v") {
		c.auth.Set("v", apiVersion)
	}

	c.auth.Set("f", "json")
	c.header.Set("User-Agent", r.UserAgent())
	c.header.Set("X-Forwarded-For", forwardedFor(r))
	return c
}

// setDevice lets Navidrome tell devices with the same client apart. Other
// servers ignore the header.
func (c *caller) setDevice(id string) { c.header.Set("X-ND-Client-Unique-Id", id) }

func (c *caller) call(ctx context.Context, endpoint string, params url.Values) (*upstreamResponse, error) {
	form := url.Values{}
	for k, v := range params {
		form[k] = v
	}

	for k, v := range c.auth {
		form[k] = v
	}

	target := c.up.base.JoinPath("rest", endpoint)
	method, body := http.MethodGet, ""
	if c.caps["formPost"] {
		method, body = http.MethodPost, form.Encode()
	} else {
		target.RawQuery = form.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, target.String(), strings.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s: invalid upstream request", endpoint)
	}

	req.Header = c.header.Clone()
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	res, err := c.up.client.Do(req)
	if err != nil {
		// url.Error prints the URL, which contains credentials.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}

		return nil, fmt.Errorf("%s: %w", endpoint, err)
	}

	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, &statusError{endpoint, res.StatusCode}
	}

	var out struct {
		Response upstreamResponse `json:"subsonic-response"`
	}

	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("%s: invalid upstream response: %w", endpoint, err)
	}

	if out.Response.Status != "ok" {
		if out.Response.Error != nil {
			return nil, out.Response.Error
		}

		return nil, fmt.Errorf("%s: upstream status %q", endpoint, out.Response.Status)
	}

	return &out.Response, nil
}

type statusError struct {
	endpoint string
	code     int
}

// missing reports whether the server lacks the endpoint. Other codes, such as
// 429, can be temporary and must not be remembered as "no extensions".
func (e *statusError) missing() bool {
	return e.code == http.StatusNotFound || e.code == http.StatusMethodNotAllowed ||
		e.code == http.StatusGone || e.code == http.StatusNotImplemented
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: upstream HTTP %d", e.endpoint, e.code) }

// authenticate asks upstream who the caller is and learns what it supports.
func (c *caller) authenticate(ctx context.Context) (string, error) {
	var name string
	switch {
	case c.auth.Has("apiKey"):
		res, err := c.call(ctx, "tokenInfo", nil)
		if err != nil {
			return "", err
		}

		name = res.TokenInfo.Username
	case c.auth.Get("u") != "":
		res, err := c.call(ctx, "getUser", url.Values{"username": {c.auth.Get("u")}})
		if err != nil {
			return "", err
		}

		name = res.User.Username
	default:
		return "", &apiError{10, "required parameter is missing: u or apiKey"}
	}

	if name == "" {
		return "", errors.New("upstream did not return a username")
	}

	caps, err := c.capabilities(ctx)
	c.caps = caps
	return name, err
}

func (c *caller) capabilities(ctx context.Context) (map[string]bool, error) {
	up := c.up
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.caps != nil && time.Since(up.capsAt) < time.Hour {
		return up.caps, nil
	}

	caps := map[string]bool{}
	res, err := c.call(ctx, "getOpenSubsonicExtensions", nil)
	var se *statusError
	var ae *apiError
	switch {
	case err == nil:
		for _, e := range res.Extensions {
			caps[e.Name] = true
		}
	case errors.As(err, &ae), errors.As(err, &se) && se.missing():
		// The server has no such endpoint, so it has no extensions.
	default:
		return nil, err
	}

	up.caps, up.capsAt = caps, time.Now()
	return caps, nil
}

func (c *caller) saveQueue(ctx context.Context, ids []string, index int, position int64) error {
	endpoint, params := "savePlayQueue", url.Values{}
	if c.caps["indexBasedQueue"] {
		endpoint = "savePlayQueueByIndex"
	}

	if len(ids) > 0 {
		params["id"] = ids
		params.Set("position", strconv.FormatInt(position, 10))
		if c.caps["indexBasedQueue"] {
			params.Set("currentIndex", strconv.Itoa(index))
		} else {
			params.Set("current", ids[index])
		}
	}

	_, err := c.call(ctx, endpoint, params)
	return err
}

// stop ends the now-playing entry of a device that lost its playback. The play
// is not counted, because the track continues on another device.
func (c *caller) stop(ctx context.Context, deviceID, trackID string, position int64) error {
	old := *c
	old.header = c.header.Clone()
	old.setDevice(deviceID)
	_, err := old.call(ctx, "reportPlayback", url.Values{
		"mediaId": {trackID}, "mediaType": {"song"}, "state": {session.Stopped},
		"positionMs": {strconv.FormatInt(position, 10)}, "ignoreScrobble": {"true"},
	})
	return err
}

func (c *caller) loadQueue(ctx context.Context) ([]json.RawMessage, error) {
	if c.caps["indexBasedQueue"] {
		res, err := c.call(ctx, "getPlayQueueByIndex", nil)
		if err != nil {
			return nil, err
		}

		return res.PlayQueueByIndex.Entry, nil
	}

	res, err := c.call(ctx, "getPlayQueue", nil)
	if err != nil {
		return nil, err
	}

	return res.PlayQueue.Entry, nil
}

// resolve stores the queue upstream and reads it back with song metadata.
// Clients without SubOver support can overwrite the upstream queue between
// both calls, so the result is checked and the exchange is retried once.
func (c *caller) resolve(ctx context.Context, ids []string, index int, position int64) ([]json.RawMessage, session.Resolved, error) {
	for range 2 {
		if err := c.saveQueue(ctx, ids, index, position); err != nil {
			return nil, session.Resolved{}, err
		}

		entries, err := c.loadQueue(ctx)
		if err != nil {
			return nil, session.Resolved{}, err
		}

		if len(entries) == 0 {
			continue
		}

		r, ok, err := match(ids, index, entries)
		if err != nil {
			return nil, session.Resolved{}, err
		}

		if ok {
			return entries, r, nil
		}
	}

	return nil, session.Resolved{}, &apiError{0, "upstream did not return the saved queue; playback was not moved"}
}

// match maps index onto entries, which must be ids minus deleted tracks. If
// the current track was deleted, the next remaining track becomes current.
func match(ids []string, index int, entries []json.RawMessage) (session.Resolved, bool, error) {
	r := session.Resolved{CurrentIndex: len(entries) - 1}
	found := false
	for i, id := range ids {
		n := len(r.Queue)
		if n == len(entries) {
			break
		}

		var song struct {
			ID       string  `json:"id"`
			Duration float64 `json:"duration"`
		}

		if err := json.Unmarshal(entries[n], &song); err != nil {
			return r, false, fmt.Errorf("invalid song in upstream queue: %w", err)
		}

		if song.ID != id {
			continue
		}

		if i >= index && !found {
			found = true
			r.CurrentIndex, r.CurrentKept = n, i == index
			r.DurationMs = int64(song.Duration * 1000)
		}

		r.Queue = append(r.Queue, id)
	}

	return r, len(r.Queue) == len(entries), nil
}
