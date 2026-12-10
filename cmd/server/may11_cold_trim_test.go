package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The 16 IPs of the 8 nx lanes the operator restarted on 2026-11-30 (ledger cl-20261130-134001-b936). The boot step
// may11_cloudmark_cold_trim re-colded them on every deploy and nx_cold_cohort skipped those lanes 12-02..12-10
// (brain #49775). They must never be listed there again.
var restartedNxIPs = []string{
	"144.225.178.27", "144.225.178.28", "144.225.178.29", "144.225.178.30",
	"144.225.178.46", "144.225.178.47", "144.225.178.48", "144.225.178.49",
	"144.225.178.94", "144.225.178.95", "144.225.178.111", "144.225.178.112",
	"144.225.178.245", "144.225.178.246", "144.225.178.247", "144.225.178.248",
}

func may11ColdTrimSQL(t *testing.T) string {
	t.Helper()
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	m := regexp.MustCompile("(?s)\\{\"may11_cloudmark_cold_trim\", `(.*?)`\\}").FindStringSubmatch(string(src))
	if m == nil {
		t.Fatal("may11_cloudmark_cold_trim not found in main.go")
	}
	return m[1]
}

// listedIPs returns the quoted IP literals in the SQL, ignoring -- comments.
func listedIPs(sql string) map[string]bool {
	out := map[string]bool{}
	for _, ln := range strings.Split(sql, "\n") {
		if i := strings.Index(ln, "--"); i >= 0 {
			ln = ln[:i]
		}
		for _, mm := range regexp.MustCompile(`'(\d+\.\d+\.\d+\.\d+)'`).FindAllStringSubmatch(ln, -1) {
			out[mm[1]] = true
		}
	}
	return out
}

func TestMay11ColdTrimSparesRestartedNxIPs(t *testing.T) {
	listed := listedIPs(may11ColdTrimSQL(t))
	for _, ip := range restartedNxIPs {
		if listed[ip] {
			t.Errorf("%s is back in may11_cloudmark_cold_trim: every boot would re-cold a restarted nx lane", ip)
		}
	}
	// negative control: the trim still colds the IPs that were never restarted
	for _, ip := range []string{"144.225.178.31", "144.225.178.12", "144.225.178.244"} {
		if !listed[ip] {
			t.Errorf("%s dropped from may11_cloudmark_cold_trim: only the 16 restarted IPs were to leave", ip)
		}
	}
	if len(listed) != 29 {
		t.Errorf("may11_cloudmark_cold_trim lists %d IPs, want 29 (45 minus the 16 restarted)", len(listed))
	}
}

func TestListedIPsSeesAReAddedIP(t *testing.T) {
	// negative control for the guard itself: a re-added IP is detected, a commented one is not
	sql := "host(ip_address) IN (\n '144.225.178.31', '144.225.178.27'\n -- '144.225.178.28'\n)"
	got := listedIPs(sql)
	if !got["144.225.178.27"] || got["144.225.178.28"] {
		t.Fatalf("listedIPs = %v", got)
	}
}
