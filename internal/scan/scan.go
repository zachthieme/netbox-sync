package scan

import (
	"context"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/zachthieme/netbox-sync/internal/kube"
	"github.com/zachthieme/netbox-sync/internal/netbox"
	"github.com/zachthieme/netbox-sync/internal/unifi"
)

type obj = netbox.Obj

// Scanner reads the network and writes what it finds to NetBox.
type Scanner struct {
	NB    *netbox.Client
	UniFi *unifi.Client
	Kube  *kube.Client // nil: skip Kubernetes
	Log   io.Writer
}

// Result says what a run found.
type Result struct {
	Devices, Online, Strangers int
	NewNotes, Resolved         []string // "device: note"
	WentOffline, BackOnline    []string // device names
	Joined                     []string // "old name is now node (role)"
}

// Today is the date written to Offline since; a variable so tests can fix it.
var Today = func() string { return time.Now().Format(time.DateOnly) }

// Most devices "gone" at once means UniFi or Kubernetes answered with a partial
// picture, not that the house lost power while the cluster stayed up.
const maxGone = 0.5

type schemaIDs struct{ observed, discovered int }

// Run scans once.
func (s *Scanner) Run(ctx context.Context) (Result, error) {
	var res Result
	ids := s.schema(ctx)
	snap, ipObjs, err := s.snapshot(ctx)
	if err != nil {
		return res, err
	}
	joins := Joins(snap)
	snap.rename(joins)
	facts, strangers := Observe(snap)
	if err := sane(snap, facts); err != nil {
		return res, err
	}

	s.join(ctx, joins, &res)

	primaryOf := map[int]NBDevice{} // observed IP id -> device using it as primary
	for _, d := range snap.NBDevices {
		if d.IPID != 0 {
			primaryOf[d.IPID] = d
		}
	}
	for i := range facts {
		f := &facts[i]
		if f.Observable {
			res.Devices++
		}
		if f.Online {
			res.Online++
		}
		s.address(ctx, f, ipObjs, primaryOf, snap.Prefixes, ids)
		s.facts(ctx, f, &res)
	}
	s.leftovers(ctx, ipObjs, primaryOf)

	claimed := map[string]bool{}
	for _, d := range snap.NBDevices {
		for _, m := range d.MACs {
			claimed[m] = true
		}
	}
	for _, d := range snap.Devices {
		claimed[strings.ToLower(d.MAC)] = true
	}
	res.Strangers = len(strangers)
	s.strangers(ctx, strangers, ipObjs, claimed, snap.Prefixes, ids)

	if n := s.NB.Changes.Total(); n > 0 && s.NB.Err() == nil {
		s.summary(ctx, res)
	}
	return res, s.NB.Err()
}

func (s *Scanner) logf(format string, args ...any) {
	if s.Log != nil {
		_, _ = fmt.Fprintf(s.Log, format+"\n", args...)
	}
}

// schema makes the tags and custom fields the scan writes to.
func (s *Scanner) schema(ctx context.Context) schemaIDs {
	nb := s.NB
	nb.Message = "netbox-sync: fields for the network scan"
	tag := func(slug, color, desc string) int {
		return netbox.ID(nb.Ensure(ctx, "extras/tags/", obj{"slug": slug}, obj{"name": slug, "color": color, "description": desc}))
	}
	ids := schemaIDs{
		observed:   tag("observed", "03a9f4", "Set by netbox-sync from what the network reports"),
		discovered: tag("discovered", "9e9e9e", "Seen on the network by netbox-sync; no device in NetBox claims it"),
	}
	field := func(name, label, typ, objType, desc string, weight int) {
		nb.Ensure(ctx, "extras/custom-fields/", obj{"name": name}, obj{
			"label": label, "type": typ, "object_types": []string{objType}, "group_name": "Network scan",
			"description": desc, "ui_editable": "no", "weight": weight,
		})
	}
	field("online", "Online", "boolean", "dcim.device", "Seen by UniFi or Ready in Kubernetes at the last scan", 100)
	field("software", "Software", "text", "dcim.device", "Firmware or OS version reported at the last scan", 110)
	field("seen_on", "Seen on", "text", "dcim.device", "Where the network sees it: switch port, AP or uplink", 120)
	field("offline_since", "Offline since", "date", "dcim.device", "Date the scan first found it offline; cleared when it's seen again", 105)
	field("sync_note", "Scan note", "longtext", "dcim.device", "Where what the network reports disagrees with NetBox; also in the journal", 130)
	field("mac", "MAC", "text", "ipam.ipaddress", "MAC address of the client using this address", 100)
	return ids
}

func (s *Scanner) snapshot(ctx context.Context) (Snapshot, map[int]obj, error) {
	var snap Snapshot
	var err error
	if snap.Devices, err = s.UniFi.Devices(ctx); err != nil {
		return snap, nil, err
	}
	if snap.Stations, err = s.UniFi.Stations(ctx); err != nil {
		return snap, nil, err
	}
	if s.Kube != nil {
		if snap.Nodes, err = s.Kube.Nodes(ctx); err != nil {
			return snap, nil, err
		}
	}

	nb := s.NB
	devices := nb.List(ctx, "dcim/devices/")
	ifaces := nb.List(ctx, "dcim/interfaces/")
	macs := nb.List(ctx, "dcim/mac-addresses/")
	ipObjs := nb.All(ctx, "ipam/ip-addresses/")
	for _, p := range nb.List(ctx, "ipam/prefixes/") {
		if pf, err := netip.ParsePrefix(netbox.Str(p, "prefix")); err == nil {
			snap.Prefixes = append(snap.Prefixes, pf)
		}
	}
	if err := nb.Err(); err != nil {
		return snap, nil, err
	}

	ifaceDev := map[int]int{}
	byDev := map[int]*NBDevice{}
	snap.Ports = map[string][]string{}
	for _, d := range devices {
		nd := &NBDevice{
			ID: netbox.ID(d), Name: netbox.Str(d, "name"), Status: netbox.Str(d, "status"),
			MACIface: map[string]int{},
		}
		if r, ok := d["role"].(obj); ok {
			nd.Role, _ = r["slug"].(string)
		}
		if t, ok := d["device_type"].(obj); ok {
			nd.Model, _ = t["model"].(string)
		}
		nd.Description, nd.Comments = netbox.Str(d, "description"), netbox.Str(d, "comments")
		nd.Custom, _ = d["custom_fields"].(obj)
		if p, ok := d["primary_ip4"].(obj); ok {
			nd.IPID = netbox.ID(p)
			nd.IP = host(netbox.Str(p, "address"))
			nd.IPObserved = hasTag(ipObjs[nd.IPID], "observed")
		}
		byDev[nd.ID] = nd
	}
	for _, i := range ifaces {
		dev := netbox.Ref(i, "device")
		nd := byDev[dev]
		if nd == nil {
			continue
		}
		ifaceDev[netbox.ID(i)] = dev
		if nd.FirstIface == 0 {
			nd.FirstIface = netbox.ID(i)
		}
		snap.Ports[nd.Name] = append(snap.Ports[nd.Name], netbox.Str(i, "name"))
		eps, _ := i["connected_endpoints"].([]any)
		for _, e := range eps {
			ep, _ := e.(obj)
			dn, _ := ep["device"].(obj)
			if name := netbox.Str(dn, "name"); name != "" {
				nd.Links = append(nd.Links, name+" "+netbox.Str(ep, "name"))
			}
		}
	}
	for _, m := range macs {
		if netbox.Str(m, "assigned_object_type") != "dcim.interface" {
			continue
		}
		iface := int(netbox.Num(m["assigned_object_id"]))
		if nd := byDev[ifaceDev[iface]]; nd != nil {
			mac := strings.ToLower(netbox.Str(m, "mac_address"))
			nd.MACs = append(nd.MACs, mac)
			nd.MACIface[mac] = iface
		}
	}
	for _, d := range devices {
		snap.NBDevices = append(snap.NBDevices, *byDev[netbox.ID(d)])
	}
	return snap, ipObjs, nil
}

// address records a device's address when NetBox doesn't declare a fixed one.
func (s *Scanner) address(ctx context.Context, f *Facts, ipObjs map[int]obj, primaryOf map[int]NBDevice,
	prefixes []netip.Prefix, ids schemaIDs) {
	d := f.Device
	if f.IP == "" || f.IPIface == 0 || (d.IP != "" && !d.IPObserved) || (d.IP == f.IP && d.IPObserved) {
		return
	}
	nb := s.NB
	nb.Message = fmt.Sprintf("netbox-sync scan: %s seen at %s", d.Name, f.IP)
	want := obj{
		"status": "dhcp", "tags": []int{ids.observed}, "description": "",
		"assigned_object_type": "dcim.interface", "assigned_object_id": f.IPIface,
		"custom_fields": obj{"mac": nil},
	}
	var ip obj
	if existing := findAddress(ipObjs, f.IP); existing != nil {
		if !hasTag(existing, "observed") && !hasTag(existing, "discovered") && existing["assigned_object_id"] != nil {
			f.Notes = append(f.Notes, fmt.Sprintf("Seen at %s, which NetBox gives to %s", f.IP, assignedTo(existing)))
			return
		}
		if other, ok := primaryOf[netbox.ID(existing)]; ok && other.ID != d.ID {
			// NetBox won't move an address that is another device's primary.
			nb.Update(ctx, "dcim/devices/", obj{"id": other.ID, "display": other.Name}, obj{"primary_ip4": nil})
			delete(primaryOf, netbox.ID(existing))
		}
		ip = existing
		if diff := netbox.Diff(existing, want); len(diff) > 0 {
			ip = nb.Update(ctx, "ipam/ip-addresses/", existing, diff)
		}
	} else {
		want["address"] = WithMask(f.IP, prefixes)
		delete(want, "custom_fields")
		ip = nb.Create(ctx, "ipam/ip-addresses/", want)
	}
	if nb.Err() != nil {
		return
	}
	ipObjs[netbox.ID(ip)] = ip
	nb.Update(ctx, "dcim/devices/", obj{"id": d.ID, "display": d.Name, "primary_ip4": d.IPID}, obj{"primary_ip4": netbox.ID(ip)})
	primaryOf[netbox.ID(ip)] = d
	if d.IPID != 0 && d.IPObserved && d.IPID != netbox.ID(ip) {
		nb.Message = fmt.Sprintf("netbox-sync scan: %s is no longer at %s", d.Name, d.IP)
		nb.Delete(ctx, "ipam/ip-addresses/", d.IPID)
		delete(ipObjs, d.IPID)
	}
}

// leftovers deletes addresses the scan recorded that no device uses any more. address
// deletes a device's old one as it moves, but if that fails, the next scan finds the
// device already at its new address and has no reason to look at the old one.
func (s *Scanner) leftovers(ctx context.Context, ipObjs map[int]obj, primaryOf map[int]NBDevice) {
	for id, o := range ipObjs {
		if _, used := primaryOf[id]; used || !hasTag(o, "observed") {
			continue
		}
		s.NB.Message = fmt.Sprintf("netbox-sync scan: %s is left over; no device uses it", host(netbox.Str(o, "address")))
		s.NB.Delete(ctx, "ipam/ip-addresses/", id)
		delete(ipObjs, id)
	}
}

// facts writes the device's custom fields, and a journal entry when its note
// or online state changes.
func (s *Scanner) facts(ctx context.Context, f *Facts, res *Result) {
	d := f.Device
	diff := FieldChanges(*f, Today())
	if len(diff) == 0 {
		return
	}
	nb := s.NB
	keys := make([]string, 0, len(diff))
	for k := range diff {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	nb.Message = "netbox-sync scan: " + strings.Join(keys, ", ")
	nb.Update(ctx, "dcim/devices/", obj{"id": d.ID, "display": d.Name, "custom_fields": d.Custom}, obj{"custom_fields": diff})

	oldNote, _ := d.Custom["sync_note"].(string)
	if note, ok := diff["sync_note"].(string); ok {
		switch {
		case note != "":
			nb.Journal(ctx, "dcim.device", d.ID, "warning", "Network scan: "+note)
			res.NewNotes = append(res.NewNotes, d.Name+": "+note)
		case oldNote != "":
			nb.Journal(ctx, "dcim.device", d.ID, "success", "Resolved: "+oldNote)
			res.Resolved = append(res.Resolved, d.Name+": "+oldNote)
		}
	}
	if on, ok := diff["online"].(bool); ok {
		if was, known := d.Custom["online"].(bool); known && was != on {
			if on {
				msg := "Back online"
				if since, _ := d.Custom["offline_since"].(string); since != "" {
					msg += " (offline since " + since + ")"
				}
				nb.Journal(ctx, "dcim.device", d.ID, "success", msg)
				res.BackOnline = append(res.BackOnline, d.Name)
			} else {
				nb.Journal(ctx, "dcim.device", d.ID, "warning", "Went offline: not seen by UniFi or Kubernetes at the daily scan")
				res.WentOffline = append(res.WentOffline, d.Name)
			}
		}
	}
	s.logf("%s: %v", d.Name, diff)
}

// FieldChanges is the custom fields to write for a device: only those whose
// value differs from what NetBox has. Offline since is set the first time the
// device is found offline and cleared when it's seen again, never rewritten.
func FieldChanges(f Facts, today string) obj {
	cur := f.Device.Custom
	want := obj{"sync_note": strings.Join(f.Notes, "; ")}
	if f.Observable {
		want["online"] = f.Online
		want["seen_on"] = f.SeenOn
		if f.Software != "" {
			want["software"] = f.Software
		}
		since, _ := cur["offline_since"].(string)
		inService := f.Device.Status == "active" || f.Device.Status == ""
		switch {
		case f.Online || !inService: // a planned device that's off isn't "down"
			want["offline_since"] = nil
		case since == "":
			want["offline_since"] = today
		}
	}
	diff := obj{}
	for k, v := range want {
		if !sameField(cur[k], v) {
			diff[k] = v
		}
	}
	return diff
}

// sane refuses a run whose sources look broken, before anything is marked offline.
func sane(snap Snapshot, facts []Facts) error {
	if len(snap.Devices) == 0 || len(snap.Stations) == 0 {
		return fmt.Errorf("UniFi returned %d devices and %d clients: not trusting an empty answer", len(snap.Devices), len(snap.Stations))
	}
	active, gone := 0, 0
	for _, f := range facts {
		if f.Observable && f.Device.Status == "active" {
			active++
			if !f.Online {
				gone++
			}
		}
	}
	if active >= 4 && float64(gone) > maxGone*float64(active) {
		return fmt.Errorf("%d of %d active devices not seen: UniFi or Kubernetes looks partly down, so nothing was marked offline", gone, active)
	}
	return nil
}

// strangers records clients no device claims as "discovered" addresses.
func (s *Scanner) strangers(ctx context.Context, strangers []Stranger, ipObjs map[int]obj, claimed map[string]bool,
	prefixes []netip.Prefix, ids schemaIDs) {
	nb := s.NB
	seenAt := map[string]string{} // mac -> address now
	for _, st := range strangers {
		seenAt[strings.ToLower(st.MAC)] = st.IP
	}
	// Old records: the client moved to another address, or a device now claims it.
	for id, o := range ipObjs {
		if !hasTag(o, "discovered") {
			continue
		}
		cf, _ := o["custom_fields"].(obj)
		mac, _ := cf["mac"].(string)
		mac = strings.ToLower(mac)
		at, still := seenAt[mac]
		switch {
		case claimed[mac]:
			nb.Message = "netbox-sync scan: " + mac + " belongs to a device in NetBox now"
		case still && at != host(netbox.Str(o, "address")):
			nb.Message = fmt.Sprintf("netbox-sync scan: %s moved to %s", mac, at)
		default:
			continue
		}
		nb.Delete(ctx, "ipam/ip-addresses/", id)
		delete(ipObjs, id)
	}
	for _, st := range strangers {
		desc := st.Label() + " (" + strings.ToLower(st.MAC)
		if st.OUI != "" && st.OUI != st.Label() {
			desc += ", " + st.OUI
		}
		desc += ")"
		if st.SeenOn != "" {
			desc += ", wired on " + st.SeenOn
		}
		desc = truncate(desc, 200)
		want := obj{"description": desc, "custom_fields": obj{"mac": strings.ToLower(st.MAC)}}
		existing := findAddress(ipObjs, st.IP)
		switch {
		case existing == nil:
			nb.Message = "netbox-sync scan: new client " + st.Label()
			want["address"], want["status"], want["tags"] = WithMask(st.IP, prefixes), "dhcp", []int{ids.discovered}
			o := nb.Create(ctx, "ipam/ip-addresses/", want)
			ipObjs[netbox.ID(o)] = o
		case hasTag(existing, "discovered"):
			if diff := netbox.Diff(existing, want); len(diff) > 0 {
				nb.Message = "netbox-sync scan: client at " + st.IP + " changed"
				nb.Update(ctx, "ipam/ip-addresses/", existing, diff)
			}
		default:
			s.logf("client %s (%s) uses %s, which NetBox has as %s", st.Label(), st.MAC, st.IP, assignedTo(existing))
		}
	}
}

// summary leaves a journal entry on the site saying what the run changed.
func (s *Scanner) summary(ctx context.Context, res Result) {
	nb := s.NB
	sites := nb.List(ctx, "dcim/sites/")
	if len(sites) == 0 {
		return
	}
	c := nb.Changes
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "Network scan: %d devices (%d online), %d unknown clients. Wrote %d created, %d updated, %d deleted.",
		res.Devices, res.Online, res.Strangers, c.Created, c.Updated, c.Deleted)
	for _, n := range res.Joined {
		b.WriteString("\n- Joined the cluster: " + n)
	}
	for _, n := range res.NewNotes {
		b.WriteString("\n- New: " + n)
	}
	for _, n := range res.Resolved {
		b.WriteString("\n- Resolved: " + n)
	}
	for _, n := range res.WentOffline {
		b.WriteString("\n- Went offline: " + n)
	}
	for _, n := range res.BackOnline {
		b.WriteString("\n- Back online: " + n)
	}
	nb.Message = "netbox-sync scan: summary"
	nb.Journal(ctx, "dcim.site", netbox.ID(sites[0]), "info", b.String())
}

// sameField compares a custom field value, treating unset and empty text alike.
func sameField(cur, want any) bool {
	if cur == nil {
		if s, ok := want.(string); ok && s == "" {
			return true
		}
	}
	return netbox.Equal(cur, want)
}

func findAddress(ipObjs map[int]obj, ip string) obj {
	var best obj
	for _, o := range ipObjs {
		if host(netbox.Str(o, "address")) == ip && (best == nil || netbox.ID(o) < netbox.ID(best)) {
			best = o
		}
	}
	return best
}

func host(addr string) string {
	h, _, _ := strings.Cut(addr, "/")
	return h
}

func hasTag(o obj, slug string) bool {
	tags, _ := o["tags"].([]any)
	for _, t := range tags {
		if m, ok := t.(obj); ok && m["slug"] == slug {
			return true
		}
	}
	return false
}

func assignedTo(o obj) string {
	if a, ok := o["assigned_object"].(obj); ok {
		if d, ok := a["device"].(obj); ok {
			return netbox.Str(d, "name") + " " + netbox.Str(a, "name")
		}
	}
	return netbox.Display(o)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
