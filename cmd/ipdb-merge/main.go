package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net"
	"os"
	"strings"
	"time"
)

type MetaData struct {
	Build     int64          `json:"build"`
	Creator   string         `json:"creator,omitempty"`
	Fields    []string       `json:"fields"`
	IPVersion uint16         `json:"ip_version"`
	Languages map[string]int `json:"languages"`
	NodeCount int            `json:"node_count"`
	TotalSize int            `json:"total_size"`
}

type ipdbRaw struct {
	meta MetaData
	data []byte // body[4+metaLen:]
}

func loadRaw(path string) (*ipdbRaw, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(body) < 4 {
		return nil, fmt.Errorf("%s: file too short", path)
	}
	metaLen := int(binary.BigEndian.Uint32(body[0:4]))
	if len(body) < 4+metaLen {
		return nil, fmt.Errorf("%s: truncated meta", path)
	}
	var meta MetaData
	if err := json.Unmarshal(body[4:4+metaLen], &meta); err != nil {
		return nil, err
	}
	data := body[4+metaLen:]
	if len(data) != meta.TotalSize {
		return nil, fmt.Errorf("%s: size mismatch got %d want %d", path, len(data), meta.TotalSize)
	}
	return &ipdbRaw{meta: meta, data: data}, nil
}

func (db *ipdbRaw) readNode(node, bit int) uint32 {
	off := node*8 + bit*4
	return binary.BigEndian.Uint32(db.data[off : off+4])
}

func (db *ipdbRaw) resolve(node uint32) []byte {
	nc := uint32(db.meta.NodeCount)
	if node <= nc {
		return nil
	}
	resolved := int(node-nc) + db.meta.NodeCount*8
	size := int(binary.BigEndian.Uint16(db.data[resolved : resolved+2]))
	return db.data[resolved+2 : resolved+2+size]
}

func (db *ipdbRaw) v4Offset() int {
	node := 0
	for i := 0; i < 96 && node < db.meta.NodeCount; i++ {
		bit := 0
		if i >= 80 {
			bit = 1
		}
		node = int(db.readNode(node, bit))
	}
	return node
}

func (db *ipdbRaw) find(ipStr string) (string, bool) {
	ipv := net.ParseIP(ipStr)
	if ipv == nil {
		return "", false
	}
	var ip net.IP
	var bitCount int
	var node int
	if v4 := ipv.To4(); v4 != nil {
		ip = v4
		bitCount = 32
		node = db.v4Offset()
	} else {
		ip = ipv.To16()
		bitCount = 128
		node = 0
	}
	for i := 0; i < bitCount; i++ {
		if node > db.meta.NodeCount {
			break
		}
		bit := ((0xFF & int(ip[i>>3])) >> uint(7-(i%8))) & 1
		node = int(db.readNode(node, bit))
	}
	if node > db.meta.NodeCount {
		return string(db.resolve(uint32(node))), true
	}
	return "", false
}

const leafFlag uint32 = 0x80000000

func main() {
	v4Path := flag.String("v4", "data/ipv4_server.ipdb", "path to ipv4 ipdb")
	v6Path := flag.String("v6", "data/ipv6_server.ipdb", "path to ipv6 ipdb")
	outPath := flag.String("out", "data/ip_dualstack.ipdb", "path to output merged ipdb")
	verify := flag.Bool("verify", true, "verify merged database with random sample queries")

	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: ipdb-merge [options]")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "Merge IPv4 and IPv6 .ipdb files into a single dual-stack .ipdb file (ip_version=3).")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "Options:")
		flag.PrintDefaults()
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "Examples:")
		fmt.Fprintln(os.Stderr, "  go run ./cmd/ipdb-merge -v4 data/ipv4_server.ipdb -v6 data/ipv6_server.ipdb -out data/ip_dualstack.ipdb")
		fmt.Fprintln(os.Stderr, "  go run ./cmd/ipdb-merge -out data/ip_dualstack.ipdb")
	}

	flag.Parse()
	if flag.NFlag() == 0 {
		flag.Usage()
		os.Exit(0)
	}

	start := time.Now()
	fmt.Printf("Loading IPv4 (%s) and IPv6 (%s)...\n", *v4Path, *v6Path)
	v4, err := loadRaw(*v4Path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load v4 failed: %v\n", err)
		os.Exit(1)
	}
	v6, err := loadRaw(*v6Path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load v6 failed: %v\n", err)
		os.Exit(1)
	}

	// Verify fields compatibility: v6 fields must be a prefix of v4 fields
	if len(v6.meta.Fields) > len(v4.meta.Fields) {
		fmt.Fprintln(os.Stderr, "error: v6 has more fields than v4")
		os.Exit(1)
	}
	for i, f := range v6.meta.Fields {
		if v4.meta.Fields[i] != f {
			fmt.Fprintf(os.Stderr, "field mismatch at %d: v4=%s v6=%s\n", i, v4.meta.Fields[i], f)
			os.Exit(1)
		}
	}
	v6Pad := strings.Repeat("\t", len(v4.meta.Fields)-len(v6.meta.Fields))
	fmt.Printf("v4: %d nodes, %d fields | v6: %d nodes, %d fields (padding v6 with %d empty fields)\n",
		v4.meta.NodeCount, len(v4.meta.Fields), v6.meta.NodeCount, len(v6.meta.Fields), len(v4.meta.Fields)-len(v6.meta.Fields))

	// Deduplicated data section builder (starts with creator prefix so valid offsets >= 3 > 0)
	var dataBuf bytes.Buffer
	creator := v4.meta.Creator
	if creator == "" {
		creator = "jsl"
	}
	dataBuf.WriteString(creator)
	dataDedup := make(map[string]uint32, 1<<20)

	addData := func(rec string) uint32 {
		if off, ok := dataDedup[rec]; ok {
			return leafFlag | off
		}
		off := uint32(dataBuf.Len())
		if off >= leafFlag {
			panic("data section exceeds 2GB limit")
		}
		var lenBuf [2]byte
		binary.BigEndian.PutUint16(lenBuf[:], uint16(len(rec)))
		dataBuf.Write(lenBuf[:])
		dataBuf.WriteString(rec)
		dataDedup[rec] = off
		return leafFlag | off
	}

	v6LeafCache := make(map[uint32]uint32, 1<<18)
	v4LeafCache := make(map[uint32]uint32, 1<<20)

	mapV6Leaf := func(old uint32) uint32 {
		if old == uint32(v6.meta.NodeCount) {
			return leafFlag // empty data (offset 0 -> resolves to nodeCount)
		}
		if v, ok := v6LeafCache[old]; ok {
			return v
		}
		raw := v6.resolve(old)
		tagged := addData(string(raw) + v6Pad)
		v6LeafCache[old] = tagged
		return tagged
	}

	mapV4Leaf := func(old uint32) uint32 {
		if old == uint32(v4.meta.NodeCount) {
			return leafFlag
		}
		if v, ok := v4LeafCache[old]; ok {
			return v
		}
		raw := v4.resolve(old)
		tagged := addData(string(raw))
		v4LeafCache[old] = tagged
		return tagged
	}

	// Step 1: Copy all v6 nodes into merged nodes slice, converting v6 leaves immediately
	v6NC := v6.meta.NodeCount
	nodes := make([]uint32, 0, (v6NC+v4.meta.NodeCount+128)*2)
	for i := 0; i < v6NC; i++ {
		l := v6.readNode(i, 0)
		r := v6.readNode(i, 1)
		if l >= uint32(v6NC) {
			l = mapV6Leaf(l)
		}
		if r >= uint32(v6NC) {
			r = mapV6Leaf(r)
		}
		nodes = append(nodes, l, r)
	}

	// Step 2: Walk ::ffff:0:0/96 (80 zeros + 16 ones) with copy-on-write to find graft slot
	cur := uint32(0)
	for i := 0; i < 95; i++ {
		bit := uint32(0)
		if i >= 80 {
			bit = 1
		}
		next := nodes[cur*2+bit]
		newIdx := uint32(len(nodes) / 2)
		if (next & leafFlag) != 0 {
			nodes = append(nodes, next, next)
		} else {
			nodes = append(nodes, nodes[next*2], nodes[next*2+1])
		}
		nodes[cur*2+bit] = newIdx
		cur = newIdx
	}
	graftSlot := cur*2 + 1 // bit 95 is 1

	// Step 3: Graft reachable v4 subtree starting from v4.v4Offset()
	v4Root := uint32(v4.v4Offset())
	v4NC := uint32(v4.meta.NodeCount)
	if v4Root >= v4NC {
		panic(fmt.Sprintf("unexpected v4 root: %d >= %d", v4Root, v4NC))
	}

	v4Remap := make([]uint32, v4NC)
	const unmapped uint32 = 0xFFFFFFFF
	for i := range v4Remap {
		v4Remap[i] = unmapped
	}

	allocV4Node := func(oldIdx uint32) uint32 {
		if m := v4Remap[oldIdx]; m != unmapped {
			return m
		}
		newIdx := uint32(len(nodes) / 2)
		v4Remap[oldIdx] = newIdx
		nodes = append(nodes, 0, 0)
		return newIdx
	}

	v4NewRoot := allocV4Node(v4Root)
	nodes[graftSlot] = v4NewRoot

	queue := make([]uint32, 0, v4NC)
	queue = append(queue, v4Root)

	for head := 0; head < len(queue); head++ {
		oldIdx := queue[head]
		newIdx := v4Remap[oldIdx]

		for bit := 0; bit < 2; bit++ {
			child := v4.readNode(int(oldIdx), bit)
			if child >= v4NC {
				nodes[int(newIdx)*2+bit] = mapV4Leaf(child)
			} else {
				if v4Remap[child] == unmapped {
					queue = append(queue, child)
				}
				nodes[int(newIdx)*2+bit] = allocV4Node(child)
			}
		}
	}

	finalNodeCount := uint32(len(nodes) / 2)
	fmt.Printf("Merged tree built: %d total nodes (%d unique data records, %.2f MB data section)\n",
		finalNodeCount, len(dataDedup), float64(dataBuf.Len())/1024/1024)

	// Step 4: Finalize leaf pointers: replace (leafFlag | offset) with (finalNodeCount + offset)
	nodeBytes := make([]byte, len(nodes)*4)
	for i, val := range nodes {
		if (val & leafFlag) != 0 {
			val = finalNodeCount + (val &^ leafFlag)
		}
		binary.BigEndian.PutUint32(nodeBytes[i*4:i*4+4], val)
	}

	buildTs := v4.meta.Build
	if v6.meta.Build > buildTs {
		buildTs = v6.meta.Build
	}

	outMeta := MetaData{
		Build:     buildTs,
		Creator:   creator,
		Fields:    v4.meta.Fields,
		IPVersion: 3, // IPv4 | IPv6
		Languages: v4.meta.Languages,
		NodeCount: int(finalNodeCount),
		TotalSize: len(nodeBytes) + dataBuf.Len(),
	}
	metaJSON, err := json.Marshal(outMeta)
	if err != nil {
		panic(err)
	}

	// Step 5: Write output file
	outFile, err := os.Create(*outPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "create output failed: %v\n", err)
		os.Exit(1)
	}
	var metaLenBuf [4]byte
	binary.BigEndian.PutUint32(metaLenBuf[:], uint32(len(metaJSON)))
	if _, err := outFile.Write(metaLenBuf[:]); err != nil {
		panic(err)
	}
	if _, err := outFile.Write(metaJSON); err != nil {
		panic(err)
	}
	if _, err := outFile.Write(nodeBytes); err != nil {
		panic(err)
	}
	if _, err := outFile.Write(dataBuf.Bytes()); err != nil {
		panic(err)
	}
	if err := outFile.Close(); err != nil {
		panic(err)
	}

	fi, _ := os.Stat(*outPath)
	fmt.Printf("Wrote %s (%.2f MB) in %v\n", *outPath, float64(fi.Size())/1024/1024, time.Since(start))

	if !*verify {
		return
	}

	// Step 6: Verification
	fmt.Println("Verifying merged database against original v4 & v6 databases...")
	merged, err := loadRaw(*outPath)
	if err != nil {
		panic(err)
	}

	testV4 := []string{"1.1.1.1", "8.8.8.8", "114.114.114.114", "223.5.5.5", "127.0.0.1", "10.0.0.1", "192.168.1.1", "255.255.255.255"}
	testV6 := []string{"::1", "2001:4860:4860::8888", "2400:3200::1", "2606:4700:4700::1111", "240e:ff:e020:9ae::1", "fe80::1"}

	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 5000; i++ {
		ip := net.IPv4(byte(rng.Intn(256)), byte(rng.Intn(256)), byte(rng.Intn(256)), byte(rng.Intn(256)))
		testV4 = append(testV4, ip.String())
	}
	for i := 0; i < 5000; i++ {
		var b [16]byte
		for j := 0; j < 16; j++ {
			b[j] = byte(rng.Intn(256))
		}
		if b[0] == 0 && b[1] == 0 && b[10] == 0xff && b[11] == 0xff {
			b[0] = 0x20
		}
		testV6 = append(testV6, net.IP(b[:]).String())
	}

	for _, ip := range testV4 {
		want, ok1 := v4.find(ip)
		got, ok2 := merged.find(ip)
		if ok1 != ok2 || want != got {
			panic(fmt.Sprintf("v4 mismatch for %s: want=(%v,%q) got=(%v,%q)", ip, ok1, want, ok2, got))
		}
	}
	for _, ip := range testV6 {
		want, ok1 := v6.find(ip)
		got, ok2 := merged.find(ip)
		if ok1 {
			want += v6Pad
		}
		if ok1 != ok2 || want != got {
			panic(fmt.Sprintf("v6 mismatch for %s: want=(%v,%q) got=(%v,%q)", ip, ok1, want, ok2, got))
		}
	}

	fmt.Printf("Verification PASSED! (%d IPv4 + %d IPv6 tested, 100%% exact match)\n", len(testV4), len(testV6))
}
