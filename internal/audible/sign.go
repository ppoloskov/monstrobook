package audible

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"time"
)

func parsePrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, fmt.Errorf("device private key is not PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse device private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("device private key is not RSA")
	}
	return key, nil
}

func signRequest(method, path string, body []byte, adpToken string, key *rsa.PrivateKey, now time.Time) (map[string]string, error) {
	date := now.UTC().Format("2006-01-02T15:04:05.000Z")
	payload := method + "\n" + path + "\n" + date + "\n" + string(body) + "\n" + adpToken
	sum := sha256.Sum256([]byte(payload))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return nil, fmt.Errorf("sign Audible request: %w", err)
	}
	return map[string]string{
		"x-adp-token":     adpToken,
		"x-adp-alg":       "SHA256withRSA:1.0",
		"x-adp-signature": base64.StdEncoding.EncodeToString(sig) + ":" + date,
	}, nil
}
