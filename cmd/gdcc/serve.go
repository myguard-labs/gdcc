package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/myguard-labs/gdcc/dcc"
)

// serveConfig is resolved from flags/env (flag > env > identity file > default).
type serveConfig struct {
	listen    string // TCP address, e.g. "127.0.0.1:8080" (empty = disabled)
	unix      string // Unix socket path (empty = disabled)
	token     string // optional shared secret (Bearer or X-GDCC-Token)
	maxConc   int    // max in-flight requests (bounded concurrency)
	threshold uint32 // reject at this body count (0 = "many")
	logStdout bool   // send info/access logs to stdout (errors stay on stderr)
	verbose   bool   // also log /check access lines (high volume)
}

// statusWriter captures the response status for the access log.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) { w.code = c; w.ResponseWriter.WriteHeader(c) }

// safetyCheck refuses an unsafe-by-default configuration: a tokenless server
// must not expose its state-changing endpoint (/report writes public DCC counts)
// to the network. With no token, only a loopback TCP bind (or a Unix socket) is
// allowed; binding all interfaces or a routable address requires a token.
func (cfg serveConfig) safetyCheck() error {
	if cfg.token != "" || cfg.listen == "" {
		return nil
	}
	if !isLoopbackListen(cfg.listen) {
		return fmt.Errorf("refusing to serve on %s without a token: set --token/GDCC_TOKEN, or bind a loopback address (127.0.0.1)", cfg.listen)
	}
	return nil
}

// isLoopbackListen reports whether a TCP listen address binds only loopback. An
// empty host (":8080") means all interfaces — not loopback.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

const (
	defaultTimeout = 5 * time.Second // what the client uses for a zero timeout
	readTimeout    = 30 * time.Second
	defaultMaxConc = 8 // when --max-concurrent is below 1
)

// removeStaleSocket clears the --unix path for a new listener. Only a socket that
// nobody answers on is removed: any other file is not ours to delete, and a live
// socket belongs to another instance.
func removeStaleSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s exists and is not a socket", path)
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("%s is in use by a running server", path)
	}
	// Any other error, such as a full queue or no permission, can come from a
	// server that is running.
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("%s may be in use: %w", path, err)
	}
	return os.Remove(path)
}

// newHandler builds the complete HTTP handler, including the concurrency limit.
func newHandler(c *dcc.Client, cfg serveConfig, m *metrics, info *log.Logger) http.Handler {
	if cfg.maxConc < 1 {
		cfg.maxConc = defaultMaxConc
	}
	// Bound in-flight requests: each fans out UDP queries to the DCC servers, so an
	// unbounded server is a socket/goroutine storm under load. Over the limit -> 503.
	sem := make(chan struct{}, cfg.maxConc)
	gate := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
				next(w, r)
			default:
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "busy"})
			}
		}
	}
	// access logs one line per request to the info stream; /check is high
	// volume so it logs only under --verbose, /report always.
	access := func(name string, next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
			next(sw, r)
			if name == "check" && !cfg.verbose {
				return
			}
			info.Printf("%s %d %.1fms", r.URL.Path, sw.code, float64(time.Since(start).Microseconds())/1000)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", getOnly(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	}))
	mux.HandleFunc("/metrics", getOnly(m.ServeHTTP))
	for name, h := range map[string]http.HandlerFunc{
		"check":  checkHandler(c, cfg.threshold, m),
		"report": reportHandler(c, m),
	} {
		mux.HandleFunc("/"+name, noBrowser(cfg.auth(gate(access(name, m.instrument(h))))))
	}
	return mux
}

// getOnly restricts a read-only endpoint to GET and HEAD.
func getOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "GET required", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

// noBrowser refuses requests sent by a web page. Browsers add Origin to every
// POST, mail software does not; without this check any site the user visits could
// report mail through a tokenless server on loopback.
func noBrowser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "browser requests are not accepted", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// runServe starts the HTTP daemon: /check, /report (gozer-shaped JSON),
// /metrics (Prometheus), /healthz. It mirrors the in-process library so a
// standalone gdcc can be a DCC sidecar.
func runServe(c *dcc.Client, cfg serveConfig, stdout, stderr io.Writer) int {
	var infoW io.Writer = stderr
	if cfg.logStdout {
		infoW = stdout
	}
	info := log.New(infoW, "gdcc: ", 0)
	errl := log.New(stderr, "gdcc: ", 0)

	if err := cfg.safetyCheck(); err != nil {
		errl.Println("serve:", err)
		return 2
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// The write timeout starts when the request header is in, so it has to cover
	// the upload and the DCC budget, and leave time for the answer.
	srv := &http.Server{
		Handler:           newHandler(c, cfg, newMetrics(), info),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		WriteTimeout:      readTimeout + timeout + 15*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	var lns []net.Listener
	if cfg.listen != "" {
		ln, err := net.Listen("tcp", cfg.listen)
		if err != nil {
			errl.Println("listen:", err)
			return 1
		}
		lns = append(lns, ln)
		info.Println("listening on", cfg.listen)
	}
	if cfg.unix != "" {
		if err := removeStaleSocket(cfg.unix); err != nil {
			errl.Println("listen unix:", err)
			return 1
		}
		ln, err := net.Listen("unix", cfg.unix)
		if err != nil {
			errl.Println("listen unix:", err)
			return 1
		}
		lns = append(lns, ln)
		info.Println("listening on unix", cfg.unix)
	}
	if len(lns) == 0 {
		errl.Println("serve: no --listen or --unix configured")
		return 2
	}
	if cfg.verbose {
		info.Println("repo:", repoURL)
	}

	errc := make(chan error, len(lns))
	var wg sync.WaitGroup
	for _, ln := range lns {
		wg.Add(1)
		go func(ln net.Listener) {
			defer wg.Done()
			errc <- srv.Serve(ln)
		}(ln)
	}
	err := <-errc
	_ = srv.Close()
	wg.Wait()
	if err != nil && err != http.ErrServerClosed {
		errl.Println("serve:", err)
		return 1
	}
	return 0
}

// checkResponse is the gozer-compatible /check answer: action + bulk, plus the
// raw per-checksum counts for debugging.
type checkResponse struct {
	Action string      `json:"action"` // reject | accept | unknown
	Bulk   *int        `json:"bulk"`
	Counts []countJSON `json:"counts,omitempty"`
}

type countJSON struct {
	Label string `json:"label"`
	Cur   uint32 `json:"cur"`
	Prev  uint32 `json:"prev"`
}

func checkHandler(c *dcc.Client, threshold uint32, m *metrics) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		msg, err := readBody(w, r)
		if err != nil {
			return
		}
		m.inc(&m.checkTotal)
		res, err := c.CheckContext(r.Context(), msg)
		if err != nil {
			m.inc(&m.errorTotal)
			m.verdictInc("unknown")
			writeJSON(w, http.StatusBadGateway, checkResponse{Action: "unknown"})
			return
		}
		v := verdict(res, threshold)
		m.verdictInc(v.Action.String())
		out := checkResponse{Action: v.Action.String(), Bulk: v.Bulk}
		if v.Action == dcc.ActionUnknown {
			// Like gozer: a count below the threshold is still worth knowing.
			if count, ok := res.BodyCount(); ok {
				n := int(count)
				out.Bulk = &n
			}
		}
		for _, ck := range res.Counts {
			out.Counts = append(out.Counts, countJSON{ck.Label, ck.Cur, ck.Prev})
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func reportHandler(c *dcc.Client, m *metrics) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		msg, err := readBody(w, r)
		if err != nil {
			return
		}
		m.inc(&m.reportTotal)
		if err := c.ReportContext(r.Context(), msg); err != nil {
			m.inc(&m.errorTotal)
			writeJSON(w, http.StatusBadGateway, map[string]bool{"reported": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"reported": true})
	}
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return nil, fmt.Errorf("method")
	}
	msg, err := readCapped(r.Body, maxStdin)
	if err == errTooLarge {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return nil, err
	}
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return nil, err
	}
	return msg, nil
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// auth wraps a handler with the optional shared-secret check (Bearer token or
// X-GDCC-Token header). No token configured → open.
func (cfg serveConfig) auth(next http.HandlerFunc) http.HandlerFunc {
	if cfg.token == "" {
		return next
	}
	want := sha256.Sum256([]byte(cfg.token))
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-GDCC-Token")
		if got == "" {
			if a := r.Header.Get("Authorization"); strings.HasPrefix(a, "Bearer ") {
				got = strings.TrimPrefix(a, "Bearer ")
			}
		}
		// Comparing hashes hides the token's length as well as its content.
		sum := sha256.Sum256([]byte(got))
		if subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}
