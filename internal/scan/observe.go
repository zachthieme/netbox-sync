// Package scan compares what the network reports (UniFi devices and clients,
// Kubernetes nodes) with NetBox, and writes down observed facts. It never moves
// cables or devices: when what it sees disagrees with the declared layout, it
// leaves a note on the device (and a journal entry) for a person to resolve.
//
// Fields it owns on a device: the custom fields online, software, seen_on and
// sync_note; and for devices with no fixed address, the IP and primary_ip4.
// Unknown clients get an IP address record tagged "discovered". A Pi that joins the
// cluster under a new name also gets that name, its role and a description (join.go).
package scan

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zachthieme/netbox-sync/internal/kube"
	"github.com/zachthieme/netbox-sync/internal/unifi"
)

// Snapshot is everything the scan looks at, read once.
type Snapshot struct {
	Devices  []unifi.Device
	Stations []unifi.Station
	Nodes    []kube.Node
	// NetBox side:
	NBDevices []NBDevice
	Prefixes  []netip.Prefix
	// Ports maps a device name to its interface names, for naming switch ports.
	Ports map[string][]string
}

// NBDevice is the part of a NetBox device the scan compares.
type NBDevice struct {
	ID     int
	Name   string
	Role   string // slug
	Model  string // device type
	Status string
	// Description and Comments are free text.
	Description, Comments string
	MACs                  []string // lower case, from its interfaces
	// MACIface maps each MAC to the interface it's on.
	MACIface map[string]int
	// FirstIface is the device's first interface, for an address with no MAC.
	FirstIface int
	// Links is where NetBox's cables lead from this device: "SW-Closet Port 13".
	Links []string
	// IP is the primary address without mask ("" if none); IPObserved is true
	// when the scan set it (tag "observed"), false when it's declared.
	IP         string
	IPID       int
	IPObserved bool
	Custom     map[string]any
}

// Facts is what the scan concludes about one NetBox device.
type Facts struct {
	Device     NBDevice
	Observable bool // some source should see it
	Online     bool
	Software   string
	SeenOn     string
	IP         string // observed address, "" if none
	IPIface    int    // interface to put it on
	Notes      []string
}

// Stranger is a client no NetBox device claims.
type Stranger struct {
	unifi.Station
	SeenOn string
}

// Observe works out the facts for every NetBox device, and the clients nobody
// claims. It is pure, so it can be tested without a network.
func Observe(s Snapshot) ([]Facts, []Stranger) {
	byMAC := map[string]unifi.Device{}
	byName := map[string]unifi.Device{}
	for _, d := range s.Devices {
		byMAC[strings.ToLower(d.MAC)] = d
		byName[d.Name] = d
	}
	stations := map[string]unifi.Station{}
	for _, st := range s.Stations {
		stations[strings.ToLower(st.MAC)] = st
	}
	nodes := map[string]kube.Node{}
	for _, n := range s.Nodes {
		nodes[n.Name] = n
	}
	seenName := func(mac string) string {
		if d, ok := byMAC[strings.ToLower(mac)]; ok {
			return d.Name
		}
		return mac
	}
	port := func(dev string, n int) string { return PortName(s.Ports[dev], n) }
	stationSeen := func(st unifi.Station) string {
		if st.Wired {
			sw := seenName(st.SwMAC)
			return sw + " " + port(sw, st.SwPort)
		}
		if st.APMAC != "" { // not the AP: roaming between APs isn't a change worth logging
			return fmt.Sprintf("Wi-Fi (%s)", st.ESSID)
		}
		return ""
	}

	claimed := map[string]bool{}
	var facts []Facts
	for _, d := range s.NBDevices {
		f := Facts{Device: d}
		ud, isUniFi := byName[d.Name]
		if !isUniFi {
			for _, m := range d.MACs {
				if x, ok := byMAC[m]; ok {
					ud, isUniFi = x, true
				}
			}
		}
		var st *unifi.Station
		for _, m := range d.MACs {
			claimed[m] = true
			if x, ok := stations[m]; ok && st == nil {
				st = &x
				f.IPIface = d.MACIface[m]
			}
		}
		node, isNode := nodes[d.Name]
		f.Observable = isUniFi || isNode || len(d.MACs) > 0

		var ips []string
		if isUniFi {
			f.Online = ud.Online()
			f.Software = "UniFi " + ud.Version
			if u := ud.Uplink; u != nil {
				switch {
				case u.Type == "wireless":
					f.SeenOn = "Wi-Fi mesh via " + u.DeviceName
				case u.DeviceName != "":
					f.SeenOn = u.DeviceName + " " + port(u.DeviceName, u.RemotePort)
				}
			}
			if ud.Online() { // a disconnected device still reports its last address
				ips = append(ips, ud.IP)
			}
			claimed[strings.ToLower(ud.MAC)] = true
		}
		if st != nil {
			f.Online = true
			if f.SeenOn == "" {
				f.SeenOn = stationSeen(*st)
			}
			ips = append(ips, st.IP)
		}
		if isNode {
			f.Online = f.Online || node.Ready
			f.Software = strings.TrimSpace(node.OS + ", kubelet " + node.Kubelet)
			ips = append([]string{node.IP}, ips...)
			if !node.Ready {
				f.Notes = append(f.Notes, "Kubernetes reports the node not Ready")
			}
			if cp := d.Role == "k8s-control-plane"; node.ControlPlane != cp && strings.HasPrefix(d.Role, "k8s-") {
				f.Notes = append(f.Notes, fmt.Sprintf("Kubernetes has it as %s; NetBox role is %s",
					map[bool]string{true: "a control-plane node", false: "a worker"}[node.ControlPlane], d.Role))
			}
		}
		for _, ip := range ips {
			if ip != "" && inPrefixes(ip, s.Prefixes) {
				f.IP = ip
				break
			}
		}
		if f.IPIface == 0 {
			f.IPIface = d.FirstIface
			if len(d.MACs) > 0 {
				f.IPIface = d.MACIface[d.MACs[0]]
			}
		}

		// Disagreements with the declared layout.
		if f.SeenOn != "" && !strings.HasPrefix(f.SeenOn, "Wi-Fi") &&
			!slices.Contains(d.Links, f.SeenOn) {
			switch {
			case len(d.Links) == 0:
				f.Notes = append(f.Notes, fmt.Sprintf("Seen on %s, but NetBox has no cable for it", f.SeenOn))
			case len(d.Links) <= 3:
				f.Notes = append(f.Notes, fmt.Sprintf("Seen on %s, but NetBox cables it to %s", f.SeenOn, strings.Join(d.Links, ", ")))
			default:
				f.Notes = append(f.Notes, fmt.Sprintf("Seen on %s, but NetBox has no cable from it to there", f.SeenOn))
			}
		}
		if f.IP != "" && d.IP != "" && !d.IPObserved && f.IP != d.IP {
			f.Notes = append(f.Notes, fmt.Sprintf("Seen at %s, but NetBox has %s", f.IP, d.IP))
		}
		// Status is intent, set in NetBox by hand; Online is what was seen. Only a
		// device meant to be out of service but online is worth a note: an active
		// device that's down already shows as Online = false.
		if f.Online && notInService[d.Status] {
			f.Notes = append(f.Notes, "Online, but NetBox status is "+d.Status)
		}
		facts = append(facts, f)
	}

	var strangers []Stranger
	for _, st := range s.Stations {
		if claimed[strings.ToLower(st.MAC)] || st.IP == "" || !inPrefixes(st.IP, s.Prefixes) {
			continue
		}
		x := Stranger{Station: st}
		if st.Wired {
			x.SeenOn = stationSeen(st)
		}
		strangers = append(strangers, x)
	}
	slices.SortFunc(strangers, func(a, b Stranger) int { return strings.Compare(a.MAC, b.MAC) })
	return facts, strangers
}

// Statuses that mean "not in service": being seen online is worth a note, since
// only a person can say the work is done.
var notInService = map[string]bool{"planned": true, "staged": true, "inventory": true, "failed": true, "offline": true}

var portNum = regexp.MustCompile(`^(Port|SFP\+) (\d+)( \(.*\))?$`)

// PortName is the NetBox name of switch port n among a device's interfaces
// ("Port 9 (WAN)", "SFP+ 52"), or "Port n" if none matches.
func PortName(ifaces []string, n int) string {
	for _, name := range ifaces {
		if m := portNum.FindStringSubmatch(name); m != nil && m[2] == strconv.Itoa(n) {
			return name
		}
	}
	return "Port " + strconv.Itoa(n)
}

func inPrefixes(ip string, ps []netip.Prefix) bool {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// WithMask gives an address its prefix's length: "10.0.0.5" -> "10.0.0.5/24".
func WithMask(ip string, ps []netip.Prefix) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	best := -1
	for _, p := range ps {
		if p.Contains(a) && p.Bits() > best {
			best = p.Bits()
		}
	}
	if best < 0 {
		best = a.BitLen()
	}
	return fmt.Sprintf("%s/%d", a, best)
}
