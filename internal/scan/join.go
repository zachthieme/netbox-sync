package scan

import (
	"context"
	"fmt"
	"strings"

	"github.com/zachthieme/netbox-sync/internal/kube"
	"github.com/zachthieme/netbox-sync/internal/netbox"
)

// Join is a Raspberry Pi in NetBox that turned up in the cluster under a name
// NetBox doesn't have: Omni names a board when it joins, so an installed or
// reinstalled one gets a new name.
type Join struct {
	Device NBDevice // as NetBox has it
	Node   kube.Node
}

// Role is the NetBox role for the node.
func (j Join) Role() string {
	if j.Node.ControlPlane {
		return "k8s-control-plane"
	}
	return "k8s-worker"
}

// Description says what the board is now.
func (j Join) Description() string {
	parts := []string{}
	if j.Node.UUID != "" {
		parts = append(parts, "Omni ID "+j.Node.UUID+".")
	}
	if j.Node.Memory > 0 && j.Node.Storage > 0 {
		parts = append(parts, fmt.Sprintf("%.1f GB memory, %.0f GB storage.", float64(j.Node.Memory)/(1<<30), float64(j.Node.Storage)/1e9))
	}
	return strings.Join(parts, " ")
}

// Joins finds them by address: Kubernetes gives the node's, UniFi says which MAC
// has it, and NetBox which Pi that is. Anything ambiguous is left alone.
func Joins(s Snapshot) []Join {
	known, ready := map[string]bool{}, map[string]bool{}
	for _, d := range s.NBDevices {
		known[d.Name] = true
	}
	for _, n := range s.Nodes {
		if n.Ready {
			ready[n.Name] = true
		}
	}
	macs := map[string][]string{} // address -> wired clients at it
	for _, st := range s.Stations {
		if st.Wired && st.IP != "" {
			macs[st.IP] = append(macs[st.IP], strings.ToLower(st.MAC))
		}
	}
	var joins []Join
	for _, n := range s.Nodes {
		if !n.Ready || known[n.Name] || len(macs[n.IP]) != 1 {
			continue
		}
		var match []NBDevice
		for _, d := range s.NBDevices {
			if _, ok := d.MACIface[macs[n.IP][0]]; ok {
				match = append(match, d)
			}
		}
		if len(match) == 1 && strings.HasPrefix(match[0].Model, "Raspberry Pi") && !ready[match[0].Name] {
			joins = append(joins, Join{match[0], n})
		}
	}
	return joins
}

// rename gives the snapshot the devices' new names and roles, so the rest of
// the scan sees them as the nodes they are.
func (s *Snapshot) rename(joins []Join) {
	for _, j := range joins {
		for i := range s.NBDevices {
			if d := &s.NBDevices[i]; d.ID == j.Device.ID {
				d.Name, d.Role = j.Node.Name, j.Role()
			}
		}
		s.Ports[j.Node.Name] = s.Ports[j.Device.Name]
	}
}

// join records them. Status stays as it is: it's set by hand.
func (s *Scanner) join(ctx context.Context, joins []Join, res *Result) {
	nb := s.NB
	for _, j := range joins {
		role := nb.Find(ctx, "dcim/device-roles/", obj{"slug": j.Role()})
		if role == nil {
			s.logf("%s joined the cluster, but NetBox has no role %s", j.Node.Name, j.Role())
			continue
		}
		d := j.Device
		nb.Message = fmt.Sprintf("netbox-sync scan: %s joined the cluster as %s", d.Name, j.Node.Name)
		want := obj{"name": j.Node.Name, "role": netbox.ID(role)}
		note := fmt.Sprintf("%s joined the cluster as %s (%s).", d.Name, j.Node.Name, j.Role())
		if text := j.Description(); text != "" {
			want["description"], want["comments"] = text, text
			for _, old := range []string{d.Description, d.Comments} {
				if old != "" && old != text && !strings.Contains(note, old) {
					note += "\n\nNotes before that: " + old
				}
			}
		}
		nb.Update(ctx, "dcim/devices/", obj{"id": d.ID, "display": d.Name, "name": d.Name, "description": d.Description}, want)
		nb.Journal(ctx, "dcim.device", d.ID, "success", note)
		res.Joined = append(res.Joined, d.Name+" is now "+j.Node.Name+" ("+j.Role()+")")
	}
}
