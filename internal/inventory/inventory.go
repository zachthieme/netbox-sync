// Package inventory reads the declared home-lab layout: rooms, racks, devices,
// cables and VLANs, from one YAML file. "netbox-sync apply" makes NetBox match it.
package inventory

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Inventory is the whole file.
type Inventory struct {
	Site         string            `yaml:"site"`
	Colors       map[string]string `yaml:"colors"`
	Locations    []Floor           `yaml:"locations"`
	Racks        []Rack            `yaml:"racks"`
	VLANs        []VLAN            `yaml:"vlans"`
	Prefixes     []Prefix          `yaml:"prefixes"`
	IPRanges     []IPRange         `yaml:"ip_ranges"`
	ServiceIPs   []ServiceIP       `yaml:"service_ips"`
	DeviceTypes  []DeviceType      `yaml:"device_types"`
	Roles        []Role            `yaml:"roles"`
	Devices      []Device          `yaml:"devices"`
	Bays         []Bay             `yaml:"bays"`
	PatchPanel   PatchPanel        `yaml:"patch_panel"`
	Cables       []Cable           `yaml:"cables"`
	Reservations []Reservation     `yaml:"reservations"`
	Interfaces   []InterfaceConfig `yaml:"interfaces"`
}

// Floor holds rooms.
type Floor struct {
	Floor string   `yaml:"floor"`
	Rooms []string `yaml:"rooms"`
}

// Rack is a rack in a room. Width is in inches, 0 for the default (19).
type Rack struct {
	Name        string `yaml:"name"`
	Location    string `yaml:"location"`
	UHeight     int    `yaml:"u_height"`
	Width       int    `yaml:"width"`
	Status      string `yaml:"status"`
	Description string `yaml:"description"`
}

// VLAN is one VLAN at the site.
type VLAN struct {
	VID         int    `yaml:"vid"`
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

// Prefix is one subnet and its VLAN.
type Prefix struct {
	Prefix      string `yaml:"prefix"`
	VLAN        int    `yaml:"vlan"`
	Description string `yaml:"description"`
}

// IPRange is a block of addresses with one purpose.
type IPRange struct {
	Start       string `yaml:"start"`
	End         string `yaml:"end"`
	Status      string `yaml:"status"`
	Description string `yaml:"description"`
}

// ServiceIP is an address no single device owns, such as a load-balancer IP.
type ServiceIP struct {
	Address     string `yaml:"address"`
	DNSName     string `yaml:"dns_name"`
	Description string `yaml:"description"`
}

// DeviceType is a model. Interface names may end in "#a-b", a numbered range.
type DeviceType struct {
	Manufacturer  string      `yaml:"manufacturer"`
	Model         string      `yaml:"model"`
	Slug          string      `yaml:"slug"`
	UHeight       float64     `yaml:"u_height"`
	SubdeviceRole string      `yaml:"subdevice_role"`
	Interfaces    []Interface `yaml:"interfaces"`
	Bays          []string    `yaml:"bays"`
	// Keystones are pass-throughs: each gets a rear port "<name> rear" (the cable
	// from outside) and a front port "<name>" (the patch).
	Keystones []string `yaml:"keystones"`
}

// Interface is an interface template on a device type.
type Interface struct {
	Name string `yaml:"name"`
	Type string `yaml:"type"`
}

// Role is a device role.
type Role struct {
	Name  string `yaml:"name"`
	Slug  string `yaml:"slug"`
	Color string `yaml:"color"`
}

// Device is one device. MAC goes on its first interface; IP, if fixed, on
// IPInterface (default: the first interface). Position 0 means not racked by U.
type Device struct {
	Name        string `yaml:"name"`
	Type        string `yaml:"type"`
	Role        string `yaml:"role"`
	Location    string `yaml:"location"`
	Rack        string `yaml:"rack"`
	Position    int    `yaml:"position"`
	Serial      string `yaml:"serial"`
	MAC         string `yaml:"mac"`
	IP          string `yaml:"ip"`
	IPInterface string `yaml:"ip_interface"`
	// Status is intent: active (default), planned, decommissioning... Not
	// offline: whether a device is up is the daily scan's Online field.
	Status      string `yaml:"status"`
	Description string `yaml:"description"`
	Comments    string `yaml:"comments"` // default: the description
}

// Bay puts a child device in a parent's bay.
type Bay struct {
	Parent string `yaml:"parent"`
	Bay    string `yaml:"bay"`
	Device string `yaml:"device"`
}

// PatchPanel is the room-run panel: port n has a rear port "n rear" (the run)
// and a front port "n" (the patch), both labelled with the room.
type PatchPanel struct {
	Device string      `yaml:"device"`
	Ports  []PanelPort `yaml:"ports"`
}

// PanelPort is one panel position.
type PanelPort struct {
	Port int    `yaml:"port"`
	Room string `yaml:"room"`
}

// Cable joins two ends. An end is [kind, device, port], kind being interface,
// frontport or rearport. Color is a name from Colors or a hex value. Length is
// like "6 in" or "1 ft". A cable that would land on an end already holding some
// other cable is skipped, unless Replace is set: then the old cable is removed.
type Cable struct {
	A       []string `yaml:"a"`
	B       []string `yaml:"b"`
	Color   string   `yaml:"color"`
	Label   string   `yaml:"label"`
	Length  string   `yaml:"length"`
	Status  string   `yaml:"status"`
	Replace bool     `yaml:"replace"`
}

// Reservation shades rack units for planned work.
type Reservation struct {
	Rack        string `yaml:"rack"`
	Units       []int  `yaml:"units"`
	Description string `yaml:"description"`
	User        string `yaml:"user"` // default admin
}

// InterfaceConfig sets VLAN mode and/or a description on existing interfaces.
// With no Mode, only the description is set.
type InterfaceConfig struct {
	Device      string   `yaml:"device"`
	Ports       []string `yaml:"ports"`
	Mode        string   `yaml:"mode"`
	Untagged    int      `yaml:"untagged"`
	Tagged      []int    `yaml:"tagged"`
	Description string   `yaml:"description"`
}

// Load reads and checks an inventory file.
func Load(path string) (*Inventory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse reads and checks inventory YAML. Unknown fields are an error, so a typo
// can't silently drop a setting.
func Parse(data []byte) (*Inventory, error) {
	var inv Inventory
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&inv); err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	if err := inv.check(); err != nil {
		return nil, fmt.Errorf("inventory: %w", err)
	}
	return &inv, nil
}

func (inv *Inventory) check() error {
	var errs []error
	types := map[string]DeviceType{}
	for _, t := range inv.DeviceTypes {
		types[t.Slug] = t
	}
	rooms := map[string]bool{}
	for _, f := range inv.Locations {
		for _, r := range f.Rooms {
			rooms[r] = true
		}
	}
	racks := map[string]bool{}
	for _, r := range inv.Racks {
		racks[r.Name] = true
		if !rooms[r.Location] {
			errs = append(errs, fmt.Errorf("rack %s: unknown room %q", r.Name, r.Location))
		}
	}
	roles := map[string]bool{}
	for _, r := range inv.Roles {
		roles[r.Slug] = true
	}
	devs := map[string]DeviceType{}
	for _, d := range inv.Devices {
		t, ok := types[d.Type]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("device %s: unknown type %q", d.Name, d.Type))
		case (d.MAC != "" || d.IP != "") && len(t.Interfaces) == 0:
			errs = append(errs, fmt.Errorf("device %s: type %s has no interface for its MAC or IP", d.Name, d.Type))
		}
		if _, dup := devs[d.Name]; dup {
			errs = append(errs, fmt.Errorf("device %s: listed twice", d.Name))
		}
		devs[d.Name] = t
		if d.Status == "offline" {
			errs = append(errs, fmt.Errorf("device %s: status is intent (active, planned, decommissioning...); whether it's up is the scan's Online field", d.Name))
		}
		if !roles[d.Role] {
			errs = append(errs, fmt.Errorf("device %s: unknown role %q", d.Name, d.Role))
		}
		if d.Location != "" && !rooms[d.Location] {
			errs = append(errs, fmt.Errorf("device %s: unknown room %q", d.Name, d.Location))
		}
		if d.Rack != "" && !racks[d.Rack] {
			errs = append(errs, fmt.Errorf("device %s: unknown rack %q", d.Name, d.Rack))
		}
	}
	for _, b := range inv.Bays {
		for _, n := range []string{b.Parent, b.Device} {
			if _, ok := devs[n]; !ok {
				errs = append(errs, fmt.Errorf("bay %s/%s: unknown device %q", b.Parent, b.Bay, n))
			}
		}
	}
	if _, ok := devs[inv.PatchPanel.Device]; inv.PatchPanel.Device != "" && !ok {
		errs = append(errs, fmt.Errorf("patch_panel: unknown device %q", inv.PatchPanel.Device))
	}
	for i, c := range inv.Cables {
		for _, end := range [][]string{c.A, c.B} {
			if len(end) != 3 || (end[0] != "interface" && end[0] != "frontport" && end[0] != "rearport") {
				errs = append(errs, fmt.Errorf("cable %d: an end must be [interface|frontport|rearport, device, port], got %v", i+1, end))
			} else if _, ok := devs[end[1]]; !ok {
				errs = append(errs, fmt.Errorf("cable %d: unknown device %q", i+1, end[1]))
			}
		}
		if _, err := inv.Color(c.Color); err != nil {
			errs = append(errs, fmt.Errorf("cable %d: %w", i+1, err))
		}
		if _, _, err := ParseLength(c.Length); err != nil {
			errs = append(errs, fmt.Errorf("cable %d: %w", i+1, err))
		}
	}
	for _, ic := range inv.Interfaces {
		if _, ok := devs[ic.Device]; !ok {
			errs = append(errs, fmt.Errorf("interfaces: unknown device %q", ic.Device))
		}
	}
	return errors.Join(errs...)
}

var hexColor = regexp.MustCompile(`^[0-9a-f]{6}$`)

// Color turns a color name or hex value into NetBox's hex form ("" for none).
func (inv *Inventory) Color(c string) (string, error) {
	if c == "" {
		return "", nil
	}
	if h, ok := inv.Colors[c]; ok {
		return h, nil
	}
	if hexColor.MatchString(c) {
		return c, nil
	}
	return "", fmt.Errorf("unknown color %q", c)
}

// ParseLength reads "6 in" or "1 ft"; "" is no length.
func ParseLength(s string) (float64, string, error) {
	if s == "" {
		return 0, "", nil
	}
	n, unit, ok := strings.Cut(s, " ")
	f, err := strconv.ParseFloat(n, 64)
	if !ok || err != nil || f <= 0 {
		return 0, "", fmt.Errorf("length %q: want like \"6 in\"", s)
	}
	switch unit {
	case "in", "ft", "m", "cm":
		return f, unit, nil
	}
	return 0, "", fmt.Errorf("length %q: unit must be in, ft, m or cm", s)
}

var numbered = regexp.MustCompile(`^(.*)#(\d+)-(\d+)$`)

// Expand turns "Port #1-3" into Port 1, Port 2, Port 3.
func Expand(name string) []string {
	m := numbered.FindStringSubmatch(name)
	if m == nil {
		return []string{name}
	}
	lo, _ := strconv.Atoi(m[2])
	hi, _ := strconv.Atoi(m[3])
	out := make([]string, 0, hi-lo+1)
	for i := lo; i <= hi; i++ {
		out = append(out, m[1]+strconv.Itoa(i))
	}
	return out
}

// Slug makes a NetBox slug from a name ("Sam's room" -> "sams-room").
func Slug(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), "'", "")
	return strings.Trim(nonSlug.ReplaceAllString(s, "-"), "-")
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)
