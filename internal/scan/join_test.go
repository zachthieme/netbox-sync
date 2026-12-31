package scan

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachthieme/netbox-sync/internal/kube"
	"github.com/zachthieme/netbox-sync/internal/netbox"
	"github.com/zachthieme/netbox-sync/internal/unifi"
)

// reinstalled is a snapshot where Omni gave the Pi a new name.
func reinstalled() Snapshot {
	s := snapshot()
	s.NBDevices[2].Model = "Raspberry Pi 5"
	s.NBDevices[2].Role = "server"
	s.NBDevices[2].Description = "Runs Debian."
	s.NBDevices[2].Links = []string{"SW-Closet Port 14"}
	s.Nodes[0] = kube.Node{Name: "talos-new-abc", IP: "10.0.40.99", Ready: true, UUID: "3637-omni", Memory: 8080088 << 10, Storage: 997406875648}
	return s
}

func TestJoins(t *testing.T) {
	s := reinstalled()
	got := Joins(s)
	if len(got) != 1 || got[0].Device.ID != 3 || got[0].Role() != "k8s-worker" {
		t.Fatalf("got %+v", got)
	}
	if want := "Omni ID 3637-omni. 7.7 GB memory, 997 GB storage."; got[0].Description() != want {
		t.Errorf("description %q, want %q", got[0].Description(), want)
	}
	s.rename(got)
	facts, _ := Observe(s)
	f := byName(facts)["talos-new-abc"]
	if !f.Online || f.Software == "" || len(f.Notes) != 0 {
		t.Errorf("after the rename it should be an ordinary node: %+v", f)
	}

	for name, change := range map[string]func(*Snapshot){
		"not Ready yet":             func(s *Snapshot) { s.Nodes[0].Ready = false },
		"NetBox has the name":       func(s *Snapshot) { s.NBDevices[2].Name = "talos-new-abc" },
		"not a Pi":                  func(s *Snapshot) { s.NBDevices[2].Model = "Mac mini" },
		"UniFi has no such address": func(s *Snapshot) { s.Stations[0].IP = "10.0.40.98" },
		"two clients at the address": func(s *Snapshot) {
			s.Stations = append(s.Stations, unifi.Station{MAC: "aa:bb:cc:00:00:09", IP: "10.0.40.99", Wired: true})
		},
		"its old name is still a node": func(s *Snapshot) {
			s.Nodes = append(s.Nodes, kube.Node{Name: "talos-ort-uw3", IP: "10.0.40.7", Ready: true})
		},
	} {
		s := reinstalled()
		change(&s)
		if got := Joins(s); len(got) != 0 {
			t.Errorf("%s: want it left alone, got %+v", name, got)
		}
	}
}

func TestJoinWrites(t *testing.T) {
	sent := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"results":[{"id":7,"slug":"k8s-worker"},{"id":8,"slug":"k8s-control-plane"}],"next":null}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		sent[r.Method+" "+r.URL.Path] = body
		_, _ = w.Write([]byte(`{"id":3}`))
	}))
	defer srv.Close()
	nb := netbox.New(srv.URL, "t", "")
	var res Result
	(&Scanner{NB: nb}).join(t.Context(), Joins(reinstalled()), &res)
	d, j := sent["PATCH /api/dcim/devices/3/"], sent["POST /api/extras/journal-entries/"]
	if nb.Err() != nil || d["name"] != "talos-new-abc" || d["role"] != 7.0 || !strings.HasPrefix(d["description"].(string), "Omni ID 3637") {
		t.Errorf("device: %v, %v", d, nb.Err())
	}
	if _, ok := d["status"]; ok {
		t.Error("Status is set by hand; the scan must not write it")
	}
	if text, _ := j["comments"].(string); !strings.Contains(text, "Runs Debian.") {
		t.Errorf("the old description must be kept in the journal: %q", text)
	}
	if len(res.Joined) != 1 || res.Joined[0] != "talos-ort-uw3 is now talos-new-abc (k8s-worker)" {
		t.Errorf("result %q", res.Joined)
	}
}
