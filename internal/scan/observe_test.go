package scan

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/zachthieme/netbox-sync/internal/kube"
	"github.com/zachthieme/netbox-sync/internal/unifi"
)

func snapshot() Snapshot {
	return Snapshot{
		Prefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("10.0.40.0/24")},
		Ports: map[string][]string{
			"SW-Closet": {"Port 1", "Port 2", "Port 13", "Port 14", "SFP+ 52"},
			"GW-Closet": {"Port 9 (WAN)", "SFP+ 11"},
		},
		Devices: []unifi.Device{
			{Name: "SW-Closet", MAC: "78:45:58:f2:9d:33", IP: "10.0.0.112", Version: "7.6", State: 1,
				Uplink: &unifi.Uplink{Type: "wire", RemotePort: 11, DeviceName: "GW-Closet"}},
			{Name: "AP-Garage", MAC: "f4:92:bf:53:04:85", IP: "10.0.0.242", Version: "6.8", State: 1,
				Uplink: &unifi.Uplink{Type: "wireless", DeviceName: "AP-SamRoom"}},
			{Name: "GW-Closet", MAC: "70:a7:41:66:58:60", IP: "100.96.7.67", Version: "6.1", State: 1},
		},
		Stations: []unifi.Station{
			{MAC: "DC:A6:32:7C:4F:1A", IP: "10.0.40.99", Wired: true, SwMAC: "78:45:58:f2:9d:33", SwPort: 14},
			{MAC: "8e:e4:80:d2:e3:12", IP: "10.0.0.96", Hostname: "iPad", APMAC: "f4:92:bf:53:04:85", ESSID: "TheVerse"},
			{MAC: "aa:bb:cc:00:00:01", IP: "10.0.0.50", Hostname: "printer", Wired: true, SwMAC: "78:45:58:f2:9d:33", SwPort: 2},
			{MAC: "aa:bb:cc:00:00:02", IP: "192.168.1.5", Hostname: "elsewhere"},
		},
		Nodes: []kube.Node{{Name: "talos-ort-uw3", IP: "10.0.40.99", Ready: true, OS: "Talos (v1.15.0)", Kubelet: "v1.38.0"}},
		NBDevices: []NBDevice{
			{ID: 1, Name: "SW-Closet", Role: "switch", Status: "active", IP: "10.0.0.112", Links: []string{"GW-Closet SFP+ 11"}},
			{ID: 2, Name: "AP-Garage", Role: "access-point", Status: "active", MACs: []string{"f4:92:bf:53:04:85"},
				MACIface: map[string]int{"f4:92:bf:53:04:85": 20}},
			{ID: 3, Name: "talos-ort-uw3", Role: "k8s-worker", Status: "active", MACs: []string{"dc:a6:32:7c:4f:1a"},
				MACIface: map[string]int{"dc:a6:32:7c:4f:1a": 30}, Links: []string{"SW-Closet Port 13"}},
			{ID: 4, Name: "Patch panel", Role: "patch-panel", Status: "active"},
			{ID: 5, Name: "LoRaWAN gateway", Status: "planned", MACs: []string{"2c:c4:07:00:26:a0"}},
			{ID: 6, Name: "GW-Closet", Role: "gateway", Status: "active", IP: "10.0.0.1"},
		},
	}
}

func byName(fs []Facts) map[string]Facts {
	m := map[string]Facts{}
	for _, f := range fs {
		m[f.Device.Name] = f
	}
	return m
}

func TestObserve(t *testing.T) {
	facts, strangers := Observe(snapshot())
	f := byName(facts)

	sw := f["SW-Closet"]
	if !sw.Online || sw.SeenOn != "GW-Closet SFP+ 11" || len(sw.Notes) != 0 || sw.Software != "UniFi 7.6" {
		t.Errorf("SW-Closet: %+v", sw)
	}
	if g := f["AP-Garage"]; g.SeenOn != "Wi-Fi mesh via AP-SamRoom" || len(g.Notes) != 0 || g.IP != "10.0.0.242" || g.IPIface != 20 {
		t.Errorf("AP-Garage: %+v", g)
	}
	pi := f["talos-ort-uw3"]
	if pi.SeenOn != "SW-Closet Port 14" || pi.IP != "10.0.40.99" || pi.Software != "Talos (v1.15.0), kubelet v1.38.0" {
		t.Errorf("pi: %+v", pi)
	}
	if want := "Seen on SW-Closet Port 14, but NetBox cables it to SW-Closet Port 13"; !slices.Contains(pi.Notes, want) {
		t.Errorf("pi notes %q, want %q", pi.Notes, want)
	}
	if p := f["Patch panel"]; p.Observable || len(p.Notes) != 0 {
		t.Errorf("patch panel should be invisible to the scan: %+v", p)
	}
	if l := f["LoRaWAN gateway"]; !l.Observable || l.Online || len(l.Notes) != 0 {
		t.Errorf("planned and off is expected, no note: %+v", l)
	}
	if g := f["GW-Closet"]; g.IP != "" || len(g.Notes) != 0 {
		t.Errorf("WAN address must not count as the gateway's address: %+v", g)
	}

	if len(strangers) != 2 {
		t.Fatalf("strangers: %+v", strangers)
	}
	if strangers[0].Hostname != "iPad" || strangers[0].SeenOn != "" {
		t.Errorf("wireless stranger: %+v", strangers[0])
	}
	if strangers[1].Hostname != "printer" || strangers[1].SeenOn != "SW-Closet Port 2" {
		t.Errorf("wired stranger: %+v", strangers[1])
	}
}

func TestObserveIntent(t *testing.T) {
	s := snapshot()
	s.NBDevices[0].IP = "10.0.0.99"   // declared, differs, but the switch is down
	s.NBDevices[1].Status = "offline" // someone set it, but it's up
	s.Nodes[0].ControlPlane = true    // NetBox says worker
	s.Devices[0].State = 0            // SW-Closet disconnected
	s.Stations = append(s.Stations, unifi.Station{MAC: "2c:c4:07:00:26:a0", IP: "10.0.0.77", Wired: true})
	f := byName(func() []Facts { fs, _ := Observe(s); return fs }())
	if sw := f["SW-Closet"]; sw.Online || len(sw.Notes) != 0 {
		t.Errorf("down switch: want Online false and no note (Online says it): %+v", sw)
	}
	if g := f["AP-Garage"]; !slices.Contains(g.Notes, "Online, but NetBox status is offline") {
		t.Errorf("AP marked offline but up: want a note: %+v", g)
	}
	if l := f["LoRaWAN gateway"]; !slices.Contains(l.Notes, "Online, but NetBox status is planned") {
		t.Errorf("planned device online: want a note: %+v", l)
	}
	if n := strings.Join(f["talos-ort-uw3"].Notes, "; "); !strings.Contains(n, "control-plane node; NetBox role is k8s-worker") {
		t.Errorf("node notes: %q", n)
	}
}

func TestPortName(t *testing.T) {
	ifaces := []string{"Port 1", "Port 9 (WAN)", "SFP+ 11", "Port 19"}
	for n, want := range map[int]string{1: "Port 1", 9: "Port 9 (WAN)", 11: "SFP+ 11", 7: "Port 7"} {
		if got := PortName(ifaces, n); got != want {
			t.Errorf("PortName(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestWithMask(t *testing.T) {
	ps := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}
	if got := WithMask("10.0.0.5", ps); got != "10.0.0.5/24" {
		t.Errorf("got %s", got)
	}
	if got := WithMask("192.168.1.1", ps); got != "192.168.1.1/32" {
		t.Errorf("got %s", got)
	}
}

func TestSane(t *testing.T) {
	s := snapshot()
	facts, _ := Observe(s)
	if err := sane(s, facts); err != nil {
		t.Errorf("normal run refused: %v", err)
	}
	empty := s
	empty.Stations = nil
	if err := sane(empty, facts); err == nil {
		t.Error("empty client list accepted")
	}
	var many []Facts
	for i := 0; i < 6; i++ {
		many = append(many, Facts{Device: NBDevice{Status: "active"}, Observable: true, Online: i < 2})
	}
	if err := sane(s, many); err == nil {
		t.Error("4 of 6 devices gone accepted")
	}
}

func TestFieldChanges(t *testing.T) {
	base := Facts{Observable: true, Online: true, SeenOn: "SW-Closet Port 1", Software: "UniFi 7",
		Device: NBDevice{Custom: map[string]any{"online": true, "seen_on": "SW-Closet Port 1", "software": "UniFi 7",
			"sync_note": nil, "offline_since": nil}}}
	if d := FieldChanges(base, "2026-12-31"); len(d) != 0 {
		t.Errorf("nothing changed, want no writes: %v", d)
	}

	down := base
	down.Online, down.SeenOn = false, ""
	d := FieldChanges(down, "2026-12-31")
	if d["online"] != false || d["offline_since"] != "2026-12-31" || d["seen_on"] != "" || len(d) != 3 {
		t.Errorf("went down: %v", d)
	}

	still := down
	still.Device.Custom = map[string]any{"online": false, "seen_on": nil, "software": "UniFi 7", "offline_since": "2026-12-31"}
	if d := FieldChanges(still, "2027-01-05"); len(d) != 0 {
		t.Errorf("still down days later: want no writes, got %v", d)
	}

	back := base
	back.Device.Custom = still.Device.Custom
	d = FieldChanges(back, "2027-01-06")
	if d["online"] != true || d["seen_on"] != "SW-Closet Port 1" || len(d) != 3 {
		t.Errorf("came back: %v", d)
	}
	if v, ok := d["offline_since"]; !ok || v != nil {
		t.Errorf("came back: offline_since should be cleared, got %v", d)
	}

	planned := down
	planned.Device.Status = "planned"
	if d := FieldChanges(planned, "2026-12-31"); d["offline_since"] != nil {
		t.Errorf("planned and off: no Offline since, got %v", d)
	}

	hidden := Facts{Device: NBDevice{Custom: map[string]any{}}}
	if d := FieldChanges(hidden, "2026-12-31"); len(d) != 0 {
		t.Errorf("a device the scan can't see gets no fields: %v", d)
	}
}
