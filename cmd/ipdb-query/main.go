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
	"ipdb/modules/ipipmod"

	"github.com/spf13/viper"
)

type fieldValue struct {
	Name  string
	Value string
}

type queryResult struct {
	IP     string
	Fields []fieldValue
	Err    string
}

func (r queryResult) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	writeJSONField(&buf, "ip", r.IP, true)
	if r.Err != "" {
		writeJSONField(&buf, "error", r.Err, false)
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

type dbMetaOutput struct {
	Path      string   `json:"path"`
	BuildTime string   `json:"build_time"`
	IPv4      bool     `json:"ipv4"`
	IPv6      bool     `json:"ipv6"`
	NodeCount int      `json:"node_count"`
	Languages []string `json:"languages"`
	Fields    []string `json:"fields"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ipdb-query", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dbPath := fs.String("db", "", "path to .ipdb file (default: auto-detect from config.yaml, /opt/data/ip_dualstack.ipdb, or data/ip_dualstack.ipdb)")
	lang := fs.String("lang", "CN", "language code (default: CN)")
	jsonOut := fs.Bool("json", false, "output result in JSON format")
	showAll := fs.Bool("all", false, "include empty fields in output")
	showInfo := fs.Bool("info", false, "show database metadata and exit")

	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: ipdb-query [options] [ip...]")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Query IPv4/IPv6 information from a local .ipdb database file.")
		fmt.Fprintln(stderr, "Supports multiple IP arguments or reading one IP per line from stdin.")
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Options:")
		fs.PrintDefaults()
		fmt.Fprintln(stderr)
		fmt.Fprintln(stderr, "Examples:")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query 8.8.8.8")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query 8.8.8.8 2001:4860:4860::8888")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -json 114.114.114.114")
		fmt.Fprintln(stderr, "  go run ./cmd/ipdb-query -db data/ipv4_server.ipdb 1.1.1.1")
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

	resolvedPath, err := resolveDBPath(*dbPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	db, err := ipipmod.NewCityFile(resolvedPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: failed to open %s: %v\n", resolvedPath, err)
		return 1
	}
	defer db.Close()

	if *showInfo {
		if err := printDBInfo(stdout, resolvedPath, db, *jsonOut); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		return 0
	}

	resolvedLang, err := resolveLang(db, *lang, langExplicit)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	if useStdin {
		return queryFromStdin(db, resolvedLang, *jsonOut, *showAll, stdin, stdout, stderr)
	}

	return queryList(db, ips, resolvedLang, *jsonOut, *showAll, stdout, stderr)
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

	return "", errors.New("no .ipdb database found (checked config.yaml, /opt/data/ip_dualstack.ipdb, and data/ip_dualstack.ipdb); specify one with -db <path>")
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

func resolveLang(db *ipipmod.City, requested string, explicit bool) (string, error) {
	langs := db.Languages()
	sort.Strings(langs)
	for _, l := range langs {
		if l == requested {
			return requested, nil
		}
	}
	if !explicit && len(langs) > 0 {
		return langs[0], nil
	}
	return "", fmt.Errorf("language %q not supported (available: %s)", requested, strings.Join(langs, ", "))
}

func lookupIP(db *ipipmod.City, ipStr, lang string, showAll bool) queryResult {
	ipStr = strings.TrimSpace(ipStr)
	if net.ParseIP(ipStr) == nil {
		return queryResult{IP: ipStr, Err: "invalid IP address"}
	}

	vals, err := db.Find(ipStr, lang)
	if err != nil {
		return queryResult{IP: ipStr, Err: err.Error()}
	}

	fieldNames := db.Fields()
	fields := make([]fieldValue, 0, len(fieldNames))
	for i, name := range fieldNames {
		val := ""
		if i < len(vals) {
			val = vals[i]
		}
		if !showAll && val == "" {
			continue
		}
		fields = append(fields, fieldValue{Name: name, Value: val})
	}
	return queryResult{IP: ipStr, Fields: fields}
}

func queryList(db *ipipmod.City, ips []string, lang string, jsonOut, showAll bool, stdout, stderr io.Writer) int {
	results := make([]queryResult, 0, len(ips))
	hasErr := false
	for _, ip := range ips {
		res := lookupIP(db, ip, lang, showAll)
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

func queryFromStdin(db *ipipmod.City, lang string, jsonOut, showAll bool, stdin io.Reader, stdout, stderr io.Writer) int {
	scanner := bufio.NewScanner(stdin)
	hasErr := false
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		res := lookupIP(db, line, lang, showAll)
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

func printDBInfo(w io.Writer, path string, db *ipipmod.City, jsonOut bool) error {
	langs := db.Languages()
	sort.Strings(langs)
	meta := dbMetaOutput{
		Path:      path,
		BuildTime: db.BuildTime().Format(time.RFC3339),
		IPv4:      db.IsIPv4(),
		IPv6:      db.IsIPv6(),
		NodeCount: db.NodeCount(),
		Languages: langs,
		Fields:    db.Fields(),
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
	fmt.Fprintf(w, "Build:     %s\n", meta.BuildTime)
	fmt.Fprintf(w, "IPv4:      %t\n", meta.IPv4)
	fmt.Fprintf(w, "IPv6:      %t\n", meta.IPv6)
	fmt.Fprintf(w, "Nodes:     %d\n", meta.NodeCount)
	fmt.Fprintf(w, "Languages: %s\n", strings.Join(meta.Languages, ", "))
	fmt.Fprintf(w, "Fields:    %s\n", strings.Join(meta.Fields, ", "))
	return nil
}
