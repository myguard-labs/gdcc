# gdcc

[![CI](https://github.com/myguard-labs/gdcc/actions/workflows/ci.yml/badge.svg)](https://github.com/myguard-labs/gdcc/actions/workflows/ci.yml)
[![Release](https://github.com/myguard-labs/gdcc/actions/workflows/release.yml/badge.svg)](https://github.com/myguard-labs/gdcc/actions/workflows/release.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/myguard-labs/gdcc.svg)](https://pkg.go.dev/github.com/myguard-labs/gdcc)

gdcc is a Go port of the [DCC](https://www.dcc-servers.net/dcc/) client. DCC, the
Distributed Checksum Clearinghouse, counts how many people received the same mail. You
send it checksums of a message and get the counts back.

A high count means bulk, not spam. Your favourite newsletter is bulk too.

The original client, `dccproc`, is a C program that a mail filter starts for every
message. It is installed set-UID and wants a `dcc` user and `/var/dcc`. gdcc is a
single binary, or a Go library you call from your own program. It uses only the
standard library, reads the message from memory and never writes it to disk.

The checksums have to be exact: with a wrong one, DCC counts a message nobody else has.
gdcc computes the same ones as `dccproc` 2.3.169, and [CI checks that](#are-the-checksums-right).

## Quick start

```sh
gdcc check < message.eml    # exits 0 if bulk, 1 if not, 2 on an error
```

```go
import "github.com/myguard-labs/gdcc/dcc"

c := &dcc.Client{}           // anonymous, public servers
res, err := c.Check(msg)     // the server's count for each checksum
v := res.Verdict()           // v.Action is reject, accept or unknown; v.Bulk is *int
_ = c.Report(msg)            // count this message at the servers

sums := dcc.Checksums(msg)   // only compute, no network
```

`Client` has the fields `Servers`, `ClientID`, `Password`, `Timeout`, `Verbose` and
`Log`. With an empty `Password`, or `ClientID` 1, you are anonymous.

## Install

[Releases](https://github.com/myguard-labs/gdcc/releases) have binaries for Linux,
FreeBSD and OpenBSD, on amd64 and arm64. A script in the gozer repository fetches the
latest one and installs it only if it matches the release's `checksums.txt`. Tell it
the OS, the architecture, where to put the binary, and `gdcc`:

```sh
curl -fsSLO https://raw.githubusercontent.com/myguard-labs/gozer/main/download.sh
sh download.sh linux amd64 /usr/local/bin gdcc
```

No curl? Download the script with `fetch` on FreeBSD or `ftp` on OpenBSD. The script
itself uses whichever it finds.

The Linux and FreeBSD binaries are static. OpenBSD wants system calls to go through
its libc, so those link to libc and libpthread from the base system.

Or build it: `go build ./cmd/gdcc`.

## Commands

```sh
gdcc check   < message.eml    # exits 0 if bulk, 1 if not, 2 on an error
gdcc report  < message.eml    # count this message at the DCC servers
gdcc cksum   < message.eml    # print the checksums, no network
gdcc register                 # save --client-id and --passwd to an ids file
gdcc serve                    # HTTP server
```

There is no `revoke`. DCC can count up but not down, so a report stays.

### What counts as bulk

| Verdict | When |
| --- | --- |
| `reject` | A checksum of the body (Body, Fuz1 or Fuz2) reached the threshold. |
| `accept` | The server whitelists the sender, in the envelope or the `From` header. |
| `unknown` | Everything else. |

The default threshold is what DCC calls "many": the point where it stops counting. Set
a lower one with `--threshold`.

A check asks all servers at once and takes the first answer. A report goes to one
server only, because servers pass reports on to each other and would count the message
twice. If you configured more than one, gdcc first looks for one that answers. A
report that gets no answer is an error; gdcc does not try it on another server.

### Options

Every option is a flag or an environment variable. The flag wins, then the
environment, then the DCC ids file.

| Flag | Variable | Meaning |
| --- | --- | --- |
| `--servers` | `GDCC_SERVERS` | Comma-separated `host[:port]` list. Replaces the public servers. |
| `--port` | `GDCC_PORT` | Port for servers given without one. Default 6277. |
| `--timeout` | `GDCC_TIMEOUT` | Time for one check or report, DNS included. Default `5s`. |
| `--client-id`, `--passwd` | `GDCC_CLIENT_ID`, `GDCC_CLIENT_PASSWD` | Your account; 1 is anonymous. An id without a password is looked up in the ids file. |
| `--out` | | `register`: file to write. Default `DCC_IDS`, else `/var/dcc/ids`. |
| `--threshold` | `GDCC_THRESHOLD` | `check` and `serve`: reject from this count. 0 means "many". |
| `--verbose` | `GDCC_VERBOSE` | Log every operation. Errors are always logged. |
| `--listen` | `GDCC_LISTEN` | `serve`: address, default `127.0.0.1:8080`. |
| `--unix` | `GDCC_UNIX` | `serve`: Unix socket. |
| `--token` | `GDCC_TOKEN` | `serve`: shared secret. Required for any TCP address other than loopback. |
| `--max-concurrent` | `GDCC_MAX_CONCURRENT` | `serve`: requests handled at once. Default the number of CPUs. |
| `--log-stdout` | `GDCC_LOG_STDOUT` | `serve`: send informational lines to stdout. Errors and warnings stay on stderr. |

A bad value in the environment is reported on stderr and replaced by the default. A
bad flag or server address ends the program with exit code 2.

### Accounts

The public servers accept anonymous clients, so most people can skip this. You cannot
register yourself: a server operator gives you a client-id and a password. Pass them
as flags or variables, or save them once:

```sh
gdcc --client-id 40000 --passwd the-password register
# register: saved client-id 40000 to /var/dcc/ids
# register: environment variables for this identity (use instead of the file):
# GDCC_CLIENT_ID=40000
# GDCC_CLIENT_PASSWD=the-password
```

This is DCC's own `ids` file, with `id passwd` lines, so an existing one works. A new
id goes first, because the first one is used. Client-ids start at 32768; lower ones
belong to servers. A password has at most 32 bytes, without spaces or `#`.

With an account, gdcc ignores answers whose signature does not match your password. A
forged UDP packet cannot slip in a count that way. If no other answer comes, the error
says the password is the likely cause.

## HTTP server

```sh
gdcc serve --token s3cret &

curl -s --data-binary @message.eml -H 'X-GDCC-Token: s3cret' http://127.0.0.1:8080/check
# {"action":"unknown","bulk":3,"counts":[...]}
```

Use `--data-binary`. Plain `-d` strips the newlines, and then you get the checksums of
a different message.

| Request | Answer |
| --- | --- |
| `POST /check` | `action` as [above](#what-counts-as-bulk). `bulk` is the highest count for the body, also below the threshold. |
| `POST /report` | `{"reported":true}` |
| `GET /metrics` | Prometheus metrics, no token |
| `GET /healthz` | health check, no token |

| Status | Meaning |
| --- | --- |
| `401` | wrong or missing token |
| `403` | the request has an `Origin` header, so it comes from a web page |
| `413` | message over 16 MiB |
| `502` | no server answered, or the message has nothing to compute a checksum of; a check then says `unknown` |
| `503` | too many requests at once |

The token goes in `X-GDCC-Token` or `Authorization: Bearer`. On loopback or a Unix
socket you can do without one. On any other address gdcc refuses to start, because `/report` changes
public counts that nobody can lower again.

An existing file at the `--unix` path is replaced only if it is a socket nobody
listens on. `/report` is always logged, `/check` only with `--verbose`.

To look a message up in Razor and Pyzor as well, use
[gozer](https://github.com/myguard-labs/gozer) instead of three separate servers.

## Are the checksums right?

The `dcc` package is a port of DCC's `ck.c`, `ckbody.c`, `ckmime.c`, `ckfuz1.c` and
`ckfuz2.c`, and of the way `dccproc` reads headers. That includes the parsing of URLs
and HTML, punycode, the dictionaries per language, the ISO 8859 tables, MIME, base64 and
quoted-printable.

- **Checksums.** A test compares gdcc with `dccproc` 2.3.169 for every mail in
  `dcc/testdata/corpus`. A missing checksum fails too.
- **Protocol.** A second test replays recorded exchanges between the real `dccproc`
  and a real `dccd`. gdcc must send the same packets and read the same counts.

For some mails the C program reads outside its own buffers. There is no right answer to
match there, so gdcc returns some checksum and does not crash.

gdcc checks and reports, and that is all. It does not take the sender's IP address from
the `Received` headers, so it sends no IP checksum, and it keeps no local whitelist.

## Tests

```sh
go test ./...
go test -fuzz=FuzzChecksums ./dcc
```

The reference values are in the repository. `dcc/testdata/gen_expected.sh` and
`dcc/testdata/gen_wire.py` make them again, in a container that has the DCC programs.

## The family

| Repository | What it is |
| --- | --- |
| [gdcc](https://github.com/myguard-labs/gdcc) | DCC client, library and command |
| [gazor](https://github.com/myguard-labs/gazor) | Razor client, library and command |
| [gyzor](https://github.com/myguard-labs/gyzor) | Pyzor client, library and command |
| [gozer](https://github.com/myguard-labs/gozer) | HTTP server with all three built in |
| [rspamd-dcc-razor-pyzor](https://github.com/myguard-labs/rspamd-dcc-razor-pyzor) | Docker image, and plugins for rspamd, SpamAssassin and Dovecot |

The article [Rspamd DCC, Razor and Pyzor in one Go backend](https://deb.myguard.nl/articles/rspamd-dcc-razor-pyzor/)
shows how they fit together.

## License

GPLv3, see [LICENSE](LICENSE). Copyright (C) 2026 Thijs Eilander.

The checksum code is ported from DCC 2.3.169, and some tables are generated from it.
DCC is Copyright (c) 2019 by Rhyolite Software, LLC. Its notice and conditions are in
[LICENSE.DCC](LICENSE.DCC) and stay in force for those parts. gdcc is a modified
version, not the DCC software, and is not affiliated with Rhyolite Software.

Releases up to v1.0.0 were published under the MIT licence.
