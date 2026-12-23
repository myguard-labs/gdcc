package main

import (
	"strings"
	"testing"
)

func TestSafetyCheck(t *testing.T) {
	if err := (serveConfig{listen: ":8080"}).safetyCheck(); err == nil {
		t.Error(":8080 without token should be refused")
	}
	if err := (serveConfig{listen: "127.0.0.1:8080"}).safetyCheck(); err != nil {
		t.Errorf("loopback without token should be allowed: %v", err)
	}
	if err := (serveConfig{listen: ":8080", token: "x"}).safetyCheck(); err != nil {
		t.Errorf("token set should allow any bind: %v", err)
	}
	if err := (serveConfig{unix: "/tmp/s"}).safetyCheck(); err != nil {
		t.Errorf("unix-only should be allowed: %v", err)
	}
}

func TestIsLoopbackListen(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true, "localhost:8080": true, "[::1]:8080": true,
		":8080": false, "0.0.0.0:8080": false, "10.0.0.5:8080": false,
	} {
		if got := isLoopbackListen(addr); got != want {
			t.Errorf("isLoopbackListen(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestReadCapped(t *testing.T) {
	if b, err := readCapped(strings.NewReader("12345"), 5); err != nil || len(b) != 5 {
		t.Errorf("exact max: %d bytes err %v", len(b), err)
	}
	if _, err := readCapped(strings.NewReader("123456"), 5); err != errTooLarge {
		t.Errorf("over max: want errTooLarge, got %v", err)
	}
}
