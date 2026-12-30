// Package unifi reads adopted devices and connected clients from the UniFi
// Network application, with an API key.
package unifi

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client talks to one UniFi console's Network application, default site.
type Client struct {
	base, key string
	http      *http.Client
}

// New returns a client for a console at base (e.g. https://10.0.0.1). The
// console's certificate is self-signed, so it isn't checked.
func New(base, key string) *Client {
	return &Client{
		base: strings.TrimRight(base, "/") + "/proxy/network/api/s/default/",
		key:  key,
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the UDM's certificate is self-signed
		}},
	}
}

// Uplink is where a device connects upward.
type Uplink struct {
	Type       string `json:"type"` // wire or wireless
	MAC        string `json:"uplink_mac"`
	RemotePort int    `json:"uplink_remote_port"`
	DeviceName string `json:"uplink_device_name"`
}

// Device is an adopted UniFi switch, AP or gateway.
type Device struct {
	Name    string  `json:"name"`
	MAC     string  `json:"mac"`
	IP      string  `json:"ip"`
	Version string  `json:"version"`
	Model   string  `json:"model"`
	State   int     `json:"state"` // 1 is connected
	Uplink  *Uplink `json:"uplink"`
}

// Online reports whether the controller has the device connected.
func (d Device) Online() bool { return d.State == 1 }

// Station is one connected client (UniFi calls them stations).
type Station struct {
	MAC      string `json:"mac"`
	IP       string `json:"ip"`
	Hostname string `json:"hostname"`
	Name     string `json:"name"` // alias set in UniFi
	OUI      string `json:"oui"`
	Wired    bool   `json:"is_wired"`
	SwMAC    string `json:"sw_mac"`
	SwPort   int    `json:"sw_port"`
	APMAC    string `json:"ap_mac"`
	ESSID    string `json:"essid"`
	Network  string `json:"network"`
}

// Label is the best name UniFi has for a client.
func (s Station) Label() string {
	for _, n := range []string{s.Name, s.Hostname, s.OUI} {
		if n != "" {
			return n
		}
	}
	return "unknown"
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-KEY", c.key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("unifi %s: %s: %s", path, resp.Status, b)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&env); err != nil {
		return fmt.Errorf("unifi %s: %w", path, err)
	}
	return json.Unmarshal(env.Data, out)
}

// Devices lists the adopted devices.
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	var d []Device
	return d, c.get(ctx, "stat/device", &d)
}

// Stations lists the connected clients.
func (c *Client) Stations(ctx context.Context) ([]Station, error) {
	var s []Station
	return s, c.get(ctx, "stat/sta", &s)
}
