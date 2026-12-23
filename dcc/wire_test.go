package dcc

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// wireRow is one exchange between the real dccproc and the real dccd, recorded by
// testdata/gen_wire.py.
type wireRow struct {
	name, mail, op  string
	id              uint32
	passwd          string
	tgts            uint32
	request, answer []byte
	counts          string // what dccproc wrote in the X-DCC header
}

func readWireRows(t *testing.T) []wireRow {
	t.Helper()
	b, err := os.ReadFile("testdata/wire.tsv")
	if err != nil {
		t.Fatal(err)
	}
	var rows []wireRow
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 9 {
			t.Fatalf("%d fields in %q", len(f), line)
		}
		id, err1 := strconv.ParseUint(f[3], 10, 32)
		tgts, err2 := strconv.ParseUint(f[5], 10, 32)
		req, err3 := hex.DecodeString(f[6])
		ans, err4 := hex.DecodeString(f[7])
		for _, err := range []error{err1, err2, err3, err4} {
			if err != nil {
				t.Fatalf("%s: %v", f[0], err)
			}
		}
		rows = append(rows, wireRow{f[0], f[1], f[2], uint32(id), f[4], uint32(tgts), req, ans, f[8]})
	}
	return rows
}

// xdcc writes the counts as dccproc does in its header: other checksums than those
// of the body only when the server whitelists them.
func xdcc(r Result) string {
	var out []string
	for _, c := range r.Counts {
		name, n := c.Label, fmt.Sprint(c.Cur)
		switch {
		case c.IsWhite():
			n = "ok"
		case !isBodyType(c.Type):
			continue
		case c.IsMany():
			n = "many"
		}
		out = append(out, name+"="+n)
	}
	return strings.Join(out, " ")
}

// TestWirePackets holds gdcc to recorded traffic: it must send what dccproc sends,
// byte for byte, and read the same counts from what dccd answers.
func TestWirePackets(t *testing.T) {
	for _, w := range readWireRows(t) {
		t.Run(w.name, func(t *testing.T) {
			msg, err := os.ReadFile("testdata/corpus/" + w.mail)
			if err != nil {
				t.Fatal(err)
			}
			nums := reqNums(w.request)
			s := newDCCServer(t, func([]byte) [][]byte { return [][]byte{w.answer} })
			c := testClient(3*time.Second, s)
			c.ClientID, c.Password = w.id, w.passwd
			// The transaction numbers are the client's choice: take the recorded ones.
			c.once.Do(func() {})
			c.hid, c.pid, c.rid = nums.h, nums.p, nums.r-1

			switch w.op {
			case "query":
				res, err := c.Check(msg)
				if err != nil {
					t.Fatal(err)
				}
				if got := xdcc(res); got != w.counts {
					t.Errorf("counts %q, dccproc: %q", got, w.counts)
				}
			case "report":
				n := w.tgts
				if n&dccTgtsSpam != 0 {
					n = Many
				}
				if err := c.ReportN(msg, n); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("unknown op %q", w.op)
			}
			if len(s.requests()) != 1 {
				t.Fatalf("%d packets, want 1", len(s.requests()))
			}
			// The transmission number is in the sender's byte order, which nobody
			// else interprets. The signature covers it, so sign again.
			sent := s.requests()[0]
			signed := bytes.Clone(sent)
			signPacket(signed, signingKey(w.passwd))
			if !bytes.Equal(sent, signed) {
				t.Error("the packet was sent with a wrong signature")
			}
			copy(sent[20:24], w.request[20:24])
			signPacket(sent, signingKey(w.passwd))
			if !bytes.Equal(sent, w.request) {
				t.Errorf("packet differs\n got %x\nwant %x", sent, w.request)
			}
			if n := binary.BigEndian.Uint32(sent[hdrLen:]); n != w.tgts {
				t.Errorf("%d targets, want %d", n, w.tgts)
			}
		})
	}
}
