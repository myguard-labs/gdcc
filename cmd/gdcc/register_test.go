package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runReg(t *testing.T, args []string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	rc := run(args, strings.NewReader(""), &out, &errb)
	return rc, out.String(), errb.String()
}

func TestCLIRegisterSavesAndPrintsEnv(t *testing.T) {
	ids := filepath.Join(t.TempDir(), "ids")
	rc, out, errb := runReg(t, []string{"--out", ids, "--client-id", "32768", "--passwd", "secret", "register"})
	if rc != 0 {
		t.Fatalf("register rc=%d err=%q", rc, errb)
	}
	// Reports the saved file AND prints bare env-var lines.
	if !strings.Contains(out, "saved client-id 32768 to "+ids) {
		t.Fatalf("missing saved-path line: %q", out)
	}
	if !strings.Contains(out, "\nGDCC_CLIENT_ID=32768\n") || !strings.Contains(out, "\nGDCC_CLIENT_PASSWD=secret\n") {
		t.Fatalf("missing/!bare env lines: %q", out)
	}
	data, err := os.ReadFile(ids)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "32768 secret") {
		t.Fatalf("ids file missing entry: %q", data)
	}
}

func TestCLIRegisterRequiresRealID(t *testing.T) {
	// Missing id (defaults to 0) and the anonymous id (1) are both rejected.
	for _, args := range [][]string{
		{"--out", filepath.Join(t.TempDir(), "ids"), "--passwd", "x", "register"},
		{"--out", filepath.Join(t.TempDir(), "ids"), "--client-id", "1", "--passwd", "x", "register"},
	} {
		rc, _, errb := runReg(t, args)
		if rc != 2 || !strings.Contains(errb, "client-id") {
			t.Fatalf("args %v: rc=%d err=%q", args, rc, errb)
		}
	}
}

func TestCLIRegisterRequiresPasswd(t *testing.T) {
	rc, _, errb := runReg(t, []string{"--out", filepath.Join(t.TempDir(), "ids"), "--client-id", "32768", "register"})
	if rc != 2 || !strings.Contains(errb, "passwd") {
		t.Fatalf("rc=%d err=%q", rc, errb)
	}
}

// The password in the environment belongs to the id there, and an empty --passwd is
// an answer, not a question.
func TestCLIRegisterPasswdFromEnvironment(t *testing.T) {
	t.Setenv("GDCC_CLIENT_ID", "40000")
	t.Setenv("GDCC_CLIENT_PASSWD", "envpw")
	for _, tc := range []struct {
		args []string
		want int
	}{
		{nil, 0},
		{[]string{"--client-id", "40000"}, 0},
		{[]string{"--client-id", "50000"}, 2},
		{[]string{"--passwd="}, 2},
	} {
		args := append([]string{"--out", filepath.Join(t.TempDir(), "ids")}, tc.args...)
		if rc, out, _ := runReg(t, append(args, "register")); rc != tc.want || (rc != 0 && strings.Contains(out, "envpw")) {
			t.Errorf("%q: rc=%d, want %d, output %q", tc.args, rc, tc.want, out)
		}
	}
}

func TestThresholdTakesTheWholeRange(t *testing.T) {
	t.Setenv("GDCC_THRESHOLD", "4294967295")
	if _, _, errb := runCLI(t, []string{"cksum"}, probe); errb != "" {
		t.Errorf("warning %q", errb)
	}
}
