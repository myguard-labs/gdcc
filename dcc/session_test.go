package dcc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// dccServer is a scripted server: reply gets each request and returns the packets
// to send back. It records the requests.
type dccServer struct {
	Server
	mu   sync.Mutex
	seen [][]byte
}

func newDCCServer(t *testing.T, reply func(req []byte) [][]byte) *dccServer {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	s := &dccServer{Server: Server{Host: "127.0.0.1", Port: conn.LocalAddr().(*net.UDPAddr).Port}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := append([]byte(nil), buf[:n]...)
			s.mu.Lock()
			s.seen = append(s.seen, req)
			s.mu.Unlock()
			for _, p := range reply(req) {
				_, _ = conn.WriteToUDP(p, from)
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close(); <-done })
	return s
}

// requests returns what the server has received so far.
func (s *dccServer) requests() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seen[:len(s.seen):len(s.seen)]
}

// ops counts the requests with an opcode.
func (s *dccServer) ops(op byte) int {
	n := 0
	for _, r := range s.requests() {
		if r[3] == op {
			n++
		}
	}
	return n
}

func reqNums(req []byte) opNums {
	return opNums{binary.BigEndian.Uint32(req[8:]), binary.BigEndian.Uint32(req[12:]), binary.BigEndian.Uint32(req[16:]), 0}
}

// answer builds a signed answer in which every checksum has count cur.
func answer(req []byte, cur uint32, passwd string) []byte {
	counts := make([]answerCount, (len(req)-hdrLen-4-sigLen)/ckLen)
	for i := range counts {
		counts[i].cur = cur
	}
	pkt := synthAnswer(reqNums(req), counts)
	signPacket(pkt, signingKey(passwd))
	return pkt
}

func errorPacket(req []byte, text, passwd string) []byte {
	pkt := append(synthAnswer(reqNums(req), nil)[:hdrLen], text...)
	pkt = append(pkt, make([]byte, sigLen)...)
	binary.BigEndian.PutUint16(pkt, uint16(len(pkt)))
	pkt[3] = opError
	signPacket(pkt, signingKey(passwd))
	return pkt
}

func replyCount(cur uint32) func([]byte) [][]byte {
	return func(req []byte) [][]byte { return [][]byte{answer(req, cur, "")} }
}

func silent([]byte) [][]byte { return nil }

func testClient(timeout time.Duration, servers ...*dccServer) *Client {
	c := &Client{Timeout: timeout, Log: func(string) {}}
	for _, s := range servers {
		c.Servers = append(c.Servers, s.Server)
	}
	return c
}

func deadline(t *testing.T, limit time.Duration, f func()) {
	t.Helper()
	start := time.Now()
	f()
	if d := time.Since(start); d > limit {
		t.Errorf("took %s, want at most %s", d, limit)
	}
}

// TestSigningKeyIsTheWholePasswordField: MD5 runs over all of DCC_PASSWD, which is
// 32 bytes. With a 16 byte key no real server accepted a signature.
func TestSigningKeyIsTheWholePasswordField(t *testing.T) {
	if k := signingKey("clientpass"); len(k) != 32 || strings.TrimRight(string(k), "\x00") != "clientpass" {
		t.Errorf("key %q", k)
	}
	if k := signingKey("a-password-of-more-than-16-ch"); !strings.HasPrefix(string(k), "a-password-of-more-than-16-ch\x00") {
		t.Errorf("a long password was cut: %q", k)
	}
	if signingKey("") != nil {
		t.Error("the anonymous client has no key")
	}
}

// TestJunkDoesNotEndTheWait: packets anyone can send must not stop the answer.
func TestJunkDoesNotEndTheWait(t *testing.T) {
	mod := func(f func(p []byte) []byte) func([]byte) []byte {
		return func(req []byte) []byte { return f(answer(req, 99, "pw")) }
	}
	for name, junk := range map[string]func([]byte) []byte{
		"one byte":       func([]byte) []byte { return []byte{1} },
		"short":          mod(func(p []byte) []byte { return p[:hdrLen] }),
		"cut":            mod(func(p []byte) []byte { return p[:len(p)-1] }),
		"trailing bytes": mod(func(p []byte) []byte { return append(p, 0) }),
		"version":        mod(func(p []byte) []byte { p[2] = 13; signPacket(p, signingKey("pw")); return p }),
		"old version":    mod(func(p []byte) []byte { p[2] = 3; signPacket(p, signingKey("pw")); return p }),
		"other id":       mod(func(p []byte) []byte { p[19]++; signPacket(p, signingKey("pw")); return p }),
		"unknown op":     mod(func(p []byte) []byte { p[3] = 6; signPacket(p, signingKey("pw")); return p }),
		"unsigned":       func(req []byte) []byte { return answer(req, 99, "") },
		"unsigned error": func(req []byte) []byte { return errorPacket(req, "go away", "") },
		"forged error":   func(req []byte) []byte { return errorPacket(req, "go away", "guess") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newDCCServer(t, func(req []byte) [][]byte { return [][]byte{junk(req), answer(req, 7, "pw")} })
			c := testClient(3*time.Second, s)
			c.ClientID, c.Password = 40000, "pw"
			res, err := c.Check([]byte(testMsg))
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.BodyCount(); n != 7 {
				t.Errorf("count %d, want the genuine 7", n)
			}
			if n := len(s.requests()); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}
}

// TestWrongLengthIsJunk: without a password no signature gives a damaged packet away.
func TestWrongLengthIsJunk(t *testing.T) {
	for name, junk := range map[string]func([]byte) []byte{
		"cut":            func(p []byte) []byte { return p[:len(p)-1] },
		"trailing bytes": func(p []byte) []byte { return append(p, 0) },
		"length field":   func(p []byte) []byte { p[1]++; return p },
	} {
		s := newDCCServer(t, func(req []byte) [][]byte { return [][]byte{junk(answer(req, 99, "")), answer(req, 7, "")} })
		res, err := testClient(3*time.Second, s).Check([]byte(testMsg))
		if n, _ := res.BodyCount(); err != nil || n != 7 {
			t.Errorf("%s: count %d, error %v, want the genuine 7", name, n, err)
		}
	}
}

func TestServerErrorIsQuoted(t *testing.T) {
	s := newDCCServer(t, func(req []byte) [][]byte {
		return [][]byte{errorPacket(req, "no\nservice \x1b[31m", "")}
	})
	_, err := testClient(2*time.Second, s).Check([]byte(testMsg))
	if err == nil || strings.ContainsAny(err.Error(), "\n\x1b") || !strings.Contains(err.Error(), `no\nservice \x1b[31m"`) {
		t.Errorf("got %q", err)
	}
}

func TestWrongPasswordIsNamed(t *testing.T) {
	s := newDCCServer(t, func(req []byte) [][]byte { return [][]byte{answer(req, 7, "other")} })
	c := testClient(300*time.Millisecond, s)
	c.ClientID, c.Password = 40000, "pw"
	if _, err := c.Check([]byte(testMsg)); !errors.Is(err, errBadSig) {
		t.Errorf("got %v", err)
	}
	c.Servers[0] = newDCCServer(t, silent).Server
	if _, err := c.Check([]byte(testMsg)); !errors.Is(err, errNoAnswer) || !strings.Contains(err.Error(), "password") {
		t.Errorf("silence with a password: %v", err)
	}
	c.Password = ""
	if _, err := c.Check([]byte(testMsg)); !errors.Is(err, errNoAnswer) || strings.Contains(err.Error(), "password") {
		t.Errorf("silence without a password: %v", err)
	}
}

// TestReportReachesOneServer: every server that hears a report counts it.
func TestReportReachesOneServer(t *testing.T) {
	a, b := newDCCServer(t, silent), newDCCServer(t, replyCount(0))
	if err := testClient(2*time.Second, a, b).ReportN([]byte(testMsg), 3); err != nil {
		t.Fatal(err)
	}
	if a.ops(opReport) != 0 || b.ops(opReport) != 1 {
		t.Errorf("reports: silent server %d, live server %d, want 0 and 1", a.ops(opReport), b.ops(opReport))
	}
	seen := b.requests()
	last := seen[len(seen)-1]
	if n := binary.BigEndian.Uint32(last[hdrLen:]); last[3] != opReport || n != 3 {
		t.Errorf("op %d for %d recipients, want a report for 3", last[3], n)
	}
	if q := seen[0]; q[3] != opQuery || binary.BigEndian.Uint32(q[hdrLen:]) != 0 || reqNums(q) == reqNums(last) {
		t.Errorf("the first packet must be a query of its own")
	}
}

// TestLosersStopBeforeTheReport: once a server has answered the query that precedes
// a report, the silent ones must hear nothing more while the report is under way.
func TestLosersStopBeforeTheReport(t *testing.T) {
	quiet := newDCCServer(t, silent)
	slow := newDCCServer(t, func(req []byte) [][]byte {
		if req[3] == opReport {
			time.Sleep(600 * time.Millisecond)
		}
		return [][]byte{answer(req, 0, "")}
	})
	// The first repeat comes after 125 ms, the second after 375 ms.
	if err := testClient(2*time.Second, quiet, slow).Report([]byte(testMsg)); err != nil {
		t.Fatal(err)
	}
	if n := len(quiet.requests()); n > 1 {
		t.Errorf("the silent server got %d packets, want 1", n)
	}
}

// TestUnconfirmedReportStaysWithItsServer: a server that takes the report and
// says nothing may have counted it.
func TestUnconfirmedReportStaysWithItsServer(t *testing.T) {
	quiet := func(req []byte) [][]byte {
		if req[3] == opReport {
			return nil
		}
		return [][]byte{answer(req, 0, "")}
	}
	a, b := newDCCServer(t, quiet), newDCCServer(t, quiet)
	if err := testClient(600*time.Millisecond, a, b).Report([]byte(testMsg)); err == nil {
		t.Error("an unconfirmed report is not a success")
	}
	if na, nb := a.ops(opReport), b.ops(opReport); (na == 0) == (nb == 0) {
		t.Errorf("%d and %d reports, want them all at one server", na, nb)
	}
}

func TestReportRefusedByServer(t *testing.T) {
	s := newDCCServer(t, func(req []byte) [][]byte { return [][]byte{errorPacket(req, "denied", "")} })
	if err := testClient(2*time.Second, s).Report([]byte(testMsg)); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("got %v", err)
	}
}

func TestReportRecipientLimit(t *testing.T) {
	s := newDCCServer(t, replyCount(0))
	c := testClient(2*time.Second, s)
	for _, n := range []uint32{dccTgtsRptMax + 1, dccTgtsTooMany - 1, dccTgtsTooMany + 1, dccTgtsSpam | 1} {
		if err := c.ReportN([]byte(testMsg), n); err == nil {
			t.Errorf("%d was accepted as a number of recipients", n)
		}
	}
	if len(s.requests()) != 0 {
		t.Error("it was sent")
	}
	for _, n := range []uint32{dccTgtsRptMax, Many} {
		if err := c.ReportN([]byte(testMsg), n); err != nil {
			t.Errorf("%d: %v", n, err)
		}
	}
}

// TestSlowDNSObeysTheBudget replaces the resolver by one that answers only when
// its context ends.
func TestSlowDNSObeysTheBudget(t *testing.T) {
	old := lookupIP
	t.Cleanup(func() { lookupIP = old })
	lookupIP = func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c := &Client{Servers: []Server{{Host: "slow.example"}, {Host: "slow2.example"}}, Timeout: 200 * time.Millisecond, Log: func(string) {}}
	deadline(t, 2*time.Second, func() {
		if _, err := c.Check([]byte(testMsg)); err == nil {
			t.Error("no error")
		}
	})
	deadline(t, 2*time.Second, func() {
		if err := c.Report([]byte(testMsg)); err == nil {
			t.Error("no error")
		}
	})
	c.Timeout = time.Hour
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	deadline(t, 2*time.Second, func() {
		if _, err := c.CheckContext(ctx, []byte(testMsg)); err == nil {
			t.Error("no error")
		}
	})
}

func TestResolveChoosesIPv4AndChecksPort(t *testing.T) {
	old := lookupIP
	t.Cleanup(func() { lookupIP = old })
	lookupIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("::ffff:192.0.2.1")}, nil
	}
	c := &Client{}
	if a, err := c.resolve(context.Background(), Server{Host: "x"}); err != nil || a.String() != "192.0.2.1:6277" {
		t.Errorf("%v %v", a, err)
	}
	for _, p := range []int{-1, 65536} {
		if _, err := c.resolve(context.Background(), Server{Host: "x", Port: p}); err == nil {
			t.Errorf("port %d accepted", p)
		}
	}
	if a, err := c.resolve(context.Background(), Server{Host: "fe80::1%eth9"}); err != nil || a.String() != "[fe80::1%eth9]:6277" {
		t.Errorf("address with a zone: %v %v", a, err)
	}
}

// TestRaceLeavesNothingBehind: the losers must stop when the winner is known.
func TestRaceLeavesNothingBehind(t *testing.T) {
	c := testClient(time.Hour, newDCCServer(t, silent), newDCCServer(t, silent), newDCCServer(t, replyCount(5)))
	before := runtime.NumGoroutine()
	for i := 0; i < 5; i++ {
		if _, err := c.Check([]byte(testMsg)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; runtime.NumGoroutine() > before; i++ {
		if i > 100 {
			t.Fatalf("%d goroutines, %d before", runtime.NumGoroutine(), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestVerdictRules(t *testing.T) {
	const many = dccTgtsTooMany
	for _, tc := range []struct {
		name      string
		counts    []CkCount
		threshold uint32
		want      Action
		bulk      int
	}{
		{"below many", []CkCount{{Type: CkBody, Cur: many - 1}}, many, ActionUnknown, 0},
		{"many", []CkCount{{Type: CkFuz2, Cur: many}}, many, ActionReject, many},
		{"at the threshold", []CkCount{{Type: CkBody, Cur: 10}}, 10, ActionReject, 10},
		{"headers do not count", []CkCount{{Type: CkMessageID, Cur: many}}, many, ActionUnknown, 0},
		{"value above many is no count", []CkCount{{Type: CkBody, Cur: many + 3}}, 10, ActionUnknown, 0},
		{"certified body does not hide spam", []CkCount{{Type: CkBody, Cur: dccTgtsOK}, {Type: CkFuz1, Cur: many}}, many, ActionReject, many},
		{"certified sender", []CkCount{{Type: CkEnvFrom, Cur: dccTgtsOK}, {Type: CkBody, Cur: many}}, many, ActionAccept, 0},
		{"one half", []CkCount{{Type: CkFrom, Cur: dccTgtsOK2}, {Type: CkBody, Cur: many}}, many, ActionReject, many},
		{"two halves", []CkCount{{Type: CkFrom, Cur: dccTgtsOK2}, {Type: CkEnvFrom, Cur: dccTgtsOK2}, {Type: CkBody, Cur: many}}, many, ActionAccept, 0},
	} {
		v := Result{Counts: tc.counts}.VerdictThreshold(tc.threshold)
		bulk := 0
		if v.Bulk != nil {
			bulk = *v.Bulk
		}
		if v.Action != tc.want || bulk != tc.bulk {
			t.Errorf("%s: %s bulk=%d, want %s bulk=%d", tc.name, v.Action, bulk, tc.want, tc.bulk)
		}
	}
	for cur, want := range map[uint32][2]bool{many - 1: {}, many: {true, false}, dccTgtsOK: {false, true}, dccTgtsOK2: {false, true}, dccTgtsOK2 + 1: {}} {
		if c := (CkCount{Cur: cur}); c.IsMany() != want[0] || c.IsWhite() != want[1] {
			t.Errorf("%#x: many %v, white %v", cur, c.IsMany(), c.IsWhite())
		}
	}
}

// TestCrashingBodies: these mails made Checksums panic. The C program reads
// outside its buffer on them, so there is no reference value.
func TestCrashingBodies(t *testing.T) {
	for name, m := range map[string]string{
		"rewind": "\n" + "http://" + strings.Repeat("a", 200) + "&\n@<" + strings.Repeat("x", 70) + "http://",
		"flush":  "Content-Transfer-Encoding: quoted-printable\n\n" + strings.Repeat(" ", 1004) + "http://aaa.bbb.ccc&\n&\n/",
	} {
		if got := Checksums([]byte(m)); len(got) == 0 {
			t.Errorf("%s: no checksums", name)
		}
	}
}

// TestHeaderMemory: many tiny header lines must not cost more than the mail.
func TestHeaderMemory(t *testing.T) {
	msg := []byte(strings.Repeat("a\n", 1<<20) + "\nbody")
	r := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			Checksums(msg)
		}
	})
	if n := r.AllocedBytesPerOp(); n > 1<<20 {
		t.Errorf("%d bytes for a %d byte mail", n, len(msg))
	}
}

func TestIdentityFileOrderAndOwner(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "real")
	link := filepath.Join(dir, "ids")
	const seed = "# keep me\n100 serverpass\n32768,delay=5 old next\n40000 other\n32768 twice\n"
	if err := os.WriteFile(file, []byte(seed), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DCC_IDS", link)
	t.Setenv("GDCC_CLIENT_ID", "")
	t.Setenv("GDCC_CLIENT_PASSWD", "")
	if err := WriteIdentityFile(link, Identity{32768, "new"}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(file)
	if want := "# keep me\n100 serverpass\n32768 new\n40000 other\n"; string(got) != want {
		t.Errorf("replace: %q, want %q", got, want)
	}
	if err := WriteIdentityFile(link, Identity{50000, "third"}); err != nil {
		t.Fatal(err)
	}
	if id := ResolveIdentity(0, ""); id != (Identity{50000, "third"}) {
		t.Errorf("the id just registered is not used: %+v", id)
	}
	fi, err := os.Stat(file)
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, %v", fi.Mode(), err)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := WriteIdentityFile(link, Identity{50000, "third"}); err == nil {
		t.Error("a link to a file that is gone was accepted")
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the broken link was replaced")
	}
}

func TestIdentityValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ids")
	for _, id := range []Identity{
		{32767, "pw"}, {100, "pw"}, {1 << 24, "pw"}, {40000, "two words"}, {40000, "a#b"}, {40000, "a\n50000 b"},
		{40000, "tab\t"}, {40000, "nul\x00"}, {40000, "a\u00a0b"}, {40000, "a\u2003b"}, {40000, "a\u0085b"}, {40000, strings.Repeat("p", 33)},
	} {
		if err := WriteIdentityFile(path, id); err == nil {
			t.Errorf("%+v was accepted", id)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refused identity was written")
	}
	for _, id := range []Identity{{32768, strings.Repeat("p", 32)}, {1<<24 - 1, "p\xe9,\"'"}} {
		if err := WriteIdentityFile(path, id); err != nil {
			t.Errorf("%+v: %v", id, err)
		}
		b, _ := os.ReadFile(path)
		if got, ok := findIdentity(strings.NewReader(string(b)), id.ClientID); !ok || got != id {
			t.Errorf("wrote %+v, read %+v", id, got)
		}
	}
}

// TestIdentityFileIsNotForOthers: it holds passwords.
func TestIdentityFileIsNotForOthers(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ids")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteIdentityFile(file, Identity{40000, "pw"}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("mode %v, error %v, want 0640", fi.Mode(), err)
	}
}

func TestResolveIdentityPrecedence(t *testing.T) {
	ids := filepath.Join(t.TempDir(), "ids")
	if err := os.WriteFile(ids, []byte("# "+strings.Repeat("x", 100000)+"\n200 server\n40000 first\n50000 second\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DCC_IDS", ids)
	for _, tc := range []struct {
		envID, envPw string
		id           uint32
		pw           string
		want         Identity
	}{
		{"", "", 0, "", Identity{40000, "first"}},
		{"", "", 50000, "", Identity{50000, "second"}},
		{"", "", 60000, "", Identity{1, ""}},
		{"", "envpw", 60000, "", Identity{60000, "envpw"}},
		{"60000", "envpw", 0, "", Identity{60000, "envpw"}},
		{"60000", "envpw", 1, "", Identity{1, ""}},
		{"60000", "envpw", 50000, "", Identity{50000, "second"}},
		{"60000", "envpw", 60000, "flag", Identity{60000, "flag"}},
		{"1", "", 0, "", Identity{1, ""}},
		{"1", "envpw", 0, "", Identity{1, ""}},
		{"", "", 1, "flag", Identity{1, ""}},
	} {
		t.Setenv("GDCC_CLIENT_ID", tc.envID)
		t.Setenv("GDCC_CLIENT_PASSWD", tc.envPw)
		if got := ResolveIdentity(tc.id, tc.pw); got != tc.want {
			t.Errorf("env %q/%q, args %d/%q: %+v, want %+v", tc.envID, tc.envPw, tc.id, tc.pw, got, tc.want)
		}
	}
}

func TestErrorsNameTheOperation(t *testing.T) {
	var log []string
	c := testClient(100*time.Millisecond, newDCCServer(t, silent))
	c.Log = func(s string) { log = append(log, s) }
	_ = c.Report([]byte(testMsg))
	_, _ = c.Check([]byte(testMsg))
	if s := fmt.Sprint(log); len(log) != 2 || !strings.HasPrefix(log[0], "report failed") || !strings.HasPrefix(log[1], "query failed") {
		t.Errorf("log %s", s)
	}
}
