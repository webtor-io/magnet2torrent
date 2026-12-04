package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli"
	"golang.org/x/time/rate"
)

func TestProbeControlPrivate(t *testing.T) {
	allow := newProbeControl(true, nil)
	for addr, ok := range map[string]bool{
		"10.0.0.1:80": true, "192.168.1.5:443": true, "172.16.0.1:80": true, "[fd00::1]:443": true,
		"[::ffff:10.0.0.1]:80": true, "192.0.2.1:80": true,
		"10.0.0.1:8080": false, "127.0.0.1:80": false, "[::1]:443": false, "[::ffff:127.0.0.1]:80": false,
		"169.254.169.254:80": false, "[fe80::1]:80": false, "100.64.0.1:80": false, "0.0.0.0:80": false,
		"[64:ff9b::a00:1]:80": false, // NAT64 of 10.0.0.1: not the private class itself
	} {
		err := allow("tcp", addr, nil)
		if ok != (err == nil) || !ok && !errors.Is(err, errProbeAddress) {
			t.Errorf("with the flag %s: %v, want ok=%v", addr, err, ok)
		}
	}
	for _, addr := range []string{"10.0.0.1:80", "[fd00::1]:443"} {
		if err := newProbeControl(false, nil)("tcp", addr, nil); !errors.Is(err, errProbeAddress) {
			t.Errorf("without the flag %s: %v, want refused", addr, err)
		}
	}
}

func TestProbePrivateRefusalNamesFlag(t *testing.T) {
	limiter := func() *rate.Limiter { return rate.NewLimiter(rate.Every(time.Minute), 1) }
	hook := logtest.NewGlobal()
	defer hook.Reset()
	deny := newProbeControl(false, limiter())
	for _, addr := range []string{"10.0.0.1:80", "10.0.0.2:80"} {
		if err := deny("tcp", addr, nil); !errors.Is(err, errProbeAddress) {
			t.Fatalf("%s: %v", addr, err)
		}
	}
	entries := hook.AllEntries()
	if len(entries) != 1 || entries[0].Level.String() != "warning" ||
		!strings.Contains(entries[0].Message, "LINK_SOURCES_ALLOW_PRIVATE=true") ||
		strings.Contains(entries[0].Message, "10.0.0.") {
		t.Fatalf("entries %+v, want one warning naming the flag without the address", entries)
	}
	hook.Reset()
	// Loopback is refused with or without the flag, and neither says anything.
	_ = newProbeControl(false, limiter())("tcp", "127.0.0.1:80", nil)
	_ = newProbeControl(true, limiter())("tcp", "127.0.0.1:80", nil)
	if n := len(hook.AllEntries()); n != 0 {
		t.Errorf("%d log entries for loopback, want 0", n)
	}
}

func TestProbeSourcesFromFlags(t *testing.T) {
	parse := func(t *testing.T) *server {
		t.Helper()
		var s *server
		app := cli.NewApp()
		app.Flags = appFlags()
		app.Action = func(c *cli.Context) (err error) {
			s, err = serverFromFlags(c)
			return err
		}
		if err := app.Run([]string{"magnet2torrent"}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	t.Run("set", func(t *testing.T) {
		hosts := t.TempDir() + "/hosts"
		if err := os.WriteFile(hosts, []byte("cloud drive.example.org\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("LINK_SOURCES_ALLOW_PRIVATE", "true")
		t.Setenv("PROBE_HOSTS_FILE", hosts)
		s := parse(t)
		if err := s.probe.control("tcp", "10.0.0.1:80", nil); err != nil {
			t.Errorf("private with the flag: %v", err)
		}
		if err := s.probe.control("tcp", "127.0.0.1:80", nil); !errors.Is(err, errProbeAddress) {
			t.Errorf("loopback with the flag: %v, want refused", err)
		}
		if rep := probeCall(t, s, "http://127.0.0.1/x", ""); rep.GetRefusal().GetClass() != probeLocal || rep.GetRefusal().GetStatus() != 0 {
			t.Errorf("loopback reply %+v, want refusal local, status 0", rep)
		}
		if s.allowLocalNetworks || s.refuseLocalNetworks("tcp", "10.0.0.1:6969", nil) == nil {
			t.Errorf("the flag opened trackers")
		}
		if s.probe.check == nil {
			t.Errorf("hosts check lost: the client was rebuilt after it")
		}
	})
	t.Run("unset", func(t *testing.T) {
		s := parse(t)
		if err := s.probe.control("tcp", "10.0.0.1:80", nil); !errors.Is(err, errProbeAddress) {
			t.Errorf("private without the flag: %v, want refused", err)
		}
	})
}
