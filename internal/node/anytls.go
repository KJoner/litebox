package node

import (
	"encoding/pem"
	"fmt"
	"strings"

	"github.com/litebox/litebox/internal/singbox"
)

// normalizeTLSParams 归一化 AnyTLS 的 TLS 模式与服务器名。协议不是 AnyTLS 时全部清空,
// 与 normalizeSnellParams 清 Snell 那几项同一个道理;REALITY 模式下证书那几项同样清空。
func normalizeTLSParams(p *InboundParams) error {
	if singbox.Protocol(p.Protocol) != singbox.ProtocolAnyTLS {
		p.TLSMode, p.TLSServerName, p.TLSCertPEM, p.TLSKeyPEM, p.TLSRegenerate = "", "", "", "", false
		return nil
	}
	mode, err := singbox.ParseTLSMode(p.TLSMode)
	if err != nil {
		return err
	}
	p.TLSMode = string(mode)
	if mode == singbox.TLSModeReality {
		p.TLSServerName, p.TLSCertPEM, p.TLSKeyPEM, p.TLSRegenerate = "", "", "", false
		return nil
	}
	p.TLSServerName = strings.ToLower(strings.TrimSpace(p.TLSServerName))
	if err := singbox.ValidateServerName(p.TLSServerName); err != nil {
		return err
	}
	cert, err := cleanCertPEM(p.TLSCertPEM)
	if err != nil {
		return err
	}
	key, err := cleanKeyPEM(p.TLSKeyPEM)
	if err != nil {
		return err
	}
	p.TLSCertPEM, p.TLSKeyPEM = cert, key
	return nil
}

// cleanCertPEM 只留证书栏里的 CERTIFICATE 块并重新编码。
//
// 证书栏的内容会明文存库、写进节点配置,而管理员手边最常见的是 fullchain 与私钥合在一起的那个 .pem ——
// 原样收下的话私钥就明文进了库、备份与节点配置(tls.X509KeyPair 会跳过不是证书的块,校验照样通过)。
// 所以混进私钥直接拒绝并说清楚,不悄悄删掉:删掉之后私钥那一栏多半是空的,报错会变成一句让人摸不着头脑的话。
func cleanCertPEM(s string) (string, error) {
	s = normalizePEM(s)
	if s == "" {
		return "", nil
	}
	var out []byte
	rest := []byte(s)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if strings.Contains(b.Type, "PRIVATE KEY") {
			return "", fmt.Errorf("%w:证书栏里混进了私钥(%s),请把私钥单独填在私钥那一栏", singbox.ErrBadCert, b.Type)
		}
		if b.Type == "CERTIFICATE" {
			out = append(out, pem.EncodeToMemory(&pem.Block{Type: b.Type, Bytes: b.Bytes})...)
		}
	}
	if len(out) == 0 {
		return "", fmt.Errorf("%w:证书栏里没有 PEM 格式的证书(-----BEGIN CERTIFICATE-----)", singbox.ErrBadCert)
	}
	return string(out), nil
}

// cleanKeyPEM 只留私钥栏里的第一个私钥块;证书误贴进来的部分丢掉(它们本来就是公开的)。
func cleanKeyPEM(s string) (string, error) {
	s = normalizePEM(s)
	if s == "" {
		return "", nil
	}
	rest := []byte(s)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if strings.Contains(b.Type, "PRIVATE KEY") {
			return string(pem.EncodeToMemory(&pem.Block{Type: b.Type, Headers: b.Headers, Bytes: b.Bytes})), nil
		}
	}
	return "", fmt.Errorf("%w:私钥栏里没有 PEM 格式的私钥(-----BEGIN … PRIVATE KEY-----)", singbox.ErrBadCert)
}

func normalizePEM(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" {
		return ""
	}
	return s + "\n"
}

// resolveTLSCert 定下这次要存的证书与私钥,并在它们有变化时做保存期的完整校验。
//
//   - 填了证书:用它;私钥没填时沿用原来的那把(续期证书常常不换私钥),配不配对由校验回答;
//   - 没填、模式没变、没要求重新生成:保持原来的证书(私钥从不回显,表单上那一栏永远是空的);
//   - 自签模式下没有可用的证书:面板生成一张;
//   - 正式证书模式下没有可用的证书:拒绝。
//
// 证书、私钥、服务器名、模式都没变时不再校验:一张快过期的证书不该让管理员改一下入口名称都保存不了,
// 到期由表单上的到期时间提醒。
func resolveTLSCert(p *InboundParams, cur *Inbound) error {
	mode := singbox.TLSMode(p.TLSMode)
	if singbox.Protocol(p.Protocol) != singbox.ProtocolAnyTLS || mode == singbox.TLSModeReality {
		return nil
	}
	sameMode := cur != nil && cur.Protocol == singbox.ProtocolAnyTLS && cur.TLSMode == p.TLSMode
	switch {
	case p.TLSCertPEM != "":
		if p.TLSKeyPEM == "" {
			if cur == nil || cur.TLSKeyPEM == "" {
				return fmt.Errorf("%w:上传证书时要一并上传私钥", singbox.ErrBadCert)
			}
			p.TLSKeyPEM = cur.TLSKeyPEM
		}
	case p.TLSKeyPEM != "":
		return fmt.Errorf("%w:只填了私钥、没填证书", singbox.ErrBadCert)
	case sameMode && !p.TLSRegenerate && cur.TLSCertPEM != "":
		p.TLSCertPEM, p.TLSKeyPEM = cur.TLSCertPEM, cur.TLSKeyPEM
	case mode == singbox.TLSModeSelfSigned:
		cert, key, err := singbox.GenerateSelfSignedCert(p.TLSServerName)
		if err != nil {
			return fmt.Errorf("生成自签证书: %w", err)
		}
		p.TLSCertPEM, p.TLSKeyPEM = cert, key
	default:
		return fmt.Errorf("%w:正式证书要上传证书链与私钥", singbox.ErrBadCert)
	}
	if sameMode && p.TLSCertPEM == cur.TLSCertPEM && p.TLSKeyPEM == cur.TLSKeyPEM &&
		p.TLSServerName == cur.TLSServerName {
		return nil
	}
	return singbox.CheckServerCert(mode, p.TLSServerName, p.TLSCertPEM, p.TLSKeyPEM, true)
}

// encryptOptional 加密一个可以为空的密文列:空串存空串 —— 加密之后的空串不为空,会被当成一把解不开的密钥。
func (s *Store) encryptOptional(plain, what string) (string, error) {
	if plain == "" {
		return "", nil
	}
	enc, err := s.cipher.Encrypt(plain)
	if err != nil {
		return "", fmt.Errorf("加密%s: %w", what, err)
	}
	return enc, nil
}

// tlsModeAuditLabel 是审计里「TLS 模式」那一栏的写法。
func tlsModeAuditLabel(mode string) string {
	if mode == "" {
		return "—"
	}
	return singbox.TLSMode(mode).Label()
}

// shortFingerprint 只留指纹的前 16 位:审计里写完整的 64 位没人读得完,前 16 位足够对得上。
func shortFingerprint(fp string) string {
	if len(fp) > 16 {
		return fp[:16] + "…"
	}
	if fp == "" {
		return "—"
	}
	return fp
}
