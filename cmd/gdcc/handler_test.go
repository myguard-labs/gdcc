package main

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/myguard-labs/gdcc/dcc"
)

func quietLog() *log.Logger { return log.New(io.Discard, "", 0) }

func post(h http.Handler, path, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// deadPort is a UDP port nobody listens on.
func deadPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).Port
}

func quietClient(port int) *dcc.Client {
	c := testClient(port)
	c.Log = func(string) {}
	return c
}

func TestHandlerVerdicts(t *testing.T) {
	for _, tc := range []struct {
		cur, threshold uint32
		want           string
	}{
		{dccManyForTest, 0, `{"action":"reject","bulk":16777200,`},
		{50, 0, `{"action":"unknown","bulk":50,`},
		{50, 51, `{"action":"unknown","bulk":50,`},
		{50, 50, `{"action":"reject","bulk":50,`},
	} {
		port, stop := fakeDCC(t, tc.cur, 0)
		m := newMetrics()
		h := newHandler(quietClient(port), serveConfig{threshold: tc.threshold}, m, quietLog())
		rec := post(h, "/check", probe)
		stop()
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), tc.want) {
			t.Errorf("count %d, threshold %d: %d %s", tc.cur, tc.threshold, rec.Code, rec.Body)
		}
		if m.count != 1 {
			t.Errorf("%d latency samples, want 1", m.count)
		}
	}
}

func TestHandlerReport(t *testing.T) {
	port, stop := fakeDCC(t, 0, 0)
	defer stop()
	m := newMetrics()
	h := newHandler(quietClient(port), serveConfig{}, m, quietLog())
	if rec := post(h, "/report", probe); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"reported":true}` {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if m.count != 1 {
		t.Errorf("%d latency samples, want 1", m.count)
	}
	h = newHandler(quietClient(deadPort(t)), serveConfig{}, m, quietLog())
	if rec := post(h, "/report", probe); rec.Code != http.StatusBadGateway || strings.TrimSpace(rec.Body.String()) != `{"reported":false}` {
		t.Errorf("no server: %d %s", rec.Code, rec.Body)
	}
}

// TestHandlerLimit holds the only slot with a server that never answers.
func TestHandlerLimit(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	c := quietClient(conn.LocalAddr().(*net.UDPAddr).Port)
	c.Timeout = time.Minute
	h := newHandler(c, serveConfig{maxConc: 1}, newMetrics(), quietLog())

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/check", strings.NewReader(probe)).WithContext(ctx))
		first <- rec.Code
	}()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, _, err := conn.ReadFromUDP(make([]byte, 2048)); err != nil {
		t.Fatal("no request reached the server: ", err)
	}
	if rec := post(h, "/check", probe); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("second request = %d, want 503", rec.Code)
	}

	// The caller going away must end the backend work and free the slot.
	start := time.Now()
	cancel()
	if code := <-first; code != http.StatusBadGateway {
		t.Errorf("cancelled request = %d, want 502", code)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the slot was held for %s after the caller left", d)
	}
	if rec := post(h, "/check", ""); rec.Code == http.StatusServiceUnavailable {
		t.Error("the slot was not freed")
	}
}

func TestHandlerMethodsAndOrigin(t *testing.T) {
	h := newHandler(quietClient(deadPort(t)), serveConfig{}, newMetrics(), quietLog())
	for _, c := range []struct {
		method, path string
		code         int
		allow        string
	}{
		{"GET", "/healthz", 200, ""},
		{"HEAD", "/metrics", 200, ""},
		{"POST", "/healthz", 405, "GET, HEAD"},
		{"POST", "/metrics", 405, "GET, HEAD"},
		{"GET", "/check", 405, "POST"},
		{"GET", "/report", 405, "POST"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.code || rec.Header().Get("Allow") != c.allow {
			t.Errorf("%s %s = %d, Allow %q", c.method, c.path, rec.Code, rec.Header().Get("Allow"))
		}
	}
	for _, p := range []string{"/check", "/report"} {
		if rec := post(h, p, probe, "Origin", "https://evil.example"); rec.Code != http.StatusForbidden {
			t.Errorf("%s from a web page = %d, want 403", p, rec.Code)
		}
		if rec := post(h, p, probe); rec.Code == http.StatusForbidden {
			t.Errorf("%s without Origin was refused", p)
		}
	}
}

func TestHandlerTokenOnEveryMessageEndpoint(t *testing.T) {
	h := newHandler(quietClient(deadPort(t)), serveConfig{token: "sek"}, newMetrics(), quietLog())
	for _, p := range []string{"/check", "/report"} {
		for tok, want := range map[string]int{"": 401, "se": 401, "sekk": 401, "sek": 502} {
			if rec := post(h, p, probe, "X-GDCC-Token", tok); rec.Code != want {
				t.Errorf("%s with token %q = %d, want %d", p, tok, rec.Code, want)
			}
			if rec := post(h, p, probe, "Authorization", "Bearer "+tok); rec.Code != want {
				t.Errorf("%s with bearer token %q = %d, want %d", p, tok, rec.Code, want)
			}
		}
	}
}

func TestRemoveStaleSocket(t *testing.T) {
	dir := t.TempDir()
	if err := removeStaleSocket(filepath.Join(dir, "none")); err != nil {
		t.Errorf("missing path: %v", err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(file); err == nil {
		t.Error("a regular file must be refused")
	}
	if b, _ := os.ReadFile(file); string(b) != "keep" {
		t.Error("the regular file was touched")
	}

	sock := filepath.Join(dir, "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock})
	if err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(sock); err == nil {
		t.Error("a live socket must be refused")
	}
	ln.SetUnlinkOnClose(false)
	_ = ln.Close()
	if err := removeStaleSocket(sock); err != nil {
		t.Errorf("stale socket: %v", err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Error("the stale socket is still there")
	}
}

func runCLI(t *testing.T, args []string, in string) (int, string, string) {
	t.Helper()
	var out, errb strings.Builder
	code := run(args, strings.NewReader(in), &out, &errb)
	return code, out.String(), errb.String()
}

func TestCLIUsageHidesSecrets(t *testing.T) {
	t.Setenv("GDCC_TOKEN", "tok-XYZZY")
	t.Setenv("GDCC_CLIENT_PASSWD", "pass-XYZZY")
	_, out, errb := runCLI(t, []string{"--help"}, "")
	if !strings.Contains(errb, "-token") {
		t.Fatalf("no usage text: %q", errb)
	}
	if strings.Contains(out+errb, "XYZZY") {
		t.Error("the usage text shows a secret")
	}
}

func TestCLITokenFromEnvironment(t *testing.T) {
	// A wildcard bind is refused without a token, and an unusable port shows that
	// the token check was passed.
	t.Setenv("GDCC_TOKEN", "")
	args := []string{"serve", "--listen", "0.0.0.0:99999"}
	if code, _, _ := runCLI(t, args, ""); code != 2 {
		t.Errorf("without a token: exit %d, want 2", code)
	}
	t.Setenv("GDCC_TOKEN", "sek")
	if code, _, _ := runCLI(t, args, ""); code != 1 {
		t.Errorf("with GDCC_TOKEN: exit %d, want 1", code)
	}
	if code, _, _ := runCLI(t, append(args, "--token="), ""); code != 2 {
		t.Errorf("an explicit empty --token must win over GDCC_TOKEN: exit %d, want 2", code)
	}
}

func TestCLIArguments(t *testing.T) {
	if code, _, errb := runCLI(t, []string{"cksum", "extra"}, probe); code != 2 || !strings.Contains(errb, "extra") {
		t.Errorf("trailing argument: exit %d, %q", code, errb)
	}
	if code, out, _ := runCLI(t, []string{"cksum", "--version"}, probe); code != 0 || strings.Contains(out, "Body") {
		t.Errorf("cksum --version: exit %d, %q", code, out)
	}
}

func TestCLIBadEnvironmentIsReported(t *testing.T) {
	for key, val := range map[string]string{
		"GDCC_TIMEOUT": "500", "GDCC_PORT": "2147483648", "GDCC_VERBOSE": "maybe",
		"GDCC_MAX_CONCURRENT": "-1", "GDCC_THRESHOLD": "4294967296", "GDCC_CLIENT_ID": "x", "GDCC_LOG_STDOUT": "2",
	} {
		t.Run(key, func(t *testing.T) {
			if _, _, errb := runCLI(t, []string{"cksum"}, probe); errb != "" {
				t.Fatalf("control: %q", errb)
			}
			t.Setenv(key, val)
			if _, _, errb := runCLI(t, []string{"cksum"}, probe); !strings.Contains(errb, key) {
				t.Errorf("no warning for %s=%s: %q", key, val, errb)
			}
		})
	}
}

func TestCLIRejectsBadNumbersAndServers(t *testing.T) {
	for _, args := range [][]string{
		{"--client-id", "4294967328", "check"},
		{"--threshold", "4294967296", "check"},
		{"--servers", "mail.example:typo", "check"},
		{"--servers", "mail.example:0", "check"},
		{"--servers", "mail.example:65536", "check"},
		{"--port", "70000", "check"},
	} {
		if code, _, errb := runCLI(t, args, probe); code != 2 || errb == "" {
			t.Errorf("%v: exit %d, %q", args, code, errb)
		}
	}
}

func TestCLIPortAppliesToThePool(t *testing.T) {
	got, err := parseServers("", 7000)
	if err != nil || len(got) != len(dcc.DefaultServers) || got[0] != (dcc.Server{Host: dcc.DefaultServers[0].Host, Port: 7000}) {
		t.Errorf("%v %v", got, err)
	}
	if dcc.DefaultServers[0].Port != 0 {
		t.Error("the shared default was changed")
	}
}

func TestCLICheckAndReport(t *testing.T) {
	port, stop := fakeDCC(t, 50, 0)
	defer stop()
	t.Setenv("DCC_IDS", "")
	srv := []string{"--servers", "127.0.0.1:" + strconv.Itoa(port), "--client-id", "1"}
	if code, out, _ := runCLI(t, append(srv, "check"), probe); code != 1 || !strings.Contains(out, "verdict: unknown") {
		t.Errorf("check: exit %d, %q", code, out)
	}
	if code, out, _ := runCLI(t, append(srv, "check", "--threshold", "50"), probe); code != 0 || !strings.Contains(out, "verdict: reject (bulk=50)") {
		t.Errorf("check with threshold: exit %d, %q", code, out)
	}
	if code, out, _ := runCLI(t, append(srv, "report"), probe); code != 0 || out != "reported\n" {
		t.Errorf("report: exit %d, %q", code, out)
	}
}
