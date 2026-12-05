# magnet2torrent

Magnet-uri to torrent converter as GRPC-service.
Here is two parts: server and client.

## Server usage

```
% ./server help
NAME:
   magnet2torrent - runs magnet2torrent server

USAGE:
   server [global options] command [command options] [arguments...]

VERSION:
   0.0.1

COMMANDS:
   probe    prints what a page answers to the Probe client, a JSON line per address (addresses from the arguments or, one per line, from stdin)
   help, h  Shows a list of commands or help for one command

GLOBAL OPTIONS:
   --host value, -H value    listening host [$LISTEN_HOST]
   --port value, -P value    listening port (default: 50051) [$LISTEN_PORT]
   --default-trackers value  trackers announced for every magnet on top of its own (comma- or whitespace-separated) [$DEFAULT_TRACKERS]
   --allow-local-networks    lets trackers and metainfo sources (xs=, as=) be contacted on local network addresses: loopback, private, link-local, CGNAT, multicast, unspecified, reserved and the rest the README lists (for a tracker on the local network); refused by default, as a torrent or a magnet picks the address [$ALLOW_LOCAL_NETWORKS]
   --link-sources-allow-private  lets Probe fetch web addresses on private networks (RFC 1918, fc00::/7), on ports 80 and 443 only, for a file server next to the instance; loopback, link-local and the other local classes stay refused; trackers keep ALLOW_LOCAL_NETWORKS [$LINK_SOURCES_ALLOW_PRIVATE]
   --probe-slots value       Probe calls a pod runs at once; one more is refused at once with RESOURCE_EXHAUSTED (probe_busy) (default: 32) [$PROBE_SLOTS]
   --probe-timeout value     deadline of a Probe call, past which it answers timeout; rest-api waits 50s, keep it below (default: 45s) [$PROBE_TIMEOUT]
   --probe-hosts-file value  file of "cloud <host>" and "platform <host>" lines: Probe answers that class for the host and its subdomains, before DNS (# starts a comment) [$PROBE_HOSTS_FILE]
   --probe-host value        probe listening host [$PROBE_HOST]
   --probe-port value        probe listening port (default: 8081) [$PROBE_PORT]
   --use-probe               enable probe [$USE_PROBE]
   --pprof-host value        pprof listening host [$PPROF_HOST]
   --pprof-port value        pprof listening port (default: 8082) [$PPROF_PORT]
   --use-pprof               enable pprof [$USE_PPROF]
   --prom-host value         prometheus metrics listening host [$PROM_HOST]
   --prom-port value         prometheus metrics listening port (default: 8083) [$PROM_PORT]
   --use-prom                use prometheus metrics [$USE_PROM]
   --help, -h                show help
   --version, -v             print the version
```

## Local network addresses

`--allow-local-networks` (`ALLOW_LOCAL_NETWORKS`, default `false`). Addresses
that come from a torrent or a magnet are not connected to when they are not
public:

- loopback (`127.0.0.0/8`, `::1`)
- private: RFC 1918 and IPv6 ULA `fc00::/7`
- link-local: `169.254.0.0/16`, with the cloud metadata address
  `169.254.169.254`, and `fe80::/10`
- unspecified `0.0.0.0`, `::`
- multicast
- CGNAT `100.64.0.0/10`
- "this network" `0.0.0.0/8`
- reserved `240.0.0.0/4`, with the broadcast address `255.255.255.255`
- site-local `fec0::/10`, deprecated
- NAT64 local-use `64:ff9b:1::/48` (RFC 8215), whatever it carries: none of
  it is on the internet, and where the IPv4 address sits in it depends on
  the translator
- any of the IPv4 ones above inside IPv6: IPv4-mapped `::ffff:0:0/96`,
  IPv4-compatible `::/96`, NAT64 `64:ff9b::/96` (the last 32 bits), 6to4
  `2002::/16` (bits 16 to 48)

The check is on the address actually connected or sent to, after DNS, so a
name that resolves to such an address and a redirect to one are refused too.
It knows address classes, not your deployment: a node's public address, and
the ports the node or a host-network pod listen on there, are public and
pass. Keep those out with an egress NetworkPolicy. A refusal is logged as a
warning at most once a minute per process, naming the refused `ip:port` and
this variable; a counter counts every refusal. Set it to `true` when a
tracker you use is on your own network. torrent-web-seeder and
magnet2torrent read the same variable.

In magnet2torrent it covers the trackers of a magnet (`tr=`),
`DEFAULT_TRACKERS`, the trackers `Verify` is given and the metainfo sources a
magnet names (`xs=`, `as=`): HTTP on connect, UDP on every send. The counter
is `m2t_local_network_refusals_total`. Peer connections are not covered.

`Probe` (a web address a user pasted to rest-api) does not read this
variable: its own client connects to public addresses on ports 80 and 443
only, whatever `ALLOW_LOCAL_NETWORKS` says. A page on your own network is
refused with class `local` (rest-api answers `link_local`); paste its magnet
or upload its `.torrent` instead. `LINK_SOURCES_ALLOW_PRIVATE=true` opens
`Probe` to private networks only (RFC 1918, `fc00::/7`), on 80 and 443;
loopback, link-local and the other local classes stay refused whatever it
says, and trackers stay behind `ALLOW_LOCAL_NETWORKS`. A private address
refused without the flag leaves one log line naming the flag, at most once a
minute. `PROBE_SLOTS` (32) is how many calls a pod
runs at once, `PROBE_TIMEOUT` (45s) the deadline of one, and
`PROBE_HOSTS_FILE` an optional list of `cloud <host>` and `platform <host>`
lines refused before DNS. `server probe <address>...` prints what the Probe
client sees for each address, a JSON line each with its host but not the
rest of the address.

A file (neither a page nor a `.torrent`) is refused with class `file`,
unless the request sets `media` (rest-api sets it for a caller in
`LINK_MEDIA_DOORS`). Then `Probe` reads the file's first and last 64 KiB
with two `Range` requests (one when the file is 64 KiB or less) to the
address the redirects led to. Both must answer `206` with the total length
in `Content-Range` and the same strong `ETag` or `Last-Modified`, else the
reply is `norange`; a file that is not video or audio of the table answers
`type`. The type and the name's extension in the reply come from the table
in `server/probe_media.go`.

## Private magnets and Verify

A private torrent (BEP 27, `private=1` in its info) may be announced only to
its own trackers. Until the info arrives nobody knows whether a magnet is
private, so the resolve announces its `tr=` and `DEFAULT_TRACKERS` and
looks it up in the DHT, as for any magnet. Once the info is in and it is
private:

- a magnet without `tr=`, or with only blank ones, is refused with
  `FAILED_PRECONDITION` and
  `ErrorInfo{domain: "magnet2torrent", reason: "private_magnet"}`, counted as
  `m2t_resolve_total{outcome="private_refused"}`;
- a magnet with `tr=` gets a torrent whose announce list is exactly its
  `tr=`, trimmed and without blanks, as one tier in the magnet's order, with
  neither `DEFAULT_TRACKERS` nor web seeds, and the reply says
  `private: true`.

`Verify(info_hash, trackers)` checks that a tracker accepts the key in its
URL for a known info-hash. It needs neither the info nor peers and runs no
torrent client: no DHT, no PEX, no `DEFAULT_TRACKERS`, only the trackers
given. Of those it keeps the `http`, `https` and `udp` URLs with a host,
each once, in tier order. One URL at a time it sends one `started` announce
with `numwant=0`; the first tracker that accepts gets a `stopped` from the
same peer (`peer_id`, `key`, port), which ends the check. A URL gets at most
5 s, all of them together 15 s, and the `stopped` 5 s more, sent even when
the caller has gone: give the call a deadline of at least 20 s.

`accepted` proves only that one of the given trackers accepted an announce
for this info-hash. An open tracker accepts any info-hash, so the check does
not prove that the caller holds a key on the tracker where the torrent is
registered.

The reply is an `outcome` and, only when refused, a `class`:

| `outcome` | when |
|---|---|
| `accepted` | a tracker accepted |
| `refused` | none accepted, and one answered with a failure reason (HTTP) or an error response (UDP) |
| `unreachable` | none accepted or refused: network, timeout, an HTTP status other than 200, an unreadable reply, a UDP connection ID mismatch, a local network address |
| `invalid` | the info-hash is not 40 hex digits or no URL is usable; nothing is sent |

The class is the first refusal's, read from the tracker's text:
`unregistered`, `key`, `client`, `account`, otherwise `other`. The text
itself never leaves the process and is not logged, since a tracker can quote
the key back; nor is a URL. A call logs one line, `verify finished`, with the
info-hash, the trackers' registrable domains or IP addresses (at most 32),
the number of URLs, the outcome and the class. The counter is
`m2t_verify_total{outcome, class}`; a call whose caller left before any
tracker accepted or refused is not counted.

What a tracker sees: the pod's IP address, the library's User-Agent, a
`peer_id` with the library's BEP 20 prefix, a random port and `key`,
`uploaded` and `downloaded` 0, and `left` unknown (2^63-1 over HTTP). For
the account behind the key this is a short session in which nothing was
downloaded.

## Client usage

It is connecting to local server instance localhost:50051.
It was made for testing purpose only.

```
% ./client magnet-uri
```