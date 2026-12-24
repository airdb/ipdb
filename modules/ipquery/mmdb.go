package ipquery

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

var mmdbMetadataMarker = []byte("\xab\xcd\xefMaxMind.com")

const (
	mmdbMaxMetadataSize    = 128 * 1024
	mmdbDataSeparatorSize  = 16
	mmdbMaxPointerDepth    = 32
	mmdbTypeExtended       = 0
	mmdbTypePointer        = 1
	mmdbTypeUTF8String     = 2
	mmdbTypeDouble         = 3
	mmdbTypeBytes          = 4
	mmdbTypeUint16         = 5
	mmdbTypeUint32         = 6
	mmdbTypeMap            = 7
	mmdbTypeInt32          = 8
	mmdbTypeUint64         = 9
	mmdbTypeUint128        = 10
	mmdbTypeArray          = 11
	mmdbTypeContainer      = 12
	mmdbTypeEndMarker      = 13
	mmdbTypeBoolean        = 14
	mmdbTypeFloat          = 15
)

type mmdbReader struct {
	path             string
	file             *os.File
	fileSize         int64
	nodeCount        uint32
	recordSize       uint16
	nodeByteSize     uint32
	searchTreeSize   int64
	dataSectionStart int64
	ipVersion        uint16
	ipv4StartNode    uint32
	majorVersion     uint16
	minorVersion     uint16
	buildEpoch       uint64
	databaseType     string
	languages        []string
	description      map[string]string
}

func openMMDB(path string) (Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%s is a directory", path)
	}
	fileSize := info.Size()
	if fileSize < int64(len(mmdbMetadataMarker)) {
		f.Close()
		return nil, fmt.Errorf("%w: file too small for MMDB", ErrCorruptDatabase)
	}

	tailSize := int64(mmdbMaxMetadataSize + len(mmdbMetadataMarker))
	if fileSize < tailSize {
		tailSize = fileSize
	}
	tailStart := fileSize - tailSize
	tailBuf := make([]byte, tailSize)
	if _, err := f.ReadAt(tailBuf, tailStart); err != nil && !errors.Is(err, io.EOF) {
		f.Close()
		return nil, err
	}

	markerIdx := bytes.LastIndex(tailBuf, mmdbMetadataMarker)
	if markerIdx < 0 {
		f.Close()
		return nil, fmt.Errorf("%w: MMDB metadata marker not found", ErrCorruptDatabase)
	}

	r := &mmdbReader{
		path:     path,
		file:     f,
		fileSize: fileSize,
	}

	metaOffset := tailStart + int64(markerIdx) + int64(len(mmdbMetadataMarker))
	metaVal, _, err := r.decodeValue(metaOffset, metaOffset, 0)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%w: failed to decode MMDB metadata: %v", ErrCorruptDatabase, err)
	}

	metaMap, ok := metaVal.(map[string]any)
	if !ok {
		f.Close()
		return nil, fmt.Errorf("%w: MMDB metadata is not a map", ErrCorruptDatabase)
	}

	r.majorVersion = uint16(asUint64(metaMap["binary_format_major_version"]))
	r.minorVersion = uint16(asUint64(metaMap["binary_format_minor_version"]))
	r.nodeCount = uint32(asUint64(metaMap["node_count"]))
	r.recordSize = uint16(asUint64(metaMap["record_size"]))
	r.ipVersion = uint16(asUint64(metaMap["ip_version"]))
	r.buildEpoch = asUint64(metaMap["build_epoch"])
	if s, ok := metaMap["database_type"].(string); ok {
		r.databaseType = s
	}
	if langsRaw, ok := metaMap["languages"].([]any); ok {
		for _, l := range langsRaw {
			if s, ok := l.(string); ok {
				r.languages = append(r.languages, s)
			}
		}
		sort.Strings(r.languages)
	}
	if descRaw, ok := metaMap["description"].(map[string]any); ok {
		r.description = make(map[string]string, len(descRaw))
		for k, v := range descRaw {
			if s, ok := v.(string); ok {
				r.description[k] = s
			}
		}
	}

	if r.recordSize != 24 && r.recordSize != 28 && r.recordSize != 32 {
		f.Close()
		return nil, fmt.Errorf("%w: unsupported MMDB record size %d", ErrCorruptDatabase, r.recordSize)
	}
	if r.ipVersion != 4 && r.ipVersion != 6 {
		f.Close()
		return nil, fmt.Errorf("%w: unsupported MMDB IP version %d", ErrCorruptDatabase, r.ipVersion)
	}

	r.nodeByteSize = uint32(r.recordSize) * 2 / 8
	r.searchTreeSize = int64(r.nodeCount) * int64(r.nodeByteSize)
	r.dataSectionStart = r.searchTreeSize + mmdbDataSeparatorSize
	if r.dataSectionStart > fileSize {
		f.Close()
		return nil, fmt.Errorf("%w: MMDB search tree exceeds file size", ErrCorruptDatabase)
	}

	if r.ipVersion == 6 {
		if err := r.initIPv4StartNode(); err != nil {
			f.Close()
			return nil, err
		}
	}

	return r, nil
}

func (r *mmdbReader) initIPv4StartNode() error {
	node := uint32(0)
	for i := 0; i < 96 && node < r.nodeCount; i++ {
		var err error
		node, err = r.readNode(node, 0)
		if err != nil {
			return err
		}
	}
	r.ipv4StartNode = node
	return nil
}

func (r *mmdbReader) Format() Format {
	return FormatMMDB
}

func (r *mmdbReader) Metadata() Metadata {
	var bt *time.Time
	if r.buildEpoch > 0 {
		t := time.Unix(int64(r.buildEpoch), 0).UTC()
		bt = &t
	}
	langs := make([]string, len(r.languages))
	copy(langs, r.languages)
	return Metadata{
		Path:        r.path,
		Format:      FormatMMDB,
		Database:    r.databaseType,
		Version:     fmt.Sprintf("%d.%d", r.majorVersion, r.minorVersion),
		BuildTime:   bt,
		IPv4:        true, // Both IPv4 (4) and dual-stack IPv6 (6) MMDBs support IPv4 lookup
		IPv6:        r.ipVersion == 6,
		NodeCount:   int(r.nodeCount),
		RecordSize:  int(r.recordSize),
		Languages:   langs,
		Description: r.description,
	}
}

func (r *mmdbReader) ResolveLang(requested string, explicit bool) (string, error) {
	if len(r.languages) == 0 {
		if explicit {
			return requested, nil
		}
		return "", nil
	}

	if match := matchMMDBLang(r.languages, requested); match != "" {
		return match, nil
	}
	if !explicit {
		if match := matchMMDBLang(r.languages, "en"); match != "" {
			return match, nil
		}
		return r.languages[0], nil
	}
	return "", fmt.Errorf("language %q not supported (available: %s)", requested, strings.Join(r.languages, ", "))
}

func matchMMDBLang(available []string, requested string) string {
	for _, l := range available {
		if l == requested {
			return l
		}
	}
	for _, l := range available {
		if strings.EqualFold(l, requested) {
			return l
		}
	}
	// Map common shorthand aliases such as CN -> zh-CN.
	alias := ""
	switch strings.ToUpper(requested) {
	case "CN", "ZH":
		alias = "zh-CN"
	case "EN":
		alias = "en"
	}
	if alias != "" {
		for _, l := range available {
			if strings.EqualFold(l, alias) {
				return l
			}
		}
	}
	return ""
}

func (r *mmdbReader) Lookup(ip net.IP, opts QueryOptions) (*Record, error) {
	if ip == nil {
		return nil, ErrInvalidIPAddress
	}

	var addr []byte
	var node uint32
	if ip4 := ip.To4(); ip4 != nil {
		addr = ip4
		if r.ipVersion == 6 {
			node = r.ipv4StartNode
		} else {
			node = 0
		}
	} else {
		if r.ipVersion != 6 {
			return nil, ErrUnsupportedIPv6
		}
		addr = ip.To16()
		node = 0
	}

	bitCount := len(addr) * 8
	for i := 0; i < bitCount && node < r.nodeCount; i++ {
		bit := (addr[i>>3] >> uint(7-(i&7))) & 1
		var err error
		node, err = r.readNode(node, int(bit))
		if err != nil {
			return nil, err
		}
	}

	if node == r.nodeCount {
		return nil, ErrNotFound
	}
	if node < r.nodeCount {
		return nil, ErrNotFound
	}

	// Per MMDB spec: pointer value > nodeCount maps to dataSectionStart + (node - nodeCount - 16)
	// which equals searchTreeSize + (node - nodeCount).
	dataOffset := r.searchTreeSize + int64(node-r.nodeCount)
	if dataOffset < r.dataSectionStart || dataOffset >= r.fileSize {
		return nil, fmt.Errorf("%w: MMDB data offset %d out of bounds", ErrCorruptDatabase, dataOffset)
	}

	val, _, err := r.decodeValue(r.dataSectionStart, dataOffset, 0)
	if err != nil {
		return nil, err
	}

	structured, ok := val.(map[string]any)
	if !ok {
		structured = map[string]any{"value": val}
	}

	var fields []Field
	flattenMMDB("", structured, opts.Lang, opts.ShowAll, &fields)

	return &Record{
		Fields:     fields,
		Structured: structured,
	}, nil
}

func (r *mmdbReader) Close() error {
	if r.file != nil {
		err := r.file.Close()
		r.file = nil
		return err
	}
	return nil
}

func (r *mmdbReader) readNode(node uint32, bit int) (uint32, error) {
	off := int64(node) * int64(r.nodeByteSize)
	var buf [8]byte
	slice := buf[:r.nodeByteSize]
	if err := r.readExact(off, slice); err != nil {
		return 0, err
	}

	switch r.recordSize {
	case 24:
		if bit == 0 {
			return uint32(slice[0])<<16 | uint32(slice[1])<<8 | uint32(slice[2]), nil
		}
		return uint32(slice[3])<<16 | uint32(slice[4])<<8 | uint32(slice[5]), nil
	case 28:
		if bit == 0 {
			return uint32(slice[3]&0xF0)<<20 | uint32(slice[0])<<16 | uint32(slice[1])<<8 | uint32(slice[2]), nil
		}
		return uint32(slice[3]&0x0F)<<24 | uint32(slice[4])<<16 | uint32(slice[5])<<8 | uint32(slice[6]), nil
	case 32:
		if bit == 0 {
			return binary.BigEndian.Uint32(slice[0:4]), nil
		}
		return binary.BigEndian.Uint32(slice[4:8]), nil
	default:
		return 0, fmt.Errorf("%w: unsupported record size %d", ErrCorruptDatabase, r.recordSize)
	}
}

func (r *mmdbReader) readExact(offset int64, buf []byte) error {
	if offset < 0 || offset+int64(len(buf)) > r.fileSize {
		return fmt.Errorf("%w: unexpected EOF at offset %d", ErrCorruptDatabase, offset)
	}
	n, err := r.file.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n != len(buf) {
		return fmt.Errorf("%w: short read at offset %d", ErrCorruptDatabase, offset)
	}
	return nil
}

func (r *mmdbReader) readByte(offset int64) (byte, error) {
	var b [1]byte
	if err := r.readExact(offset, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func (r *mmdbReader) decodeValue(baseOffset, offset int64, depth int) (any, int64, error) {
	if depth > mmdbMaxPointerDepth {
		return nil, 0, fmt.Errorf("%w: MMDB nesting/pointer depth exceeded", ErrCorruptDatabase)
	}

	ctrl, err := r.readByte(offset)
	if err != nil {
		return nil, 0, err
	}
	offset++

	typeNum := int(ctrl >> 5)
	if typeNum == mmdbTypePointer {
		ptr, nextOff, err := r.decodePointer(ctrl, offset)
		if err != nil {
			return nil, 0, err
		}
		val, _, err := r.decodeValue(baseOffset, baseOffset+int64(ptr), depth+1)
		if err != nil {
			return nil, 0, err
		}
		return val, nextOff, nil
	}

	if typeNum == mmdbTypeExtended {
		ext, err := r.readByte(offset)
		if err != nil {
			return nil, 0, err
		}
		offset++
		typeNum = int(ext) + 7
	}

	size := int(ctrl & 0x1F)
	if typeNum == mmdbTypeBoolean {
		return size != 0, offset, nil
	}

	if size >= 29 {
		size, offset, err = r.decodeExtendedSize(size, offset)
		if err != nil {
			return nil, 0, err
		}
	}

	switch typeNum {
	case mmdbTypeUTF8String:
		buf := make([]byte, size)
		if err := r.readExact(offset, buf); err != nil {
			return nil, 0, err
		}
		return string(buf), offset + int64(size), nil

	case mmdbTypeDouble:
		if size != 8 {
			return nil, 0, fmt.Errorf("%w: invalid double size %d", ErrCorruptDatabase, size)
		}
		var buf [8]byte
		if err := r.readExact(offset, buf[:]); err != nil {
			return nil, 0, err
		}
		return math.Float64frombits(binary.BigEndian.Uint64(buf[:])), offset + 8, nil

	case mmdbTypeFloat:
		if size != 4 {
			return nil, 0, fmt.Errorf("%w: invalid float size %d", ErrCorruptDatabase, size)
		}
		var buf [4]byte
		if err := r.readExact(offset, buf[:]); err != nil {
			return nil, 0, err
		}
		return float64(math.Float32frombits(binary.BigEndian.Uint32(buf[:]))), offset + 4, nil

	case mmdbTypeBytes:
		buf := make([]byte, size)
		if err := r.readExact(offset, buf); err != nil {
			return nil, 0, err
		}
		return buf, offset + int64(size), nil

	case mmdbTypeUint16, mmdbTypeUint32, mmdbTypeUint64:
		if size > 8 {
			return nil, 0, fmt.Errorf("%w: integer size %d too large", ErrCorruptDatabase, size)
		}
		var buf [8]byte
		if err := r.readExact(offset, buf[8-size:]); err != nil {
			return nil, 0, err
		}
		return binary.BigEndian.Uint64(buf[:]), offset + int64(size), nil

	case mmdbTypeInt32:
		if size > 4 {
			return nil, 0, fmt.Errorf("%w: int32 size %d too large", ErrCorruptDatabase, size)
		}
		var buf [4]byte
		if err := r.readExact(offset, buf[4-size:]); err != nil {
			return nil, 0, err
		}
		return int32(binary.BigEndian.Uint32(buf[:])), offset + int64(size), nil

	case mmdbTypeUint128:
		if size > 16 {
			return nil, 0, fmt.Errorf("%w: uint128 size %d too large", ErrCorruptDatabase, size)
		}
		buf := make([]byte, size)
		if err := r.readExact(offset, buf); err != nil {
			return nil, 0, err
		}
		return new(big.Int).SetBytes(buf).String(), offset + int64(size), nil

	case mmdbTypeMap:
		m := make(map[string]any, size)
		cur := offset
		for i := 0; i < size; i++ {
			kVal, nextOff, err := r.decodeValue(baseOffset, cur, depth+1)
			if err != nil {
				return nil, 0, err
			}
			key, ok := kVal.(string)
			if !ok {
				return nil, 0, fmt.Errorf("%w: MMDB map key is not a string", ErrCorruptDatabase)
			}
			vVal, nextOff, err := r.decodeValue(baseOffset, nextOff, depth+1)
			if err != nil {
				return nil, 0, err
			}
			m[key] = vVal
			cur = nextOff
		}
		return m, cur, nil

	case mmdbTypeArray:
		arr := make([]any, size)
		cur := offset
		for i := 0; i < size; i++ {
			elem, nextOff, err := r.decodeValue(baseOffset, cur, depth+1)
			if err != nil {
				return nil, 0, err
			}
			arr[i] = elem
			cur = nextOff
		}
		return arr, cur, nil

	case mmdbTypeContainer, mmdbTypeEndMarker:
		return nil, offset, nil

	default:
		return nil, 0, fmt.Errorf("%w: unknown MMDB data type %d", ErrCorruptDatabase, typeNum)
	}
}

func (r *mmdbReader) decodePointer(ctrl byte, offset int64) (uint32, int64, error) {
	ptrSize := (ctrl >> 3) & 0x03
	val := uint32(ctrl & 0x07)

	switch ptrSize {
	case 0:
		var b [1]byte
		if err := r.readExact(offset, b[:]); err != nil {
			return 0, 0, err
		}
		return (val << 8) | uint32(b[0]), offset + 1, nil
	case 1:
		var b [2]byte
		if err := r.readExact(offset, b[:]); err != nil {
			return 0, 0, err
		}
		return ((val << 16) | uint32(b[0])<<8 | uint32(b[1])) + 2048, offset + 2, nil
	case 2:
		var b [3]byte
		if err := r.readExact(offset, b[:]); err != nil {
			return 0, 0, err
		}
		return ((val << 24) | uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])) + 526336, offset + 3, nil
	case 3:
		var b [4]byte
		if err := r.readExact(offset, b[:]); err != nil {
			return 0, 0, err
		}
		return binary.BigEndian.Uint32(b[:]), offset + 4, nil
	default:
		return 0, 0, ErrCorruptDatabase
	}
}

func (r *mmdbReader) decodeExtendedSize(size int, offset int64) (int, int64, error) {
	switch size {
	case 29:
		b, err := r.readByte(offset)
		if err != nil {
			return 0, 0, err
		}
		return 29 + int(b), offset + 1, nil
	case 30:
		var b [2]byte
		if err := r.readExact(offset, b[:]); err != nil {
			return 0, 0, err
		}
		return 285 + int(binary.BigEndian.Uint16(b[:])), offset + 2, nil
	case 31:
		var b [3]byte
		if err := r.readExact(offset, b[:]); err != nil {
			return 0, 0, err
		}
		v := int(b[0])<<16 | int(b[1])<<8 | int(b[2])
		return 65821 + v, offset + 3, nil
	default:
		return size, offset, nil
	}
}

func asUint64(v any) uint64 {
	switch n := v.(type) {
	case uint64:
		return n
	case int32:
		if n < 0 {
			return 0
		}
		return uint64(n)
	default:
		return 0
	}
}

func flattenMMDB(prefix string, val any, lang string, showAll bool, out *[]Field) {
	switch v := val.(type) {
	case map[string]any:
		// When !showAll and this is a localized "names" map (string values), pick the preferred language.
		if !showAll && (prefix == "names" || strings.HasSuffix(prefix, ".names")) {
			if k, s, ok := pickLocalizedName(v, lang); ok {
				if s != "" {
					*out = append(*out, Field{Name: prefix + "." + k, Value: s})
				}
				return
			}
		}
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			childPrefix := k
			if prefix != "" {
				childPrefix = prefix + "." + k
			}
			flattenMMDB(childPrefix, v[k], lang, showAll, out)
		}
	case []any:
		for i, elem := range v {
			childPrefix := fmt.Sprintf("%s[%d]", prefix, i)
			flattenMMDB(childPrefix, elem, lang, showAll, out)
		}
	default:
		s := formatMMDBScalar(v)
		if !showAll && s == "" {
			return
		}
		*out = append(*out, Field{Name: prefix, Value: s})
	}
}

func pickLocalizedName(m map[string]any, lang string) (string, string, bool) {
	if len(m) == 0 {
		return "", "", false
	}
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if _, ok := v.(string); !ok {
			return "", "", false
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if lang != "" {
		if match := matchMMDBLang(keys, lang); match != "" {
			return match, m[match].(string), true
		}
	}
	if match := matchMMDBLang(keys, "en"); match != "" {
		return match, m[match].(string), true
	}
	return keys[0], m[keys[0]].(string), true
}

func formatMMDBScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case uint64:
		return strconv.FormatUint(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []byte:
		return hex.EncodeToString(x)
	default:
		return fmt.Sprintf("%v", x)
	}
}
