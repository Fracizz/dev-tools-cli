package transfer

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"golang.org/x/crypto/scrypt"
	"gopkg.in/yaml.v3"
)

// MinPassphrase 是导出口令的最短长度（字节）。
const MinPassphrase = 12

// Sealed 是加密后的凭据：scrypt 派生密钥，AES-256-GCM 加密。
type Sealed struct {
	Alg   string `yaml:"alg"`
	Salt  []byte `yaml:"salt"`
	Nonce []byte `yaml:"nonce"`
	Data  []byte `yaml:"data"`
}

const sealAlg = "scrypt-32768-8-1+aes-256-gcm"

// Seal 用口令加密内存里的凭据；没有明文凭据时什么也不做。
func (b *Bundle) Seal(passphrase string) error {
	if len(b.plain) == 0 {
		return nil
	}
	if len(passphrase) < MinPassphrase {
		return fmt.Errorf("导出口令至少 %d 个字符", MinPassphrase)
	}
	plain, err := json.Marshal(b.plain)
	if err != nil {
		return fmt.Errorf("序列化凭据：%w", err)
	}
	s := &Sealed{Alg: sealAlg, Salt: make([]byte, 16)}
	if _, err := rand.Read(s.Salt); err != nil {
		return err
	}
	gcm, err := newGCM(passphrase, s.Salt)
	if err != nil {
		return err
	}
	s.Nonce = make([]byte, gcm.NonceSize())
	if _, err := rand.Read(s.Nonce); err != nil {
		return err
	}
	aad, err := b.sealContext()
	if err != nil {
		return err
	}
	s.Data = gcm.Seal(nil, s.Nonce, plain, aad)
	b.Secrets = s
	return nil
}

// Unseal 用口令解出凭据。
func (b *Bundle) Unseal(passphrase string) error {
	if b.Secrets == nil {
		return errors.New("导出文件里没有加密凭据")
	}
	s := b.Secrets
	if s.Alg != sealAlg {
		return fmt.Errorf("不支持的加密算法 %q，请升级 devx", s.Alg)
	}
	gcm, err := newGCM(passphrase, s.Salt)
	if err != nil {
		return err
	}
	if len(s.Nonce) != gcm.NonceSize() {
		return errors.New("加密凭据已损坏")
	}
	aad, err := b.sealContext()
	if err != nil {
		return err
	}
	plain, err := gcm.Open(nil, s.Nonce, s.Data, aad)
	if err != nil {
		return errors.New("解密失败：口令不对，或导出文件在导出后被改动过")
	}
	if err := json.Unmarshal(plain, &b.plain); err != nil {
		return fmt.Errorf("解析凭据：%w", err)
	}
	return nil
}

// sealContext 把密文绑定到目标与 skill 内容：否则改掉文件里的 host，
// 就能让导入方把密码发到别的地址。
func (b *Bundle) sealContext() ([]byte, error) {
	c := *b
	c.Secrets = nil
	out, err := yaml.Marshal(&c)
	if err != nil {
		return nil, fmt.Errorf("序列化导出文件：%w", err)
	}
	return out, nil
}

func newGCM(passphrase string, salt []byte) (cipher.AEAD, error) {
	key, err := scrypt.Key([]byte(passphrase), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return nil, fmt.Errorf("派生密钥：%w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
