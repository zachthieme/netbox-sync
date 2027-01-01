# netbox-sync

Records what the home lab's network reports in [NetBox](https://netbox.dev).
NetBox is the source of truth for the layout (racks, devices, cables, VLANs), edited in
its web page; `scan` adds what UniFi (adopted devices and connected clients) and
Kubernetes (nodes) report. A CronJob in the cluster runs it daily.

```bash
NETBOX_TOKEN="$(security find-generic-password -s netbox-api-token -w)" UNIFI_API_KEY=... \
  go run . scan -n
```

Until 2026-12-31 there was also an `apply` command that loaded the layout from an
inventory file; it's in git history.

`netbox-sync serve` waits to be asked for a scan instead, for the "Scan now" button on the
home dashboard: `POST /scan` starts one, unless one is running or ended under 30 seconds
ago, and `GET /status` says how the last one went. It has no login and can only start the
same scan, so a network policy should limit who reaches it. `LISTEN` sets its address
(default `:8080`). It also looks at the cluster every minute and scans when a new node has
become ready, so an installed Pi is in NetBox a few minutes after it joins.

`-n` is a dry run (report, don't write), `-v` prints every change, `-profile` the requests made.

## What the scan may change

The scan never moves cables or devices and never touches Status, so it can't fight
edits made in the web page. Two fields keep intent and reality apart:

- **Status** (built in) is intent: active, planned, decommissioning. It's set by hand
  in NetBox; use Online, not Offline, for a device that's merely down.
- **Online** (custom) is what the last scan saw, with **Offline since**, the date it was
  first found down. Offline since is written once when a device goes down and cleared
  once when it's back, so a device that stays down costs nothing day to day.

The scan owns only:

- **Custom fields on devices** (group "Network scan"): `online`, `offline_since`,
  `software` (firmware or Talos and kubelet version), `seen_on` (switch port or uplink as
  UniFi reports it; just "Wi-Fi" for Wi-Fi clients, so roaming between APs isn't a change)
  and `sync_note`. A device that goes down or comes back gets a journal entry.
- **DHCP addresses:** a device with no fixed address in NetBox gets the address it
  is seen at, tagged `observed`, as its primary IPv4. Fixed addresses are only compared. An `observed`
  address that's no device's primary any more is deleted.
- **A Pi that joins the cluster:** Omni gives a board a new name when it's installed, so
  the scan renames the Pi in NetBox, sets its role (`k8s-worker` or `k8s-control-plane`)
  and writes a new description and comments with its Omni ID, memory and storage. The old
  text goes in the device's journal. It finds the Pi by address: Kubernetes has the
  node's, UniFi its MAC, and NetBox the Pi with that MAC on an interface. Only devices
  whose type starts with "Raspberry Pi" are changed, and only on a single clear match.
- **Unknown clients:** a client no device claims is recorded as an IP address with status
  DHCP, tagged `discovered`, with its name and MAC. The record goes when the client moves
  to another address or a device in NetBox claims its MAC.

The scan writes a disagreement between the network and NetBox to `sync_note`, and adds a
journal entry to the device. It adds a "Resolved" entry when the disagreement clears. It
checks for:

- a device seen on a different switch port, or at a different address;
- a device online while its Status says it's out of service (planned, staged, failed, offline);
- a node whose Kubernetes role differs from NetBox's.

Fix these by correcting the record in NetBox (or the network, if the record is right).

## How changes are logged

- **Changelog:** every write is made as the NetBox user `netbox-sync`, so NetBox's
  changelog (Other > Change Log) shows each change under that name. Each change carries a
  reason in its message, like "netbox-sync scan: AP-Closet seen at 10.0.0.116".
- **Run summary:** each scan that changes something adds a summary journal entry to the
  site.
- **Quiet runs:** every field is compared before writing, so a run that finds nothing
  new writes nothing: no changelog entries, no journal entries.
- **Safety stop:** if UniFi answers with no clients, or more than half the active devices
  seem gone at once, the scan stops and writes nothing: that looks like a broken source,
  not an outage. The job fails, which alerts.

## Settings

| Variable | Default | |
|---|---|---|
| `NETBOX_URL` | `https://nb.jjforge.io` | |
| `NETBOX_TOKEN` | | API token (v2, `nbt_…`) |
| `NETBOX_HOST` | | Host header, for reaching NetBox by its service address |
| `UNIFI_URL` | `https://10.0.0.1` | scan only |
| `UNIFI_API_KEY` | | scan only |
| `KUBE_API` | | For example `http://127.0.0.1:8001` from `kubectl proxy`. In a pod the service account is used; elsewhere Kubernetes is skipped unless this is set. |

## Speed

NetBox on a Raspberry Pi takes about 0.6 s to answer each request, however small. So
each endpoint is fetched whole once and compared locally, and every write updates that
copy. A scan that finds nothing new
takes about 5 s.

## Development

`make test lint vuln`, then `make release` pushes `main`; GitHub Actions builds
`ghcr.io/zachthieme/netbox-sync:<commit>` for arm64 and amd64.

If GitHub Actions is down or broken, run `make publish` after the push: it builds and
publishes the same image from this machine. It needs Docker running, and `gh` allowed to
publish packages (`gh auth refresh -s write:packages`, once per machine).

## Licence

[MIT](LICENSE).
