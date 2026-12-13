package ipipmod

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"time"
	"unsafe"
)

const IPv4 = 0x01
const IPv6 = 0x02

var (
	ErrFileSize = errors.New("IP Database file size error.")
	ErrMetaData = errors.New("IP Database metadata error.")
	ErrReadFull = errors.New("IP Database ReadFull error.")

	ErrDatabaseError = errors.New("database error")

	ErrIPFormat = errors.New("Query IP Format error.")

	ErrNoSupportLanguage = errors.New("language not support")
	ErrNoSupportIPv4     = errors.New("IPv4 not support")
	ErrNoSupportIPv6     = errors.New("IPv6 not support")

	ErrDataNotExists = errors.New("data is not exists")
)

type MetaData struct {
	Build     int64          `json:"build"`
	IPVersion uint16         `json:"ip_version"`
	Languages map[string]int `json:"languages"`
	NodeCount int            `json:"node_count"`
	TotalSize int            `json:"total_size"`
	Fields    []string       `json:"fields"`
}

type reader struct {
	fileSize   int
	nodeCount  int
	v4offset   int
	dataOffset int64

	meta MetaData
	data []byte
	file *os.File

	refType map[string]string
}

func newReader(name string, obj interface{}) (*reader, error) {
	var err error
	var fileInfo os.FileInfo
	fileInfo, err = os.Stat(name)
	if err != nil {
		return nil, err
	}
	fileSize := int(fileInfo.Size())
	if fileSize < 4 {
		return nil, ErrFileSize
	}
	body, err := os.ReadFile(name)
	if err != nil {
		return nil, ErrReadFull
	}

	return initBytes(body, fileSize, obj)
}

func newFileReader(name string, obj interface{}) (*reader, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}

	fileInfo, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	fileSize := int(fileInfo.Size())
	if fileSize < 4 {
		f.Close()
		return nil, ErrFileSize
	}

	var lenBuf [4]byte
	if _, err := io.ReadFull(f, lenBuf[:]); err != nil {
		f.Close()
		return nil, ErrReadFull
	}
	metaLength := int(binary.BigEndian.Uint32(lenBuf[:]))
	if fileSize < (4 + metaLength) {
		f.Close()
		return nil, ErrFileSize
	}

	metaBuf := make([]byte, metaLength)
	if _, err := io.ReadFull(f, metaBuf); err != nil {
		f.Close()
		return nil, ErrReadFull
	}

	var meta MetaData
	if err := json.Unmarshal(metaBuf, &meta); err != nil {
		f.Close()
		return nil, err
	}
	if len(meta.Languages) == 0 || len(meta.Fields) == 0 {
		f.Close()
		return nil, ErrMetaData
	}
	if fileSize != (4 + metaLength + meta.TotalSize) {
		f.Close()
		return nil, ErrFileSize
	}

	db := &reader{
		fileSize:   fileSize,
		nodeCount:  meta.NodeCount,
		dataOffset: int64(4 + metaLength),
		meta:       meta,
		file:       f,
		refType:    buildRefType(obj),
	}

	if err := db.initV4Offset(); err != nil {
		f.Close()
		return nil, err
	}

	return db, nil
}

func (db *reader) Close() error {
	if db.file != nil {
		err := db.file.Close()
		db.file = nil
		return err
	}
	return nil
}

func buildRefType(obj interface{}) map[string]string {
	if obj == nil {
		return nil
	}
	t := reflect.TypeOf(obj).Elem()
	dm := make(map[string]string, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		k := t.Field(i).Tag.Get("json")
		dm[k] = t.Field(i).Name
	}
	return dm
}

func newReaderFromBytes(body []byte, obj interface{}) (*reader, error) {
	if len(body) < 4 {
		return nil, ErrFileSize
	}
	return initBytes(body, len(body), obj)
}

func initBytes(body []byte, fileSize int, obj interface{}) (*reader, error) {
	var meta MetaData
	metaLength := int(binary.BigEndian.Uint32(body[0:4]))
	if fileSize < (4 + metaLength) {
		return nil, ErrFileSize
	}
	if err := json.Unmarshal(body[4:4+metaLength], &meta); err != nil {
		return nil, err
	}
	if len(meta.Languages) == 0 || len(meta.Fields) == 0 {
		return nil, ErrMetaData
	}
	if fileSize != (4 + metaLength + meta.TotalSize) {
		return nil, ErrFileSize
	}

	db := &reader{
		fileSize:  fileSize,
		nodeCount: meta.NodeCount,

		meta:    meta,
		refType: buildRefType(obj),

		data: body[4+metaLength:],
	}

	if err := db.initV4Offset(); err != nil {
		return nil, err
	}

	return db, nil
}

func (db *reader) initV4Offset() error {
	if db.v4offset != 0 {
		return nil
	}
	node := 0
	for i := 0; i < 96 && node < db.nodeCount; i++ {
		var err error
		if i >= 80 {
			node, err = db.readNode(node, 1)
		} else {
			node, err = db.readNode(node, 0)
		}
		if err != nil {
			return err
		}
	}
	db.v4offset = node
	return nil
}

func (db *reader) Find(addr, language string) ([]string, error) {
	return db.find1(addr, language)
}

func (db *reader) FindMap(addr, language string) (map[string]string, error) {

	data, err := db.find1(addr, language)
	if err != nil {
		return nil, err
	}
	info := make(map[string]string, len(db.meta.Fields))
	for k, v := range data {
		info[db.meta.Fields[k]] = v
	}

	return info, nil
}

func (db *reader) find0(addr string) ([]byte, error) {

	var err error
	var node int
	ipv := net.ParseIP(addr)
	if ip := ipv.To4(); ip != nil {
		if !db.IsIPv4Support() {
			return nil, ErrNoSupportIPv4
		}

		node, err = db.search(ip, 32)
	} else if ip := ipv.To16(); ip != nil {
		if !db.IsIPv6Support() {
			return nil, ErrNoSupportIPv6
		}

		node, err = db.search(ip, 128)
	} else {
		return nil, ErrIPFormat
	}

	if err != nil || node < 0 {
		return nil, err
	}

	body, err := db.resolve(node)
	if err != nil {
		return nil, err
	}

	return body, nil
}

func (db *reader) find1(addr, language string) ([]string, error) {

	off, ok := db.meta.Languages[language]
	if !ok {
		return nil, ErrNoSupportLanguage
	}

	body, err := db.find0(addr)
	if err != nil {
		return nil, err
	}

	str := (*string)(unsafe.Pointer(&body))
	tmp := strings.Split(*str, "\t")

	if (off + len(db.meta.Fields)) > len(tmp) {
		return nil, ErrDatabaseError
	}

	return tmp[off : off+len(db.meta.Fields)], nil
}

func (db *reader) search(ip net.IP, bitCount int) (int, error) {

	var node int

	if bitCount == 32 {
		node = db.v4offset
	} else {
		node = 0
	}

	for i := 0; i < bitCount; i++ {
		if node >= db.nodeCount {
			break
		}

		var err error
		node, err = db.readNode(node, ((0xFF&int(ip[i>>3]))>>uint(7-(i%8)))&1)
		if err != nil {
			return -1, err
		}
	}

	if node > db.nodeCount {
		return node, nil
	}

	return -1, ErrDataNotExists
}

func (db *reader) readNode(node, index int) (int, error) {
	off := node*8 + index*4
	if off < 0 || off+4 > db.meta.TotalSize {
		return 0, ErrDatabaseError
	}
	if db.file != nil {
		var buf [4]byte
		if _, err := db.file.ReadAt(buf[:], db.dataOffset+int64(off)); err != nil {
			return 0, err
		}
		return int(binary.BigEndian.Uint32(buf[:])), nil
	}
	return int(binary.BigEndian.Uint32(db.data[off : off+4])), nil
}

func (db *reader) resolve(node int) ([]byte, error) {
	resolved := node - db.nodeCount + db.nodeCount*8
	if resolved < 0 || resolved+2 > db.meta.TotalSize {
		return nil, ErrDatabaseError
	}

	if db.file != nil {
		var lenBuf [2]byte
		if _, err := db.file.ReadAt(lenBuf[:], db.dataOffset+int64(resolved)); err != nil {
			return nil, err
		}
		size := int(binary.BigEndian.Uint16(lenBuf[:]))
		if (resolved + 2 + size) > db.meta.TotalSize {
			return nil, ErrDatabaseError
		}
		buf := make([]byte, size)
		if _, err := db.file.ReadAt(buf, db.dataOffset+int64(resolved+2)); err != nil {
			return nil, err
		}
		return buf, nil
	}

	size := int(binary.BigEndian.Uint16(db.data[resolved : resolved+2]))
	if (resolved + 2 + size) > len(db.data) {
		return nil, ErrDatabaseError
	}
	bytes := db.data[resolved+2 : resolved+2+size]

	return bytes, nil
}

func (db *reader) IsIPv4Support() bool {
	return (int(db.meta.IPVersion) & IPv4) == IPv4
}

func (db *reader) IsIPv6Support() bool {
	return (int(db.meta.IPVersion) & IPv6) == IPv6
}

func (db *reader) Build() time.Time {
	return time.Unix(db.meta.Build, 0).In(time.UTC)
}

func (db *reader) Languages() []string {
	ls := make([]string, 0, len(db.meta.Languages))
	for k := range db.meta.Languages {
		ls = append(ls, k)
	}
	return ls
}
