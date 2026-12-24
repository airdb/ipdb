package ipquery

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
)

const (
	ipipDATFlagEntries  = 256
	ipipDATFlagSize     = ipipDATFlagEntries * 4 // 1,024 bytes
	ipipDATEntrySize    = 8                      // 4B BE endIP + 3B LE dataOffset + 1B dataLen
	ipipDATXFlagEntries = 65536
	ipipDATXFlagSize    = ipipDATXFlagEntries * 4 // 262,144 bytes
	ipipDATXEntrySize   = 9                       // 4B BE endIP + 3B LE dataOffset + 2B BE dataLen
)

var ipipDATFieldNames = []string{
	"country_name",
	"region_name",
	"city_name",
	"owner_domain",
	"isp_domain",
	"latitude",
	"longitude",
	"timezone",
	"utc_offset",
	"china_admin_code",
	"idd_code",
	"country_code",
	"continent_code",
	"idc",
	"base_station",
}

type ipipDATReader struct {
	path        string
	file        *os.File
	fileSize    int64
	isDATX      bool
	flagEntries int
	flagSize    int64
	entrySize   int64
	indexStart  int64
	dataBase    int64
	recordCount int
}

func isValidIPIPDAT(f *os.File, fileSize int64) bool {
	return validateIPIPDATLayout(f, fileSize, false)
}

func isValidIPIPDATX(f *os.File, fileSize int64) bool {
	return validateIPIPDATLayout(f, fileSize, true)
}

func validateIPIPDATLayout(f *os.File, fileSize int64, isDATX bool) bool {
	flagEntries := ipipDATFlagEntries
	flagSize := int64(ipipDATFlagSize)
	entrySize := int64(ipipDATEntrySize)
	if isDATX {
		flagEntries = ipipDATXFlagEntries
		flagSize = ipipDATXFlagSize
		entrySize = ipipDATXEntrySize
	}

	// Layout:
	// [0 : 4]                          BE uint32 offset (= 4 + flagSize + N*entrySize + flagSize)
	// [4 : 4 + flagSize]               flag table (flagEntries x 4B LE)
	// [4 + flagSize : offset-flagSize] N index entries (entrySize bytes each)
	// [offset - flagSize : EOF]        UTF-8 tab-separated string payload section
	indexStart := int64(4) + flagSize
	if fileSize <= indexStart+entrySize {
		return false
	}

	var hdr [4]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		return false
	}
	offset := int64(binary.BigEndian.Uint32(hdr[:]))
	dataBase := offset - flagSize
	if dataBase <= indexStart || dataBase >= fileSize {
		return false
	}
	indexBytes := dataBase - indexStart
	if indexBytes%entrySize != 0 {
		return false
	}
	recordCount := indexBytes / entrySize
	if recordCount <= 0 {
		return false
	}

	// Verify monotonic prefix table samples and valid endIP ordering.
	prev := uint32(0)
	step := 1
	if isDATX {
		step = 256
	}
	var fb [4]byte
	for i := 0; i < flagEntries; i += step {
		if _, err := f.ReadAt(fb[:], 4+int64(i)*4); err != nil {
			return false
		}
		v := binary.LittleEndian.Uint32(fb[:])
		if v < prev || int64(v) > recordCount {
			return false
		}
		prev = v
	}

	// Check last flag entry as well.
	if _, err := f.ReadAt(fb[:], 4+int64(flagEntries-1)*4); err != nil {
		return false
	}
	lastFlag := binary.LittleEndian.Uint32(fb[:])
	if lastFlag < prev || int64(lastFlag) > recordCount {
		return false
	}

	// Check first and last index entries have valid endIP ordering and data bounds.
	firstRec := make([]byte, entrySize)
	lastRec := make([]byte, entrySize)
	if _, err := f.ReadAt(firstRec, indexStart); err != nil {
		return false
	}
	if _, err := f.ReadAt(lastRec, indexStart+(recordCount-1)*entrySize); err != nil {
		return false
	}
	firstEndIP := binary.BigEndian.Uint32(firstRec[0:4])
	lastEndIP := binary.BigEndian.Uint32(lastRec[0:4])
	if firstEndIP > lastEndIP {
		return false
	}

	for _, rec := range [][]byte{firstRec, lastRec} {
		dataOff := int64(readUint24LE(rec[4:7]))
		var dataLen int64
		if isDATX {
			dataLen = int64(binary.BigEndian.Uint16(rec[7:9]))
		} else {
			dataLen = int64(rec[7])
		}
		if dataBase+dataOff+dataLen > fileSize {
			return false
		}
	}

	return true
}

func openIPIPDAT(path string, isDATX bool) (Reader, error) {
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

	if !validateIPIPDATLayout(f, fileSize, isDATX) {
		f.Close()
		kind := "IPIP .dat (17monipdb)"
		if isDATX {
			kind = "IPIP .datx"
		}
		return nil, fmt.Errorf("%w: invalid %s header/layout", ErrCorruptDatabase, kind)
	}

	flagEntries := ipipDATFlagEntries
	flagSize := int64(ipipDATFlagSize)
	entrySize := int64(ipipDATEntrySize)
	if isDATX {
		flagEntries = ipipDATXFlagEntries
		flagSize = ipipDATXFlagSize
		entrySize = ipipDATXEntrySize
	}

	var hdr [4]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		f.Close()
		return nil, err
	}
	offset := int64(binary.BigEndian.Uint32(hdr[:]))
	indexStart := int64(4) + flagSize
	dataBase := offset - flagSize
	recordCount := int((dataBase - indexStart) / entrySize)

	return &ipipDATReader{
		path:        path,
		file:        f,
		fileSize:    fileSize,
		isDATX:      isDATX,
		flagEntries: flagEntries,
		flagSize:    flagSize,
		entrySize:   entrySize,
		indexStart:  indexStart,
		dataBase:    dataBase,
		recordCount: recordCount,
	}, nil
}

func (r *ipipDATReader) Format() Format {
	if r.isDATX {
		return FormatIPIPDATX
	}
	return FormatIPIPDAT
}

func (r *ipipDATReader) Metadata() Metadata {
	dbName := "IPIP.net Legacy (.dat / 17monipdb)"
	if r.isDATX {
		dbName = "IPIP.net Legacy (.datx)"
	}
	return Metadata{
		Path:        r.path,
		Format:      r.Format(),
		Database:    dbName,
		IPv4:        true,
		IPv6:        false,
		RecordCount: r.recordCount,
		Fields:      []string{"country_name", "region_name", "city_name", "owner_domain", "isp_domain"},
	}
}

func (r *ipipDATReader) ResolveLang(requested string, explicit bool) (string, error) {
	return "", nil
}

func (r *ipipDATReader) Lookup(ip net.IP, opts QueryOptions) (*Record, error) {
	if ip == nil {
		return nil, ErrInvalidIPAddress
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, ErrUnsupportedIPv6
	}

	target := binary.BigEndian.Uint32(ip4)
	prefix := int(ip4[0])
	if r.isDATX {
		prefix = (int(ip4[0]) << 8) | int(ip4[1])
	}

	startIdx, err := r.readFlag(prefix)
	if err != nil {
		return nil, err
	}
	highIdx := r.recordCount - 1
	if prefix+1 < r.flagEntries {
		nextIdx, err := r.readFlag(prefix + 1)
		if err == nil && nextIdx >= startIdx && nextIdx < r.recordCount {
			// Include nextIdx in case a CIDR range spans across the prefix boundary.
			highIdx = nextIdx
		}
	}

	if startIdx >= r.recordCount {
		return nil, ErrNotFound
	}

	// Binary search for the smallest index entry with endIP >= target.
	l := startIdx
	h := highIdx
	foundIdx := -1
	var rec [ipipDATXEntrySize]byte
	recSlice := rec[:r.entrySize]

	for l <= h {
		m := (l + h) >> 1
		if err := r.readExact(r.indexStart+int64(m)*r.entrySize, recSlice); err != nil {
			return nil, err
		}
		endIP := binary.BigEndian.Uint32(recSlice[0:4])
		if endIP >= target {
			foundIdx = m
			h = m - 1
		} else {
			l = m + 1
		}
	}

	if foundIdx < 0 {
		return nil, ErrNotFound
	}

	if err := r.readExact(r.indexStart+int64(foundIdx)*r.entrySize, recSlice); err != nil {
		return nil, err
	}
	dataOff := int64(readUint24LE(recSlice[4:7]))
	var dataLen int64
	if r.isDATX {
		dataLen = int64(binary.BigEndian.Uint16(recSlice[7:9]))
	} else {
		dataLen = int64(recSlice[7])
	}

	buf := make([]byte, dataLen)
	if err := r.readExact(r.dataBase+dataOff, buf); err != nil {
		return nil, err
	}

	parts := strings.Split(string(buf), "\t")
	fields := make([]Field, 0, len(parts))
	for i, val := range parts {
		if !opts.ShowAll && val == "" {
			continue
		}
		name := fmt.Sprintf("field_%d", i+1)
		if i < len(ipipDATFieldNames) {
			name = ipipDATFieldNames[i]
		}
		fields = append(fields, Field{Name: name, Value: val})
	}
	return &Record{Fields: fields}, nil
}

func (r *ipipDATReader) readFlag(idx int) (int, error) {
	var fb [4]byte
	if err := r.readExact(4+int64(idx)*4, fb[:]); err != nil {
		return 0, err
	}
	return int(binary.LittleEndian.Uint32(fb[:])), nil
}

func (r *ipipDATReader) readExact(offset int64, buf []byte) error {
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

func (r *ipipDATReader) Close() error {
	if r.file != nil {
		err := r.file.Close()
		r.file = nil
		return err
	}
	return nil
}
