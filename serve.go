package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/zachthieme/netbox-sync/internal/kube"
)

const (
	scanLimit = 15 * time.Minute // the CronJob's own limit
	scanPause = 30 * time.Second // between scans, so a stuck button can't load NetBox
	maxLines  = 40

	watchEvery = time.Minute // between looks for new nodes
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

// joined reports whether a node has turned up since the last call that succeeded,
// and been Ready for two calls in a row: by then UniFi knows its address.
type joined struct {
	known   map[string]bool // nil until the first look
	waiting map[string]bool
}

func (j *joined) look(nodes []kube.Node) bool {
	now, found := map[string]bool{}, false
	first := j.known == nil
	if first {
		j.known = map[string]bool{}
	}
	for _, n := range nodes {
		switch {
		case !n.Ready || j.known[n.Name]:
		case first:
			j.known[n.Name] = true
		case j.waiting[n.Name]:
			j.known[n.Name], found = true, true
		default:
			now[n.Name] = true
		}
	}
	j.waiting = now
	return found
}

// watch scans when a node joins the cluster, so a newly installed Pi is in
// NetBox within a few minutes. The daily scan catches any it misses.
func (s *scans) watch(ctx context.Context, k *kube.Client) {
	var j joined
	due := false
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		if nodes, err := k.Nodes(ctx); err == nil {
			due = j.look(nodes) || due
		} else if ctx.Err() == nil {
			_, _ = fmt.Fprintln(os.Stderr, "watch for new nodes:", err)
		}
		if due && s.start(time.Now()) {
			due = false
			_, _ = fmt.Fprintln(os.Stdout, "a node joined the cluster: scanning")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func serve(ctx context.Context, addr string, k *kube.Client, scan func(context.Context, io.Writer) error) error {
	s := &scans{run: scan, ctx: ctx, Lines: []string{}}
	if k != nil {
		go s.watch(ctx, k)
	}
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
