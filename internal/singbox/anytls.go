package singbox

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"time"
)

// ProtocolAnyTLS 是 AnyTLS(v24 S5)。sing-box 核心自带(不要构建标签),入站按 users[].name 设
// metadata.User,所以能开多出口;用户凭据复用 UUID(当 password),与 Trojan 一样。
//
// 与 VLESS / Trojan 不同,它的 TLS 层有三种模式(TLSMode),REALITY 只是其中之一 ——
// 所以「这个入站用不用 REALITY」要问入站(InboundParams.RealityTLS),不能只问协议。
const ProtocolAnyTLS Protocol = "ANYTLS"

// TLSMode 是 AnyTLS 入站的 TLS 模式。
type TLSMode string

const (
	// TLSModeReality:与 VLESS 同一套握手目标、密钥对、short_id;不需要证书与域名。
	// mihomo 的 anytls 没有 reality-opts,所以这一档进不了 Clash 订阅。
	TLSModeReality TLSMode = "REALITY"
	// TLSModeCert:正式证书(管理员上传证书链与私钥)。客户端按系统 CA 校验、SNI 是证书上的域名。
	TLSModeCert TLSMode = "CERT"
	// TLSModeSelfSigned:面板生成的自签证书。客户端**固定证书**(sing-box 固定公钥、mihomo 固定证书指纹),
	// 不关闭校验 —— 「跳过证书校验」与「固定一张证书」是两件事,前者谁都能冒充。
	TLSModeSelfSigned TLSMode = "SELF_SIGNED"
)

// ParseTLSMode 解析 TLS 模式。空串按 REALITY:与 VLESS / Trojan 的默认一致。
func ParseTLSMode(raw string) (TLSMode, error) {
	switch TLSMode(strings.ToUpper(strings.TrimSpace(raw))) {
	case "", TLSModeReality:
		return TLSModeReality, nil
	case TLSModeCert:
		return TLSModeCert, nil
	case TLSModeSelfSigned:
		return TLSModeSelfSigned, nil
	}
	return "", fmt.Errorf("未知的 TLS 模式 %q(只收 REALITY / CERT / SELF_SIGNED)", raw)
}

// Label 是给人看的名字。
func (m TLSMode) Label() string {
	switch m {
	case TLSModeCert:
		return "正式证书"
	case TLSModeSelfSigned:
		return "自签证书(固定指纹)"
	}
	return "REALITY"
}

// RealityTLS 回答「这个入站的 TLS 是不是 REALITY」:VLESS 与 Trojan 永远是,AnyTLS 看 TLS 模式。
// 握手目标实测、REALITY 密钥对、订阅里的 reality 参数都以它为准。
func (in InboundParams) RealityTLS() bool {
	if in.Protocol == ProtocolAnyTLS {
		mode, _ := ParseTLSMode(string(in.TLSMode))
		return mode == TLSModeReality
	}
	return in.Protocol.UsesReality()
}

// UsesRealityWith 是 RealityTLS 的「协议 + 模式」版本,给手上只有这两列的调用方(表单校验、订阅)用。
func UsesRealityWith(p Protocol, mode string) bool {
	return InboundParams{Protocol: p, TLSMode: TLSMode(mode)}.RealityTLS()
}

// anytlsTLS 是 AnyTLS 入站的 TLS 段。证书与私钥内联(按行拆开),不落成单独的文件:
// 「配置不落盘」只搬 config.json 一个文件,另写一个私钥文件就把凭据留在了磁盘上。
func anytlsTLS(params InboundParams) *InboundTLS {
	if params.RealityTLS() {
		return realityTLS(params)
	}
	return &InboundTLS{
		Enabled:     true,
		ServerName:  params.TLSServerName,
		Certificate: pemLines(params.TLSCertPEM),
		Key:         pemLines(params.TLSKeyPEM),
	}
}

// pemLines 把 PEM 拆成行(sing-box 的 certificate / key 收字符串数组,逐行拼回去)。
func pemLines(s string) []string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func validateAnyTLSParams(in InboundParams) error {
	mode, err := ParseTLSMode(string(in.TLSMode))
	if err != nil {
		return err
	}
	if mode == TLSModeReality {
		if err := validateRealityParams(in); err != nil {
			return err
		}
	} else if err := CheckServerCert(mode, in.TLSServerName, in.TLSCertPEM, in.TLSKeyPEM, false); err != nil {
		return err
	}
	return validateUUIDUsers(in)
}

// tlsModeLabelOf 是配置比对里那一侧 TLS 的说法。
func tlsModeLabelOf(t *InboundTLS) string {
	if t == nil {
		return "(无)"
	}
	if t.Reality != nil {
		return TLSModeReality.Label()
	}
	return "证书"
}

// ---- 证书 ----

// ErrBadCert 是证书或私钥不能用。
var ErrBadCert = errors.New("TLS 证书不可用")

// GenerateSelfSignedCert 生成一张自签证书(ECDSA P-256,十年)。serverName 非空时写进 SAN ——
// 客户端固定的是证书 / 公钥,不校验主机名,所以名字只影响握手里发出去的 SNI。
func GenerateSelfSignedCert(serverName string) (certPEM, keyPEM string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return "", "", err
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: serverName},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if serverName != "" {
		tmpl.DNSNames = []string{serverName}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	return certPEM, keyPEM, nil
}

// leafCert 取 PEM 里的第一张证书(叶子)。
func leafCert(certPEM string) (*x509.Certificate, []*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := []byte(certPEM)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("%w:证书解析失败:%v", ErrBadCert, err)
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, nil, fmt.Errorf("%w:没有找到 PEM 格式的证书(-----BEGIN CERTIFICATE-----)", ErrBadCert)
	}
	return certs[0], certs[1:], nil
}

// CertPublicKeySHA256 是 sing-box certificate_public_key_sha256 要的值:base64(sha256(叶子证书的 SPKI DER))。
// 与 sing-box common/tls.VerifyPublicKeySHA256 的算法逐字一致。
func CertPublicKeySHA256(certPEM string) (string, error) {
	leaf, _, err := leafCert(certPEM)
	if err != nil {
		return "", err
	}
	spki, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil {
		return "", fmt.Errorf("%w:%v", ErrBadCert, err)
	}
	sum := sha256.Sum256(spki)
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

// CertFingerprintSHA256 是 mihomo fingerprint 要的值:叶子证书 DER 的 sha256,小写十六进制。
func CertFingerprintSHA256(certPEM string) (string, error) {
	leaf, _, err := leafCert(certPEM)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(leaf.Raw)
	return hex.EncodeToString(sum[:]), nil
}

// CertNotAfter 是叶子证书的到期时间(给界面显示)。
func CertNotAfter(certPEM string) (time.Time, error) {
	leaf, _, err := leafCert(certPEM)
	if err != nil {
		return time.Time{}, err
	}
	return leaf.NotAfter, nil
}

// ValidateServerName 校验证书模式的 SNI:必须是域名(SNI 里放不了 IP)。
func ValidateServerName(name string) error {
	if name == "" {
		return nil
	}
	if net.ParseIP(name) != nil {
		return fmt.Errorf("TLS 服务器名 %q 不能是 IP —— SNI 里只能放域名;没有域名时留空", name)
	}
	if !domainPattern.MatchString(name) {
		return fmt.Errorf("TLS 服务器名 %q 不是合法域名", name)
	}
	return nil
}

// CheckServerCert 校验证书模式的入站能不能用。
//
// 不论 strict:证书与私钥都在、成对、证书解析得出来,正式证书要有 SNI 域名。这几条渲染期也查 ——
// 不成对的证书会让 sing-box 起不来,整台机器的入口一起断。
//
// strict(保存时)再查:没过期;正式证书覆盖这个域名、并按本机的系统根证书校验整条链 ——
// 正式证书的订阅不带指纹,客户端靠 CA 校验,链不完整或不被信任的话用户连不上,而面板这边一切正常。
// 这几条不放进渲染期:证书过期之后整台机器渲染不出配置,别的入口也跟着下发不了;
// 主控换了机器、根证书库不同,也不该让一份已经保存的配置渲染不出来。
func CheckServerCert(mode TLSMode, serverName, certPEM, keyPEM string, strict bool) error {
	if strings.TrimSpace(certPEM) == "" || strings.TrimSpace(keyPEM) == "" {
		return fmt.Errorf("%w:证书或私钥为空", ErrBadCert)
	}
	if _, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM)); err != nil {
		return fmt.Errorf("%w:证书与私钥不配对或格式不对:%v", ErrBadCert, err)
	}
	leaf, intermediates, err := leafCert(certPEM)
	if err != nil {
		return err
	}
	if err := ValidateServerName(serverName); err != nil {
		return err
	}
	if mode == TLSModeCert && serverName == "" {
		return fmt.Errorf("%w:正式证书要填 SNI 域名(证书上的那个域名)", ErrBadCert)
	}
	if !strict {
		return nil
	}
	now := time.Now()
	if now.After(leaf.NotAfter) {
		return fmt.Errorf("%w:证书已于 %s 过期", ErrBadCert, leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if now.Before(leaf.NotBefore) {
		return fmt.Errorf("%w:证书要到 %s 才生效", ErrBadCert, leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	if mode != TLSModeCert {
		return nil
	}
	if err := leaf.VerifyHostname(serverName); err != nil {
		return fmt.Errorf("%w:证书不覆盖 %s:%v", ErrBadCert, serverName, err)
	}
	pool := x509.NewCertPool()
	for _, c := range intermediates {
		pool.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: serverName, Intermediates: pool, CurrentTime: now}); err != nil {
		return fmt.Errorf("%w:证书链不被系统根证书信任(%v)。客户端按 CA 校验正式证书,这样的证书用户连不上;"+
			"请上传完整的证书链(叶子证书在前,中间证书在后);自签证书请改选「自签证书(固定指纹)」", ErrBadCert, err)
	}
	return nil
}
