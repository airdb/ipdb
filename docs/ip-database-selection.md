# 离线 IP 数据库选型总结（面向 1Core256M 容器实例）

本文档总结了在 **1Core256M 容器实例** 资源约束下，离线 IP 数据库格式（`.ipdb`、`.mmdb`、`.xdb` / ip2region v3）在**自建可行性、体积、速度、内存占用与 IPv4/IPv6 合并**等方面的对比与落地建议。

---

## 一、运行环境约束

- **目标规格**：统一要求使用 **1Core256M** 的容器实例（1 vCPU / 256 MB RAM）。
- **核心瓶颈**：扣除操作系统与服务进程本身开销后，留给离线 IP 数据库的可用内存非常有限，因此**低内存占用**是格式选型的首要约束。

---

## 二、离线 IP 数据库能否自己生成？

结论：**文件格式非常简单，完全可以自己打包；真正的壁垒在于底层数据的采集与标注。**

### 1. 格式层（容易）
以 `.ipdb`（IPIP.net 标准格式）为例，二进制结构非常清晰：
1. **4 字节大端整数**：Metadata JSON 长度
2. **JSON 元数据**：包含 `build`、`fields`、`ip_version`（1=v4, 2=v6, 3=双栈）、`languages`、`node_count`、`total_size`
3. **二叉前缀树（Radix Tree）**：每节点 8 字节（左右子指针各 4 字节）
4. **去重数据区**：`2 字节长度 + \t 分隔的字符串`

只要有 `CIDR -> 字段` 的源数据，百来行代码即可生成标准 `.ipdb`、`.mmdb` 或 `.xdb`。

### 2. 数据层（分维度难度）
- **国家 + ASN + 运营商（容易，精度高）**：可基于五大 RIR 分配表 + BGP 路由表（RouteViews / RIPE RIS）自动定期构建。
- **城市 + 经纬度（中等）**：可合并 GeoLite2、DB-IP Lite、IPinfo Lite、纯真（QQWry）等免费源，但国内细粒度精度不如商业库。
- **IDC / 机房 / 基站 / Anycast / 家宽标注（最难）**：无高质量免费全量源，需依赖全球探针测绘、BGP/rDNS 清洗与长期人工/算法校验。

> [!NOTE]
> 如果手里已有高质量商业 `.ipdb`（例如含 11 个字段的 `ipv4_server.ipdb` 202 MB + `ipv6_server.ipdb` 54 MB），更实用的做法是**解包 → 裁剪不需要的字段 / 合并相邻相同 IP 段 → 转为更省内存的格式**。

---

## 三、`.ipdb` vs `.mmdb` vs `.xdb` 全面对比

### 1. 核心特性对比

| 维度 | `.ipdb` (IPIP.net) | `.mmdb` (MaxMind) | `.xdb` (ip2region) |
| :--- | :--- | :--- | :--- |
| **底层索引** | 二叉前缀树（固定 32-bit 节点） | 二叉前缀树（24/28/32-bit 压缩节点） | **512 KB 二级向量索引 + 区间二分** |
| **数据结构** | 扁平字符串（`\t` 分隔） | **嵌套强类型**（类 JSON，支持 Map/Array/多语言） | 扁平字符串（`\|` 分隔） |
| **IPv4 / IPv6** | 均支持（可分库或双栈） | **原生单文件双栈**（生态最稳） | v2 仅 IPv4；**v3 起支持 IPv6（分库）** |
| **内存策略** | 官方 SDK 默认**全量加载进内存** | 原生支持 **`mmap` 内存映射**（按需分页） | **3 档可选**：全内存 / **仅 512 KB** / 纯文件 |
| **生态通用性** | 国内常见，多语言 SDK 齐全 | **全球事实标准**（Nginx/Envoy/ClickHouse 原生支持） | 国内开源流行，主流语言 Binding 齐全 |

### 2. 文件体积估算对比
以现有 `ipv4_server.ipdb`（**202 MB**，1747 万节点：索引树 ~140 MB + 数据区 ~62 MB）为基准：

| 场景 | `.ipdb` | `.mmdb` | `.xdb` |
| :--- | :--- | :--- | :--- |
| **完整保留全部 11 个字段（仅 IPv4）** | **202 MB**（现状） | ~150 – 190 MB（75%–95%） | **~100 – 145 MB**（50%–70%） |
| **裁剪经纬度（保留国家/省/市/运营商/ASN/IDC）** | ~60 – 100 MB | ~40 – 70 MB | **~25 – 50 MB** |

> 去掉 `longitude`/`latitude` 是瘦身最有效的手段：同一城市的相邻 IP 段不再因经纬度微小差异而被迫拆分，节点数与记录数通常可减半以上。

### 3. 查询速度与 QPS 对比（编译型语言，IPv4）

| 格式 & 加载模式 | 内存占用 | 单次耗时 | 单核理论 QPS |
| :--- | :--- | :--- | :--- |
| **`.xdb`（全内存）** | 等于文件大小 | **~0.2 – 1 µs** | 100万 – 300万+ |
| **`.ipdb`（全内存）** | 等于文件大小 | **~0.5 – 2 µs** | 50万 – 200万 |
| **`.mmdb`（`mmap` 热缓存）** | OS 按需分页 | **~1 – 5 µs** | 20万 – 80万 |
| **`.xdb`（512 KB 索引模式）** | **固定 512 KB** | **~10 – 50 µs** | 2万 – 10万 |
| **`.xdb`（纯文件 0 内存）** | ~0 | ~50 – 300 µs | 3千 – 2万 |

> 在线 HTTP API 单次网络往返通常在 20,000–100,000 µs（20–100 ms），上述任意模式（含 512 KB 索引模式）对接口耗时都几乎无感知。

---

## 四、`.xdb` 三种加载模式与 ip2region v3

### 1. `.xdb` 的 3 种加载模式

| 对比项 | 方式 1：纯文件 | 方式 2：缓存 VectorIndex | 方式 3：全文件加载到内存 |
| :--- | :--- | :--- | :--- |
| **内存占用** | ~0 | **固定 512 KB**（与文件大小无关） | 等于 `.xdb` 文件体积 |
| **磁盘 IO** | 高（多次随机读） | 低（仅小区间二分 + 读数据） | **0** |
| **并发安全** | ❌ 不安全 | ⚠️ 512 KB 索引全局共享；Searcher 需按请求创建或池化复用 | ✅ **完全并发安全**（全局单例） |
| **推荐程度** | 不建议线上使用 | **小内存机器 + 大库首选** | **内存充裕或裁剪后库较小时首选** |

### 2. ip2region v3 简介
- **原生 IPv6 支持**：采用 `ip2region_v4.xdb` + `ip2region_v6.xdb` 分库架构，文件头新增 IP 版本标识与指针宽度信息，加载时强校验协议版本。
- **沿用低内存高性能引擎**：IPv6 同样支持上述 3 种加载模式，512 KB 索引模式下查询通常在 **几十微秒** 内。
- **自带 Maker 打包工具**：可将任意自定义文本（`起始IP|结束IP|字段内容`）通过 `--version=ipv4` 或 `--version=ipv6` 编译成 `.xdb`。
- **多语言支持**：Go、Java、C/C++、Python、PHP、Node.js、Rust、Lua/Nginx 等主流 Binding 均已跟进。

---

## 五、IPv4 + IPv6 能否合并为单文件？

以现有的 `ipv4_server.ipdb`（202 MB，11 字段）+ `ipv6_server.ipdb`（54 MB，8 字段）（合计 256 MB）为例：

| 目标格式 | 是否支持单文件双栈 | 保留全字段体积 | 裁剪经纬度后预估体积 | 建议 |
| :--- | :--- | :--- | :--- | :--- |
| **`.mmdb`** | ✅ **原生支持** | ~195 – 235 MB（预估） | **~60 – 100 MB** | **单文件双栈最优解**，配合 `mmap` 省内存且生态通用 |
| **`.ipdb`** | ✅ 支持（`ip_version: 3`） | **250.75 MB（实测）** | ~75 – 125 MB | 默认全内存加载，1Core256M 容器实例会直接 OOM |
| **`.xdb` (v3)** | ❌ 官方不支持 | — | — | 不要强塞 `::ffff:`（会废掉 512 KB 索引）；保留 `v4.xdb` + `v6.xdb` 两个文件，代码层按 IP 类型路由即可 |

> [!NOTE]
> **实测细节（`.ipdb` 双栈合并）**：
> - `ipv4_server.ipdb` 包含 11 个字段，而 `ipv6_server.ipdb` 仅包含前 8 个字段（缺少 `idc`、`base_station`、`anycast`）。合并时需为每条 IPv6 记录末尾补齐 3 个空字段（`\t\t\t`），否则读取器在校验字段数时会报错。
> - 合并后实测共 **22,354,018 节点**、**825,273 条去重记录**、文件大小 **250.75 MB**。

---

## 六、最终选型建议（面向 1Core256M 容器实例）

1. **追求极致省内存 + 不介意 v4/v6 两个文件**：
   - 将现有两份 `.ipdb` 转为 **ip2region v3 的 `v4.xdb` + `v6.xdb`**。
   - 若不裁剪字段：用 **512 KB VectorIndex 模式**（两库合计仅占 **1 MB 内存**，延迟几十微秒，通过对象池复用 Searcher）。
   - 若裁剪经纬度（两库合计约 35–70 MB）：甚至可直接用 **全内存模式**，全局单例无锁并发。
2. **要求单文件双栈 + 生态最省心（对接 Nginx / 多语言标准库）**：
   - 裁剪不需要的字段后，合并打包为单个 **`.mmdb`**（约 60–100 MB），使用 **`mmap` 模式**读取。

---

## 七、本仓库 `.ipdb` 双栈合并工具用法

本仓库已内置合并工具 `cmd/ipdb-merge/main.go`，可将独立的 IPv4 / IPv6 `.ipdb` 通过树级嫁接合并为单个 `ip_version: 3` 双栈库（自动补齐字段并抽样校验 10,000+ 条 IP）：

```bash
# 不带参数运行默认输出帮助信息
go run ./cmd/ipdb-merge

# 执行合并（默认读取 data/ipv4_server.ipdb 和 data/ipv6_server.ipdb）
go run ./cmd/ipdb-merge -out data/ip_dualstack.ipdb

# 自定义输入输出路径
go run ./cmd/ipdb-merge \
  -v4 data/ipv4_server.ipdb \
  -v6 data/ipv6_server.ipdb \
  -out data/ip_dualstack.ipdb \
  -verify=true
```

---

## 八、本仓库多格式离线查询工具用法（`cmd/ipdb-query`）

本仓库内置的 `cmd/ipdb-query`（底层实现见 `modules/ipquery/`）支持按需文件读取（`ReadAt`，不整库加载进内存），已统一支持以下离线格式（默认按文件头签名与扩展名自动识别，也可通过 `-format` 显式指定）：

- **`.ipdb`**：IPIP.net（IPv4 / IPv6 / 双栈）
- **`.mmdb`**：MaxMind DB v2.0（24/28/32-bit 树，IPv4 / IPv6 / 双栈，`-json` 输出原生嵌套结构，`-lang CN` 自动映射 `zh-CN`）
- **`.xdb`**：ip2region v2（IPv4）与 v3（IPv4 / IPv6）
- **`.dat` / `.datx`**：纯真 `qqwry.dat`（自动 GBK/GB18030 转 UTF-8）与 IPIP 旧版 `17monipdb.dat` / `.datx`

```bash
# 查看元数据
go run ./cmd/ipdb-query -db data/GeoLite2-City.mmdb -info

# 查询 MMDB / XDB / QQWry .dat / IPIP .dat(.datx)
go run ./cmd/ipdb-query -db data/GeoLite2-City.mmdb -json 8.8.8.8
go run ./cmd/ipdb-query -db data/ip2region_v4.xdb 114.114.114.114
go run ./cmd/ipdb-query -db data/ip2region_v6.xdb 2001:4860:4860::8888
go run ./cmd/ipdb-query -db data/qqwry.dat 8.8.8.8
go run ./cmd/ipdb-query -db data/17monipdb.dat 1.1.1.1

# 显式指定格式
go run ./cmd/ipdb-query -db custom.bin -format mmdb 8.8.8.8
```
