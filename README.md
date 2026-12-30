# netbox-sync

Keeps [NetBox](https://netbox.dev) in step with the home lab. One binary, two commands:

- **`apply`** makes NetBox match the declared layout in an inventory file: rooms,
  racks, device types, devices, bays, patch panel, cables, VLANs, prefixes and
  addresses. The inventory lives in the home-lab repo
  (`clusters/theverse-lab/apps/netbox/inventory.yaml`); run this after editing it.
- **`scan`** records what the network reports. A CronJob in the cluster runs it
  daily. It reads UniFi (adopted devices and connected clients) and Kubernetes (nodes).

```bash
NETBOX_TOKEN="$(security find-generic-password -s netbox-api-token -w)" \
  go run . apply -n ~/code/home-lab/clusters/theverse-lab/apps/netbox/inventory.yaml
```

`-n` is a dry run (report, don't write), `-v` prints every change, `-profile` the requests made.

## What the scan may change

The scan never moves cables or devices, so it can't fight `apply`. It owns only:

- **Status, between Active and Offline.** An active device the network doesn't see goes
  Offline; an offline one seen again goes back to Active, each with a journal entry.
  Other statuses (planned, decommissioning, ...) are plans and belong to the inventory,
  which can't say `offline`; `apply` leaves a device the scan made Offline alone. If
  UniFi answers with no clients, or more than half the active devices seem gone at once,
  the scan stops and changes nothing: that looks like a broken source, not an outage.

- **Custom fields on devices** (group "Network scan"): `online`, `software` (firmware or
  Talos and kubelet version), `seen_on` (switch port, AP or uplink as UniFi reports it)
  and `sync_note`.
- **DHCP addresses:** a device with no fixed address in the inventory gets the address it
  is seen at, tagged `observed`, as its primary IPv4. Fixed addresses are only compared.
- **Unknown clients:** a client no device claims is recorded as an IP address with status
  DHCP, tagged `discovered`, with its name and MAC. The record goes when the client moves
  to another address or a device in the inventory claims its MAC.

The scan writes a disagreement between the network and NetBox to `sync_note`, and adds a
journal entry to the device. It adds a "Resolved" entry when the disagreement clears. It
checks for:

- a device seen on a different switch port, or at a different address;
- a device online while NetBox says it's planned, staged or failed;
- a node whose Kubernetes role differs from NetBox's.

Fix these by editing the inventory and running `apply`.

## How changes are logged

- **Changelog:** every write is made as the NetBox user `netbox-sync`, so NetBox's
  changelog (Other > Change Log) shows each change under that name. Each change carries a
  reason in its message, like "netbox-sync scan: AP-Closet seen at 10.0.0.116".
  `apply` writes carry "netbox-sync apply".
- **Run summary:** each scan that changes something adds a summary journal entry to the
  site.
- **Quiet runs:** a run that finds nothing new writes nothing.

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
copy. `apply` makes about 20 requests and takes about 12 s; a scan that finds nothing new
takes about 5 s.

## Development

`make test lint`, then `make release` pushes `main`; GitHub Actions builds
`ghcr.io/zachthieme/netbox-sync:<commit>` for arm64 and amd64.
