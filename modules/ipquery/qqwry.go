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

	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	qqwryHeaderSize    = 8
	qqwryIndexSize     = 7
	qqwryRedirectMode1 = 0x01
	qqwryRedirectMode2 = 0x02
	qqwryMaxStringLen  = 4096
)

type qqwryReader struct {
	path        string
	file        *os.File
	fileSize    int64
	firstIndex  uint32
	lastIndex   uint32
	recordCount int
	versionInfo string
}

func isValidQQWry(f *os.File, fileSize int64) bool {
	if fileSize < qqwryHeaderSize+qqwryIndexSize {
		return false
	}
	var hdr [qqwryHeaderSize]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		return false
	}
	first := binary.LittleEndian.Uint32(hdr[0:4])
	last := binary.LittleEndian.Uint32(hdr[4:8])
	if first < qqwryHeaderSize || last < first || int64(last)+qqwryIndexSize > fileSize {
		return false
	}
	if (last-first)%qqwryIndexSize != 0 {
		return false
	}

	var firstEntry, lastEntry [qqwryIndexSize]byte
	if _, err := f.ReadAt(firstEntry[:], int64(first)); err != nil {
		return false
	}
	if _, err := f.ReadAt(lastEntry[:], int64(last)); err != nil {
		return false
	}
	firstIP := binary.LittleEndian.Uint32(firstEntry[0:4])
	lastIP := binary.LittleEndian.Uint32(lastEntry[0:4])
	if firstIP > lastIP {
		return false
	}
	recOff0 := readUint24LE(firstEntry[4:7])
	recOffLast := readUint24LE(lastEntry[4:7])
	if recOff0 < qqwryHeaderSize || int64(recOff0)+4 > fileSize {
		return false
	}
	if recOffLast < qqwryHeaderSize || int64(recOffLast)+4 > fileSize {
		return false
	}
	return true
}

func openQQWry(path string) (Reader, error) {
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
	if !isValidQQWry(f, fileSize) {
		f.Close()
		return nil, fmt.Errorf("%w: invalid QQWry .dat header", ErrCorruptDatabase)
	}

	var hdr [qqwryHeaderSize]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		f.Close()
		return nil, err
	}
	first := binary.LittleEndian.Uint32(hdr[0:4])
	last := binary.LittleEndian.Uint32(hdr[4:8])
	count := int((last-first)/qqwryIndexSize) + 1

	r := &qqwryReader{
		path:        path,
		file:        f,
		fileSize:    fileSize,
		firstIndex:  first,
		lastIndex:   last,
		recordCount: count,
	}

	// QQWry convention: 255.255.255.0 stores the database version/date string.
	if country, area, err := r.lookupUint32(binary.BigEndian.Uint32(net.IPv4(255, 255, 255, 0).To4())); err == nil {
		ver := strings.TrimSpace(strings.TrimSpace(country) + " " + strings.TrimSpace(area))
		if ver != "" {
			r.versionInfo = ver
		}
	}

	return r, nil
}

func (r *qqwryReader) Format() Format {
	return FormatQQWry
}

func (r *qqwryReader) Metadata() Metadata {
	return Metadata{
		Path:        r.path,
		Format:      FormatQQWry,
		Database:    "QQWry (CZ88.NET)",
		Version:     r.versionInfo,
		IPv4:        true,
		IPv6:        false,
		RecordCount: r.recordCount,
		Fields:      []string{"country", "area"},
	}
}

func (r *qqwryReader) ResolveLang(requested string, explicit bool) (string, error) {
	return "", nil
}

func (r *qqwryReader) Lookup(ip net.IP, opts QueryOptions) (*Record, error) {
	if ip == nil {
		return nil, ErrInvalidIPAddress
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, ErrUnsupportedIPv6
	}

	country, area, err := r.lookupUint32(binary.BigEndian.Uint32(ip4))
	if err != nil {
		return nil, err
	}

	fields := make([]Field, 0, 2)
	if opts.ShowAll || country != "" {
		fields = append(fields, Field{Name: "country", Value: country})
	}
	if opts.ShowAll || area != "" {
		fields = append(fields, Field{Name: "area", Value: area})
	}
	return &Record{Fields: fields}, nil
}

func (r *qqwryReader) lookupUint32(target uint32) (string, string, error) {
	// Binary search for the largest index entry with startIP <= target.
	l := 0
	h := r.recordCount - 1
	best := -1
	var entry [qqwryIndexSize]byte

	for l <= h {
		m := (l + h) >> 1
		off := int64(r.firstIndex) + int64(m)*qqwryIndexSize
		if err := r.readExact(off, entry[:]); err != nil {
			return "", "", err
		}
		startIP := binary.LittleEndian.Uint32(entry[0:4])
		if startIP <= target {
			best = m
			l = m + 1
		} else {
			h = m - 1
		}
	}

	if best < 0 {
		return "", "", ErrNotFound
	}

	off := int64(r.firstIndex) + int64(best)*qqwryIndexSize
	if err := r.readExact(off, entry[:]); err != nil {
		return "", "", err
	}
	recOff := int64(readUint24LE(entry[4:7]))

	var endBuf [4]byte
	if err := r.readExact(recOff, endBuf[:]); err != nil {
		return "", "", err
	}
	endIP := binary.LittleEndian.Uint32(endBuf[:])
	if target > endIP {
		return "", "", ErrNotFound
	}

	return r.readRecord(recOff + 4)
}

func (r *qqwryReader) readRecord(offset int64) (string, string, error) {
	mode, err := r.readByte(offset)
	if err != nil {
		return "", "", err
	}

	var country, area string
	switch mode {
	case qqwryRedirectMode1:
		countryOff, err := r.readOffset3(offset + 1)
		if err != nil {
			return "", "", err
		}
		mode2, err := r.readByte(countryOff)
		if err != nil {
			return "", "", err
		}
		if mode2 == qqwryRedirectMode2 {
			cOff, err := r.readOffset3(countryOff + 1)
			if err != nil {
				return "", "", err
			}
			country, _, err = r.readGBKString(cOff)
			if err != nil {
				return "", "", err
			}
			area, err = r.readArea(countryOff + 4)
			if err != nil {
				return "", "", err
			}
		} else {
			var n int64
			country, n, err = r.readGBKString(countryOff)
			if err != nil {
				return "", "", err
			}
			area, err = r.readArea(countryOff + n)
			if err != nil {
				return "", "", err
			}
		}

	case qqwryRedirectMode2:
		cOff, err := r.readOffset3(offset + 1)
		if err != nil {
			return "", "", err
		}
		country, _, err = r.readGBKString(cOff)
		if err != nil {
			return "", "", err
		}
		area, err = r.readArea(offset + 4)
		if err != nil {
			return "", "", err
		}

	default:
		var n int64
		country, n, err = r.readGBKString(offset)
		if err != nil {
			return "", "", err
		}
		area, err = r.readArea(offset + n)
		if err != nil {
			return "", "", err
		}
	}

	return strings.TrimSpace(country), strings.TrimSpace(area), nil
}

func (r *qqwryReader) readArea(offset int64) (string, error) {
	if offset >= r.fileSize {
		return "", nil
	}
	mode, err := r.readByte(offset)
	if err != nil {
		return "", err
	}
	if mode == qqwryRedirectMode1 || mode == qqwryRedirectMode2 {
		areaOff, err := r.readOffset3(offset + 1)
		if err != nil {
			return "", err
		}
		if areaOff == 0 {
			return "", nil
		}
		s, _, err := r.readGBKString(areaOff)
		return s, err
	}
	s, _, err := r.readGBKString(offset)
	return s, err
}

func (r *qqwryReader) readGBKString(offset int64) (string, int64, error) {
	if offset < 0 || offset >= r.fileSize {
		return "", 0, fmt.Errorf("%w: QQWry string offset %d out of bounds", ErrCorruptDatabase, offset)
	}

	var raw []byte
	var chunk [64]byte
	cur := offset
	for len(raw) < qqwryMaxStringLen && cur < r.fileSize {
		toRead := int64(len(chunk))
		if cur+toRead > r.fileSize {
			toRead = r.fileSize - cur
		}
		n, err := r.file.ReadAt(chunk[:toRead], cur)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", 0, err
		}
		if n == 0 {
			break
		}
		if idx := bytes.IndexByte(chunk[:n], 0); idx >= 0 {
			raw = append(raw, chunk[:idx]...)
			decoded, decErr := decodeGB18030(raw)
			if decErr != nil {
				return string(raw), int64(len(raw)) + 1, nil
			}
			return decoded, int64(len(raw)) + 1, nil
		}
		raw = append(raw, chunk[:n]...)
		cur += int64(n)
	}

	decoded, err := decodeGB18030(raw)
	if err != nil {
		return string(raw), int64(len(raw)), nil
	}
	return decoded, int64(len(raw)), nil
}

func decodeGB18030(b []byte) (string, error) {
	if len(b) == 0 {
		return "", nil
	}
	out, err := simplifiedchinese.GB18030.NewDecoder().Bytes(b)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (r *qqwryReader) readOffset3(offset int64) (int64, error) {
	var b [3]byte
	if err := r.readExact(offset, b[:]); err != nil {
		return 0, err
	}
	return int64(readUint24LE(b[:])), nil
}

func (r *qqwryReader) readByte(offset int64) (byte, error) {
	var b [1]byte
	if err := r.readExact(offset, b[:]); err != nil {
		return 0, err
	}
	return b[0], nil
}

func (r *qqwryReader) readExact(offset int64, buf []byte) error {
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

func (r *qqwryReader) Close() error {
	if r.file != nil {
		err := r.file.Close()
		r.file = nil
		return err
	}
	return nil
}

func readUint24LE(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16
}
