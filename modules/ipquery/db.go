package ipquery

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Format identifies a supported offline IP database file format.
type Format string

const (
	FormatAuto     Format = "auto"
	FormatIPDB     Format = "ipdb"
	FormatMMDB     Format = "mmdb"
	FormatXDB      Format = "xdb"
	FormatDAT      Format = "dat"
	FormatQQWry    Format = "qqwry"
	FormatIPIPDAT  Format = "ipip-dat"
	FormatIPIPDATX Format = "ipip-datx"
)

var (
	ErrNotFound         = errors.New("record not found")
	ErrUnsupportedIPv4  = errors.New("IPv4 not supported by database")
	ErrUnsupportedIPv6  = errors.New("IPv6 not supported by database")
	ErrInvalidFormat    = errors.New("unsupported or unrecognized database format")
	ErrCorruptDatabase  = errors.New("invalid or corrupt database file")
	ErrInvalidIPAddress = errors.New("invalid IP address")
)

// Field represents a single named key-value field in a query result.
type Field struct {
	Name  string
	Value string
}

// Record holds the lookup result for a single IP address.
type Record struct {
	// Fields holds ordered key-value pairs for text rendering and flat JSON output.
	Fields []Field
	// Structured holds the native hierarchical object for formats such as MMDB.
	// When non-nil, JSON output preserves its nested structure.
	Structured map[string]any
}

// Metadata describes a loaded IP database.
type Metadata struct {
	Path        string            `json:"path"`
	Format      Format            `json:"format"`
	Database    string            `json:"database,omitempty"`
	Version     string            `json:"version,omitempty"`
	BuildTime   *time.Time        `json:"build_time,omitempty"`
	IPv4        bool              `json:"ipv4"`
	IPv6        bool              `json:"ipv6"`
	NodeCount   int               `json:"node_count,omitempty"`
	RecordCount int               `json:"record_count,omitempty"`
	RecordSize  int               `json:"record_size,omitempty"`
	Languages   []string          `json:"languages,omitempty"`
	Fields      []string          `json:"fields,omitempty"`
	Description map[string]string `json:"description,omitempty"`
}

// QueryOptions controls language selection and empty-field visibility during lookup.
type QueryOptions struct {
	Lang         string
	LangExplicit bool
	ShowAll      bool
}

// Reader is the common interface implemented by all offline IP database readers.
type Reader interface {
	Format() Format
	Metadata() Metadata
	ResolveLang(requested string, explicit bool) (string, error)
	Lookup(ip net.IP, opts QueryOptions) (*Record, error)
	Close() error
}

// ParseFormat normalizes a user-supplied format name.
func ParseFormat(s string) (Format, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return FormatAuto, nil
	case "ipdb":
		return FormatIPDB, nil
	case "mmdb", "maxmind", "geoip2":
		return FormatMMDB, nil
	case "xdb", "ip2region":
		return FormatXDB, nil
	case "dat":
		return FormatDAT, nil
	case "qqwry", "cz88":
		return FormatQQWry, nil
	case "ipip-dat", "17mon", "17monipdb":
		return FormatIPIPDAT, nil
	case "datx", "ipip-datx":
		return FormatIPIPDATX, nil
	default:
		return "", fmt.Errorf("unknown format %q (supported: auto, ipdb, mmdb, xdb, dat, qqwry, ipip-dat, ipip-datx)", s)
	}
}

// Open opens an IP database file using the requested format (or auto-detection when FormatAuto).
func Open(path string, format Format) (Reader, error) {
	if format == "" || format == FormatAuto {
		detected, err := DetectFormat(path)
		if err != nil {
			return nil, err
		}
		format = detected
	}

	if format == FormatDAT {
		detected, err := detectDATFormat(path)
		if err != nil {
			return nil, err
		}
		format = detected
	}

	switch format {
	case FormatIPDB:
		return openIPDB(path)
	case FormatMMDB:
		return openMMDB(path)
	case FormatXDB:
		return openXDB(path)
	case FormatQQWry:
		return openQQWry(path)
	case FormatIPIPDAT:
		return openIPIPDAT(path, false)
	case FormatIPIPDATX:
		return openIPIPDAT(path, true)
	default:
		return nil, fmt.Errorf("%w: %s", ErrInvalidFormat, format)
	}
}

// DetectFormat inspects the file extension and binary structure to determine the database format.
func DetectFormat(path string) (Format, error) {
	ext := strings.ToLower(filepath.Ext(path))

	// Check unambiguous file signatures first so misnamed files still work.
	if isMMDBFile(path) {
		return FormatMMDB, nil
	}
	if isIPDBFile(path) {
		return FormatIPDB, nil
	}

	switch ext {
	case ".ipdb":
		return FormatIPDB, nil
	case ".mmdb":
		return FormatMMDB, nil
	case ".xdb":
		return FormatXDB, nil
	case ".datx":
		return FormatIPIPDATX, nil
	case ".dat":
		return detectDATFormat(path)
	}

	// Extensionless or custom-named files: inspect binary headers.
	if isXDBFile(path) {
		return FormatXDB, nil
	}
	if datFmt, err := detectDATFormat(path); err == nil {
		return datFmt, nil
	}

	return "", fmt.Errorf("%w for %s (specify -format ipdb|mmdb|xdb|dat|qqwry|ipip-dat|ipip-datx)", ErrInvalidFormat, path)
}

func isMMDBFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() < int64(len(mmdbMetadataMarker)) {
		return false
	}

	tailSize := int64(mmdbMaxMetadataSize + len(mmdbMetadataMarker))
	if info.Size() < tailSize {
		tailSize = info.Size()
	}
	buf := make([]byte, tailSize)
	if _, err := f.ReadAt(buf, info.Size()-tailSize); err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	return bytes.LastIndex(buf, mmdbMetadataMarker) >= 0
}

func isIPDBFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() < 16 {
		return false
	}

	var lenBuf [4]byte
	if _, err := f.ReadAt(lenBuf[:], 0); err != nil {
		return false
	}
	metaLen := int64(binary.BigEndian.Uint32(lenBuf[:]))
	if metaLen < 2 || metaLen > 1<<20 || 4+metaLen > info.Size() {
		return false
	}
	metaBuf := make([]byte, metaLen)
	if _, err := f.ReadAt(metaBuf, 4); err != nil {
		return false
	}
	if metaBuf[0] != '{' {
		return false
	}
	var meta struct {
		NodeCount int            `json:"node_count"`
		TotalSize int64          `json:"total_size"`
		Fields    []string       `json:"fields"`
		Languages map[string]int `json:"languages"`
	}
	if err := json.Unmarshal(metaBuf, &meta); err != nil {
		return false
	}
	return meta.NodeCount > 0 && len(meta.Fields) > 0 && len(meta.Languages) > 0 && (4+metaLen+meta.TotalSize) == info.Size()
}

func isXDBFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.IsDir() || info.Size() < xdbHeaderSize+xdbVectorIndexSize {
		return false
	}
	var hdr [xdbHeaderSize]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		return false
	}
	ver := binary.LittleEndian.Uint16(hdr[0:2])
	policy := binary.LittleEndian.Uint16(hdr[2:4])
	startPtr := int64(binary.LittleEndian.Uint32(hdr[8:12]))
	endPtr := int64(binary.LittleEndian.Uint32(hdr[12:16]))
	ipVer := binary.LittleEndian.Uint16(hdr[16:18])

	if ver != 2 && ver != 3 {
		return false
	}
	if policy != 1 && policy != 2 {
		return false
	}
	if ver == 3 && ipVer != 0 && ipVer != 4 && ipVer != 6 {
		return false
	}
	return startPtr >= xdbHeaderSize+xdbVectorIndexSize && endPtr >= startPtr && endPtr < info.Size()
}

func detectDATFormat(path string) (Format, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%s is a directory", path)
	}
	size := info.Size()

	if isValidIPIPDATX(f, size) {
		return FormatIPIPDATX, nil
	}
	if isValidIPIPDAT(f, size) {
		return FormatIPIPDAT, nil
	}
	if isValidQQWry(f, size) {
		return FormatQQWry, nil
	}

	return "", fmt.Errorf("%w: %s is not a recognized .dat format (supported .dat formats: qqwry.dat, 17monipdb.dat, ipip .datx)", ErrInvalidFormat, path)
}
