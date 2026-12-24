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

func TestRunMultiFormatCLI(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Minimal valid MMDB (24-bit, IPv6 dual-stack)
	mmdbPath := filepath.Join(tmpDir, "sample.mmdb")
	writeMinimalMMDB(t, mmdbPath)

	t.Run("mmdb text and structured json and info", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", mmdbPath, "-json", "8.8.8.8"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var obj map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, stdout.String())
		}
		if obj["ip"] != "8.8.8.8" {
			t.Fatalf("expected ip=8.8.8.8, got %v", obj["ip"])
		}
		country, ok := obj["country"].(map[string]any)
		if !ok || country["iso_code"] != "US" {
			t.Fatalf("expected nested country.iso_code=US, got %v", obj)
		}

		// Text output with default -lang CN -> zh-CN
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"-db", mmdbPath, "8.8.8.8"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "country.names.zh-CN:") || !strings.Contains(stdout.String(), "美国") {
			t.Fatalf("unexpected mmdb text output:\n%s", stdout.String())
		}

		// Info JSON
		stdout.Reset()
		stderr.Reset()
		code = run([]string{"-db", mmdbPath, "-info", "-json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var meta dbMetaOutput
		if err := json.Unmarshal(stdout.Bytes(), &meta); err != nil {
			t.Fatalf("invalid info json: %v", err)
		}
		if meta.Format != "mmdb" || meta.RecordSize != 24 || !meta.IPv4 || !meta.IPv6 {
			t.Fatalf("unexpected mmdb meta: %+v", meta)
		}
	})

	// 2. Minimal valid XDB (v2 IPv4)
	xdbPath := filepath.Join(tmpDir, "sample.xdb")
	writeMinimalXDB(t, xdbPath)

	t.Run("xdb query and info", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", xdbPath, "-json", "114.114.114.114"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var obj map[string]string
		if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, stdout.String())
		}
		if obj["country"] != "中国" || obj["city"] != "南京市" || obj["raw"] != "中国|0|江苏省|南京市|信风" {
			t.Fatalf("unexpected xdb json: %v", obj)
		}

		stdout.Reset()
		stderr.Reset()
		code = run([]string{"-db", xdbPath, "-info"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 || !strings.Contains(stdout.String(), "Format:    xdb") {
			t.Fatalf("unexpected xdb info (code=%d): %s %s", code, stdout.String(), stderr.String())
		}
	})

	// 3. Minimal valid QQWry .dat
	qqwryPath := filepath.Join(tmpDir, "qqwry.dat")
	writeMinimalQQWry(t, qqwryPath)

	t.Run("qqwry dat query and explicit format", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", qqwryPath, "-format", "dat", "-json", "8.8.8.8"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
		}
		var obj map[string]string
		if err := json.Unmarshal(stdout.Bytes(), &obj); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, stdout.String())
		}
		if obj["country"] != "US" || obj["area"] != "Google DNS" {
			t.Fatalf("unexpected qqwry json: %v", obj)
		}
	})

	t.Run("unknown format returns exit 2", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"-db", qqwryPath, "-format", "invalid", "8.8.8.8"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("expected exit 2, got %d", code)
		}
	})
}

func writeMinimalMMDB(t *testing.T, path string) {
	t.Helper()
	// Single-node 24-bit IPv6 dual-stack MMDB where both left/right point directly to data offset 0.
	// nodeCount = 1, so data pointer = 1 + 16 + 0 = 17.
	var buf bytes.Buffer
	// Node 0: left=17, right=17 (24-bit big-endian each)
	buf.Write([]byte{0, 0, 17, 0, 0, 17})
	// 16-byte separator
	buf.Write(make([]byte, 16))

	writeStr := func(s string) {
		buf.WriteByte(byte(2<<5) | byte(len(s)))
		buf.WriteString(s)
	}
	writeMap := func(n int) {
		buf.WriteByte(byte(7<<5) | byte(n))
	}
	writeUint16 := func(v uint16) {
		buf.WriteByte(byte(5<<5) | 2)
		buf.WriteByte(byte(v >> 8))
		buf.WriteByte(byte(v))
	}
	writeUint32 := func(v uint32) {
		buf.WriteByte(byte(6<<5) | 4)
		buf.Write([]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	}
	writeArray := func(n int) {
		buf.WriteByte(byte(0)) // extended
		buf.WriteByte(byte(11 - 7))
		// wait: size goes in control byte low 5 bits!
		buf.Truncate(buf.Len() - 2)
		buf.WriteByte(byte(n))
		buf.WriteByte(byte(11 - 7))
	}

	// Data record at offset 0: {"country":{"iso_code":"US","names":{"en":"United States","zh-CN":"美国"}}}
	writeMap(1)
	writeStr("country")
	writeMap(2)
	writeStr("iso_code")
	writeStr("US")
	writeStr("names")
	writeMap(2)
	writeStr("en")
	writeStr("United States")
	writeStr("zh-CN")
	writeStr("美国")

	// Metadata marker + metadata map
	buf.WriteString("\xab\xcd\xefMaxMind.com")
	writeMap(7)
	writeStr("binary_format_major_version")
	writeUint16(2)
	writeStr("binary_format_minor_version")
	writeUint16(0)
	writeStr("database_type")
	writeStr("Test-City")
	writeStr("ip_version")
	writeUint16(6)
	writeStr("languages")
	writeArray(2)
	writeStr("en")
	writeStr("zh-CN")
	writeStr("node_count")
	writeUint32(1)
	writeStr("record_size")
	writeUint16(24)

	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeMinimalXDB(t *testing.T, path string) {
	t.Helper()
	hdr := make([]byte, 256)
	vec := make([]byte, 256*256*8)
	payload := []byte("中国|0|江苏省|南京市|信风")

	dataPtr := uint32(256 + len(vec))
	idxPtr := dataPtr + uint32(len(payload))

	// Vector index for 114.114.*.*
	vOff := (114*256 + 114) * 8
	putU32LE := func(b []byte, v uint32) {
		b[0], b[1], b[2], b[3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
	}
	putU16LE := func(b []byte, v uint16) {
		b[0], b[1] = byte(v), byte(v>>8)
	}
	putU32LE(vec[vOff:vOff+4], idxPtr)
	putU32LE(vec[vOff+4:vOff+8], idxPtr)

	// Header
	putU16LE(hdr[0:2], 2)
	putU16LE(hdr[2:4], 1)
	putU32LE(hdr[4:8], 1700000000)
	putU32LE(hdr[8:12], idxPtr)
	putU32LE(hdr[12:16], idxPtr)

	// 14-byte segment for 114.114.114.0 - 114.114.114.255
	var seg [14]byte
	putU32LE(seg[0:4], 114<<24|114<<16|114<<8|0)
	putU32LE(seg[4:8], 114<<24|114<<16|114<<8|255)
	putU16LE(seg[8:10], uint16(len(payload)))
	putU32LE(seg[10:14], dataPtr)

	var buf bytes.Buffer
	buf.Write(hdr)
	buf.Write(vec)
	buf.Write(payload)
	buf.Write(seg[:])
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeMinimalQQWry(t *testing.T, path string) {
	t.Helper()
	var buf bytes.Buffer
	buf.Write(make([]byte, 8))

	recOff := uint32(buf.Len())
	// End IP: 8.8.8.255 (little-endian)
	endIP := uint32(8<<24 | 8<<16 | 8<<8 | 255)
	buf.Write([]byte{byte(endIP), byte(endIP >> 8), byte(endIP >> 16), byte(endIP >> 24)})
	buf.WriteString("US\x00Google DNS\x00")

	idxOff := uint32(buf.Len())
	startIP := uint32(8<<24 | 8<<16 | 8<<8 | 0)
	buf.Write([]byte{byte(startIP), byte(startIP >> 8), byte(startIP >> 16), byte(startIP >> 24)})
	buf.Write([]byte{byte(recOff), byte(recOff >> 8), byte(recOff >> 16)})

	data := buf.Bytes()
	data[0], data[1], data[2], data[3] = byte(idxOff), byte(idxOff>>8), byte(idxOff>>16), byte(idxOff>>24)
	data[4], data[5], data[6], data[7] = byte(idxOff), byte(idxOff>>8), byte(idxOff>>16), byte(idxOff>>24)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
