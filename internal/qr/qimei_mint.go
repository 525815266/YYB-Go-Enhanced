package qr

// Independent qimei cpt=1 (/ola/v2) registration client.
//
// Protocol recovered from qimei.dll 5.1.4.3 + native capture (2026-12-19):
//   ky  = base64(RSA_PKCS1v15(l2key||l2iv))
//   pms = base64(AES_CBC(0300000001 || AES_CBC(profile, L1_KEY, L1_IV), l2key, l2iv))
//   sn  = 4c438510 || M[4] || C[5] || BE32(X) || final || 8 zero bytes
//   M   = MD5(cpt||ky||pms||tm||nn)
//   C   = M XOR ChaCha20(key=LE32(X)+28 zero bytes, nonce=LE64(0x65a4e57fef44a2a3), ctr=0)
//   tail8  = 28 C[5] 47 2b M[4] 2c 4c 4b
//   second = M[0:4] || X>>24 || 000000 || C[1:5] || 78563412
//   final  = MD5(PREFIX||tail8) XOR (tail8||tail8) XOR second

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	qimeiPubKeyB64 = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEApLEpcsiHA/PE4MKl7WS7r11RijhytmEQH8jaY3nKhvq/KC29yEpJVAu+/" +
		"asRp9mpoxCAiaTxJynVZMw5amwe24ff0Eau/MLCcfG9jFq8fp0LJwXmKtJuwha2hVr6zhW1+Q1h8f3T9hu+QMZTRxqQnIY1mjqDY1/" +
		"ARAK2hMzS+uoB+COosppWgFxOcQhzkjcM7Oa0RO+rSaatWsgBrKspVEXFMYfHS+awD8qGXZyyOVaiDNvXgLfPecJerKCOFdujwR3isg" +
		"tEEe8yyRryUm1FZgdIi8e+t23Lp0XDDB6LCox7DWLKmRjQ5K/5R7+HmSwNLANkw6yTUuLtYcoMY2nOUwIDAQAB"
	qimeiAppKey = "0WIN0GIA035UNMF7"
	qimeiUA     = "Mozilla/5.0 (Windows NT 6.1; Win64; x64; rv:89.0) Gecko/20100101 Firefox/89.0"
)

// qimeiURL 是 snowflake 注册端点；var 以便测试指向本地 mock 服务端。
var qimeiURL = "https://snowflake.qq.com/ola/v2"

var (
	qimeiL1Key  = []byte{0xFF, 0x80, 0x20, 0x03, 0xF6, 0x7F, 0x55, 0xBE, 0x8B, 0x53, 0x5A, 0x97, 0xB0, 0x1B, 0x45, 0x9D}
	qimeiL1IV   = []byte{0xB8, 0x22, 0x19, 0x69, 0xC2, 0x7A, 0x80, 0x19, 0xD5, 0x33, 0xB1, 0x39, 0xAD, 0xE7, 0x1B, 0xCC}
	qimeiSNSalt = []byte{0xB4, 0x35, 0xB4, 0x06, 0x9B, 0x69, 0xAD, 0x11, 0xED, 0x30, 0x96, 0x51, 0xF7, 0xDB, 0xFA, 0x2D}
	qimeiNonce  = []byte{0xa3, 0xa2, 0x44, 0xef, 0x7f, 0xe5, 0xa4, 0x65} // LE64(0x65a4e57fef44a2a3)
)

func qimeiPKCS7(data []byte) []byte {
	n := aes.BlockSize - len(data)%aes.BlockSize
	return append(append([]byte{}, data...), bytes.Repeat([]byte{byte(n)}, n)...)
}

func qimeiUnPKCS7(data []byte) []byte {
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return data
	}
	n := int(data[len(data)-1])
	if n < 1 || n > aes.BlockSize || n > len(data) {
		return data
	}
	for _, b := range data[len(data)-n:] {
		if int(b) != n {
			return data
		}
	}
	return data[:len(data)-n]
}

func qimeiAESEnc(data, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := qimeiPKCS7(data)
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, plain)
	return out, nil
}

func qimeiAESDec(data, key, iv []byte) ([]byte, error) {
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("ciphertext not aligned")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	return qimeiUnPKCS7(out), nil
}

func rotl32(v, n uint32) uint32 { return (v << n) | (v >> (32 - n)) }

// qimeiChaChaBlock implements the original ChaCha20 block function with a
// 64-bit nonce and 64-bit counter (state layout used by qimei.dll).
func qimeiChaChaBlock(key, nonce []byte, counter uint64) []byte {
	st := make([]uint32, 16)
	const0 := []byte("expand 32-byte k")
	for i := 0; i < 4; i++ {
		st[i] = binary.LittleEndian.Uint32(const0[4*i : 4*i+4])
	}
	for i := 0; i < 8; i++ {
		st[4+i] = binary.LittleEndian.Uint32(key[4*i : 4*i+4])
	}
	st[12] = uint32(counter)
	st[13] = uint32(counter >> 32)
	st[14] = binary.LittleEndian.Uint32(nonce[0:4])
	st[15] = binary.LittleEndian.Uint32(nonce[4:8])
	x := append([]uint32{}, st...)
	qr := func(a, b, c, d int) {
		x[a] += x[b]
		x[d] = rotl32(x[d]^x[a], 16)
		x[c] += x[d]
		x[b] = rotl32(x[b]^x[c], 12)
		x[a] += x[b]
		x[d] = rotl32(x[d]^x[a], 8)
		x[c] += x[d]
		x[b] = rotl32(x[b]^x[c], 7)
	}
	for i := 0; i < 10; i++ {
		qr(0, 4, 8, 12)
		qr(1, 5, 9, 13)
		qr(2, 6, 10, 14)
		qr(3, 7, 11, 15)
		qr(0, 5, 10, 15)
		qr(1, 6, 11, 12)
		qr(2, 7, 8, 13)
		qr(3, 4, 9, 14)
	}
	out := make([]byte, 64)
	for i := 0; i < 16; i++ {
		binary.LittleEndian.PutUint32(out[4*i:4*i+4], x[i]+st[i])
	}
	return out
}

// makeQimeiSN builds the 34-byte sn (68 hex chars). X is the microsecond value;
// pass 0 to derive a random one consistent with tm.
func makeQimeiSN(cpt, ky, pms, tm, nn string, X uint32) string {
	sum := md5.Sum([]byte(cpt + ky + pms + tm + nn))
	M := sum[:]
	if X == 0 {
		var b [1]byte
		_, _ = rand.Read(b[:])
		// X//1000 must equal tm%1000 (server cross-checks the microsecond field)
		tmMs, err := strconv.ParseInt(tm, 10, 64)
		if err != nil {
			tmMs = timeNowMillis()
		}
		X = uint32((tmMs%1000)*1000) + uint32(b[0])%1000
	}
	var key [32]byte
	binary.LittleEndian.PutUint32(key[:4], X)
	ks := qimeiChaChaBlock(key[:], qimeiNonce, 0)
	C := make([]byte, 16)
	for i := range C {
		C[i] = M[i] ^ ks[i]
	}
	tail8 := []byte{0x28, C[5], 0x47, 0x2b, M[4], 0x2c, 0x4c, 0x4b}
	second := append([]byte{}, M[0:4]...)
	second = append(second, byte(X>>24), 0, 0, 0)
	second = append(second, C[1:5]...)
	second = append(second, 0x78, 0x56, 0x34, 0x12)
	t := md5.Sum(append(append([]byte{}, qimeiSNSalt...), tail8...))
	final := make([]byte, 16)
	for i := range final {
		final[i] = t[i] ^ tail8[i%8] ^ second[i]
	}
	sn := []byte{0x4c, 0x43, 0x85, 0x10, M[4], C[5]}
	var xb [4]byte
	binary.BigEndian.PutUint32(xb[:], X)
	sn = append(sn, xb[:]...)
	sn = append(sn, final...)
	sn = append(sn, make([]byte, 8)...)
	return hex.EncodeToString(sn)
}

func timeNowMillis() int64 { return time.Now().UnixMilli() }

type qimeiCpt1Body struct {
	Cpt string `json:"cpt"`
	Ext string `json:"ext"`
	Ky  string `json:"ky"`
	NN  string `json:"nn"`
	Pms string `json:"pms"`
	SN  string `json:"sn"`
	Tm  string `json:"tm"`
}

type qimeiMintResult struct {
	Body  qimeiCpt1Body
	L2Key []byte
	L2IV  []byte
}

// buildQimeiCpt1 constructs a full cpt=1 registration request for the given
// plaintext protobuf device profile.
// qimeiServerPubKeyB64 可在测试中替换为自建密钥对的公钥（DER base64），
// 以便用本地 mock 服务端做端到端加解密验证。
var qimeiServerPubKeyB64 = qimeiPubKeyB64

func buildQimeiCpt1(profile []byte) (*qimeiMintResult, error) {
	der, err := base64.StdEncoding.DecodeString(qimeiServerPubKeyB64)
	if err != nil {
		return nil, err
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("not an RSA public key")
	}
	l2key := make([]byte, 16)
	l2iv := make([]byte, 16)
	if _, err = rand.Read(l2key); err != nil {
		return nil, err
	}
	if _, err = rand.Read(l2iv); err != nil {
		return nil, err
	}
	secret := append(append([]byte{}, l2key...), l2iv...)
	kyBytes, err := rsa.EncryptPKCS1v15(rand.Reader, pub, secret)
	if err != nil {
		return nil, err
	}
	ky := base64.StdEncoding.EncodeToString(kyBytes)
	l1, err := qimeiAESEnc(profile, qimeiL1Key, qimeiL1IV)
	if err != nil {
		return nil, err
	}
	layer1 := append([]byte{0x03, 0x00, 0x00, 0x00, 0x01}, l1...)
	l2, err := qimeiAESEnc(layer1, l2key, l2iv)
	if err != nil {
		return nil, err
	}
	pms := base64.StdEncoding.EncodeToString(l2)
	var nnB [8]byte
	if _, err = rand.Read(nnB[:]); err != nil {
		return nil, err
	}
	tm := fmt.Sprintf("%d", timeNowMillis())
	nn := hex.EncodeToString(nnB[:])
	ext, _ := json.Marshal(map[string]string{"app_key": qimeiAppKey})
	body := qimeiCpt1Body{
		Cpt: "1", Ext: string(ext), Ky: ky, NN: nn, Pms: pms,
		SN: makeQimeiSN("1", ky, pms, tm, nn, 0), Tm: tm,
	}
	return &qimeiMintResult{Body: body, L2Key: l2key, L2IV: l2iv}, nil
}

type qimeiResp struct {
	Code int    `json:"code"`
	Data string `json:"data"`
}

// defaultQimeiHTTPClient 供未显式传入 client 的签发调用复用，带连接池与 DoH 回退拨号。
var defaultQimeiHTTPClient = qimeiProxyHTTPClient("", 15*time.Second)

// doQimeiCpt1 posts the request and decrypts the server response with our l2 key.
func doQimeiCpt1(ctx context.Context, r *qimeiMintResult, client *http.Client) (*qimeiResp, []byte, error) {
	payload, err := json.Marshal(r.Body)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, qimeiURL, bytes.NewReader(payload))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", qimeiUA)
	req.Header.Set("Connection", "Keep-Alive")
	req.Header.Set("Cache-Control", "no-cache")
	if client == nil {
		client = defaultQimeiHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	var out qimeiResp
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, raw, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out.Data == "" {
		return &out, nil, nil
	}
	ct, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return &out, nil, err
	}
	plain, err := qimeiAESDec(ct, r.L2Key, r.L2IV)
	return &out, plain, err
}
