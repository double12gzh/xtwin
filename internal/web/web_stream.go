package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

func (s *Server) handleEventsStream(w http.ResponseWriter, r *http.Request) {
	if s.eventsHub == nil {
		writeFail(r.Context(), w, http.StatusNotImplemented, errcode.ErrConfigInvalid.WithMsg("realtime event stream requires a store backend supporting LISTEN/NOTIFY (such as postgres)"))
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	_ = rc.Flush()

	ch, unsubscribe := s.eventsHub.subscribe(r.Context())
	defer unsubscribe()

	for {
		select {
		case <-r.Context().Done():
			return
		case n, ok := <-ch:
			if !ok {
				return
			}
			raw, err := json.Marshal(n)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: xtwin_change\ndata: %s\n\n", raw)
			_ = rc.Flush()
		}
	}
}
