package ipquery

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// --- MMDB Test Builder ---

type mmdbTestNode struct {
	left  uint32
	right uint32
}

type mmdbTestBuilder struct {
	recordSize uint16
	ipVersion  uint16
	nodes      []mmdbTestNode
	dataBuf    bytes.Buffer
}

func newMMDBTestBuilder(recordSize, ipVersion uint16) *mmdbTestBuilder {
	return &mmdbTestBuilder{
		recordSize: recordSize,
		ipVersion:  ipVersion,
		nodes:      []mmdbTestNode{{}}, // root node 0
	}
}

func (b *mmdbTestBuilder) insertCIDR(cidr string, dataOffset uint32) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	var ipBytes []byte
	ones, bits := ipNet.Mask.Size()
	if b.ipVersion == 6 {
		if bits == 32 {
			// IPv4 in IPv6 MMDB lives under ::/96 (96 zero bits + 32 IPv4 bits).
			ipBytes = make([]byte, 16)
			copy(ipBytes[12:], ipNet.IP.To4())
			ones += 96
		} else {
			ipBytes = ipNet.IP.To16()
		}
	} else {
		ipBytes = ipNet.IP.To4()
	}

	// Mark unresolved placeholder pointers with high bit 0x80000000 | dataOffset;
	// finalize() resolves them to nodeCount + 16 + dataOffset.
	const dataTag = uint32(0x80000000)
	node := uint32(0)
	for i := 0; i < ones; i++ {
		bit := (ipBytes[i>>3] >> uint(7-(i&7))) & 1
		if i == ones-1 {
			if bit == 0 {
				b.nodes[node].left = dataTag | dataOffset
			} else {
				b.nodes[node].right = dataTag | dataOffset
			}
			return
		}
		var next uint32
		if bit == 0 {
			next = b.nodes[node].left
		} else {
			next = b.nodes[node].right
		}
		if next == 0 || (next&dataTag) != 0 {
			newIdx := uint32(len(b.nodes))
			b.nodes = append(b.nodes, mmdbTestNode{})
			if bit == 0 {
				b.nodes[node].left = newIdx
			} else {
				b.nodes[node].right = newIdx
			}
			node = newIdx
		} else {
			node = next
		}
	}
}

func (b *mmdbTestBuilder) encodeVal(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case mmdbPtr:
		// Pointer size 0 (11-bit offset < 2048)
		ctrl := byte(mmdbTypePointer<<5) | byte((x.offset>>8)&0x07)
		buf.WriteByte(ctrl)
		buf.WriteByte(byte(x.offset & 0xFF))
	case string:
		writeMMDBHeader(buf, mmdbTypeUTF8String, len(x))
		buf.WriteString(x)
	case []byte:
		writeMMDBHeader(buf, mmdbTypeBytes, len(x))
		buf.Write(x)
	case bool:
		bVal := 0
		if x {
			bVal = 1
		}
		writeMMDBHeader(buf, mmdbTypeBoolean, bVal)
	case uint16:
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], x)
		trimmed := trimLeadingZeroBytes(tmp[:])
		writeMMDBHeader(buf, mmdbTypeUint16, len(trimmed))
		buf.Write(trimmed)
	case uint32:
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], x)
		trimmed := trimLeadingZeroBytes(tmp[:])
		writeMMDBHeader(buf, mmdbTypeUint32, len(trimmed))
		buf.Write(trimmed)
	case uint64:
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], x)
		trimmed := trimLeadingZeroBytes(tmp[:])
		writeMMDBHeader(buf, mmdbTypeUint64, len(trimmed))
		buf.Write(trimmed)
	case int32:
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], uint32(x))
		writeMMDBHeader(buf, mmdbTypeInt32, 4)
		buf.Write(tmp[:])
	case float64:
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], math.Float64bits(x))
		writeMMDBHeader(buf, mmdbTypeDouble, 8)
		buf.Write(tmp[:])
	case float32:
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], math.Float32bits(x))
		writeMMDBHeader(buf, mmdbTypeFloat, 4)
		buf.Write(tmp[:])
	case []any:
		writeMMDBHeader(buf, mmdbTypeArray, len(x))
		for _, elem := range x {
			b.encodeVal(buf, elem)
		}
	case map[string]any:
		writeMMDBHeader(buf, mmdbTypeMap, len(x))
		for k, val := range x {
			b.encodeVal(buf, k)
			b.encodeVal(buf, val)
		}
	default:
		panic("unsupported test type")
	}
}

type mmdbPtr struct {
	offset uint32
}

func writeMMDBHeader(buf *bytes.Buffer, typ int, size int) {
	var sizeBits byte
	var extra []byte
	switch {
	case size < 29:
		sizeBits = byte(size)
	case size < 285:
		sizeBits = 29
		extra = []byte{byte(size - 29)}
	default:
		sizeBits = 30
		var tmp [2]byte
		binary.BigEndian.PutUint16(tmp[:], uint16(size-285))
		extra = tmp[:]
	}

	if typ <= 7 {
		buf.WriteByte(byte(typ<<5) | sizeBits)
	} else {
		buf.WriteByte(sizeBits)
		buf.WriteByte(byte(typ - 7))
	}
	if len(extra) > 0 {
		buf.Write(extra)
	}
}

func trimLeadingZeroBytes(b []byte) []byte {
	i := 0
	for i < len(b) && b[i] == 0 {
		i++
	}
	return b[i:]
}

func (b *mmdbTestBuilder) addData(v any) uint32 {
	off := uint32(b.dataBuf.Len())
	b.encodeVal(&b.dataBuf, v)
	return off
}

func (b *mmdbTestBuilder) build(dbType string, langs []string) []byte {
	const dataTag = uint32(0x80000000)
	nodeCount := uint32(len(b.nodes))

	resolve := func(v uint32) uint32 {
		if v == 0 {
			return nodeCount // not found
		}
		if (v & dataTag) != 0 {
			return nodeCount + 16 + (v &^ dataTag)
		}
		return v
	}

	var out bytes.Buffer
	for _, n := range b.nodes {
		l := resolve(n.left)
		r := resolve(n.right)
		switch b.recordSize {
		case 24:
			out.Write([]byte{
				byte(l >> 16), byte(l >> 8), byte(l),
				byte(r >> 16), byte(r >> 8), byte(r),
			})
		case 28:
			mid := byte(((l >> 24) & 0x0F) << 4) | byte((r>>24)&0x0F)
			out.Write([]byte{
				byte(l >> 16), byte(l >> 8), byte(l),
				mid,
				byte(r >> 16), byte(r >> 8), byte(r),
			})
		case 32:
			var tmp [8]byte
			binary.BigEndian.PutUint32(tmp[0:4], l)
			binary.BigEndian.PutUint32(tmp[4:8], r)
			out.Write(tmp[:])
		}
	}

	// 16-byte null separator
	out.Write(make([]byte, 16))
	// Data section
	out.Write(b.dataBuf.Bytes())
	// Metadata marker
	out.Write(mmdbMetadataMarker)

	langsAny := make([]any, len(langs))
	for i, l := range langs {
		langsAny[i] = l
	}
	meta := map[string]any{
		"binary_format_major_version": uint16(2),
		"binary_format_minor_version": uint16(0),
		"build_epoch":                 uint64(1700000000),
		"database_type":               dbType,
		"description": map[string]any{
			"en": "Test MMDB Database",
		},
		"ip_version":  b.ipVersion,
		"languages":   langsAny,
		"node_count":  nodeCount,
		"record_size": b.recordSize,
	}
	b.encodeVal(&out, meta)
	return out.Bytes()
}

func TestMMDBAllRecordSizesAndDualStack(t *testing.T) {
	for _, recSize := range []uint16{24, 28, 32} {
		t.Run("dualstack_"+string(rune('0'+recSize/10))+string(rune('0'+recSize%10)), func(t *testing.T) {
			b := newMMDBTestBuilder(recSize, 6)
			sharedCity := b.addData(map[string]any{
				"names": map[string]any{
					"en":    "Mountain View",
					"zh-CN": "山景城",
				},
			})
			googleOff := b.addData(map[string]any{
				"country": map[string]any{
					"iso_code": "US",
					"names": map[string]any{
						"en":    "United States",
						"zh-CN": "美国",
					},
				},
				"city": mmdbPtr{offset: sharedCity},
				"location": map[string]any{
					"latitude":        float64(37.386),
					"longitude":       float64(-122.0838),
					"accuracy_radius": uint16(1000),
				},
				"traits": map[string]any{
					"autonomous_system_number": uint32(15169),
					"is_anycast":               true,
					"offset_signed":            int32(-8),
				},
				"subdivisions": []any{
					map[string]any{
						"iso_code": "CA",
						"names": map[string]any{
							"en":    "California",
							"zh-CN": "加利福尼亚州",
						},
					},
				},
			})
			b.insertCIDR("8.8.8.0/24", googleOff)
			b.insertCIDR("2001:4860:4860::/48", googleOff)

			path := filepath.Join(t.TempDir(), "test.mmdb")
			if err := os.WriteFile(path, b.build("GeoLite2-City", []string{"en", "zh-CN"}), 0o644); err != nil {
				t.Fatalf("write mmdb: %v", err)
			}

			db, err := Open(path, FormatAuto)
			if err != nil {
				t.Fatalf("Open mmdb failed: %v", err)
			}
			defer db.Close()

			if db.Format() != FormatMMDB {
				t.Fatalf("expected FormatMMDB, got %s", db.Format())
			}
			meta := db.Metadata()
			if !meta.IPv4 || !meta.IPv6 || meta.RecordSize != int(recSize) || meta.Database != "GeoLite2-City" {
				t.Fatalf("unexpected metadata: %+v", meta)
			}

			// Language mapping: CN -> zh-CN
			lang, err := db.ResolveLang("CN", false)
			if err != nil || lang != "zh-CN" {
				t.Fatalf("expected zh-CN, got %q (err=%v)", lang, err)
			}
			if _, err := db.ResolveLang("fr", true); err == nil {
				t.Fatalf("expected error for unsupported explicit language")
			}

			// Query IPv4 and IPv6
			for _, ipStr := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
				rec, err := db.Lookup(net.ParseIP(ipStr), QueryOptions{Lang: "zh-CN"})
				if err != nil {
					t.Fatalf("Lookup(%s) failed: %v", ipStr, err)
				}
				if rec.Structured == nil {
					t.Fatalf("expected structured map for MMDB")
				}
				fieldMap := fieldsToMap(rec.Fields)
				if fieldMap["country.iso_code"] != "US" {
					t.Fatalf("expected US, got %v", fieldMap)
				}
				if fieldMap["country.names.zh-CN"] != "美国" {
					t.Fatalf("expected 美国, got %v", fieldMap)
				}
				if fieldMap["city.names.zh-CN"] != "山景城" {
					t.Fatalf("expected 山景城 via pointer, got %v", fieldMap)
				}
				if fieldMap["traits.is_anycast"] != "true" || fieldMap["traits.offset_signed"] != "-8" {
					t.Fatalf("unexpected traits: %v", fieldMap)
				}
				if fieldMap["subdivisions[0].names.zh-CN"] != "加利福尼亚州" {
					t.Fatalf("unexpected subdivision: %v", fieldMap)
				}
				// Without -all, en should be filtered out from localized names
				if _, exists := fieldMap["country.names.en"]; exists {
					t.Fatalf("expected country.names.en to be omitted when ShowAll=false")
				}

				// With -all, both languages appear
				recAll, err := db.Lookup(net.ParseIP(ipStr), QueryOptions{Lang: "zh-CN", ShowAll: true})
				if err != nil {
					t.Fatalf("Lookup ShowAll failed: %v", err)
				}
				allMap := fieldsToMap(recAll.Fields)
				if allMap["country.names.en"] != "United States" || allMap["country.names.zh-CN"] != "美国" {
					t.Fatalf("expected all languages with ShowAll=true, got %v", allMap)
				}
			}

			// Missing IP -> ErrNotFound
			if _, err := db.Lookup(net.ParseIP("1.1.1.1"), QueryOptions{}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected ErrNotFound, got %v", err)
			}
		})
	}
}

func TestMMDBIPv4OnlyRejectsIPv6(t *testing.T) {
	b := newMMDBTestBuilder(24, 4)
	off := b.addData(map[string]any{"asn": uint32(13335)})
	b.insertCIDR("1.1.1.0/24", off)

	path := filepath.Join(t.TempDir(), "v4.mmdb")
	if err := os.WriteFile(path, b.build("GeoLite2-ASN", nil), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path, FormatAuto)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Lookup(net.ParseIP("1.1.1.1"), QueryOptions{}); err != nil {
		t.Fatalf("expected IPv4 hit, got %v", err)
	}
	if _, err := db.Lookup(net.ParseIP("2606:4700:4700::1111"), QueryOptions{}); !errors.Is(err, ErrUnsupportedIPv6) {
		t.Fatalf("expected ErrUnsupportedIPv6, got %v", err)
	}
}

// --- XDB Test Builder ---

type xdbSegment struct {
	startIP net.IP
	endIP   net.IP
	region  string
}

func buildTestXDB(version, ipVersion uint16, segs []xdbSegment) []byte {
	hdr := make([]byte, xdbHeaderSize)
	vec := make([]byte, xdbVectorIndexSize)

	var dataBuf bytes.Buffer
	dataBase := uint32(xdbHeaderSize + xdbVectorIndexSize)
	type encodedSeg struct {
		startIP net.IP
		endIP   net.IP
		dataPtr uint32
		dataLen uint16
	}
	encoded := make([]encodedSeg, 0, len(segs))
	for _, s := range segs {
		ptr := dataBase + uint32(dataBuf.Len())
		dataBuf.WriteString(s.region)
		encoded = append(encoded, encodedSeg{
			startIP: s.startIP,
			endIP:   s.endIP,
			dataPtr: ptr,
			dataLen: uint16(len(s.region)),
		})
	}

	startIndexPtr := dataBase + uint32(dataBuf.Len())
	segSize := uint32(xdbIPv4SegmentSize)
	if ipVersion == 6 {
		segSize = xdbIPv6SegmentSize
	}

	var idxBuf bytes.Buffer
	for i, s := range encoded {
		curPtr := startIndexPtr + uint32(i)*segSize
		var ipBytes []byte
		if ipVersion == 4 {
			sip := s.startIP.To4()
			eip := s.endIP.To4()
			ipBytes = sip
			var raw [xdbIPv4SegmentSize]byte
			binary.LittleEndian.PutUint32(raw[0:4], binary.BigEndian.Uint32(sip))
			binary.LittleEndian.PutUint32(raw[4:8], binary.BigEndian.Uint32(eip))
			binary.LittleEndian.PutUint16(raw[8:10], s.dataLen)
			binary.LittleEndian.PutUint32(raw[10:14], s.dataPtr)
			idxBuf.Write(raw[:])
		} else {
			sip := s.startIP.To16()
			eip := s.endIP.To16()
			ipBytes = sip
			var raw [xdbIPv6SegmentSize]byte
			copy(raw[0:16], sip)
			copy(raw[16:32], eip)
			binary.LittleEndian.PutUint16(raw[32:34], s.dataLen)
			binary.LittleEndian.PutUint32(raw[34:38], s.dataPtr)
			idxBuf.Write(raw[:])
		}

		// Populate vector index slot for (ip[0], ip[1])
		vOff := (int(ipBytes[0])*256 + int(ipBytes[1])) * 8
		if binary.LittleEndian.Uint32(vec[vOff:vOff+4]) == 0 {
			binary.LittleEndian.PutUint32(vec[vOff:vOff+4], curPtr)
		}
		binary.LittleEndian.PutUint32(vec[vOff+4:vOff+8], curPtr)
	}

	endIndexPtr := startIndexPtr + uint32(len(encoded)-1)*segSize
	binary.LittleEndian.PutUint16(hdr[0:2], version)
	binary.LittleEndian.PutUint16(hdr[2:4], xdbPolicyVectorIndex)
	binary.LittleEndian.PutUint32(hdr[4:8], 1700000000)
	binary.LittleEndian.PutUint32(hdr[8:12], startIndexPtr)
	binary.LittleEndian.PutUint32(hdr[12:16], endIndexPtr)
	if version >= 3 {
		binary.LittleEndian.PutUint16(hdr[16:18], ipVersion)
		binary.LittleEndian.PutUint16(hdr[18:20], 4)
	}

	var out bytes.Buffer
	out.Write(hdr)
	out.Write(vec)
	out.Write(dataBuf.Bytes())
	out.Write(idxBuf.Bytes())
	return out.Bytes()
}

func TestXDBv2AndV3(t *testing.T) {
	t.Run("xdb v2 IPv4", func(t *testing.T) {
		raw := buildTestXDB(2, 4, []xdbSegment{
			{net.ParseIP("8.8.8.0"), net.ParseIP("8.8.8.255"), "美国|0|0|0|谷歌"},
			{net.ParseIP("114.114.114.0"), net.ParseIP("114.114.114.255"), "中国|0|江苏省|南京市|信风"},
		})
		path := filepath.Join(t.TempDir(), "ip2region_v2.xdb")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		db, err := Open(path, FormatAuto)
		if err != nil {
			t.Fatalf("Open xdb v2 failed: %v", err)
		}
		defer db.Close()

		meta := db.Metadata()
		if meta.Format != FormatXDB || !meta.IPv4 || meta.IPv6 || meta.RecordCount != 2 {
			t.Fatalf("unexpected xdb metadata: %+v", meta)
		}

		rec, err := db.Lookup(net.ParseIP("114.114.114.114"), QueryOptions{})
		if err != nil {
			t.Fatalf("lookup failed: %v", err)
		}
		fm := fieldsToMap(rec.Fields)
		if fm["country"] != "中国" || fm["province"] != "江苏省" || fm["city"] != "南京市" || fm["isp"] != "信风" {
			t.Fatalf("unexpected fields: %v", fm)
		}
		if _, ok := fm["region"]; ok {
			t.Fatalf("expected placeholder '0' region omitted when ShowAll=false")
		}
		if fm["raw"] != "中国|0|江苏省|南京市|信风" {
			t.Fatalf("unexpected raw: %v", fm["raw"])
		}

		if _, err := db.Lookup(net.ParseIP("2001:4860:4860::8888"), QueryOptions{}); !errors.Is(err, ErrUnsupportedIPv6) {
			t.Fatalf("expected ErrUnsupportedIPv6, got %v", err)
		}
	})

	t.Run("xdb v3 IPv4 5-field with ISO code", func(t *testing.T) {
		raw := buildTestXDB(3, 4, []xdbSegment{
			{net.ParseIP("114.114.114.0"), net.ParseIP("114.114.114.255"), "中国|江苏|南京|电信|CN"},
		})
		path := filepath.Join(t.TempDir(), "ip2region_v3_v4.xdb")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		db, err := Open(path, FormatAuto)
		if err != nil {
			t.Fatalf("Open xdb v3 v4 failed: %v", err)
		}
		defer db.Close()

		rec, err := db.Lookup(net.ParseIP("114.114.114.114"), QueryOptions{})
		if err != nil {
			t.Fatal(err)
		}
		fm := fieldsToMap(rec.Fields)
		if fm["country"] != "中国" || fm["province"] != "江苏" || fm["city"] != "南京" || fm["isp"] != "电信" || fm["country_code"] != "CN" {
			t.Fatalf("unexpected v3 fields: %v", fm)
		}
	})

	t.Run("xdb v3 IPv6", func(t *testing.T) {
		raw := buildTestXDB(3, 6, []xdbSegment{
			{net.ParseIP("2001:4860:4860::"), net.ParseIP("2001:4860:4860::ffff"), "美国|加利福尼亚|山景城|谷歌|US"},
			{net.ParseIP("2400:3200::"), net.ParseIP("2400:3200::ffff"), "中国|浙江|杭州|阿里云|CN"},
		})
		// Test extensionless auto-detection as well
		path := filepath.Join(t.TempDir(), "ip2region_v6_noext")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		db, err := Open(path, FormatAuto)
		if err != nil {
			t.Fatalf("Open xdb v3 v6 failed: %v", err)
		}
		defer db.Close()

		meta := db.Metadata()
		if meta.IPv4 || !meta.IPv6 || meta.RecordCount != 2 {
			t.Fatalf("unexpected v6 xdb metadata: %+v", meta)
		}

		rec, err := db.Lookup(net.ParseIP("2001:4860:4860::8888"), QueryOptions{})
		if err != nil {
			t.Fatalf("lookup v6 failed: %v", err)
		}
		fm := fieldsToMap(rec.Fields)
		if fm["country"] != "美国" || fm["isp"] != "谷歌" || fm["country_code"] != "US" {
			t.Fatalf("unexpected v6 fields: %v", fm)
		}

		if _, err := db.Lookup(net.ParseIP("8.8.8.8"), QueryOptions{}); !errors.Is(err, ErrUnsupportedIPv4) {
			t.Fatalf("expected ErrUnsupportedIPv4, got %v", err)
		}
	})
}

// --- QQWry Test Builder ---

func encodeGBK(s string) []byte {
	out, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(s))
	if err != nil {
		panic(err)
	}
	return out
}

func writeUint24LE(buf *bytes.Buffer, v uint32) {
	buf.Write([]byte{byte(v), byte(v >> 8), byte(v >> 16)})
}

func buildTestQQWry() []byte {
	var buf bytes.Buffer
	// Reserve 8-byte header
	buf.Write(make([]byte, 8))

	// Shared strings for redirect modes
	sharedCountryOff := uint32(buf.Len())
	buf.Write(encodeGBK("中国广东省深圳市"))
	buf.WriteByte(0)

	sharedAreaOff := uint32(buf.Len())
	buf.Write(encodeGBK("电信"))
	buf.WriteByte(0)

	// Shared mode1 target with mode2 country + direct area
	mode1TargetOff := uint32(buf.Len())
	buf.WriteByte(qqwryRedirectMode2)
	writeUint24LE(&buf, sharedCountryOff)
	buf.Write(encodeGBK("联通"))
	buf.WriteByte(0)

	type idxItem struct {
		startIP uint32
		recOff  uint32
	}
	var items []idxItem

	writeEndIP := func(ip string) uint32 {
		off := uint32(buf.Len())
		var tmp [4]byte
		binary.LittleEndian.PutUint32(tmp[:], binary.BigEndian.Uint32(net.ParseIP(ip).To4()))
		buf.Write(tmp[:])
		return off
	}

	// Record 1: Direct strings (1.1.1.0 - 1.1.1.255)
	rec1 := writeEndIP("1.1.1.255")
	buf.Write(encodeGBK("澳大利亚"))
	buf.WriteByte(0)
	buf.Write(encodeGBK("Cloudflare DNS"))
	buf.WriteByte(0)
	items = append(items, idxItem{binary.BigEndian.Uint32(net.ParseIP("1.1.1.0").To4()), rec1})

	// Record 2: Mode 0x02 country + Mode 0x02 area (8.8.8.0 - 8.8.8.255)
	rec2 := writeEndIP("8.8.8.255")
	buf.WriteByte(qqwryRedirectMode2)
	writeUint24LE(&buf, sharedCountryOff)
	buf.WriteByte(qqwryRedirectMode2)
	writeUint24LE(&buf, sharedAreaOff)
	items = append(items, idxItem{binary.BigEndian.Uint32(net.ParseIP("8.8.8.0").To4()), rec2})

	// Record 3: Mode 0x01 -> Mode 0x02 country + direct area (114.114.114.0 - 114.114.114.255)
	rec3 := writeEndIP("114.114.114.255")
	buf.WriteByte(qqwryRedirectMode1)
	writeUint24LE(&buf, mode1TargetOff)
	items = append(items, idxItem{binary.BigEndian.Uint32(net.ParseIP("114.114.114.0").To4()), rec3})

	// Record 4: QQWry version entry at 255.255.255.0 - 255.255.255.255
	rec4 := writeEndIP("255.255.255.255")
	buf.Write(encodeGBK("纯真网络"))
	buf.WriteByte(0)
	buf.Write(encodeGBK("2026年12月20日IP数据"))
	buf.WriteByte(0)
	items = append(items, idxItem{binary.BigEndian.Uint32(net.ParseIP("255.255.255.0").To4()), rec4})

	firstIdx := uint32(buf.Len())
	for _, it := range items {
		var tmp [4]byte
		binary.LittleEndian.PutUint32(tmp[:], it.startIP)
		buf.Write(tmp[:])
		writeUint24LE(&buf, it.recOff)
	}
	lastIdx := firstIdx + uint32(len(items)-1)*qqwryIndexSize

	data := buf.Bytes()
	binary.LittleEndian.PutUint32(data[0:4], firstIdx)
	binary.LittleEndian.PutUint32(data[4:8], lastIdx)
	return data
}

func TestQQWryDAT(t *testing.T) {
	path := filepath.Join(t.TempDir(), "qqwry.dat")
	if err := os.WriteFile(path, buildTestQQWry(), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, FormatAuto)
	if err != nil {
		t.Fatalf("Open qqwry.dat failed: %v", err)
	}
	defer db.Close()

	if db.Format() != FormatQQWry {
		t.Fatalf("expected FormatQQWry, got %s", db.Format())
	}
	meta := db.Metadata()
	if !meta.IPv4 || meta.IPv6 || meta.RecordCount != 4 || meta.Version != "纯真网络 2026年12月20日IP数据" {
		t.Fatalf("unexpected qqwry metadata: %+v", meta)
	}

	cases := []struct {
		ip      string
		country string
		area    string
	}{
		{"1.1.1.1", "澳大利亚", "Cloudflare DNS"},
		{"8.8.8.8", "中国广东省深圳市", "电信"},
		{"114.114.114.114", "中国广东省深圳市", "联通"},
	}
	for _, tc := range cases {
		rec, err := db.Lookup(net.ParseIP(tc.ip), QueryOptions{})
		if err != nil {
			t.Fatalf("Lookup(%s) failed: %v", tc.ip, err)
		}
		fm := fieldsToMap(rec.Fields)
		if fm["country"] != tc.country || fm["area"] != tc.area {
			t.Fatalf("Lookup(%s) = %v, want country=%q area=%q", tc.ip, fm, tc.country, tc.area)
		}
	}

	if _, err := db.Lookup(net.ParseIP("2.2.2.2"), QueryOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for gap IP, got %v", err)
	}
	if _, err := db.Lookup(net.ParseIP("::1"), QueryOptions{}); !errors.Is(err, ErrUnsupportedIPv6) {
		t.Fatalf("expected ErrUnsupportedIPv6, got %v", err)
	}
}

// --- IPIP Legacy .dat / .datx Test Builder ---

type ipipDATRecord struct {
	endIP string
	text  string
}

func buildTestIPIPDAT(isDATX bool, recs []ipipDATRecord) []byte {
	flagEntries := ipipDATFlagEntries
	flagSize := ipipDATFlagSize
	entrySize := ipipDATEntrySize
	if isDATX {
		flagEntries = ipipDATXFlagEntries
		flagSize = ipipDATXFlagSize
		entrySize = ipipDATXEntrySize
	}

	var dataBuf bytes.Buffer
	type encRec struct {
		endIP   uint32
		dataOff uint32
		dataLen uint16
	}
	encoded := make([]encRec, 0, len(recs))
	for _, r := range recs {
		off := uint32(dataBuf.Len())
		dataBuf.WriteString(r.text)
		encoded = append(encoded, encRec{
			endIP:   binary.BigEndian.Uint32(net.ParseIP(r.endIP).To4()),
			dataOff: off,
			dataLen: uint16(len(r.text)),
		})
	}

	// Build monotonic prefix flag table: for each prefix p, first record whose endIP >= prefixStart
	flags := make([]uint32, flagEntries)
	recIdx := 0
	for p := 0; p < flagEntries; p++ {
		var prefixStart uint32
		if isDATX {
			prefixStart = uint32(p) << 16
		} else {
			prefixStart = uint32(p) << 24
		}
		for recIdx < len(encoded) && encoded[recIdx].endIP < prefixStart {
			recIdx++
		}
		flags[p] = uint32(recIdx)
	}

	// Header offset = 4 + flagSize + N*entrySize + flagSize
	headerOffset := uint32(4 + flagSize + len(encoded)*entrySize + flagSize)

	var out bytes.Buffer
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], headerOffset)
	out.Write(hdr[:])

	for _, f := range flags {
		var fb [4]byte
		binary.LittleEndian.PutUint32(fb[:], f)
		out.Write(fb[:])
	}

	for _, e := range encoded {
		var eb [4]byte
		binary.BigEndian.PutUint32(eb[:], e.endIP)
		out.Write(eb[:])
		writeUint24LE(&out, e.dataOff)
		if isDATX {
			var lb [2]byte
			binary.BigEndian.PutUint16(lb[:], e.dataLen)
			out.Write(lb[:])
		} else {
			out.WriteByte(byte(e.dataLen))
		}
	}

	out.Write(dataBuf.Bytes())
	return out.Bytes()
}

func TestIPIPLegacyDATAndDATX(t *testing.T) {
	recs := []ipipDATRecord{
		{"1.255.255.255", "澳大利亚\t\t\tCloudflare\t"},
		{"8.8.8.255", "美国\t加利福尼亚\t山景城\t\tGoogle"},
		{"255.255.255.255", "保留地址\t保留地址\t\t\t"},
	}

	t.Run("17monipdb.dat auto-detected as ipip-dat", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "17monipdb.dat")
		if err := os.WriteFile(path, buildTestIPIPDAT(false, recs), 0o644); err != nil {
			t.Fatal(err)
		}

		db, err := Open(path, FormatAuto)
		if err != nil {
			t.Fatalf("Open 17monipdb.dat failed: %v", err)
		}
		defer db.Close()

		if db.Format() != FormatIPIPDAT {
			t.Fatalf("expected FormatIPIPDAT, got %s", db.Format())
		}
		rec, err := db.Lookup(net.ParseIP("8.8.8.8"), QueryOptions{})
		if err != nil {
			t.Fatalf("lookup failed: %v", err)
		}
		fm := fieldsToMap(rec.Fields)
		if fm["country_name"] != "美国" || fm["region_name"] != "加利福尼亚" || fm["city_name"] != "山景城" || fm["isp_domain"] != "Google" {
			t.Fatalf("unexpected fields: %v", fm)
		}
	})

	t.Run("ipip.datx auto-detected even with .dat extension", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "renamed_datx.dat")
		if err := os.WriteFile(path, buildTestIPIPDAT(true, recs), 0o644); err != nil {
			t.Fatal(err)
		}

		db, err := Open(path, FormatAuto)
		if err != nil {
			t.Fatalf("Open renamed datx failed: %v", err)
		}
		defer db.Close()

		if db.Format() != FormatIPIPDATX {
			t.Fatalf("expected FormatIPIPDATX, got %s", db.Format())
		}
		rec, err := db.Lookup(net.ParseIP("1.1.1.1"), QueryOptions{})
		if err != nil {
			t.Fatalf("lookup failed: %v", err)
		}
		fm := fieldsToMap(rec.Fields)
		if fm["country_name"] != "澳大利亚" || fm["owner_domain"] != "Cloudflare" {
			t.Fatalf("unexpected fields: %v", fm)
		}
	})
}

func fieldsToMap(fields []Field) map[string]string {
	m := make(map[string]string, len(fields))
	for _, f := range fields {
		m[f.Name] = f.Value
	}
	return m
}
