// Package apply makes NetBox match the declared inventory. It is safe to run
// again: each object is found by its natural key and created or patched, so a
// second run makes no changes.
package apply

import (
	"context"
	"fmt"
	"strconv"

	"github.com/zachthieme/netbox-sync/internal/inventory"
	"github.com/zachthieme/netbox-sync/internal/netbox"
)

type obj = netbox.Obj

type end struct{ kind, device, port string }

var endpoints = map[string]string{
	"interface": "dcim/interfaces/", "frontport": "dcim/front-ports/", "rearport": "dcim/rear-ports/",
}

var objectTypes = map[string]string{
	"interface": "dcim.interface", "frontport": "dcim.frontport", "rearport": "dcim.rearport",
}

type applier struct {
	ctx   context.Context
	nb    *netbox.Client
	inv   *inventory.Inventory
	ports map[end]int // every interface, front and rear port made here
}

// Run applies inv to NetBox. Check nb.Err() and nb.Changes afterwards.
func Run(ctx context.Context, nb *netbox.Client, inv *inventory.Inventory) error {
	a := &applier{ctx: ctx, nb: nb, inv: inv, ports: map[end]int{}}
	a.run()
	return nb.Err()
}

func (a *applier) ensure(path string, lookup, data obj) obj {
	return a.nb.Ensure(a.ctx, path, lookup, data)
}

func (a *applier) run() {
	inv := a.inv
	site := netbox.ID(a.ensure("dcim/sites/", obj{"slug": inventory.Slug(inv.Site)}, obj{"name": inv.Site, "status": "active"}))

	loc := map[string]int{}
	for _, f := range inv.Locations {
		floor := netbox.ID(a.ensure("dcim/locations/", obj{"slug": inventory.Slug(f.Floor), "site_id": site},
			obj{"name": f.Floor, "site": site, "status": "active"}))
		for _, room := range f.Rooms {
			loc[room] = netbox.ID(a.ensure("dcim/locations/", obj{"slug": inventory.Slug(room), "site_id": site},
				obj{"name": room, "site": site, "parent": floor, "status": "active"}))
		}
	}

	racks := map[string]int{}
	for _, r := range inv.Racks {
		data := obj{"site": site, "location": loc[r.Location], "u_height": r.UHeight,
			"status": or(r.Status, "active"), "description": r.Description}
		if r.Width != 0 {
			data["width"] = r.Width
		}
		racks[r.Name] = netbox.ID(a.ensure("dcim/racks/", obj{"name": r.Name, "site_id": site}, data))
	}

	vlan := map[int]int{}
	for _, v := range inv.VLANs {
		vlan[v.VID] = netbox.ID(a.ensure("ipam/vlans/", obj{"vid": v.VID, "site_id": site},
			obj{"name": v.Name, "site": site, "status": "active", "description": v.Description}))
	}
	for _, p := range inv.Prefixes {
		a.ensure("ipam/prefixes/", obj{"prefix": p.Prefix}, obj{"vlan": vlan[p.VLAN], "status": "active",
			"description": p.Description, "scope_type": "dcim.site", "scope_id": site})
	}
	for _, r := range inv.IPRanges {
		a.ensure("ipam/ip-ranges/", obj{"start_address": r.Start, "end_address": r.End},
			obj{"status": r.Status, "description": r.Description})
	}
	for _, s := range inv.ServiceIPs {
		a.ensure("ipam/ip-addresses/", obj{"address": s.Address},
			obj{"status": "active", "role": "vip", "dns_name": s.DNSName, "description": s.Description})
	}

	mfr := map[string]int{}
	types := map[string]inventory.DeviceType{}
	typeID := map[string]int{}
	for _, t := range inv.DeviceTypes {
		if _, ok := mfr[t.Manufacturer]; !ok {
			mfr[t.Manufacturer] = netbox.ID(a.ensure("dcim/manufacturers/", obj{"slug": inventory.Slug(t.Manufacturer)},
				obj{"name": t.Manufacturer}))
		}
		data := obj{"manufacturer": mfr[t.Manufacturer], "model": t.Model, "u_height": t.UHeight, "is_full_depth": false}
		if t.SubdeviceRole != "" {
			data["subdevice_role"] = t.SubdeviceRole
		}
		id := netbox.ID(a.ensure("dcim/device-types/", obj{"slug": t.Slug}, data))
		types[t.Slug], typeID[t.Slug] = t, id
		for _, b := range t.Bays {
			a.ensure("dcim/device-bay-templates/", obj{"device_type_id": id, "name": b}, obj{"device_type": id})
		}
	}
	role := map[string]int{}
	for _, r := range inv.Roles {
		role[r.Slug] = netbox.ID(a.ensure("dcim/device-roles/", obj{"slug": r.Slug}, obj{"name": r.Name, "color": r.Color}))
	}

	dev := map[string]int{}
	for _, d := range inv.Devices {
		t := types[d.Type]
		data := obj{"device_type": typeID[d.Type], "role": role[d.Role], "site": site,
			"status": or(d.Status, "active"), "serial": d.Serial, "description": truncate(d.Description, 200),
			"comments": or(d.Comments, d.Description)}
		// The daily scan owns active <-> offline: don't undo its "offline".
		if data["status"] == "active" {
			if cur := a.nb.Find(a.ctx, "dcim/devices/", obj{"name": d.Name}); netbox.Str(cur, "status") == "offline" {
				delete(data, "status")
			}
		}
		if d.Location != "" {
			data["location"] = loc[d.Location]
		}
		if d.Rack != "" {
			data["rack"] = racks[d.Rack]
		}
		if d.Position != 0 {
			data["position"], data["face"] = d.Position, "front"
		}
		id := netbox.ID(a.ensure("dcim/devices/", obj{"name": d.Name}, data))
		dev[d.Name] = id
		for _, tmpl := range t.Interfaces {
			for _, n := range inventory.Expand(tmpl.Name) {
				a.ports[end{"interface", d.Name, n}] = netbox.ID(a.ensure("dcim/interfaces/",
					obj{"device_id": id, "name": n}, obj{"device": id, "type": tmpl.Type}))
			}
		}
		if len(t.Interfaces) == 0 {
			continue
		}
		first := inventory.Expand(t.Interfaces[0].Name)[0]
		if d.MAC != "" {
			m := a.ensure("dcim/mac-addresses/", obj{"mac_address": d.MAC},
				obj{"assigned_object_type": "dcim.interface", "assigned_object_id": a.ports[end{"interface", d.Name, first}]})
			a.ensure("dcim/interfaces/", obj{"device_id": id, "name": first}, obj{"primary_mac_address": netbox.ID(m)})
		}
		if d.IP != "" {
			on := or(d.IPInterface, first)
			ip := a.ensure("ipam/ip-addresses/", obj{"address": d.IP}, obj{"status": "active",
				"assigned_object_type": "dcim.interface", "assigned_object_id": a.ports[end{"interface", d.Name, on}]})
			a.ensure("dcim/devices/", obj{"name": d.Name}, obj{"primary_ip4": netbox.ID(ip)})
		}
	}

	for _, b := range inv.Bays {
		a.ensure("dcim/device-bays/", obj{"device_id": dev[b.Parent], "name": b.Bay},
			obj{"device": dev[b.Parent], "installed_device": dev[b.Device]})
	}

	// Keystones: a rear port and a front port mapped to it, per keystone.
	for _, d := range inv.Devices {
		for _, k := range types[d.Type].Keystones {
			rear := a.ensure("dcim/rear-ports/", obj{"device_id": dev[d.Name], "name": k + " rear"},
				obj{"device": dev[d.Name], "type": "8p8c", "positions": 1})
			a.frontPort(dev[d.Name], d.Name, k, netbox.ID(rear), "")
			a.ports[end{"rearport", d.Name, k + " rear"}] = netbox.ID(rear)
		}
	}

	// Patch panel: a rear port (the room run) and a front port (the patch) per position.
	if pp := inv.PatchPanel.Device; pp != "" {
		for _, p := range inv.PatchPanel.Ports {
			n := strconv.Itoa(p.Port)
			rear := a.ensure("dcim/rear-ports/", obj{"device_id": dev[pp], "name": n + " rear"},
				obj{"device": dev[pp], "type": "8p8c", "positions": 1, "label": p.Room})
			a.frontPort(dev[pp], pp, n, netbox.ID(rear), p.Room)
			a.ports[end{"rearport", pp, n + " rear"}] = netbox.ID(rear)
		}
	}

	for _, c := range inv.Cables {
		a.cable(c)
	}

	if len(inv.Reservations) > 0 {
		users := map[string]int{}
		for _, r := range inv.Reservations {
			u := or(r.User, "admin")
			if _, ok := users[u]; !ok {
				users[u] = netbox.ID(a.nb.Find(a.ctx, "users/users/", obj{"username": u}))
			}
			a.ensure("dcim/rack-reservations/", obj{"rack_id": racks[r.Rack], "description": r.Description},
				obj{"rack": racks[r.Rack], "units": sortedInts(r.Units), "user": users[u]})
		}
	}

	for _, ic := range inv.Interfaces {
		for _, p := range ic.Ports {
			body := obj{"description": ic.Description}
			if ic.Mode != "" {
				tagged := []int{}
				if ic.Mode == "tagged" {
					for _, v := range ic.Tagged {
						tagged = append(tagged, vlan[v])
					}
				}
				body["mode"], body["untagged_vlan"], body["tagged_vlans"] = ic.Mode, vlan[ic.Untagged], tagged
			}
			a.ensure("dcim/interfaces/", obj{"device_id": dev[ic.Device], "name": p}, body)
		}
	}
}

// frontPort finds a front port or creates it mapped to its rear port. NetBox
// doesn't let the mapping change after creation, so an existing port is kept.
func (a *applier) frontPort(device int, deviceName, name string, rear int, label string) {
	fp := a.nb.Find(a.ctx, "dcim/front-ports/", obj{"device_id": device, "name": name})
	if fp == nil && a.nb.Err() == nil {
		body := obj{"device": device, "name": name, "type": "8p8c",
			"rear_ports": []obj{{"position": 1, "rear_port": rear, "rear_port_position": 1}}}
		if label != "" {
			body["label"] = label
		}
		fp = a.nb.Create(a.ctx, "dcim/front-ports/", body)
	}
	a.ports[end{"frontport", deviceName, name}] = netbox.ID(fp)
}

// cable makes sure c exists. If both ends already share one cable, its color and
// length (and for a Replace cable, its label and status) follow the inventory.
// If an end holds some other cable it is left alone, unless Replace is set.
func (a *applier) cable(c inventory.Cable) {
	ea, eb := end{c.A[0], c.A[1], c.A[2]}, end{c.B[0], c.B[1], c.B[2]}
	ida, okA := a.ports[ea]
	idb, okB := a.ports[eb]
	if !okA || !okB {
		a.fail(fmt.Errorf("cable %v-%v: no such port", c.A, c.B))
		return
	}
	ca := netbox.Ref(a.nb.Get(a.ctx, endpoints[ea.kind], ida), "cable")
	cb := netbox.Ref(a.nb.Get(a.ctx, endpoints[eb.kind], idb), "cable")
	color, _ := a.inv.Color(c.Color)
	want := obj{"color": color}
	if n, unit, _ := inventory.ParseLength(c.Length); n != 0 {
		want["length"], want["length_unit"] = n, unit
	}
	status := or(c.Status, "connected")
	if ca != 0 && ca == cb {
		if c.Replace {
			want["label"], want["status"] = c.Label, status
		}
		a.ensure("dcim/cables/", obj{"id": ca}, want)
		return
	}
	if (ca != 0 || cb != 0) && !c.Replace {
		return
	}
	for _, old := range unique(ca, cb) {
		a.nb.Delete(a.ctx, "dcim/cables/", old)
	}
	body := obj{
		"a_terminations": []obj{{"object_type": objectTypes[ea.kind], "object_id": ida}},
		"b_terminations": []obj{{"object_type": objectTypes[eb.kind], "object_id": idb}},
		"status":         status, "label": c.Label,
	}
	for k, v := range want {
		body[k] = v
	}
	a.nb.Create(a.ctx, "dcim/cables/", body)
}

func (a *applier) fail(err error) {
	if a.nb.Err() == nil {
		a.nb.Fail(err)
	}
}

func unique(ids ...int) []int {
	var out []int
	for _, id := range ids {
		if id != 0 && (len(out) == 0 || out[0] != id) {
			out = append(out, id)
		}
	}
	return out
}

func sortedInts(in []int) []int {
	out := append([]int(nil), in...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
