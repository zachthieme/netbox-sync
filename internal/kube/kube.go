// Package kube lists Kubernetes nodes: names, addresses, versions and readiness.
// It needs only "list nodes".
package kube

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const accountDir = "/var/run/secrets/kubernetes.io/serviceaccount/"

// Client talks to one cluster.
type Client struct {
	base      string
	tokenFile string
	http      *http.Client
}

// New returns a client for an API address that needs no login, such as the one
// "kubectl proxy" serves.
func New(base string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 30 * time.Second}}
}

// InCluster returns a client that uses the pod's service account, or nil when
// not running in a pod.
func InCluster() (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if _, err := os.Stat(accountDir + "token"); host == "" || err != nil {
		return nil, nil //nolint:nilnil // outside a cluster is a normal way to run
	}
	ca, err := os.ReadFile(accountDir + "ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read cluster certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("cluster certificate is not valid PEM")
	}
	c := New("https://" + net.JoinHostPort(host, port))
	c.tokenFile = accountDir + "token"
	c.http.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return c, nil
}

// Node is one machine.
type Node struct {
	Name         string
	IP           string // InternalIP
	ControlPlane bool
	Ready        bool
	OS           string // e.g. "Talos (v1.15.2)"
	Kubelet      string // e.g. "v1.38.1"
	UUID         string // the machine's; Omni's ID for it
	Memory       int64  // bytes
	Storage      int64  // bytes, on the system drive
}

type nodeList struct {
	Items []struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
		Status struct {
			Addresses []struct {
				Type    string `json:"type"`
				Address string `json:"address"`
			} `json:"addresses"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
			NodeInfo struct {
				OSImage        string `json:"osImage"`
				KubeletVersion string `json:"kubeletVersion"`
				SystemUUID     string `json:"systemUUID"`
			} `json:"nodeInfo"`
			Capacity struct {
				Memory  string `json:"memory"`
				Storage string `json:"ephemeral-storage"`
			} `json:"capacity"`
		} `json:"status"`
	} `json:"items"`
}

// quantity reads a size as nodes report it ("8080088Ki", "997406875648"), or 0.
func quantity(s string) int64 {
	unit := int64(1)
	for suffix, n := range map[string]int64{"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30} {
		if t, ok := strings.CutSuffix(s, suffix); ok {
			s, unit = t, n
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0
	}
	return n * unit
}

// Nodes lists the cluster's nodes.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/v1/nodes", nil)
	if err != nil {
		return nil, err
	}
	if c.tokenFile != "" {
		tok, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return nil, fmt.Errorf("list nodes: %s: %s", resp.Status, b)
	}
	var l nodeList
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&l); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	out := make([]Node, 0, len(l.Items))
	for _, it := range l.Items {
		n := Node{Name: it.Metadata.Name, OS: it.Status.NodeInfo.OSImage, Kubelet: it.Status.NodeInfo.KubeletVersion,
			UUID: it.Status.NodeInfo.SystemUUID, Memory: quantity(it.Status.Capacity.Memory), Storage: quantity(it.Status.Capacity.Storage)}
		_, n.ControlPlane = it.Metadata.Labels["node-role.kubernetes.io/control-plane"]
		for _, a := range it.Status.Addresses {
			if a.Type == "InternalIP" && n.IP == "" && !strings.Contains(a.Address, ":") {
				n.IP = a.Address
			}
		}
		for _, cond := range it.Status.Conditions {
			if cond.Type == "Ready" {
				n.Ready = cond.Status == "True"
			}
		}
		out = append(out, n)
	}
	return out, nil
}
