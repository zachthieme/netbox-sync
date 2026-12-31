package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	scanLimit = 15 * time.Minute // the CronJob's own limit
	scanPause = 30 * time.Second // between scans, so a stuck button can't load NetBox
	maxLines  = 40
)

// scans runs one scan at a time and remembers the last.
type scans struct {
	run func(context.Context, io.Writer) error
	ctx context.Context //nolint:containedctx // a scan outlives the request that asked for it

	mu       sync.Mutex
	Running  bool      `json:"running"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	OK       bool      `json:"ok"`
	Lines    []string  `json:"lines"` // what it printed
}

// start begins a scan and reports whether it did.
func (s *scans) start(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Running || now.Sub(s.Finished) < scanPause {
		return false
	}
	s.Running, s.Started = true, now
	go func() {
		ctx, cancel := context.WithTimeout(s.ctx, scanLimit)
		defer cancel()
		var out bytes.Buffer
		err := s.run(ctx, io.MultiWriter(&out, os.Stdout))
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if err != nil {
			lines = append(lines, "failed: "+err.Error())
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.Running, s.Finished, s.OK, s.Lines = false, time.Now(), err == nil, lines[max(0, len(lines)-maxLines):]
	}()
	return true
}

func (s *scans) handler() http.Handler {
	status := func(w http.ResponseWriter, code int) {
		s.mu.Lock()
		body, err := json.Marshal(s)
		s.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write(body)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { status(w, http.StatusOK) })
	mux.HandleFunc("POST /scan", func(w http.ResponseWriter, _ *http.Request) {
		if s.start(time.Now()) {
			status(w, http.StatusAccepted)
			return
		}
		status(w, http.StatusConflict)
	})
	return mux
}

func serve(ctx context.Context, addr string, scan func(context.Context, io.Writer) error) error {
	s := &scans{run: scan, ctx: ctx, Lines: []string{}}
	srv := &http.Server{Addr: addr, Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
