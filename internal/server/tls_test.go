// 日期: 2026-11-29 23:58:12.408
// 作者: Zhai Wenjia

package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeSelfSigned 生成一份自签证书 + 私钥落盘，返回两个路径与证书 PEM。
// ⚠️ 测试里现生成而不是塞固定 PEM：固定 PEM 会在 2026 年后过期，届时测试
// 变成「时间炸弹」，而红的原因与 TLS 逻辑毫无关系。
func writeSelfSigned(t *testing.T) (certPath, keyPath string, certPEM []byte, key *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成私钥失败: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fg-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发证书失败: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	dir := t.TempDir()
	certPath = filepath.Join(dir, "server.crt")
	keyPath = filepath.Join(dir, "server.key")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("写证书失败: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("写私钥失败: %v", err)
	}
	return certPath, keyPath, certPEM, key
}

// TestValidateDataAddr 是「非环回必须 TLS」的判据（SDD AC-01）。
func TestValidateDataAddr(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		tlsOn   bool
		wantErr bool
		why     string
	}{
		{"环回可明文", "127.0.0.1:9090", false, false, "本机开发不该被迫生成证书"},
		{"ipv6环回可明文", "[::1]:9090", false, false, "同上，::1 也是环回"},
		{"全接口无TLS被拒", "0.0.0.0:9090", false, true, "全接口 = 任何网卡都能连，明文等于公开传输"},
		{"空主机无TLS被拒", ":9090", false, true, "空主机等同全接口，Go 的 :port 语义"},
		{"私网无TLS被拒", "10.0.0.5:9090", false, true, "私网也可能被同网段嗅探"},
		{"公网无TLS被拒", "203.0.113.9:9090", false, true, "公网明文是最高危形态"},
		{"全接口有TLS放行", "0.0.0.0:9090", true, false, "有 TLS 才允许对外"},
		{"公网有TLS放行", "203.0.113.9:9090", true, false, "TLS 是放行条件，不是限制"},
		{"非法地址报错", "9090", false, true, "缺主机名要明确报错，不能当 0.0.0.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateDataAddr(c.addr, c.tlsOn)
			if c.wantErr && err == nil {
				t.Fatalf("addr=%q tls=%v 应拒绝（%s），实际放行", c.addr, c.tlsOn, c.why)
			}
			if !c.wantErr && err != nil {
				t.Fatalf("addr=%q tls=%v 应放行（%s），实际拒绝: %v", c.addr, c.tlsOn, c.why, err)
			}
		})
	}
}

// TestBuildTLSConfig 覆盖证书装配的三条：正常、缺文件、mTLS。
func TestBuildTLSConfig(t *testing.T) {
	certPath, keyPath, certPEM, _ := writeSelfSigned(t)

	t.Run("正常装配", func(t *testing.T) {
		cfg, err := BuildTLSConfig(certPath, keyPath, "")
		if err != nil {
			t.Fatalf("应装配成功: %v", err)
		}
		if cfg.MinVersion != tls.VersionTLS12 {
			t.Fatalf("最低版本必须是 TLS1.2，实际 %x", cfg.MinVersion)
		}
		if len(cfg.Certificates) != 1 {
			t.Fatalf("应加载 1 份证书，实际 %d", len(cfg.Certificates))
		}
		if cfg.ClientAuth != tls.NoClientCert {
			t.Fatalf("未给 clientCA 时不该要求客户端证书，实际 %v", cfg.ClientAuth)
		}
	})

	t.Run("缺证书文件报错", func(t *testing.T) {
		if _, err := BuildTLSConfig(filepath.Join(t.TempDir(), "nope.crt"), keyPath, ""); err == nil {
			t.Fatal("证书文件不存在应报错，不能静默起明文")
		}
	})

	t.Run("clientCA开启mTLS", func(t *testing.T) {
		caPath := filepath.Join(t.TempDir(), "client-ca.crt")
		if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
			t.Fatalf("写 CA 失败: %v", err)
		}
		cfg, err := BuildTLSConfig(certPath, keyPath, caPath)
		if err != nil {
			t.Fatalf("应装配成功: %v", err)
		}
		if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
			t.Fatalf("给了 clientCA 必须要求并校验客户端证书，实际 %v", cfg.ClientAuth)
		}
		if cfg.ClientCAs == nil || len(cfg.ClientCAs.Subjects()) != 1 {
			t.Fatal("ClientCAs 应加载到 1 个主体")
		}
	})

	t.Run("clientCA文件损坏报错", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "bad.crt")
		if err := os.WriteFile(bad, []byte("not a pem"), 0o600); err != nil {
			t.Fatalf("写坏 CA 失败: %v", err)
		}
		if _, err := BuildTLSConfig(certPath, keyPath, bad); err == nil {
			t.Fatal("CA 文件无有效证书应报错（否则 mTLS 形同虚设）")
		}
	})
}
