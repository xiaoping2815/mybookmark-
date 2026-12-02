package config

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
)

// DecryptKey 解析 32 字节 hex 密钥（token_enc_key / clipboard_enc_key 通用）。
func DecryptKey(hexKey string) ([]byte, error) {
	b, err := hex.DecodeString(hexKey)
	if err != nil {
		return nil, fmt.Errorf("密钥非法 hex: %w", err)
	}
	if len(b) != 32 {
		return nil, errors.New("密钥长度必须为 32 字节")
	}
	return b, nil
}

// Cipher 用于对称加解密 OAuth token。
type Cipher struct{ aead cipher.AEAD }

// NewCipher 使用 32 字节密钥构造 AES-256-GCM。
func NewCipher(key []byte) (*Cipher, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

// Encrypt 返回 nonce||ciphertext。
func (c *Cipher) Encrypt(plain []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := randRead(nonce); err != nil {
		return nil, err
	}
	return c.aead.Seal(nonce, nonce, plain, nil), nil
}

// Decrypt 解析 nonce||ciphertext。
func (c *Cipher) Decrypt(blob []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(blob) < ns {
		return nil, errors.New("ciphertext too short")
	}
	return c.aead.Open(nil, blob[:ns], blob[ns:], nil)
}
