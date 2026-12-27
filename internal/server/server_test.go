package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MattiaPun/SubOver/internal/session"
)

// fake is an OpenSubsonic server with one shared queue per server.
type fake struct {
	mu         sync.Mutex
	extensions string
	noExtCode  int // HTTP status if extensions is empty; default 404
	queue      []string
	deleted    string
	reports    []string
	calls      []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/music/rest/"), ".view")
	f.calls = append(f.calls, r.Method+" "+name)
	w.Header().Set("Content-Type", "application/json")
	reply := func(s string) { _, _ = fmt.Fprintf(w, `{"subsonic-response":{"status":"ok"%s}}`, s) }
	if name == "getOpenSubsonicExtensions" {
		if f.extensions == "" {
			w.WriteHeader(max(f.noExtCode, 404))
			return
		}
		reply(`,"openSubsonicExtensions":` + f.extensions)
		return
	}
	if r.Form.Get("p") != "secret" && r.Form.Get("apiKey") != "key" {
		_, _ = fmt.Fprint(w, `{"subsonic-response":{"status":"failed","error":{"code":40,"message":"Wrong username or password"}}}`)
		return
	}
	switch name {
	case "getUser":
		reply(`,"user":{"username":"alice"}`)
	case "tokenInfo":
		reply(`,"tokenInfo":{"username":"alice"}`)
	case "savePlayQueue", "savePlayQueueByIndex":
		f.queue = r.Form["id"]
		reply("")
	case "getPlayQueue", "getPlayQueueByIndex":
		var e []string
		for _, id := range f.queue {
			if id != f.deleted {
				e = append(e, fmt.Sprintf(`{"id":%q,"title":"T","duration":100}`, id))
			}
		}
		key := "playQueue"
		if name == "getPlayQueueByIndex" {
			key = "playQueueByIndex"
		}
		reply(`,"` + key + `":{"entry":[` + strings.Join(e, ",") + `]}`)
	case "reportPlayback":
		f.reports = append(f.reports, strings.Join([]string{r.Header.Get("X-ND-Client-Unique-Id"),
			r.Form.Get("mediaId"), r.Form.Get("state"), r.Form.Get("positionMs"), r.Form.Get("ignoreScrobble")}, " "))
		reply("")
	case "stream":
		w.Header().Set("Content-Type", "audio/mpeg")
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader("0123456789"))
	default:
		reply("")
	}
}

const fullExtensions = `[{"name":"formPost","versions":[1]},{"name":"indexBasedQueue","versions":[1]},{"name":"playbackReport","versions":[1]}]`

func start(t *testing.T, f *fake) *httptest.Server {
	up := httptest.NewServer(f)
	t.Cleanup(up.Close)
	base, _ := url.Parse(up.URL + "/music")
	srv := httptest.NewServer(New(base, session.NewManager(30*time.Second, time.Now), "test"))
	t.Cleanup(srv.Close)
	return srv
}

type reply struct {
	Status  string
	Error   *apiError
	Session struct {
		session.View
		Entry []struct{ ID, Title string }
	} `json:"playbackSession"`
	Conflict *session.Conflict `json:"playbackConflict"`
}

func post(t *testing.T, srv *httptest.Server, endpoint, query string) reply {
	t.Helper()
	form, _ := url.ParseQuery("u=alice&p=secret&c=test&v=1.16.1&f=json&" + query)
	res, err := http.PostForm(srv.URL+"/rest/"+endpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out struct {
		R reply `json:"subsonic-response"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.R
}

func TestHandoff(t *testing.T) {
	for name, ext := range map[string]string{"all extensions": fullExtensions, "no extensions": ""} {
		t.Run(name, func(t *testing.T) {
			f := &fake{extensions: ext}
			srv := start(t, f)
			saved := post(t, srv, "savePlayQueueByIndex", "deviceId=a&deviceName=lap%1Btop&id=x&id=y&id=x&currentIndex=2")
			epoch := fmt.Sprint(saved.Session.Epoch)
			if saved.Status != "ok" || saved.Session.DeviceName != "laptop" {
				t.Fatalf("%+v", saved)
			}

			res, err := http.Get(srv.URL + "/rest/playbackEvents?u=alice&p=secret&c=t&v=1&f=json&deviceId=a")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			events := bufio.NewScanner(res.Body)
			next := func() (s session.Snapshot) {
				for events.Scan() {
					if data, ok := strings.CutPrefix(events.Text(), "data: "); ok {
						if err := json.Unmarshal([]byte(data), &s); err != nil {
							t.Fatal(err)
						}
						return s
					}
				}
				t.Fatal("event stream ended")
				return
			}
			if s := next(); len(s.Sessions) != 1 || s.Moved != nil {
				t.Fatalf("%+v", s)
			}

			post(t, srv, "reportPlayback", "deviceId=a&mediaId=x&mediaType=song&positionMs=42000&state=paused&epoch="+epoch)
			f.mu.Lock()
			f.deleted, f.queue = "y", []string{"legacy"} // legacy client wrote, one track deleted
			f.mu.Unlock()
			if r := post(t, srv, "claimPlayback", "deviceId=b&fromDeviceId=a&fromEpoch=1"); r.Conflict == nil || r.Conflict.Reason != "superseded" {
				t.Fatalf("%+v", r)
			}
			got := post(t, srv, "claimPlayback", "deviceId=b&fromDeviceId=a&fromEpoch="+epoch)
			if got.Status != "ok" || got.Session.CurrentIndex != 1 || got.Session.PositionMs != 42000 ||
				got.Session.State != "paused" || len(got.Session.Entry) != 2 || got.Session.Entry[1].Title != "T" {
				t.Fatalf("%+v", got)
			}
			for s := next(); s.Moved == nil; s = next() {
			}
			late := post(t, srv, "savePlayQueueByIndex", "deviceId=a&id=old&currentIndex=0&epoch="+epoch)
			if late.Conflict == nil || late.Conflict.Reason != "moved" || late.Conflict.MovedTo != "b" {
				t.Fatalf("%+v", late)
			}
			var want []string
			if ext != "" {
				want = []string{"a x paused 42000 ", "a x stopped 42000 true"}
			}
			if !slices.Equal(f.reports, want) {
				t.Fatalf("reports %q, want %q", f.reports, want)
			}
		})
	}
}

func TestRejects(t *testing.T) {
	srv := start(t, &fake{extensions: fullExtensions})
	res, err := http.Get(srv.URL + "/rest/getPlaybackSessions?u=alice&p=wrong&f=json&deviceId=a")
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		R reply `json:"subsonic-response"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if out.R.Error == nil || out.R.Error.Code != 40 {
		t.Fatalf("wrong password: %+v", out.R)
	}
	for _, c := range []struct {
		endpoint, query string
		code            int
	}{
		{"getPlaybackSessions", "", 10},
		{"getPlaybackSessions", "deviceId=../x", 10},
		{"savePlayQueueByIndex", "deviceId=a&id=x&currentIndex=1", 10},
		{"savePlayQueueByIndex", "deviceId=a&id=x&currentIndex=0&epoch=0", 10},
		{"reportPlayback", "deviceId=a&mediaId=x&mediaType=song&positionMs=1&state=playing", 10},
		{"claimPlayback", "deviceId=a&fromDeviceId=nobody", 70},
		{"claimPlayback", "deviceId=a&fromDeviceId=b&fromEpoch=0", 10},
		{"savePlayQueue", "deviceId=a&id=x", 0},
	} {
		if r := post(t, srv, c.endpoint, c.query); r.Error == nil || r.Error.Code != c.code {
			t.Errorf("%s %s: %+v", c.endpoint, c.query, r)
		}
	}
}

func TestPassThrough(t *testing.T) {
	f := &fake{extensions: fullExtensions}
	srv := start(t, f)
	if r := post(t, srv, "savePlayQueue.view", "id=l1&id=l2"); r.Status != "ok" || len(f.queue) != 2 {
		t.Fatalf("legacy POST body lost: %+v %v", r, f.queue)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/rest/stream?u=alice&p=secret", nil)
	req.Header.Set("Range", "bytes=2-4")
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 206 || res.ContentLength != 3 {
		t.Fatal(res, err)
	}
	_ = res.Body.Close()
	res, _ = http.Get(srv.URL + "/rest/getOpenSubsonicExtensions?f=json")
	var out struct {
		R upstreamResponse `json:"subsonic-response"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if e := out.R.Extensions; len(e) != 4 || e[3].Name != extensionName {
		t.Fatalf("%+v", e)
	}
}

func TestExtensionDetection(t *testing.T) {
	f := &fake{noExtCode: 429}
	srv := start(t, f)
	if r := post(t, srv, "getPlaybackSessions", "deviceId=a"); r.Status != "failed" {
		t.Fatalf("temporary error taken as a missing endpoint: %+v", r)
	}
	f.mu.Lock()
	f.noExtCode = 501
	f.mu.Unlock()
	if r := post(t, srv, "getPlaybackSessions", "deviceId=a"); r.Status != "ok" {
		t.Fatalf("%+v", r)
	}
}
