package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

const (
	keepalive    = 15 * time.Second
	streamMaxAge = time.Hour // forces a new credential check
	writeTimeout = 10 * time.Second
)

// events streams a full snapshot on connect and after each change. Missed
// events need no replay because every event contains the whole state.
func (s *Server) events(w http.ResponseWriter, r *request) error {
	wake, read, cancel, err := r.user.Subscribe(r.device)
	if err != nil {
		return err
	}

	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // nginx would hold events back
	w.Header().Set("Access-Control-Allow-Origin", "*")

	rc := http.NewResponseController(w)
	send := func(text string) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := fmt.Fprint(w, text); err != nil {
			return false
		}

		return rc.Flush() == nil
	}

	tick := time.NewTicker(keepalive)
	defer tick.Stop()
	expire := time.NewTimer(streamMaxAge)
	defer expire.Stop()
	for {
		ok := true
		select {
		case <-wake:
			data, err := json.Marshal(snapshotBody(read()))
			if err != nil {
				return nil // headers are sent; the client reconnects
			}

			ok = send("event: sessions\ndata: " + string(data) + "\n\n")
		case <-tick.C:
			ok = send(": keepalive\n\n")
		case <-expire.C:
			return nil
		case <-s.done:
			return nil
		case <-r.Context().Done():
			return nil
		}

		if !ok {
			return nil
		}
	}
}
