// Command netbox-sync keeps NetBox in step with the home lab.
//
//	netbox-sync scan [-n] [-v]   record what the network reports
//	netbox-sync serve            wait to be asked for a scan (LISTEN, default :8080)
//
// NetBox is the source of truth for the layout; edit it in the web page.
//
// Settings come from the environment: NETBOX_URL (default https://nb.jjforge.io),
// NETBOX_TOKEN, NETBOX_HOST (optional Host header), UNIFI_URL (default
// https://10.0.0.1), UNIFI_API_KEY, and KUBE_API (optional; in a pod the
// service account is used, elsewhere Kubernetes is skipped unless it's set).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"
	_ "time/tzdata" // dates in the container's TZ; distroless has no zone files

	"github.com/zachthieme/netbox-sync/internal/kube"
	"github.com/zachthieme/netbox-sync/internal/netbox"
	"github.com/zachthieme/netbox-sync/internal/scan"
	"github.com/zachthieme/netbox-sync/internal/unifi"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "netbox-sync:", err)
		os.Exit(1)
	}
}

const usage = `usage:
  netbox-sync scan [-n] [-v] [-profile]
  netbox-sync serve`

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cmd := args[0]
	if cmd == "serve" {
		k, err := cluster()
		if err != nil {
			return err
		}
		return serve(ctx, env("LISTEN", ":8080"), k, func(ctx context.Context, out io.Writer) error {
			return run(ctx, []string{"scan"}, out)
		})
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	dry := fs.Bool("n", false, "dry run: report changes without making them")
	verbose := fs.Bool("v", false, "print every change")
	profile := fs.Bool("profile", false, "print the requests made")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	nb := netbox.New(env("NETBOX_URL", "https://nb.jjforge.io"), os.Getenv("NETBOX_TOKEN"), os.Getenv("NETBOX_HOST"))
	if os.Getenv("NETBOX_TOKEN") == "" {
		return netbox.ErrNoToken
	}
	nb.DryRun = *dry
	if *verbose {
		nb.Debug = out
	}
	start := time.Now()
	var err error
	switch cmd {
	case "scan":
		err = runScan(ctx, nb, out)
	default:
		return errors.New(usage)
	}
	if *profile {
		printProfile(out, nb)
	}
	if err != nil {
		return err
	}
	verb := "done"
	if *dry {
		verb = "dry run, would make"
	}
	c := nb.Changes
	_, _ = fmt.Fprintf(out, "%s: %d created, %d updated, %d deleted (%s)\n", verb, c.Created, c.Updated, c.Deleted,
		time.Since(start).Round(time.Second))
	return nil
}

// cluster returns the Kubernetes client, or nil when there's no cluster to ask.
func cluster() (*kube.Client, error) {
	if api := os.Getenv("KUBE_API"); api != "" {
		return kube.New(api), nil
	}
	return kube.InCluster()
}

func runScan(ctx context.Context, nb *netbox.Client, out io.Writer) error {
	key := os.Getenv("UNIFI_API_KEY")
	if key == "" {
		return errors.New("set UNIFI_API_KEY")
	}
	s := &scan.Scanner{NB: nb, UniFi: unifi.New(env("UNIFI_URL", "https://10.0.0.1"), key), Log: out}
	var err error
	if s.Kube, err = cluster(); err != nil {
		return err
	}
	if s.Kube == nil {
		_, _ = fmt.Fprintln(out, "not in a cluster and KUBE_API unset: skipping Kubernetes")
	}
	res, err := s.Run(ctx)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "scanned %d devices (%d online), %d unknown clients\n", res.Devices, res.Online, res.Strangers)
	for _, n := range res.Joined {
		_, _ = fmt.Fprintln(out, "joined the cluster:", n)
	}
	for _, n := range res.NewNotes {
		_, _ = fmt.Fprintln(out, "new note:", n)
	}
	for _, n := range res.Resolved {
		_, _ = fmt.Fprintln(out, "resolved:", n)
	}
	for _, n := range res.WentOffline {
		_, _ = fmt.Fprintln(out, "went offline:", n)
	}
	for _, n := range res.BackOnline {
		_, _ = fmt.Fprintln(out, "back online:", n)
	}
	return nil
}

func printProfile(out io.Writer, nb *netbox.Client) {
	keys := make([]string, 0, len(nb.Calls))
	total, n := time.Duration(0), 0
	for k, s := range nb.Calls {
		keys = append(keys, k)
		total += s.Time
		n += s.Count
	}
	sort.Slice(keys, func(i, j int) bool { return nb.Calls[keys[i]].Time > nb.Calls[keys[j]].Time })
	for _, k := range keys {
		s := nb.Calls[k]
		_, _ = fmt.Fprintf(out, "%6d %7.1fs %s\n", s.Count, s.Time.Seconds(), k)
	}
	_, _ = fmt.Fprintf(out, "%d requests, %.0fs\n", n, total.Seconds())
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
