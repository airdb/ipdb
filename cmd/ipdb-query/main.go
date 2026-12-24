package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"ipdb/modules/config"
	"ipdb/modules/ipquery"

	"github.com/spf13/viper"
)

type queryResult struct {
	IP         string
	Fields     []ipquery.Field
	Structured map[string]any
	Err        string
}

func (r queryResult) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	writeJSONField(&buf, "ip", r.IP, true)
	if r.Err != "" {
		writeJSONField(&buf, "error", r.Err, false)
	} else if r.Structured != nil {
		keys := make([]string, 0, len(r.Structured))
		for k := range r.Structured {
			if k == "ip" {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := writeJSONAnyField(&buf, k, r.Structured[k]); err != nil {
				return nil, err
			}
		}
	} else {
		for _, f := range r.Fields {
			writeJSONField(&buf, f.Name, f.Value, false)
		}
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func writeJSONField(buf *bytes.Buffer, key, val string, first bool) {
	if !first {
		buf.WriteByte(',')
	}
	kb, _ := json.Marshal(key)
	vb, _ := json.Marshal(val)
	buf.Write(kb)
	buf.WriteByte(':')
	buf.Write(vb)
}

func writeJSONAnyField(buf *bytes.Buffer, key string, val any) error {
	kb, err := json.Marshal(key)
	if err != nil {
		return err
	}
	vb, err := json.Marshal(val)
	if err != nil {
		return err
	}
	buf.WriteByte(',')
	buf.Write(kb)
	buf.WriteByte(':')
	buf.Write(vb)
	return nil
}

type dbMetaOutput struct {
	Path        string            `json:"path"`
	Format      string            `json:"format,omitempty"`
	Database    string            `json:"database,omitempty"`
	Version     string            `json:"version,omitempty"`
	BuildTime   string            `json:"build_time,omitempty"`
	IPv4        bool              `json:"ipv4"`
	IPv6        bool              `json:"ipv6"`
	NodeCount   int               `json:"node_count,omitempty"`
	RecordCount int               `json:"record_count,omitempty"`
	RecordSize  int               `json:"record_size,omitempty"`
	Languages   []string          `json:"languages,omitempty"`
	Fields      []string          `json:"fields,omitempty"`
	Description map[string]string `json:"description,omitempty"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ipdb-query", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "path to database file (.ipdb, .mmdb, .xdb, .dat, .datx; default: auto-detect)")
	formatFlag := fs.String("format", "auto", "database format: auto, ipdb, mmdb, xdb, dat, qqwry, ipip-dat, ipip-datx")
	lang := fs.String("lang", "CN", "language code (default: CN; maps to zh-CN for MMDB)")
	jsonOut := fs.Bool("json", false, "output result in JSON format")
	showAll := fs.Bool("all", false, "include empty fields (and all languages for MMDB) in output")
	showInfo := fs.Bool("info", false, "show database metadata and exit")

	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: ipdb-query [options] [ip...]")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Query IPv4/IPv6 information from a local IP database file.")
		fmt.Fprintln(stderr, "Supported formats: .ipdb (IPIP), .mmdb (MaxMind), .xdb (ip2region v2/v3), .dat (QQWry / 17monipdb), .datx (IPIP legacy).")
		fmt.Fprintln(stderr, "Supports multiple IP arguments or reading one IP per line from stdin.")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Options:")
		fs.PrintDefaults()
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Examples:")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query 8.8.8.8")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query 8.8.8.8 2001:4860:4860::8888")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -json 114.114.114.114")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -db data/GeoLite2-City.mmdb -json 8.8.8.8")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -db data/ip2region_v4.xdb 114.114.114.114")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -db data/qqwry.dat 8.8.8.8")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -db data/17monipdb.dat 1.1.1.1")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -info")
		fmt.Fprintln(stderr, "  printf '1.1.1.1\\n8.8.8.8\\n' | go run ./cmd/ipdb-query -json")
	}

	ips, err := parseArgs(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	langExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "lang" {
			langExplicit = true
		}
	})

	useStdin := false
	if len(ips) == 1 && ips[0] == "-" {
		useStdin = true
		ips = nil
	} else if len(ips) == 0 && !*showInfo {
		if isPipedInput(stdin) {
			useStdin = true
		} else {
			fs.Usage()
			return 0
		}
	}

	parsedFormat, err := ipquery.ParseFormat(*formatFlag)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	resolvedPath, err := resolveDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	db, err := ipquery.Open(resolvedPath, parsedFormat)
	if err != nil {
		fmt.Fprintf(stderr, "error: failed to open %s: %v\n", resolvedPath, err)
		return 1
	}
	defer db.Close()

	if *showInfo {
		if err := printDBInfo(stdout, db, *jsonOut); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	resolvedLang, err := db.ResolveLang(*lang, langExplicit)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	opts := ipquery.QueryOptions{
		Lang:         resolvedLang,
		LangExplicit: langExplicit,
		ShowAll:      *showAll,
	}

	if useStdin {
		return queryFromStdin(db, opts, *jsonOut, stdin, stdout, stderr)
	}

	return queryList(db, ips, opts, *jsonOut, stdout, stderr)
}

// parseArgs allows flags to appear before or after positional IP arguments.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	flagPart := args
	var literalPart []string
	for i, a := range args {
		if a == "--" {
			flagPart = args[:i]
			literalPart = args[i+1:]
			break
		}
	}

	var positional []string
	remaining := flagPart
	for len(remaining) > 0 {
		if remaining[0] == "-" || !strings.HasPrefix(remaining[0], "-") {
			positional = append(positional, remaining[0])
			remaining = remaining[1:]
			continue
		}
		if err := fs.Parse(remaining); err != nil {
			return nil, err
		}
		remaining = fs.Args()
	}

	positional = append(positional, literalPart...)
	return positional, nil
}

func isPipedInput(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return true
	}
	stat, err := f.Stat()
	if err != nil {
		return false
	}
	return (stat.Mode() & os.ModeCharDevice) == 0
}

var defaultDBCandidates = []string{
	"/opt/data/ip_dualstack.ipdb",
	"data/ip_dualstack.ipdb",
	"/app/ipdb/data/ip_dualstack.ipdb",
	"data/ipv4_server.ipdb",
	"data/ipv6_server.ipdb",
}

func resolveDBPath(explicit string) (string, error) {
	return resolveDBPathWithCandidates(explicit, defaultDBCandidates)
}

func resolveDBPathWithCandidates(explicit string, candidates []string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}

	if cfgPath := readIPIPPathFromConfig(); cfgPath != "" && fileExists(cfgPath) {
		return cfgPath, nil
	}

	for _, p := range candidates {
		if fileExists(p) {
			return p, nil
		}
	}

	return "", errors.New("no database found (checked config.yaml, /opt/data/ip_dualstack.ipdb, and data/ip_dualstack.ipdb); specify one with -db <path>")
}

func readIPIPPathFromConfig() string {
	v := viper.New()
	v.SetConfigType("yaml")
	v.SetConfigName("config.yaml")
	v.AddConfigPath(".")
	if err := v.ReadInConfig(); err != nil {
		return ""
	}
	var cfg config.Config
	if err := v.Unmarshal(&cfg); err != nil || cfg.IPIP == nil {
		return ""
	}
	return cfg.IPIP.Path
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func lookupIP(db ipquery.Reader, ipStr string, opts ipquery.QueryOptions) queryResult {
	ipStr = strings.TrimSpace(ipStr)
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return queryResult{IP: ipStr, Err: "invalid IP address"}
	}

	rec, err := db.Lookup(ip, opts)
	if err != nil {
		return queryResult{IP: ipStr, Err: err.Error()}
	}

	return queryResult{
		IP:         ipStr,
		Fields:     rec.Fields,
		Structured: rec.Structured,
	}
}

func queryList(db ipquery.Reader, ips []string, opts ipquery.QueryOptions, jsonOut bool, stdout, stderr io.Writer) int {
	results := make([]queryResult, 0, len(ips))
	hasErr := false
	for _, ip := range ips {
		res := lookupIP(db, ip, opts)
		if res.Err != "" {
			hasErr = true
		}
		results = append(results, res)
	}

	if jsonOut {
		var out []byte
		var err error
		if len(results) == 1 {
			out, err = json.MarshalIndent(results[0], "", "  ")
		} else {
			out, err = json.MarshalIndent(results, "", "  ")
		}
		if err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(out))
		if hasErr {
			return 1
		}
		return 0
	}

	for i, res := range results {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		writeTextResult(stdout, res)
	}
	if hasErr {
		return 1
	}
	return 0
}

func queryFromStdin(db ipquery.Reader, opts ipquery.QueryOptions, jsonOut bool, stdin io.Reader, stdout, stderr io.Writer) int {
	scanner := bufio.NewScanner(stdin)
	hasErr := false
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		res := lookupIP(db, line, opts)
		if res.Err != "" {
			hasErr = true
		}
		if jsonOut {
			b, err := json.Marshal(res)
			if err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			fmt.Fprintln(stdout, string(b))
		} else {
			if count > 0 {
				fmt.Fprintln(stdout)
			}
			writeTextResult(stdout, res)
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(stderr, "error reading stdin: %v\n", err)
		return 1
	}
	if hasErr {
		return 1
	}
	return 0
}

func writeTextResult(w io.Writer, res queryResult) {
	if res.Err != "" {
		fmt.Fprintf(w, "ip:    %s\n", res.IP)
		fmt.Fprintf(w, "error: %s\n", res.Err)
		return
	}

	maxKeyLen := len("ip")
	for _, f := range res.Fields {
		if len(f.Name) > maxKeyLen {
			maxKeyLen = len(f.Name)
		}
	}

	fmt.Fprintf(w, "%-*s %s\n", maxKeyLen+1, "ip:", res.IP)
	for _, f := range res.Fields {
		fmt.Fprintf(w, "%-*s %s\n", maxKeyLen+1, f.Name+":", f.Value)
	}
}

func printDBInfo(w io.Writer, db ipquery.Reader, jsonOut bool) error {
	m := db.Metadata()
	langs := make([]string, len(m.Languages))
	copy(langs, m.Languages)
	sort.Strings(langs)

	buildTimeStr := ""
	if m.BuildTime != nil {
		buildTimeStr = m.BuildTime.Format(time.RFC3339)
	}

	meta := dbMetaOutput{
		Path:        m.Path,
		Format:      string(m.Format),
		Database:    m.Database,
		Version:     m.Version,
		BuildTime:   buildTimeStr,
		IPv4:        m.IPv4,
		IPv6:        m.IPv6,
		NodeCount:   m.NodeCount,
		RecordCount: m.RecordCount,
		RecordSize:  m.RecordSize,
		Languages:   langs,
		Fields:      m.Fields,
		Description: m.Description,
	}

	if jsonOut {
		b, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(b))
		return nil
	}

	fmt.Fprintf(w, "Database:  %s\n", meta.Path)
	if meta.Format != "" {
		fmt.Fprintf(w, "Format:    %s\n", meta.Format)
	}
	if meta.Database != "" {
		fmt.Fprintf(w, "Type:      %s\n", meta.Database)
	}
	if meta.Version != "" {
		fmt.Fprintf(w, "Version:   %s\n", meta.Version)
	}
	if meta.BuildTime != "" {
		fmt.Fprintf(w, "Build:     %s\n", meta.BuildTime)
	}
	fmt.Fprintf(w, "IPv4:      %t\n", meta.IPv4)
	fmt.Fprintf(w, "IPv6:      %t\n", meta.IPv6)
	if meta.NodeCount > 0 {
		fmt.Fprintf(w, "Nodes:     %d\n", meta.NodeCount)
	}
	if meta.RecordCount > 0 {
		fmt.Fprintf(w, "Records:   %d\n", meta.RecordCount)
	}
	if meta.RecordSize > 0 {
		fmt.Fprintf(w, "RecSize:   %d-bit\n", meta.RecordSize)
	}
	if len(meta.Languages) > 0 {
		fmt.Fprintf(w, "Languages: %s\n", strings.Join(meta.Languages, ", "))
	}
	if len(meta.Fields) > 0 {
		fmt.Fprintf(w, "Fields:    %s\n", strings.Join(meta.Fields, ", "))
	}
	if len(meta.Description) > 0 {
		keys := make([]string, 0, len(meta.Description))
		for k := range meta.Description {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, meta.Description[k]))
		}
		fmt.Fprintf(w, "Desc:      %s\n", strings.Join(parts, ", "))
	}
	return nil
}
