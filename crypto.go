package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const masterKeySize = 32

type secretCipher struct {
	aead cipher.AEAD
	key  []byte
}

func loadOrCreateSecretCipher(dataDir string) (*secretCipher, error) {
	keyPath := filepath.Join(dataDir, "master.key")
	key, errRead := os.ReadFile(keyPath)
	if errors.Is(errRead, os.ErrNotExist) {
		key = make([]byte, masterKeySize)
		if _, errRandom := io.ReadFull(rand.Reader, key); errRandom != nil {
			return nil, fmt.Errorf("generate master key: %w", errRandom)
		}
		file, errCreate := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errCreate != nil {
			return nil, fmt.Errorf("create master key: %w", errCreate)
		}
		if _, errWrite := file.Write(key); errWrite != nil {
			_ = file.Close()
			return nil, fmt.Errorf("write master key: %w", errWrite)
		}
		if errSync := file.Sync(); errSync != nil {
			_ = file.Close()
			return nil, fmt.Errorf("sync master key: %w", errSync)
		}
		if errClose := file.Close(); errClose != nil {
			return nil, fmt.Errorf("close master key: %w", errClose)
		}
	} else if errRead != nil {
		return nil, fmt.Errorf("read master key: %w", errRead)
	}
	if len(key) != masterKeySize {
		return nil, fmt.Errorf("master key must contain exactly %d bytes", masterKeySize)
	}
	if errChmod := os.Chmod(keyPath, 0o600); errChmod != nil {
		return nil, fmt.Errorf("protect master key: %w", errChmod)
	}

	block, errAES := aes.NewCipher(key)
	if errAES != nil {
		return nil, fmt.Errorf("create AES cipher: %w", errAES)
	}
	aead, errGCM := cipher.NewGCM(block)
	if errGCM != nil {
		return nil, fmt.Errorf("create AES-GCM cipher: %w", errGCM)
	}
	return &secretCipher{aead: aead, key: append([]byte(nil), key...)}, nil
}

func (c *secretCipher) encrypt(plaintext, aad string) ([]byte, error) {
	if c == nil || c.aead == nil {
		return nil, errors.New("secret cipher is not initialized")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, errRandom := io.ReadFull(rand.Reader, nonce); errRandom != nil {
		return nil, fmt.Errorf("generate nonce: %w", errRandom)
	}
	return c.aead.Seal(nonce, nonce, []byte(plaintext), []byte(aad)), nil
}

func (c *secretCipher) decrypt(ciphertext []byte, aad string) (string, error) {
	if c == nil || c.aead == nil {
		return "", errors.New("secret cipher is not initialized")
	}
	if len(ciphertext) < c.aead.NonceSize() {
		return "", errors.New("encrypted value is truncated")
	}
	nonce := ciphertext[:c.aead.NonceSize()]
	plaintext, errOpen := c.aead.Open(nil, nonce, ciphertext[c.aead.NonceSize():], []byte(aad))
	if errOpen != nil {
		return "", fmt.Errorf("decrypt value: %w", errOpen)
	}
	return string(plaintext), nil
}

func (c *secretCipher) fingerprint(value string) string {
	mac := hmac.New(sha256.New, c.key)
	_, _ = mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}
