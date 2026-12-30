package inventory

import (
	"slices"
	"strings"
	"testing"
)

const good = `
site: Home
colors: {pink: e0559a}
locations: [{floor: Main floor, rooms: [Office, Closet]}]
racks: [{name: Closet rack, location: Closet, u_height: 20}]
device_types:
  - {manufacturer: Ubiquiti, model: Lite 8, slug: lite8, u_height: 0, interfaces: [{name: "Port #1-3", type: 1000base-t}]}
roles: [{name: Switch, slug: switch, color: "2196f3"}]
devices:
  - {name: SW-A, type: lite8, role: switch, location: Office}
  - {name: SW-B, type: lite8, role: switch, location: Closet, rack: Closet rack}
cables:
  - {a: [interface, SW-A, Port 1], b: [interface, SW-B, Port 3], color: pink, length: "6 in"}
`

func TestParse(t *testing.T) {
	inv, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := inv.Color("pink"); c != "e0559a" {
		t.Errorf("color %q", c)
	}
	if n, u, err := ParseLength(inv.Cables[0].Length); n != 6 || u != "in" || err != nil {
		t.Errorf("length %v %v %v", n, u, err)
	}
}

func TestParseErrors(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unknown field": {"u_height: 20}", "u_height: 20, colour: red}"},
		"unknown type":  {"name: SW-A, type: lite8", "name: SW-A, type: lite9"},
		"unknown room":  {"location: Office}", "location: Attic}"},
		"bad end":       {"[interface, SW-B, Port 3]", "[cable, SW-B, Port 3]"},
		"bad color":     {"color: pink", "color: mauve"},
		"bad length":    {`"6 in"`, `"six in"`},
		"offline":       {"location: Office}", "location: Office, status: offline}"},
	} {
		if _, err := Parse([]byte(strings.Replace(good, edit[0], edit[1], 1))); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestExpandAndSlug(t *testing.T) {
	if got := Expand("Port #1-3"); !slices.Equal(got, []string{"Port 1", "Port 2", "Port 3"}) {
		t.Errorf("%v", got)
	}
	if got := Expand("eth0"); !slices.Equal(got, []string{"eth0"}) {
		t.Errorf("%v", got)
	}
	if got := Slug("Sam's room"); got != "sams-room" {
		t.Errorf("%q", got)
	}
}
