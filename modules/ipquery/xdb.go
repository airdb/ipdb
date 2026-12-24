package ipquery

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

const (
	xdbHeaderSize        = 256
	xdbVectorIndexRows   = 256
	xdbVectorIndexCols   = 256
	xdbVectorIndexEntry  = 8
	xdbVectorIndexSize   = xdbVectorIndexRows * xdbVectorIndexCols * xdbVectorIndexEntry // 524,288 bytes (512 KiB)
	xdbIPv4SegmentSize   = 14                                                             // 4B start + 4B end + 2B len + 4B ptr
	xdbIPv6SegmentSize   = 38                                                             // 16B start + 16B end + 2B len + 4B ptr
	xdbPolicyVectorIndex = 1
)

type xdbReader struct {
	path            string
	file            *os.File
	fileSize        int64
	version         uint16
	indexPolicy     uint16
	createdAt       uint32
	startIndexPtr   uint32
	endIndexPtr     uint32
	ipVersion       uint16 // 4 or 6
	runtimePtrBytes uint16
	segmentSize     int64
}

func openXDB(path string) (Reader, error) {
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
	if fileSize < xdbHeaderSize+xdbVectorIndexSize {
		f.Close()
		return nil, fmt.Errorf("%w: file too small for XDB (%d bytes)", ErrCorruptDatabase, fileSize)
	}

	var hdr [xdbHeaderSize]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		f.Close()
		return nil, err
	}

	version := binary.LittleEndian.Uint16(hdr[0:2])
	indexPolicy := binary.LittleEndian.Uint16(hdr[2:4])
	createdAt := binary.LittleEndian.Uint32(hdr[4:8])
	startIndexPtr := binary.LittleEndian.Uint32(hdr[8:12])
	endIndexPtr := binary.LittleEndian.Uint32(hdr[12:16])
	ipVersion := binary.LittleEndian.Uint16(hdr[16:18])
	runtimePtrBytes := binary.LittleEndian.Uint16(hdr[18:20])

	if version != 2 && version != 3 {
		f.Close()
		return nil, fmt.Errorf("%w: unsupported XDB version %d", ErrCorruptDatabase, version)
	}
	if version == 2 || ipVersion == 0 {
		ipVersion = 4
	}
	if ipVersion != 4 && ipVersion != 6 {
		f.Close()
		return nil, fmt.Errorf("%w: unsupported XDB IP version %d", ErrCorruptDatabase, ipVersion)
	}
	if runtimePtrBytes == 0 {
		runtimePtrBytes = 4
	}

	segSize := int64(xdbIPv4SegmentSize)
	if ipVersion == 6 {
		segSize = xdbIPv6SegmentSize
	}

	if int64(startIndexPtr) < xdbHeaderSize+xdbVectorIndexSize ||
		endIndexPtr < startIndexPtr ||
		int64(endIndexPtr)+segSize > fileSize {
		f.Close()
		return nil, fmt.Errorf("%w: invalid XDB index pointers (%d..%d, fileSize=%d)", ErrCorruptDatabase, startIndexPtr, endIndexPtr, fileSize)
	}

	return &xdbReader{
		path:            path,
		file:            f,
		fileSize:        fileSize,
		version:         version,
		indexPolicy:     indexPolicy,
		createdAt:       createdAt,
		startIndexPtr:   startIndexPtr,
		endIndexPtr:     endIndexPtr,
		ipVersion:       ipVersion,
		runtimePtrBytes: runtimePtrBytes,
		segmentSize:     segSize,
	}, nil
}

func (r *xdbReader) Format() Format {
	return FormatXDB
}

func (r *xdbReader) Metadata() Metadata {
	var bt *time.Time
	if r.createdAt > 0 {
		t := time.Unix(int64(r.createdAt), 0).UTC()
		bt = &t
	}
	recCount := 0
	if r.endIndexPtr >= r.startIndexPtr {
		recCount = int(int64(r.endIndexPtr-r.startIndexPtr)/r.segmentSize) + 1
	}
	fields := []string{"country", "region", "province", "city", "isp", "raw"}
	if r.version >= 3 {
		fields = []string{"country", "province", "city", "isp", "country_code", "raw"}
	}
	return Metadata{
		Path:        r.path,
		Format:      FormatXDB,
		Database:    fmt.Sprintf("ip2region xdb v%d (IPv%d)", r.version, r.ipVersion),
		Version:     fmt.Sprintf("%d", r.version),
		BuildTime:   bt,
		IPv4:        r.ipVersion == 4,
		IPv6:        r.ipVersion == 6,
		RecordCount: recCount,
		Fields:      fields,
	}
}

func (r *xdbReader) ResolveLang(requested string, explicit bool) (string, error) {
	return "", nil
}

func (r *xdbReader) Lookup(ip net.IP, opts QueryOptions) (*Record, error) {
	if ip == nil {
		return nil, ErrInvalidIPAddress
	}

	var ipBytes []byte
	if ip4 := ip.To4(); ip4 != nil {
		if r.ipVersion != 4 {
			return nil, ErrUnsupportedIPv4
		}
		ipBytes = ip4
	} else {
		if r.ipVersion != 6 {
			return nil, ErrUnsupportedIPv6
		}
		ipBytes = ip.To16()
	}

	// Read vector index entry (8 bytes) on demand using the first two IP bytes.
	il0 := int64(ipBytes[0])
	il1 := int64(ipBytes[1])
	vIdxOff := int64(xdbHeaderSize) + (il0*xdbVectorIndexCols+il1)*xdbVectorIndexEntry
	var vBuf [8]byte
	if err := r.readExact(vIdxOff, vBuf[:]); err != nil {
		return nil, err
	}

	sPtr := binary.LittleEndian.Uint32(vBuf[0:4])
	ePtr := binary.LittleEndian.Uint32(vBuf[4:8])
	if sPtr == 0 || ePtr == 0 || sPtr > ePtr {
		return nil, ErrNotFound
	}

	var dataLen uint16
	var dataPtr uint32
	var found bool

	if r.ipVersion == 4 {
		dataLen, dataPtr, found = r.searchIPv4(binary.BigEndian.Uint32(ipBytes), sPtr, ePtr)
	} else {
		dataLen, dataPtr, found = r.searchIPv6(ipBytes, sPtr, ePtr)
	}
	if !found {
		return nil, ErrNotFound
	}
	if dataLen == 0 {
		return &Record{Fields: []Field{{Name: "raw", Value: ""}}}, nil
	}

	dataBuf := make([]byte, dataLen)
	if err := r.readExact(int64(dataPtr), dataBuf); err != nil {
		return nil, err
	}

	raw := string(dataBuf)
	return &Record{Fields: parseXDBFields(raw, r.version, opts.ShowAll)}, nil
}

func (r *xdbReader) searchIPv4(target uint32, sPtr, ePtr uint32) (uint16, uint32, bool) {
	var seg [xdbIPv4SegmentSize]byte
	l := int64(0)
	h := int64(ePtr-sPtr) / xdbIPv4SegmentSize
	for l <= h {
		m := (l + h) >> 1
		off := int64(sPtr) + m*xdbIPv4SegmentSize
		if err := r.readExact(off, seg[:]); err != nil {
			return 0, 0, false
		}
		sip := binary.LittleEndian.Uint32(seg[0:4])
		if target < sip {
			h = m - 1
			continue
		}
		eip := binary.LittleEndian.Uint32(seg[4:8])
		if target > eip {
			l = m + 1
			continue
		}
		dataLen := binary.LittleEndian.Uint16(seg[8:10])
		dataPtr := binary.LittleEndian.Uint32(seg[10:14])
		return dataLen, dataPtr, true
	}
	return 0, 0, false
}

func (r *xdbReader) searchIPv6(target []byte, sPtr, ePtr uint32) (uint16, uint32, bool) {
	var seg [xdbIPv6SegmentSize]byte
	l := int64(0)
	h := int64(ePtr-sPtr) / xdbIPv6SegmentSize
	for l <= h {
		m := (l + h) >> 1
		off := int64(sPtr) + m*xdbIPv6SegmentSize
		if err := r.readExact(off, seg[:]); err != nil {
			return 0, 0, false
		}
		if bytes.Compare(target, seg[0:16]) < 0 {
			h = m - 1
			continue
		}
		if bytes.Compare(target, seg[16:32]) > 0 {
			l = m + 1
			continue
		}
		dataLen := binary.LittleEndian.Uint16(seg[32:34])
		dataPtr := binary.LittleEndian.Uint32(seg[34:38])
		return dataLen, dataPtr, true
	}
	return 0, 0, false
}

func (r *xdbReader) readExact(offset int64, buf []byte) error {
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

func (r *xdbReader) Close() error {
	if r.file != nil {
		err := r.file.Close()
		r.file = nil
		return err
	}
	return nil
}

func parseXDBFields(raw string, version uint16, showAll bool) []Field {
	parts := strings.Split(raw, "|")
	var names []string

	switch len(parts) {
	case 5:
		if version >= 3 && !looksLikeV2FiveParts(parts) {
			names = []string{"country", "province", "city", "isp", "country_code"}
		} else {
			names = []string{"country", "region", "province", "city", "isp"}
		}
	case 4:
		names = []string{"country", "province", "city", "isp"}
	default:
		names = make([]string, len(parts))
		for i := range parts {
			names[i] = fmt.Sprintf("field_%d", i+1)
		}
	}

	fields := make([]Field, 0, len(parts)+1)
	for i, val := range parts {
		if !showAll && (val == "" || val == "0") {
			continue
		}
		fields = append(fields, Field{Name: names[i], Value: val})
	}
	fields = append(fields, Field{Name: "raw", Value: raw})
	return fields
}

func looksLikeV2FiveParts(parts []string) bool {
	// ip2region v2 schema is country|region|province|city|isp where region is commonly "0"
	// and the 5th field is an ISP name (not a 2-letter uppercase ISO country code).
	if parts[1] == "0" && !isISOAlpha2(parts[4]) {
		return true
	}
	return false
}

func isISOAlpha2(s string) bool {
	if len(s) != 2 {
		return false
	}
	return s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}
