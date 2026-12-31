package qr

// 应用宝 PC 端设备画像构造与 qimei36 签发编排。
//
// 明文 protobuf 结构逆向自 qimei.dll 5.1.4.3 原生 cpt=1 注册请求
//（2046 字节真实样本，2026-12-19 截获），外层两个子消息：
//
//	field 1 请求头:
//	  1  varint  cpt（PC 渠道为 1）
//	  2  string  当前毫秒时间戳 + 16 位十六进制随机串（29 字节）
//	  3  varint  平台，PC = 3
//	  4  string  app_key（0WIN0GIA035UNMF7）
//	  5  string  灯塔 SDK 版本（5.1.4.3）
//	  6  string  宿主程序版本
//	  7  string  系统描述（"Windows Windows 10 Pro,level 10.0.26300"）
//	  8  string  OEM 厂商占位
//	  9  string  空
//	  10 string  设备 guid（32 位十六进制，账号独立）
//	  11 string  宿主进程名
//	  12 string  网络类型（net_6）
//	  13 varint  固定 1
//
//	field 2 设备画像（Windows 硬件与系统遥测，字段 1-55，全部字符串，
//	除 49 为 varint）：
//	  1   主机名            2   宿主程序完整路径
//	  3   "0"               4   计算机名
//	  5   系统制造商        6   架构（AMD64）
//	  7   CPU 品牌串        8   CPU family
//	  9   CPU model hex     10  系统安装时间
//	  11  主板厂商          12  主板型号
//	  13  BIOS 厂商         14  BIOS 版本
//	  15  BIOS 日期         16  键盘布局
//	  17  时区名            18  物理内存字节数
//	  19  虚拟内存字节数    20  首网卡 MAC（12 位）
//	  21  卷 GUID           22  磁盘型号
//	  23  磁盘固件版本      24  CPU 名称
//	  25  CPU 特征 ID       26  Windows 产品 ID
//	  27  MachineGuid       28  UUID
//	  29  序列号占位        30  SMBIOS UUID
//	  32  32 位大写十六进制 33/34 UUID
//	  35  时间              36  事件日志摘要（id,timestamp;…）
//	  38  "0"               40  "0"
//	  41  磁盘总字节数      42  网卡列表（name,type,mac;…）
//	  43  磁盘总线描述      44  数字串
//	  45  k1-k6 时间戳      48  局域网 IP
//	  49  varint 2          50  浏览器/GPU 遥测 JSON
//	  54  "{}"              55  "{}"
//
// 响应 protobuf：field 1 = qimei36（36 位十六进制，PC 型第 25-28 位为
// "3000"），field 2 = guid 回显（请求头 1.10 填 guid 时服务端完成绑定），
// field 3 = 56 位十六进制设备令牌。

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"time"

	"yyb_go/internal/doh"
)

// ---------------------------------------------------------------------------
// 最小 protobuf wire 编解码
// ---------------------------------------------------------------------------

func qimeiAppendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func qimeiAppendFieldBytes(b []byte, num int, val []byte) []byte {
	b = qimeiAppendVarint(b, uint64(num)<<3|2)
	b = qimeiAppendVarint(b, uint64(len(val)))
	return append(b, val...)
}

func qimeiAppendFieldString(b []byte, num int, s string) []byte {
	return qimeiAppendFieldBytes(b, num, []byte(s))
}

func qimeiAppendFieldVarint(b []byte, num int, v uint64) []byte {
	b = qimeiAppendVarint(b, uint64(num)<<3|0)
	return qimeiAppendVarint(b, v)
}

func qimeiAppendFieldMessage(b []byte, num int, msg []byte) []byte {
	return qimeiAppendFieldBytes(b, num, msg)
}

type qimeiPBField struct {
	Num    int
	Wire   byte
	Varint uint64
	Bytes  []byte
}

func qimeiParseFields(data []byte) ([]qimeiPBField, error) {
	var fields []qimeiPBField
	i := 0
	for i < len(data) {
		tag, n := binary.Uvarint(data[i:])
		if n <= 0 {
			return nil, fmt.Errorf("protobuf tag 解码失败（偏移 %d）", i)
		}
		i += n
		num, wire := int(tag>>3), byte(tag&0x7)
		switch wire {
		case 0:
			v, n2 := binary.Uvarint(data[i:])
			if n2 <= 0 {
				return nil, fmt.Errorf("protobuf varint 解码失败（字段 %d）", num)
			}
			i += n2
			fields = append(fields, qimeiPBField{Num: num, Wire: 0, Varint: v})
		case 2:
			l, n2 := binary.Uvarint(data[i:])
			if n2 <= 0 {
				return nil, fmt.Errorf("protobuf 长度解码失败（字段 %d）", num)
			}
			i += n2
			if l > uint64(len(data)-i) {
				return nil, fmt.Errorf("protobuf 字段 %d 长度越界", num)
			}
			fields = append(fields, qimeiPBField{Num: num, Wire: 2, Bytes: data[i : i+int(l)]})
			i += int(l)
		default:
			return nil, fmt.Errorf("protobuf 不支持的 wire 类型 %d（字段 %d）", wire, num)
		}
	}
	return fields, nil
}

func qimeiFieldByNum(fields []qimeiPBField, num int) (qimeiPBField, bool) {
	for _, f := range fields {
		if f.Num == num {
			return f, true
		}
	}
	return qimeiPBField{}, false
}

// ---------------------------------------------------------------------------
// 画像构造（按 guid 确定性生成：同账号重签画像稳定，服务端返回同一 qimei36）
// ---------------------------------------------------------------------------

func qimeiGuidSeed(guid string) int64 {
	sum := sha256.Sum256([]byte("yyb:qimei-profile:" + strings.ToLower(guid)))
	return int64(binary.LittleEndian.Uint64(sum[:8]))
}

func qimeiRandHex(rng *rand.Rand, nBytes int) string {
	b := make([]byte, nBytes)
	for i := range b {
		b[i] = byte(rng.Intn(256))
	}
	return hex.EncodeToString(b)
}

type qimeiCPUModel struct {
	Brand, Name, Family, Model, Feature string
}

var qimeiCPUPool = []qimeiCPUModel{
	{"Intel64 Family 6 Model 183 Stepping 1, GenuineIntel", "13th Gen Intel(R) Core(TM) i7-13700K", "6", "b701", "BFEBFBFF000B0671"},
	{"Intel64 Family 6 Model 186 Stepping 3, GenuineIntel", "13th Gen Intel(R) Core(TM) i5-13400", "6", "b903", "BFEBFBFF000B0671"},
	{"Intel64 Family 6 Model 158 Stepping 10, GenuineIntel", "Intel(R) Core(TM) i7-9700 CPU @ 3.00GHz", "6", "9e0a", "BFEBFBFF000906EA"},
	{"Intel64 Family 6 Model 167 Stepping 1, GenuineIntel", "11th Gen Intel(R) Core(TM) i5-11400F", "6", "a701", "BFEBFBFF000A0671"},
	{"AMD64 Family 25 Model 33 Stepping 2, AuthenticAMD", "AMD Ryzen 5 5600X 6-Core Processor", "25", "2102", "178BFBFF00A20F10"},
	{"AMD64 Family 25 Model 80 Stepping 0, AuthenticAMD", "AMD Ryzen 7 5700X 8-Core Processor", "25", "5000", "178BFBFF00A20F10"},
}

var qimeiManufacturerPool = []string{
	"ASUS", "ASUSTeK COMPUTER INC.", "Gigabyte Technology Co., Ltd.",
	"Micro-Star International Co., Ltd.", "ASRock", "Colorful",
}

var qimeiBoardPool = []struct{ Vendor, Product string }{
	{"ASUS", "System Product Name"},
	{"ASUSTeK COMPUTER INC.", "PRIME B760M-A D4"},
	{"Gigabyte Technology Co., Ltd.", "B650M DS3H"},
	{"Micro-Star International Co., Ltd.", "PRO B760M-P DDR4"},
	{"ASRock", "B550M Steel Legend"},
}

var qimeiBIOSPool = []struct{ Vendor, Version, Date string }{
	{"American Megatrends Inc.", "1836", "04/16/2026"},
	{"American Megatrends Inc.", "3602", "09/07/2025"},
	{"American Megatrends Inc.", "2423", "02/11/2026"},
	{"Insyde Corp.", "1.13.0", "07/22/2025"},
}

var qimeiOSPool = []string{
	"Windows Windows 10 Pro,level 10.0.26300",
	"Windows Windows 10 Home,level 10.0.19045",
	"Windows Windows 11 Pro,level 10.0.22631",
	"Windows Windows 11 Home,level 10.0.22000",
}

type qimeiDiskModel struct{ Name, Firmware string }

var qimeiDiskPool = []qimeiDiskModel{
	{"Samsung SSD 980 PRO 1TB", "5B2QGXA7"},
	{"WDC WD10EZEX-08WN4A0", "01.01A01"},
	{"KIOXIA EXCERIA NVMe SSD 512GB", "AGHA4101"},
	{"Kingston SA400S37240G", "SBFK25D1"},
	{"HFM001GD3JX016N", "H5018B10"},
	{"SanDisk SDSSDA-1T00", "411100RL"},
}

type qimeiGPUModel struct{ Name, PCI string }

var qimeiGPUPool = []qimeiGPUModel{
	{"Intel(R) UHD Graphics 770", `PCI\VEN_8086&DEV_A780&SUBSYS_88821043&REV_04`},
	{"NVIDIA GeForce RTX 4060", `PCI\VEN_10DE&DEV_2882&SUBSYS_40601849&REV_A1`},
	{"AMD Radeon(TM) Graphics", `PCI\VEN_1002&DEV_1638&SUBSYS_16381002&REV_C6`},
	{"NVIDIA GeForce GTX 1660 SUPER", `PCI\VEN_10DE&DEV_21C4&SUBSYS_37071458&REV_A1`},
}

var qimeiResolutionPool = []string{"2560x1440", "1920x1080", "3840x2160", "2560x1080"}
var qimeiChromePool = []string{"159.0.8154.59", "131.0.6778.86", "138.0.7204.97"}
var qimeiEdgePool = []string{"159.0.4402.55", "131.0.2903.112", "138.0.3351.83"}

var qimeiAdapterPool = []struct {
	Name string
	Type int
}{
	{"Intel(R) Ethernet Controller I226-V", 6},
	{"Realtek PCIe GbE Family Controller", 6},
	{"Intel(R) Wi-Fi 6E AX211 160MHz", 71},
	{"Bluetooth Device (Personal Area Network)", 6},
	{"Tailscale Tunnel", 53},
	{"VMware Virtual Ethernet Adapter for VMnet1", 6},
	{"Microsoft Wi-Fi Direct Virtual Adapter", 71},
}

var qimeiHostnames = []string{"32652", "DESKTOP-8F2K1QA", "DESKTOP-J41LM7C", "LAPTOP-VN08T3R"}

var qimeiSerialPlaceholders = []string{
	"System Serial Number", "To be filled by O.E.M.", "Default string",
}

func qimeiPick[T any](rng *rand.Rand, pool []T) T {
	return pool[rng.Intn(len(pool))]
}

func qimeiUUID(rng *rand.Rand, upper bool) string {
	var b [16]byte
	for i := range b {
		b[i] = byte(rng.Intn(256))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	s := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	if upper {
		return strings.ToUpper(s)
	}
	return s
}

// buildAppstoreQimeiProfile 生成 cpt=1 注册明文 protobuf。画像字段由 guid
// 确定性生成（时间戳字段除外），同一账号重签时画像字节稳定。
func buildAppstoreQimeiProfile(guid string) []byte {
	rng := rand.New(rand.NewSource(qimeiGuidSeed(guid)))
	guid = strings.ToLower(guid)

	cpu := qimeiPick(rng, qimeiCPUPool)
	board := qimeiPick(rng, qimeiBoardPool)
	bios := qimeiPick(rng, qimeiBIOSPool)
	disk := qimeiPick(rng, qimeiDiskPool)
	gpu := qimeiPick(rng, qimeiGPUPool)
	osDesc := qimeiPick(rng, qimeiOSPool)
	manufacturer := qimeiPick(rng, qimeiManufacturerPool)
	serial := qimeiPick(rng, qimeiSerialPlaceholders)
	resolution := qimeiPick(rng, qimeiResolutionPool)

	// 首网卡 MAC（12 位十六进制），同时作为字段 20。
	firstMAC := qimeiRandHex(rng, 6)
	var adapters []string
	adapters = append(adapters, fmt.Sprintf("%s,%d,%s", qimeiAdapterPool[rng.Intn(2)].Name, 6, firstMAC))
	nExtra := 2 + rng.Intn(3)
	used := map[string]bool{qimeiAdapterPool[rng.Intn(2)].Name: true}
	for i := 0; i < nExtra; i++ {
		a := qimeiPick(rng, qimeiAdapterPool)
		if used[a.Name] {
			continue
		}
		used[a.Name] = true
		adapters = append(adapters, fmt.Sprintf("%s,%d,%s", a.Name, a.Type, qimeiRandHex(rng, 6)))
	}

	// 事件日志摘要：id,timestamp;…（确定性时间戳，epoch 基准 2024 年起）。
	baseSec := int64(1711956367) // 2024-04-01 前后
	var evs []string
	for i := 0; i < 4+rng.Intn(3); i++ {
		id := []int{43, 19, 7024, 7040, 6005, 6006, 1074}[rng.Intn(7)]
		sec := baseSec + int64(rng.Intn(90*24*3600))
		evs = append(evs, fmt.Sprintf("%d,%s", id, time.Unix(sec, 0).Format("2006-01-02 15:04:05")))
	}

	// k1-k6 时间戳（确定性）。
	var ks []string
	for i := 1; i <= 6; i++ {
		ks = append(ks, fmt.Sprintf("k%d:%d", i, baseSec+int64(rng.Intn(30*24*3600))))
	}

	// 字段 50：浏览器/GPU 遥测 JSON（map 序列化按键排序，与真实抓包一致）。
	fifty := map[string]any{
		"edgeid": strings.ToUpper(qimeiRandHex(rng, 16)),
		"gpudn":  gpu.Name,
		"gpupci": gpu.PCI,
		"ov":     "5.1.4.3",
		"war":    resolution,
		"wcv":    qimeiPick(rng, qimeiChromePool),
		"wdl":    []int{45056, 65536, 24576}[rng.Intn(3)],
		"wev":    qimeiPick(rng, qimeiEdgePool),
		"wlr":    resolution,
		"wlt":    1,
		"wmc":    1,
		"wnp":    []int{8, 16, 24}[rng.Intn(3)],
		"wot":    0,
		"wpr":    resolution,
		"wul":    "zh-CN",
	}
	fiftyJSON, _ := json.Marshal(fifty)

	physMem := []string{"17179869184", "34359738368", "68719476736"}[rng.Intn(3)]
	diskBytes := []string{"500107862016", "1000204886016", "2000398934016"}[rng.Intn(3)]

	installTime := time.Unix(baseSec+int64(rng.Intn(365*24*3600)), 0).Format("2006-01-02 15:04:05")
	biosTime := time.Unix(baseSec+int64(rng.Intn(365*24*3600)), 0).Format("2006-01-02 15:04:05")

	var header []byte
	header = qimeiAppendFieldVarint(header, 1, 1)
	header = qimeiAppendFieldString(header, 2, fmt.Sprintf("%d%s", timeNowMillis(), qimeiRandHex(rng, 8)))
	header = qimeiAppendFieldVarint(header, 3, 3)
	header = qimeiAppendFieldString(header, 4, qimeiAppKey)
	header = qimeiAppendFieldString(header, 5, "5.1.4.3")
	header = qimeiAppendFieldString(header, 6, "5.10.8300.6980")
	header = qimeiAppendFieldString(header, 7, osDesc)
	header = qimeiAppendFieldString(header, 8, "To be filled by O.E.M.")
	header = qimeiAppendFieldString(header, 9, "")
	header = qimeiAppendFieldString(header, 10, guid)
	header = qimeiAppendFieldString(header, 11, "AndrowsStore.exe")
	header = qimeiAppendFieldString(header, 12, "net_6")
	header = qimeiAppendFieldVarint(header, 13, 1)

	var pb []byte
	pb = qimeiAppendFieldString(pb, 1, qimeiPick(rng, qimeiHostnames))
	pb = qimeiAppendFieldString(pb, 2, `C:\Program Files\Tencent\Androws\Application\5.10.8300.6980\AndrowsStore.exe`)
	pb = qimeiAppendFieldString(pb, 3, "0")
	pb = qimeiAppendFieldString(pb, 4, strings.ToUpper(qimeiRandHex(rng, 2)))
	pb = qimeiAppendFieldString(pb, 5, manufacturer)
	pb = qimeiAppendFieldString(pb, 6, "AMD64")
	pb = qimeiAppendFieldString(pb, 7, cpu.Brand)
	pb = qimeiAppendFieldString(pb, 8, cpu.Family)
	pb = qimeiAppendFieldString(pb, 9, cpu.Model)
	pb = qimeiAppendFieldString(pb, 10, installTime)
	pb = qimeiAppendFieldString(pb, 11, board.Vendor)
	pb = qimeiAppendFieldString(pb, 12, board.Product)
	pb = qimeiAppendFieldString(pb, 13, bios.Vendor)
	pb = qimeiAppendFieldString(pb, 14, bios.Version)
	pb = qimeiAppendFieldString(pb, 15, bios.Date)
	pb = qimeiAppendFieldString(pb, 16, "Chinese (Simplified) - US Keyboard;")
	pb = qimeiAppendFieldString(pb, 17, "中国标准时间")
	pb = qimeiAppendFieldString(pb, 18, physMem)
	pb = qimeiAppendFieldString(pb, 19, "140737488224256")
	pb = qimeiAppendFieldString(pb, 20, firstMAC)
	pb = qimeiAppendFieldString(pb, 21, fmt.Sprintf("%s_%s_%s_%s.", qimeiRandHex(rng, 2), qimeiRandHex(rng, 2), qimeiRandHex(rng, 2), qimeiRandHex(rng, 2)))
	pb = qimeiAppendFieldString(pb, 22, disk.Name)
	pb = qimeiAppendFieldString(pb, 23, disk.Firmware)
	pb = qimeiAppendFieldString(pb, 24, cpu.Name)
	pb = qimeiAppendFieldString(pb, 25, cpu.Feature)
	pb = qimeiAppendFieldString(pb, 26, fmt.Sprintf("00%03d-%05d-%05d-AA%03d", rng.Intn(1000), rng.Intn(100000), rng.Intn(100000), rng.Intn(1000)))
	pb = qimeiAppendFieldString(pb, 27, qimeiUUID(rng, false))
	pb = qimeiAppendFieldString(pb, 28, qimeiUUID(rng, true))
	pb = qimeiAppendFieldString(pb, 29, serial)
	pb = qimeiAppendFieldString(pb, 30, qimeiUUID(rng, true))
	pb = qimeiAppendFieldString(pb, 32, strings.ToUpper(qimeiRandHex(rng, 16)))
	pb = qimeiAppendFieldString(pb, 33, qimeiUUID(rng, true))
	pb = qimeiAppendFieldString(pb, 34, qimeiUUID(rng, true))
	pb = qimeiAppendFieldString(pb, 35, biosTime)
	pb = qimeiAppendFieldString(pb, 36, strings.Join(evs, ";")+";")
	pb = qimeiAppendFieldString(pb, 38, "0")
	pb = qimeiAppendFieldString(pb, 40, "0")
	pb = qimeiAppendFieldString(pb, 41, diskBytes)
	pb = qimeiAppendFieldString(pb, 42, strings.Join(adapters, ";")+";")
	pb = qimeiAppendFieldString(pb, 43, "NVMe "+disk.Name)
	pb = qimeiAppendFieldString(pb, 44, fmt.Sprintf("%d", int64(100000000000000000)+rng.Int63n(89999999999999999)))
	pb = qimeiAppendFieldString(pb, 45, strings.Join(ks, ";")+";")
	pb = qimeiAppendFieldString(pb, 48, fmt.Sprintf("192.168.%d.%d", 0+rng.Intn(32), 2+rng.Intn(250)))
	pb = qimeiAppendFieldVarint(pb, 49, 2)
	pb = qimeiAppendFieldString(pb, 50, string(fiftyJSON))
	pb = qimeiAppendFieldString(pb, 54, "{}")
	pb = qimeiAppendFieldString(pb, 55, "{}")

	var out []byte
	out = qimeiAppendFieldMessage(out, 1, header)
	out = qimeiAppendFieldMessage(out, 2, pb)
	return out
}

// ---------------------------------------------------------------------------
// 响应解析与签发编排
// ---------------------------------------------------------------------------

// appstoreMintedQimei 是一次成功签发的设备身份。
type appstoreMintedQimei struct {
	Qimei36 string
	GUID    string
	Token   string
}

// parseQimeiMintResponse 解析 snowflake cpt=1 响应明文 protobuf。
func parseQimeiMintResponse(plain []byte) (qimei36, guidEcho, token string, err error) {
	fields, perr := qimeiParseFields(plain)
	if perr != nil {
		return "", "", "", perr
	}
	if f, ok := qimeiFieldByNum(fields, 1); ok && f.Wire == 2 {
		qimei36 = string(f.Bytes)
	}
	if f, ok := qimeiFieldByNum(fields, 2); ok && f.Wire == 2 {
		guidEcho = string(f.Bytes)
	}
	if f, ok := qimeiFieldByNum(fields, 3); ok && f.Wire == 2 {
		token = string(f.Bytes)
	}
	if qimei36 == "" {
		return "", "", "", fmt.Errorf("snowflake 响应缺少 qimei36 字段")
	}
	return qimei36, guidEcho, token, nil
}

// mintPCQimei36Fn 是签发入口的包内 hook，测试可替换。
var mintPCQimei36Fn = MintPCQimei36

// MintPCQimei36 通过 snowflake cpt=1 为 guid 签发独立的真实 PC 型 qimei36。
// 带重试与退避；画像按 guid 确定性生成，重签稳定返回同一枚 qimei36。
func MintPCQimei36(ctx context.Context, guid string, client *http.Client) (*appstoreMintedQimei, error) {
	guid = strings.ToLower(strings.TrimSpace(guid))
	if len(guid) != 32 {
		return nil, fmt.Errorf("签发 qimei36 需要 32 位设备 guid，实为 %d 位", len(guid))
	}
	if client == nil {
		client = defaultQimeiHTTPClient
	}
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		minted, err := mintPCQimei36Once(ctx, guid, client)
		if err == nil {
			return minted, nil
		}
		lastErr = err
		select {
		case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("签发应用宝设备 qimei36 失败: %w", lastErr)
}

func mintPCQimei36Once(ctx context.Context, guid string, client *http.Client) (*appstoreMintedQimei, error) {
	req, err := buildQimeiCpt1(buildAppstoreQimeiProfile(guid))
	if err != nil {
		return nil, err
	}
	resp, plain, err := doQimeiCpt1(ctx, req, client)
	if err != nil {
		return nil, err
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("snowflake 返回 code=%d", resp.Code)
	}
	q36, _, token, err := parseQimeiMintResponse(plain)
	if err != nil {
		return nil, err
	}
	q36 = strings.ToLower(q36)
	if !IsPCAppstoreQimei36(q36) {
		return nil, fmt.Errorf("snowflake 返回非 PC 型 qimei36: %s", q36)
	}
	return &appstoreMintedQimei{Qimei36: q36, GUID: guid, Token: token}, nil
}

// qimeiProxyHTTPClient 按账号代理配置构造签发请求使用的 HTTP 客户端。
// 支持 http/http-connect 与 socks5/socks5h；无代理时保留环境代理（HTTPS_PROXY 等）并走直连。
// 两种路径都挂载 DoH 回退拨号：本地 DNS 被广告过滤/劫持把 snowflake.qq.com 解析为
// 0.0.0.0、0.0.0.1、:: 等占位地址时，自动通过 HTTPS DoH 解析真实 IP 直连，保留 TLS SNI/Host 校验。
// 显式配置代理时只回退解析代理服务器自身地址，目标站请求仍经代理出口发出。
func qimeiProxyHTTPClient(proxyValue string, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = appstoreRegisterTimeout
	}
	transport := doh.WrapTransport(http.DefaultTransport.(*http.Transport).Clone())
	client := &http.Client{Timeout: timeout, Transport: transport}

	proxyValue = strings.TrimSpace(proxyValue)
	if proxyValue == "" {
		return client
	}
	normalized, err := normalizeEnvSubscribeProxy(proxyValue)
	if err != nil {
		return client
	}
	normalized = strings.Replace(normalized, "http-connect://", "http://", 1)
	normalized = strings.Replace(normalized, "socks5h://", "socks5://", 1)
	proxyURL, err := url.Parse(normalized)
	if err != nil {
		return client
	}
	transport.Proxy = http.ProxyURL(proxyURL)
	return client
}
