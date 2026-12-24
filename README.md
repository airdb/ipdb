# IPDB

IP Database service refer to the collection, analysis, and provision of data related to Internet Protocol (IP) addresses. This information can be used for a variety of purposes, such as improving website analytics, identifying and preventing fraudulent activities, personalizing user experiences, and more.

For example, few provide can offers GeoIP2 data services and databases that cover 99.9999% of IP addresses in use and are updated weekly.

## Build and Run

### Step 1: Purchase and dowload the IP dataset or IP database from IPIP, IPPlus360, MaxMind, IP2location, etc

- [IPIP](https://www.ipip.net/product/ip.html)
- [IPPlus360](https://www.ipplus360.com/)
- [MaxMind](https://www.maxmind.com/en/home)
- [IP2location](https://www.ip2location.com/)

### Step 2: Unzip IP Database and setup the config file

- Save the file to ./data directory
- Update the config.yaml file

### Step 3: Build ipdb service

```bash
git clone https://github.com/airdb/ipdb

cd ipdb

make build

make start
```

### Step 4: Use the IPdb service

```bash
$ curl 127.0.0.1:8080/

==== Welcome to ipdb service ====

Usage: visit or curl the url directly, then you will get the ip information.

IP2Location: https://www.ip2location.com/
  GET /v1/ip2location/
  GET /v1/ip2location/{ip}

IPIP: https://www.ipip.net/
  GET /v1/ipip/
  GET /v1/ipip/{ip}

MaxMind: https://www.maxmind.com/
  GET /v1/maxmind/
  GET /v1/maxmind/{ip}

IPPlus360: https://www.ipplus360.com/
  GET /v1/ipplus360/
  GET /v1/ipplus360/{ip}


Thank you for following us!!
https://github.com/airdb
```

### CLI Query

You can query IPv4/IPv6 information directly from local offline IP database files using `cmd/ipdb-query`. All formats are read on demand via `ReadAt` without loading the entire database into memory.

#### Supported Formats

| Format | Extensions | IP Version | Notes |
| :--- | :--- | :--- | :--- |
| **IPIP.net** | `.ipdb` | IPv4 / IPv6 / Dual-stack | Full metadata, multi-language support |
| **MaxMind DB** | `.mmdb` | IPv4 / IPv6 / Dual-stack | v2.0 (24/28/32-bit trees), nested JSON with `-json`, `-lang CN` maps to `zh-CN` |
| **ip2region** | `.xdb` | v2: IPv4; v3: IPv4 / IPv6 | On-demand 512 KiB VectorIndex lookup + binary search, parses `\|`-delimited fields + `raw` |
| **QQWry (纯真)** | `.dat` | IPv4 | Auto-detected, GBK/GB18030 to UTF-8 decoding, version info via `-info` |
| **IPIP Legacy** | `.dat`, `.datx` | IPv4 | Auto-detected (`17monipdb.dat` / `.datx`), UTF-8 tab-delimited fields |

#### Options

- `-db <path>`: Path to database file (default: auto-detect from `config.yaml`, `/opt/data/ip_dualstack.ipdb`, or `data/ip_dualstack.ipdb`).
- `-format <fmt>`: Override format auto-detection (`auto`, `ipdb`, `mmdb`, `xdb`, `dat`, `qqwry`, `ipip-dat`, `ipip-datx`).
- `-lang <code>`: Language code (default: `CN`; maps to `zh-CN` for MMDB).
- `-json`: Output JSON (object for single IP, array for multiple IPs, NDJSON for stdin; preserves nested structure for MMDB).
- `-all`: Include empty/placeholder fields (and all language names for MMDB).
- `-info`: Print database metadata and exit.

#### Examples

```bash
# Show help
go run ./cmd/ipdb-query

# Query a single IP (auto-detects config.yaml, /opt/data/ip_dualstack.ipdb, or data/ip_dualstack.ipdb)
go run ./cmd/ipdb-query 8.8.8.8
go run ./cmd/ipdb-query 2001:4860:4860::8888

# Query MMDB / XDB / QQWry .dat / IPIP .dat(.datx) files
go run ./cmd/ipdb-query -db data/GeoLite2-City.mmdb 8.8.8.8
go run ./cmd/ipdb-query -db data/GeoLite2-City.mmdb -json 2001:4860:4860::8888
go run ./cmd/ipdb-query -db data/ip2region_v4.xdb 114.114.114.114
go run ./cmd/ipdb-query -db data/ip2region_v6.xdb 2001:4860:4860::8888
go run ./cmd/ipdb-query -db data/qqwry.dat 8.8.8.8
go run ./cmd/ipdb-query -db data/17monipdb.dat 1.1.1.1

# Query multiple IPs or output JSON
go run ./cmd/ipdb-query -json 8.8.8.8 114.114.114.114

# Specify database file / explicit format / show empty fields / inspect metadata
go run ./cmd/ipdb-query -db data/ipv4_server.ipdb -all 1.1.1.1
go run ./cmd/ipdb-query -db custom.bin -format mmdb -info
go run ./cmd/ipdb-query -info

# Batch query from stdin (outputs NDJSON with -json)
printf "114.114.114.114\n223.5.5.5\n" | go run ./cmd/ipdb-query -json
```

## Reference

### IPDB Database API Document

[![IPDB Database API Document](https://godoc.org/github.com/ipipdotnet/ipdb-go?status.svg)](https://godoc.org/github.com/ipipdotnet/ipdb-go)

### IP2Location Database API Document

[![IP2Location Database API Document](https://godoc.org/github.com/ipipdotnet/ipdb-go/ip2location?status.svg)](https://godoc.org/github.com/ipipdotnet/ipdb-go/ip2location)
