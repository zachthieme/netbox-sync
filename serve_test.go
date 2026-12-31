package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zachthieme/netbox-sync/internal/kube"
)

func TestServe(t *testing.T) {
	gate, runs := make(chan error), 0
	s := &scans{ctx: context.Background(), run: func(_ context.Context, out io.Writer) error {
		runs++
		_, _ = fmt.Fprintln(out, "scanned 3 devices")
		return <-gate
	}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	call := func(method, path string) (int, *scans) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		got := &scans{}
		_ = json.NewDecoder(res.Body).Decode(got)
		return res.StatusCode, got
	}
	if code, _ := call("GET", "/scan"); code != http.StatusMethodNotAllowed {
		t.Errorf("GET /scan = %d: following a link must not start one", code)
	}
	if code, got := call("POST", "/scan"); code != http.StatusAccepted || !got.Running {
		t.Fatalf("start = %d %v", code, got.Running)
	}
	if code, _ := call("POST", "/scan"); code != http.StatusConflict {
		t.Errorf("second start = %d while one runs", code)
	}
	gate <- errors.New("NetBox is down")
	var got *scans
	for range 100 {
		if _, got = call("GET", "/status"); !got.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got.Running || got.OK || len(got.Lines) != 2 || got.Lines[1] != "failed: NetBox is down" {
		t.Errorf("after a failure: %v %v %q", got.Running, got.OK, got.Lines)
	}
	if code, _ := call("POST", "/scan"); code != http.StatusConflict || runs != 1 {
		t.Errorf("start straight after = %d, %d runs", code, runs)
	}
	if !s.start(time.Now().Add(time.Minute)) {
		t.Error("can't start again a minute later")
	}
	gate <- nil
}

func TestJoined(t *testing.T) {
	a, b := kube.Node{Name: "a", Ready: true}, kube.Node{Name: "b", Ready: true}
	starting := kube.Node{Name: "b"}
	var j joined
	for i, step := range []struct {
		nodes []kube.Node
		want  bool
	}{
		{[]kube.Node{a}, false}, // the ones there at the start aren't new
		{[]kube.Node{a, starting}, false},
		{[]kube.Node{a, b}, false}, // Ready once
		{[]kube.Node{a, b}, true},  // twice
		{[]kube.Node{a, b}, false}, // only once
		{[]kube.Node{b}, false},
		{[]kube.Node{a, b}, false}, // a restarted: not new
	} {
		if got := j.look(step.nodes); got != step.want {
			t.Errorf("step %d = %v, want %v", i, got, step.want)
		}
	}
}
