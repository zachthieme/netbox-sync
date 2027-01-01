package netbox

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fake is a tiny NetBox: one endpoint, list, get, create, patch.
type fake struct {
	mu    sync.Mutex
	objs  map[int]map[string]any
	calls []string
	next  int
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	var body map[string]any
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		_ = json.Unmarshal(b, &body)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/dcim/devices/":
		var res []any
		for _, o := range f.objs {
			if n := r.URL.Query().Get("name"); n == "" || o["name"] == n {
				res = append(res, o)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": res, "next": nil})
	case r.Method == http.MethodPost:
		f.next++
		body["id"] = f.next
		delete(body, "changelog_message")
		f.objs[f.next] = body
		_ = json.NewEncoder(w).Encode(body)
	case r.Method == http.MethodPatch:
		var id int
		_, _ = strings.NewReader(strings.TrimPrefix(r.URL.Path, "/api/dcim/devices/")).Read(nil)
		for k := range f.objs {
			if r.URL.Path == "/api/dcim/devices/"+itoa(k)+"/" {
				id = k
			}
		}
		for k, v := range body {
			if k != "changelog_message" {
				f.objs[id][k] = v
			}
		}
		_ = json.NewEncoder(w).Encode(f.objs[id])
	default:
		http.NotFound(w, r)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestEnsure(t *testing.T) {
	f := &fake{objs: map[int]map[string]any{
		1: {"id": 1, "name": "sw", "status": map[string]any{"value": "active", "label": "Active"},
			"site": map[string]any{"id": 7, "name": "Home"}, "u_height": 1.0, "tags": []any{map[string]any{"id": 3}, map[string]any{"id": 2}}},
	}, next: 1}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := New(srv.URL, "t", "")
	c.Message = "test"
	ctx := context.Background()

	// Same values in other shapes: no write.
	c.Ensure(ctx, "dcim/devices/", Obj{"name": "sw", "site_id": 7}, Obj{"status": "active", "site": 7, "u_height": 1, "tags": []int{2, 3}})
	if c.Changes.Total() != 0 {
		t.Fatalf("unexpected write: %v", f.calls)
	}
	// A real difference: one PATCH with just that field.
	o := c.Ensure(ctx, "dcim/devices/", Obj{"name": "sw"}, Obj{"status": "offline", "u_height": 1})
	if c.Changes.Updated != 1 || Str(o, "status") != "offline" {
		t.Fatalf("changes %+v, object %v", c.Changes, o)
	}
	// Missing: created, and found again from the copy without a request.
	c.Ensure(ctx, "dcim/devices/", Obj{"name": "new"}, Obj{"status": "active"})
	before := len(f.calls)
	if c.Find(ctx, "dcim/devices/", Obj{"name": "new"}) == nil || len(f.calls) != before {
		t.Fatalf("created object not served from the copy: %v", f.calls[before:])
	}
	if c.Err() != nil {
		t.Fatal(c.Err())
	}
	gets := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, "GET") {
			gets++
		}
	}
	// One bulk read, plus one check with NetBox before creating what the copy lacks.
	if gets != 2 {
		t.Errorf("want 2 GETs, got %d: %v", gets, f.calls)
	}
}

func TestDryRun(t *testing.T) {
	f := &fake{objs: map[int]map[string]any{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := New(srv.URL, "t", "")
	c.DryRun = true
	ctx := context.Background()
	o := c.Ensure(ctx, "dcim/devices/", Obj{"name": "x"}, Obj{"status": "active"})
	if ID(o) >= 0 || c.Changes.Created != 1 || len(f.objs) != 0 {
		t.Fatalf("dry run wrote: %v %+v", o, f.objs)
	}
	if c.Find(ctx, "dcim/devices/", Obj{"name": "x"}) == nil {
		t.Error("dry-run object should be findable")
	}
}

func TestMatchesAndDiff(t *testing.T) {
	o := Obj{"vid": json.Number("40"), "site": Obj{"id": json.Number("1")}, "mac_address": "AA:BB:CC:DD:EE:FF",
		"status": Obj{"value": "active"}, "custom_fields": Obj{"online": true}}
	if !Matches(o, map[string]any{"vid": 40, "site_id": 1, "mac_address": "aa:bb:cc:dd:ee:ff", "status": "active"}) {
		t.Error("should match")
	}
	if Matches(o, map[string]any{"vid": 41}) {
		t.Error("should not match")
	}
	if d := Diff(o, Obj{"mac_address": "aa:bb:cc:dd:ee:ff", "custom_fields": Obj{"online": true}}); len(d) != 0 {
		t.Errorf("diff %v", d)
	}
	if d := Diff(o, Obj{"custom_fields": Obj{"online": false}}); len(d) != 1 {
		t.Errorf("diff %v", d)
	}
}

func TestEndpoint(t *testing.T) {
	if p, id := endpoint("dcim/cables/12/"); p != "dcim/cables/" || id != 12 {
		t.Errorf("%s %d", p, id)
	}
	if p, id := endpoint("dcim/cables/?limit=1"); p != "dcim/cables/" || id != 0 {
		t.Errorf("%s %d", p, id)
	}
}

// NetBox answers a delete that has any body, even "null", with 400 No data provided.
func TestDeleteSendsNoBody(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := New(srv.URL, "t", "")
	c.Message = "test"
	c.Delete(t.Context(), "ipam/ip-addresses/", 17)
	if want := "DELETE /api/ipam/ip-addresses/17/ "; c.Err() != nil || len(got) != 1 || got[0] != want {
		t.Errorf("sent %q, want %q (%v)", got, want, c.Err())
	}
}
