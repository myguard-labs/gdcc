// Command gdcc is a Go DCC (Distributed Checksum Clearinghouse) client. The
// core lives in package dcc, which the gozer backend links in-process behind one
// HTTP endpoint for rspamd; this command is the standalone CLI front-end.
//
// CLI usage (message on stdin, never touches disk):
//
//	gdcc check    < message.eml   # exit 0 = bulk (reject), 1 = not bulk
//	gdcc report   < message.eml   # report the message to the DCC servers
//	gdcc cksum    < message.eml   # print computed checksums (offline, debug)
//	gdcc register                 # save --client-id/--passwd to a DCC ids file
//
// Flags: --servers (comma list of host[:port]), --port, --timeout,
// --client-id, --passwd, --out (register: ids file), --threshold (reject at
// this body count; default "many"), --verbose, --version. Env fallbacks:
// GDCC_SERVERS, GDCC_CLIENT_ID, GDCC_CLIENT_PASSWD, DCC_IDS (ids file path).
//
// DCC has no client-side registration — the dccd operator issues your numeric
// client-id and password out of band — so `register` only persists credentials
// you already have (so later check/report authenticate automatically); it does
// not obtain them. It also prints them as GDCC_CLIENT_ID=/GDCC_CLIENT_PASSWD=
// env lines.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/myguard-labs/gdcc/dcc"
)

var version = "dev"

const repoURL = "https://github.com/myguard-labs/gdcc"

// maxStdin bounds the message read from stdin (DCC messages are small).
const maxStdin = 16 << 20 // 16 MiB

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gdcc", flag.ContinueOnError)
	fs.SetOutput(stderr)
	// Every option is settable by flag and by env (flag > env > default).
	env := envReader{stderr}
	servers := fs.String("servers", os.Getenv("GDCC_SERVERS"), "comma list of DCC servers host[:port] (default public pool)")
	port := fs.Int("port", env.count("GDCC_PORT", 0), "default server port (0 = 6277)")
	timeout := fs.Duration("timeout", env.dur("GDCC_TIMEOUT", defaultTimeout), "total network budget of one check or report")
	clientID := fs.Uint("client-id", uint(env.num("GDCC_CLIENT_ID", 0)), "DCC client-id (1 = anonymous)")
	passwd := fs.String("passwd", "", "DCC client password, default GDCC_CLIENT_PASSWD (authenticated ids)")
	out := fs.String("out", "", "register: ids file to write (default DCC_IDS, else /var/dcc/ids)")
	threshold := fs.Uint("threshold", uint(env.num("GDCC_THRESHOLD", 0)), "check, serve: reject when a body checksum count reaches this (0 = DCC \"many\")")
	verbose := fs.Bool("verbose", env.on("GDCC_VERBOSE"), "log per-operation detail (errors are logged regardless)")
	listen := fs.String("listen", envStr("GDCC_LISTEN", "127.0.0.1:8080"), "serve: HTTP listen address host:port — serves /check,/report,/metrics,/healthz (default loopback 127.0.0.1:8080; '' disables TCP)")
	unix := fs.String("unix", os.Getenv("GDCC_UNIX"), "serve: also serve the HTTP API on this Unix socket path (optional)")
	token := fs.String("token", "", "serve: shared-secret token, default GDCC_TOKEN; required to bind a non-loopback address")
	maxConc := fs.Int("max-concurrent", env.count("GDCC_MAX_CONCURRENT", runtime.NumCPU()), "serve: max in-flight requests, default = CPU count (over the limit -> 503)")
	logStdout := fs.Bool("log-stdout", env.on("GDCC_LOG_STDOUT"), "serve: send info/access logs to stdout; errors stay on stderr")
	showVer := fs.Bool("version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	op := ""
	if len(rest) > 0 {
		op = rest[0]
		// Allow flags after the subcommand too (gdcc serve --listen ...), not just
		// before it — Go's flag package otherwise stops at the first positional.
		if err := fs.Parse(rest[1:]); err != nil {
			return 2
		}
	}
	if *showVer {
		fmt.Fprintln(stdout, "gdcc", version)
		return 0
	}
	if op == "" {
		fmt.Fprintln(stderr, "usage: gdcc [flags] check|report|cksum|register|serve")
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected argument %q after %s\n", fs.Arg(0), op)
		return 2
	}
	if *clientID > math.MaxUint32 || *threshold > math.MaxUint32 {
		fmt.Fprintln(stderr, "--client-id and --threshold must fit in 32 bits")
		return 2
	}
	id, limit := uint32(*clientID), uint32(*threshold) // #nosec G115 -- checked above
	// Not flag defaults: the usage text prints those, and it ends up in logs.
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if !set["token"] {
		*token = os.Getenv("GDCC_TOKEN")
	}

	// newClient resolves the identity, which can read files: only for the commands
	// that go to the network.
	newClient := func() (*dcc.Client, error) {
		srvs, err := parseServers(*servers, *port)
		if err != nil {
			return nil, err
		}
		who := dcc.Identity{ClientID: 1}
		if !set["passwd"] || *passwd != "" { // --passwd= asks for the anonymous client
			who = dcc.ResolveIdentity(id, *passwd)
		}
		if who.Anonymous() && (id > 1 || (id == 0 && os.Getenv("DCC_IDS") != "")) {
			fmt.Fprintln(stderr, "gdcc: no usable client-id and password found, continuing as the anonymous client")
		}
		return &dcc.Client{
			Servers:  srvs,
			ClientID: who.ClientID,
			Password: who.Password,
			Timeout:  *timeout,
			Verbose:  *verbose,
			Log:      func(s string) { fmt.Fprintln(stderr, s) },
		}, nil
	}

	switch op {
	case "register":
		// The password in the environment goes with the id there.
		if envID := env.num("GDCC_CLIENT_ID", 0); !set["passwd"] && (envID == 0 || envID == id) {
			*passwd = os.Getenv("GDCC_CLIENT_PASSWD")
		}
		return runRegister(*out, id, *passwd, stdout, stderr)
	case "cksum":
		raw, err := readStdin(stdin, stderr)
		if err != nil {
			return 2
		}
		for _, ck := range dcc.Checksums(raw) {
			fmt.Fprintf(stdout, "%-12s %s\n", ck.Label+":", ck.Sum)
		}
		return 0
	case "check", "report", "serve":
	default:
		fmt.Fprintf(stderr, "unknown op %q\n", op)
		return 2
	}

	c, err := newClient()
	if err != nil {
		fmt.Fprintln(stderr, op+":", err)
		return 2
	}
	if op == "serve" {
		return runServe(c, serveConfig{listen: *listen, unix: *unix, token: *token, maxConc: *maxConc, threshold: limit, logStdout: *logStdout, verbose: *verbose}, stdout, stderr)
	}
	raw, err := readStdin(stdin, stderr)
	if err != nil {
		return 2
	}
	if op == "check" {
		return doCheck(c, raw, limit, stdout, stderr)
	}
	if err := c.Report(raw); err != nil {
		fmt.Fprintln(stderr, "report:", err)
		return 1
	}
	fmt.Fprintln(stdout, "reported")
	return 0
}

// verdict applies the operator's threshold; 0 means DCC's "many".
func verdict(res dcc.Result, threshold uint32) dcc.Verdict {
	if threshold == 0 {
		return res.Verdict()
	}
	return res.VerdictThreshold(threshold)
}

func doCheck(c *dcc.Client, raw []byte, threshold uint32, stdout, stderr io.Writer) int {
	res, err := c.Check(raw)
	if err != nil {
		fmt.Fprintln(stderr, "check:", err)
		return 2
	}
	for _, ck := range res.Counts {
		fmt.Fprintf(stdout, "%-12s cur=%d prev=%d\n", ck.Label+":", ck.Cur, ck.Prev)
	}
	v := verdict(res, threshold)
	if v.Bulk != nil {
		fmt.Fprintf(stdout, "verdict: %s (bulk=%d)\n", v.Action, *v.Bulk)
	} else {
		fmt.Fprintf(stdout, "verdict: %s\n", v.Action)
	}
	if v.Action == dcc.ActionReject {
		return 0 // bulk/spam → listed
	}
	return 1 // not bulk
}

func readStdin(stdin io.Reader, stderr io.Writer) ([]byte, error) {
	raw, err := readCapped(stdin, maxStdin)
	if err != nil {
		fmt.Fprintln(stderr, "read stdin:", err)
		return nil, err
	}
	return raw, nil
}

// errTooLarge is returned by readCapped when input exceeds the cap, so callers
// reject it instead of processing a silent truncated prefix.
var errTooLarge = errors.New("message exceeds the maximum size")

// readCapped reads up to max bytes and returns errTooLarge if there is more (it
// reads max+1 so an exactly-max message is accepted, an over-cap one rejected).
func readCapped(r io.Reader, max int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > max {
		return nil, errTooLarge
	}
	return b, nil
}

// parseServers turns "h1,h2:1234,[::1]:99" into Servers. An empty spec is the
// public pool, with the port the operator chose.
func parseServers(spec string, defPort int) ([]dcc.Server, error) {
	if defPort < 0 || defPort > 65535 {
		return nil, fmt.Errorf("invalid port %d", defPort)
	}
	var out []dcc.Server
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		host, port := item, defPort
		if h, p, err := net.SplitHostPort(item); err == nil {
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil || n == 0 || h == "" {
				return nil, fmt.Errorf("invalid server %q: want host[:port]", item)
			}
			host, port = h, int(n)
		} else if strings.HasPrefix(item, "[") && strings.HasSuffix(item, "]") {
			// bracketed IPv6 without a port: [::1]
			host = item[1 : len(item)-1]
		}
		// bare IPv6 (no brackets, no port) falls through as host=item.
		out = append(out, dcc.Server{Host: host, Port: port})
	}
	if len(out) == 0 {
		for _, s := range dcc.DefaultServers {
			out = append(out, dcc.Server{Host: s.Host, Port: defPort})
		}
	}
	return out, nil
}

// envReader reads typed environment variables and warns about a value it cannot
// use, because the default that replaces it may not be what the operator meant.
type envReader struct{ warn io.Writer }

func (e envReader) bad(key, want string) {
	fmt.Fprintf(e.warn, "gdcc: ignoring %s: want %s\n", key, want)
}

func (e envReader) num(key string, def uint32) uint32 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		e.bad(key, "a whole number from 0")
		return def
	}
	return uint32(n)
}

// count is num for an int, which has 32 bits on some systems.
func (e envReader) count(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 0 {
		e.bad(key, "a whole number from 0")
		return def
	}
	return int(n)
}

func (e envReader) dur(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.bad(key, "a duration with a unit, such as 5s")
		return def
	}
	return d
}

func (e envReader) on(key string) bool {
	switch strings.ToLower(os.Getenv(key)) {
	case "1", "true", "yes", "on":
		return true
	case "", "0", "false", "no", "off":
		return false
	}
	e.bad(key, "true or false")
	return false
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
