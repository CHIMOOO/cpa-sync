// Package secure protects the master–follower channel with one shared secret.
//
// The secret itself never travels. Requests carry an HMAC over the method,
// path, query, a timestamp and the body; snapshots are sealed with AES-256-GCM.
// A snapshot holds CPA's API keys and upstream credentials, so it stays
// confidential even when the master is reached over plain HTTP.
package secure

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderNode      = "X-Sync-Node"
	HeaderTimestamp = "X-Sync-Timestamp"
	HeaderSignature = "X-Sync-Signature"

	// MaxClockSkew bounds how old or how far ahead a signed request may be.
	MaxClockSkew = 5 * time.Minute
)

// MinSecretLength keeps the shared secret out of brute-force range.
const MinSecretLength = 24

type Keys struct {
	auth []byte
	enc  []byte
}

func Derive(secret string) (Keys, error) {
	secret = strings.TrimSpace(secret)
	if len(secret) < MinSecretLength {
		return Keys{}, errors.New("sync_secret 至少 24 个字符")
	}
	auth, err := hkdf.Key(sha256.New, []byte(secret), []byte("cpa-sync/v1"), "request-signature", 32)
	if err != nil {
		return Keys{}, err
	}
	enc, err := hkdf.Key(sha256.New, []byte(secret), []byte("cpa-sync/v1"), "snapshot-encryption", 32)
	if err != nil {
		return Keys{}, err
	}
	return Keys{auth: auth, enc: enc}, nil
}

func (k Keys) mac(method, pathAndQuery, node string, timestamp int64, body []byte) []byte {
	bodySum := sha256.Sum256(body)
	mac := hmac.New(sha256.New, k.auth)
	for _, part := range []string{method, pathAndQuery, node, strconv.FormatInt(timestamp, 10), hex.EncodeToString(bodySum[:])} {
		mac.Write([]byte(part))
		mac.Write([]byte{0})
	}
	return mac.Sum(nil)
}

// Sign returns the signature header value for one request.
func (k Keys) Sign(method, pathAndQuery, node string, timestamp int64, body []byte) string {
	return hex.EncodeToString(k.mac(method, pathAndQuery, node, timestamp, body))
}

// Verify checks a signature and that the timestamp is recent.
func (k Keys) Verify(method, pathAndQuery, node, timestamp, signature string, body []byte, now time.Time) error {
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return errors.New("请求缺少时间戳")
	}
	skew := now.Sub(time.Unix(ts, 0))
	if skew > MaxClockSkew || skew < -MaxClockSkew {
		return errors.New("两台服务器的时间相差超过 5 分钟，请校准系统时间")
	}
	got, err := hex.DecodeString(signature)
	if err != nil || !hmac.Equal(got, k.mac(method, pathAndQuery, node, ts, body)) {
		return errors.New("签名不对：主端和内网节点的 sync_secret 不一致")
	}
	return nil
}

// Seal encrypts plaintext; the output is base64 text so it travels as a body.
func (k Keys) Seal(plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(k.enc)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, []byte("cpa-sync/snapshot"))
	out := make([]byte, base64.StdEncoding.EncodedLen(len(sealed)))
	base64.StdEncoding.Encode(out, sealed)
	return out, nil
}

func (k Keys) Open(sealed []byte) ([]byte, error) {
	raw := make([]byte, base64.StdEncoding.DecodedLen(len(sealed)))
	n, err := base64.StdEncoding.Decode(raw, sealed)
	if err != nil {
		return nil, errors.New("主端返回的数据无法解码")
	}
	raw = raw[:n]
	block, err := aes.NewCipher(k.enc)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize() {
		return nil, errors.New("主端返回的数据不完整")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte("cpa-sync/snapshot"))
	if err != nil {
		return nil, errors.New("无法解密主端数据：主端和内网节点的 sync_secret 不一致")
	}
	return plain, nil
}

// RandomSecret returns n random bytes as URL-safe text.
func RandomSecret(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}
