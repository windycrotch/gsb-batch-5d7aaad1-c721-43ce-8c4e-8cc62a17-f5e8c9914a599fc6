package localapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// Pace of the event stream.
const (
	streamPoll      = 300 * time.Millisecond
	streamKeepAlive = 15 * time.Second
	streamBatch     = 200
)

// lastEventID returns the highest event ID the node has.
func (s *Server) lastEventID() (int64, error) {
	var last int64
	for {
		evs, err := s.node.Events(last, 1000)
		if err != nil || len(evs) == 0 {
			return last, err
		}
		last = evs[len(evs)-1].ID
	}
}

// stream is a server-sent event stream of the node's event log: one "event"
// per log entry with an ID above `after` (the query value or Last-Event-ID;
// without either, only entries that come after the connection opens). The
// log is polled on a short ticker. The stream ends when the client leaves or
// the server shuts down.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	after, err := s.streamStart(r)
	if err != nil {
		writeError(w, statusOf(err), err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 2000\n: connected\n\n")
	fl.Flush()
	poll, keep := time.NewTicker(streamPoll), time.NewTicker(streamKeepAlive)
	defer poll.Stop()
	defer keep.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.quit:
			return
		case <-keep.C:
			fmt.Fprint(w, ": keep-alive\n\n")
		case <-poll.C:
			evs, err := s.node.Events(after, streamBatch)
			if err != nil {
				return
			}
			for _, ev := range evs {
				raw, _ := json.Marshal(ev)
				fmt.Fprintf(w, "id: %d\nevent: event\ndata: %s\n\n", ev.ID, raw)
				after = ev.ID
			}
			if len(evs) == 0 {
				continue
			}
		}
		fl.Flush()
	}
}

func (s *Server) streamStart(r *http.Request) (int64, error) {
	for _, v := range []string{r.URL.Query().Get("after"), r.Header.Get("Last-Event-ID")} {
		if v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				return 0, badRequest{fmt.Errorf("bad event ID %q", v)}
			}
			return n, nil
		}
	}
	return s.lastEventID()
}
