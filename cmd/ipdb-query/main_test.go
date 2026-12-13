package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ipdb/modules/ipipmod"
)

const testDualStackDB = "../../data/ip_dualstack.ipdb"

func skipIfNoDB(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(testDualStackDB); err != nil {
		t.Skipf("skipping test: %s not found", testDualStackDB)
	}
}

func TestNewCityFileMatchesInMemory(t *testing.T) {
	skipIfNoDB(t)

	fileDB, err := ipipmod.NewCityFile(testDualStackDB)
	if err != nil {
		t.Fatalf("NewCityFile failed: %v", err)
	}
	defer fileDB.Close()

	memDB, err := ipipmod.NewCity(testDualStackDB)
	if err != nil {
		t.Fatalf("NewCity failed: %v", err)
	}

	ips := []string{
		"1.1.1.1",
		"8.8.8.8",
		"114.114.114.114",
		"223.5.5.5",
		"127.0.0.1",
		"2001:4860:4860::8888",
		"2400:3200::1",
		"2606:4700:4700::1111",
		"::1",
	}

	for _, ip := range ips {
		want, err1 := memDB.Find(ip, "CN")
		got, err2 := fileDB.Find(ip, "CN")
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("ip %s error mismatch: mem=%v file=%v", ip, err1, err2)
		}
		if strings.Join(want, "\t") != strings.Join(got, "\t") {
			t.Fatalf("ip %s result mismatch: want=%v got=%v", ip, want, got)
		}
	}
}

func TestRunQuerySingleAndMulti(t *testing.T) {
	skipIfNoDB(t)

	t.Run("single IPv4 text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", testDualStackDB, "8.8.8.8"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "ip:") || !strings.Contains(out, "8.8.8.8") || !strings.Contains(out, "country_name:") {
			t.Fatalf("unexpected text output:\n%s", out)
		}
	})

	t.Run("flag after positional IP with json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"2001:4860:4860::8888", "-json", "-db", testDualStackDB}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var obj map[string]string
		if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil {
			t.Fatalf("invalid json output: %v\n%s", err, stdout.String())
		}
		if obj["ip"] != "2001:4860:4860::8888" {
			t.Fatalf("expected ip field, got %v", obj)
		}
		if obj["country_name"] == "" {
			t.Fatalf("expected non-empty country_name, got %v", obj)
		}
	})

	t.Run("multiple IPs json array", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", testDualStackDB, "-json", "1.1.1.1", "8.8.8.8"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var arr []map[string]string
		if err := json.Unmarshal(stdout.Bytes(), &arr); err != nil {
			t.Fatalf("invalid json array: %v\n%s", err, stdout.String())
		}
		if len(arr) != 2 || arr[0]["ip"] != "1.1.1.1" || arr[1]["ip"] != "8.8.8.8" {
			t.Fatalf("unexpected array: %v", arr)
		}
	})

	t.Run("stdin batch ndjson", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		input := "# comment line\n\n1.1.1.1\n2001:4860:4860::8888\n"
		code := run([]string{"-db", testDualStackDB, "-json"}, strings.NewReader(input), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 NDJSON lines, got %d:\n%s", len(lines), stdout.String())
		}
		for _, line := range lines {
			var obj map[string]string
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				t.Fatalf("invalid ndjson line %q: %v", line, err)
			}
		}
	})

	t.Run("invalid IP returns exit 1", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", testDualStackDB, "not-an-ip"}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("expected exit 1, got %d", code)
		}
		if !strings.Contains(stdout.String(), "invalid IP address") {
			t.Fatalf("expected error in output, got:\n%s", stdout.String())
		}
	})

	t.Run("info json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", testDualStackDB, "-info", "-json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var meta dbMetaOutput
		if err := json.Unmarshal(stdout.Bytes(), &meta); err != nil {
			t.Fatalf("invalid info json: %v\n%s", err, stdout.String())
		}
		if !meta.IPv4 || !meta.IPv6 || meta.NodeCount == 0 {
			t.Fatalf("unexpected metadata: %+v", meta)
		}
	})
}

func TestResolveDBPathDefaultOrder(t *testing.T) {
	if len(defaultDBCandidates) < 2 {
		t.Fatalf("expected at least 2 default candidates, got %v", defaultDBCandidates)
	}
	if defaultDBCandidates[0] != "/opt/data/ip_dualstack.ipdb" {
		t.Fatalf("expected primary default path /opt/data/ip_dualstack.ipdb, got %q", defaultDBCandidates[0])
	}
	if defaultDBCandidates[1] != "data/ip_dualstack.ipdb" {
		t.Fatalf("expected fallback default path data/ip_dualstack.ipdb, got %q", defaultDBCandidates[1])
	}

	tmpDir := t.TempDir()
	primary := filepath.Join(tmpDir, "opt_dualstack.ipdb")
	fallback := filepath.Join(tmpDir, "data_dualstack.ipdb")

	if err := os.WriteFile(fallback, []byte("fallback"), 0o644); err != nil {
		t.Fatalf("write fallback failed: %v", err)
	}

	// Only fallback exists -> returns fallback
	got, err := resolveDBPathWithCandidates("", []string{primary, fallback})
	if err != nil {
		t.Fatalf("expected fallback path, got err: %v", err)
	}
	if got != fallback {
		t.Fatalf("expected %q, got %q", fallback, got)
	}

	// Both exist -> returns primary
	if err := os.WriteFile(primary, []byte("primary"), 0o644); err != nil {
		t.Fatalf("write primary failed: %v", err)
	}
	got, err = resolveDBPathWithCandidates("", []string{primary, fallback})
	if err != nil {
		t.Fatalf("expected primary path, got err: %v", err)
	}
	if got != primary {
		t.Fatalf("expected %q, got %q", primary, got)
	}

	// Explicit -db overrides all
	got, err = resolveDBPathWithCandidates("/custom/path.ipdb", []string{primary, fallback})
	if err != nil {
		t.Fatalf("expected explicit path, got err: %v", err)
	}
	if got != "/custom/path.ipdb" {
		t.Fatalf("expected explicit path, got %q", got)
	}

	// None exist -> returns error
	_, err = resolveDBPathWithCandidates("", []string{filepath.Join(tmpDir, "missing1.ipdb"), filepath.Join(tmpDir, "missing2.ipdb")})
	if err == nil {
		t.Fatalf("expected error when no candidate exists")
	}
}
