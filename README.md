# gdcc

[![CI](https://github.com/myguard-labs/gdcc/actions/workflows/ci.yml/badge.svg)](https://github.com/myguard-labs/gdcc/actions/workflows/ci.yml)
[![Release](https://github.com/myguard-labs/gdcc/actions/workflows/release.yml/badge.svg)](https://github.com/myguard-labs/gdcc/actions/workflows/release.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/myguard-labs/gdcc.svg)](https://pkg.go.dev/github.com/myguard-labs/gdcc)

> A dependency-free **Go port of the [DCC](https://www.dcc-servers.net/dcc/)
> (Distributed Checksum Clearinghouse) client** — `check` / `report` — for
> streaming pipelines, with zero on-disk message handling.

gdcc computes DCC's message checksums **byte-for-byte identically to the reference
`dccproc`** and speaks the client-server UDP protocol (anonymous or keyed), so the
public DCC servers accept its queries. The checksums are the part that has to be
exact; they are verified against real `dccproc` 2.3.169 in CI. gdcc is a Go
port of the DCC client code, not DCC itself.

Use it two ways:

- **As a Go library** — `import "github.com/myguard-labs/gdcc/dcc"` and call
  `Client.Check/Report` in-process. This is how the
  [gozer](https://github.com/myguard-labs/gozer) backend uses it: linked directly —
  no subprocess, no `/var/dcc`, no set-uid `dccproc`.
- **As a CLI** — `gdcc check|report|cksum` (message on stdin, never touches disk),
  plus a `gdcc serve` HTTP sidecar.

## Quick start

```go
// library
import "github.com/myguard-labs/gdcc/dcc"

c := &dcc.Client{}                 // zero value: anonymous, public server pool
res, err := c.Check(msg)           // per-checksum counts from the server
v := res.Verdict()                 // {Action: reject|accept|unknown, Bulk *int}
_ = c.Report(msg)                  // report the message to the servers

sums := dcc.Checksums(msg)         // offline: the computed checksums (debug)
```

`Client` mirrors the gazor/gyzor shape: `Servers`, `ClientID`, `Password`,
`Timeout`, `Verbose`, `Log`. An empty `Password` (or `ClientID` 1) is the
anonymous client.

```sh
# CLI — exit 0 = bulk (reject), 1 = not bulk, 2 = error
gdcc check < message.eml
```

## The DRP family

Three pure-Go network clients, one orchestrator binary, one Docker deployment —
each wire-compatible with the original perl/python/C tool:

| Repo | Role |
|------|------|
| [gdcc](https://github.com/myguard-labs/gdcc) | DCC client — library + CLI |
| [gazor](https://github.com/myguard-labs/gazor) | Razor 2 client — library + CLI |
| [gyzor](https://github.com/myguard-labs/gyzor) | Pyzor client — library + CLI |
| [gozer](https://github.com/myguard-labs/gozer) | backend binary — links all three in-process behind one HTTP endpoint |
| [rspamd-dcc-razor-pyzor](https://github.com/myguard-labs/rspamd-dcc-razor-pyzor) | Docker deployment — gozer image + rspamd plugin + dovecot sieve |

The three clients share the same `Client` shape, CLI/env conventions and `serve`
API. Background: [why we rewrote them in Go](https://github.com/myguard-labs/rspamd-dcc-razor-pyzor#the-go-rewrite-gazor-gyzor-gdcc-gozer).

**Why Go?** The classic DCC client is C and forks `dccproc` per message, dragging
in glibc, a set-uid helper, the `dcc` user and `/var/dcc`. gdcc is one static
binary: no fork, the message stays in RAM, and every checksum is parity-tested
against real `dccproc`. Dropping it into gozer lets that image become
`FROM scratch` / distroless-static with zero subprocesses.

## CLI

```sh
gdcc check   < message.eml    # exit 0 = bulk (reject), 1 = not bulk, 2 = error
gdcc report  < message.eml    # report the message to the DCC servers
gdcc cksum   < message.eml    # print the computed checksums (offline, debug)
gdcc register                 # save --client-id/--passwd to a DCC ids file
gdcc serve                    # HTTP sidecar: /check /report /metrics /healthz
```

Every option is settable by flag **or** environment variable (flag > env >
DCC ids file > default):

| flag | env | meaning |
|------|-----|---------|
| `--servers` | `GDCC_SERVERS` | comma list of `host[:port]` (IPv4/IPv6/hostname); replaces the DNS pool |
| `--port` | `GDCC_PORT` | server port where `--servers` gives none (6277) |
| `--timeout` | `GDCC_TIMEOUT` | network budget of one check or report, DNS included (5s) |
| `--client-id` / `--passwd` | `GDCC_CLIENT_ID` / `GDCC_CLIENT_PASSWD` | authenticated identity (1 = anonymous). An id without a password is looked up in the ids file |
| `--out` | — | `register`: ids file to write (default `DCC_IDS`, else `/var/dcc/ids`) |
| `--threshold` | `GDCC_THRESHOLD` | `check` and `serve`: reject at this body count (0 = DCC "many") |
| `--verbose` | `GDCC_VERBOSE` | per-operation logging (errors are logged either way) |
| `--listen` / `--unix` / `--token` | `GDCC_LISTEN` / `GDCC_UNIX` / `GDCC_TOKEN` | `serve` HTTP listen address `host:port` (default loopback `127.0.0.1:8080`), optional Unix socket, shared secret (**required to bind a non-loopback address**) |
| `--max-concurrent` | `GDCC_MAX_CONCURRENT` | `serve` max in-flight requests (default the number of CPUs; over the limit → `503`) |
| `--log-stdout` | `GDCC_LOG_STDOUT` | `serve` send info/access logs to stdout; **errors/warnings stay on stderr**. `/report` access logged always, `/check` under `--verbose`. |

A value in the environment that gdcc cannot use is reported on stderr and replaced
by the default; a wrong flag or server address ends the program with exit code 2.

With no identity given, gdcc falls back to the DCC ids file (`DCC_IDS` env or
`/var/dcc/ids`) and finally to the anonymous client.

### Credentials

DCC has **no client-side registration** — the dccd operator issues your numeric
client-id and password out of band. Supply them three ways (precedence order):

1. **Flags / env** — `--client-id`+`--passwd` (`GDCC_CLIENT_ID`/`GDCC_CLIENT_PASSWD`).
2. **`gdcc register`** — persists the supplied id+password to a DCC ids file
   (`--out`, else `DCC_IDS`, else `/var/dcc/ids`; dir `0700`, file `0600`, atomic,
   idempotent per id) so later `check`/`report` authenticate automatically. Both
   `--client-id` and `--passwd` are required — it **saves** credentials, it does
   not **obtain** them. A new id is put first, because the first one in the file is
   used. Client-ids run from 32768 (lower ones are ids of servers), and a password
   has at most 32 bytes without white space or `#`. It reports the file it wrote and prints the identity as
   bare `GDCC_CLIENT_ID=`/`GDCC_CLIENT_PASSWD=` lines:

   ```sh
   gdcc --client-id 40000 --passwd s3cret register
   # register: saved client-id 40000 to /var/dcc/ids
   # register: environment variables for this identity (use instead of the file):
   # GDCC_CLIENT_ID=40000
   # GDCC_CLIENT_PASSWD=s3cret
   gdcc --out ./ids --client-id 40000 --passwd s3cret register | grep '^GDCC_' > gdcc.env
   ```
3. **The DCC ids file** itself (`id passwd` lines), drop-in with the standard
   `/var/dcc/ids`.

### serve mode

`gdcc serve` runs a plain **HTTP/1.1** server. **Safe by default:** it binds
loopback (`127.0.0.1:8080`) and bounds in-flight requests (`--max-concurrent`
→ `503` over the limit). Exposing it on another address requires a
`--token` — it refuses a non-loopback bind without one (`/report` writes public
DCC counts). Set `--listen host:port` / `GDCC_LISTEN` (and/or a Unix socket via
`--unix`):

- `POST /check` → `{"action":"reject|accept|unknown","bulk":N,"counts":[...]}` (the `action`/`bulk` shape matches the gozer DCC sub-result: `bulk` is the highest body count, also below the threshold)
- `POST /report` → `{"reported":true}`
- `GET /metrics` → Prometheus exposition (request/verdict counters, latency histogram)
- `GET /healthz`

POST the raw RFC-822 message as the body (`--data-binary` keeps the bytes intact —
the checksums are computed over them):

```sh
gdcc serve --listen :8080 --token s3cret &

# query — JSON verdict (drop the header if no --token was set)
curl -s --data-binary @message.eml \
  -H 'X-GDCC-Token: s3cret' http://127.0.0.1:8080/check
# {"action":"unknown","bulk":3,"counts":[…]}

# report to the DCC servers — Bearer works too (DCC has no revoke)
curl -s --data-binary @spam.eml -H 'Authorization: Bearer s3cret' http://127.0.0.1:8080/report
curl -s http://127.0.0.1:8080/metrics      # no auth
```

An optional `--token` requires a `Bearer` or `X-GDCC-Token` header on `/check` and
`/report`. Default bind is loopback `127.0.0.1:8080` (gozer is `8077`,
`gyzor serve` `8078`, `gazor serve` `8079`). Messages over 16 MiB are rejected
(`413`), not silently truncated. For an **authenticated** client (`--passwd`),
server answers whose DCC signature does not verify against the password are
ignored, so a spoofed UDP reply cannot inject counts. If no other answer comes,
the error names the password as the likely cause.

Requests with an `Origin` header are refused (`403`): web browsers send it, mail
software does not, and a web page must not be able to report mail through a server
on your loopback address. An existing file at the `--unix` path is only replaced if
it is a socket that nobody listens on.

### What counts as bulk

`reject` means that a body checksum (Body, Fuz1 or Fuz2) reached the threshold.
`accept` means that the server certified the sender: env_From or From, the same
checksums the C client trusts by default. Everything else is `unknown`.

A check asks all servers at once and takes the first answer. A report goes to one
server only, because servers pass reports on to each other and would count the
message twice. With more than one server configured, gdcc first sends a query to
find one that answers. A report without an answer is an error and is not sent to
another server.

## Correctness

The checksums are the make-or-break: a wrong checksum means the server sees a
different fingerprint and DCC silently scores nothing. The `dcc` package is a port
of DCC's `ck.c`, `ckbody.c`, `ckmime.c`, `ckfuz1.c` and `ckfuz2.c`, and of the way
`dccproc` reads headers: the URL/HTML state machines, punycode, the language word
dictionaries, the 8859 charset tables, MIME multipart, base64 and quoted-printable.

A **parity test** compares gdcc with values from `dccproc` 2.3.169 for every mail in
`dcc/testdata/corpus`; a missing checksum fails too. A **wire
test** replays recorded exchanges between the real `dccproc` and a real `dccd`
(`dcc/testdata/wire.tsv`): gdcc must send the same packets and read the same counts. During development the two were also compared on thousands of generated
mails. Where the C program reads outside its own buffers there is nothing to match,
and gdcc returns some checksum instead of crashing. The scanner is fuzzed against
panics and for determinism.

## Scope

Check and report only. DCC has no network "un-report" — a count cannot be
decremented — so there is no revoke (matching gozer, which returns `dcc: null`
for `/revoke`). gdcc does not take the sender's IP address from the `Received`
headers, so it sends no IP checksum, and it keeps no local whitelist.

## Prebuilt binaries

[Releases](https://github.com/myguard-labs/gdcc/releases) carry cgo-free binaries
for Linux, FreeBSD and OpenBSD, each for amd64 and arm64. The Linux and FreeBSD
ones are static. OpenBSD requires programs to go through its libc, so those link
to the base system's libc and libpthread and need nothing else. The `download.sh`
script in the gozer repository fetches the latest one and installs it only if
its checksum matches the release's `checksums.txt`. Give it the OS, the
architecture, the destination directory and `gdcc`:

```sh
curl -fsSLO https://raw.githubusercontent.com/myguard-labs/gozer/main/download.sh
sh download.sh freebsd amd64 /usr/local/bin gdcc
```

Without curl, download the script with `fetch` on FreeBSD or `ftp` on OpenBSD;
the script itself uses whichever is there.

## Build / test

```sh
go build ./cmd/gdcc
go test ./...                                   # includes the dccproc parity gate
go test -fuzz=FuzzChecksums ./dcc               # checksum fuzzing
```

The parity golden vectors (`dcc/testdata/expected.tsv`) are committed;
`dcc/testdata/gen_wire.py` records the packets again and
`dcc/testdata/gen_expected.sh` regenerates them from real `dccproc` (run from a
container that ships the dcc binaries).

## See also

- The rest of the family is in the table above.
- [The Go rewrite: gazor, gyzor, gdcc, gozer](https://github.com/myguard-labs/rspamd-dcc-razor-pyzor#the-go-rewrite-gazor-gyzor-gdcc-gozer) — why the perl/python/C clients were rewritten in Go
- Blog article: <https://deb.myguard.nl/2026/06/rspamd-dcc-razor-pyzor-docker-backend/>
- Docker Hub: <https://hub.docker.com/r/eilandert/rspamd-dcc-razor-pyzor>

## License

**GPLv3**, see [LICENSE](LICENSE). Copyright (C) 2026 Thijs Eilander.

The checksum code is ported from DCC 2.3.169 and some tables are generated from
it. DCC is Copyright (c) 2019 by Rhyolite Software, LLC; its notice and conditions
are in [LICENSE.DCC](LICENSE.DCC) and stay in force for those parts. gdcc is a
modified version, not the DCC software, and is not affiliated with Rhyolite
Software.

Releases up to v1.0.0 were published under the MIT licence.
