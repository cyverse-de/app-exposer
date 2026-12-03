package datastore

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// deJWTLifetime bounds each signed token. terrain checks it when a request
// starts, so a long transfer outlives its token safely.
const deJWTLifetime = 5 * time.Minute

// Signer signs DE JWTs, the X-Iplant-De-Jwt assertions terrain accepts from
// keys in its accepted_keys directory.
type Signer struct {
	signer jose.Signer
}

// NewSigner returns a Signer for an unencrypted PEM RSA private key, PKCS#1
// or PKCS#8. terrain verifies RS256 by default.
func NewSigner(keyFile string) (*Signer, error) {
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("reading the DE JWT signing key: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("the DE JWT signing key file holds no PEM block")
	}
	key, err := parseRSAKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing the DE JWT signing key; it must be an unencrypted RSA key: %w", err)
	}
	return newSigner(key)
}

func parseRSAKey(der []byte) (*rsa.PrivateKey, error) {
	if k, err := x509.ParsePKCS1PrivateKey(der); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("the key is a %T, not RSA", k)
	}
	return rk, nil
}

func newSigner(key *rsa.PrivateKey) (*Signer, error) {
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return nil, err
	}
	return &Signer{signer: s}, nil
}

// Sign returns a DE JWT for user, a short username without its domain.
func (s *Signer) Sign(user string) (string, error) {
	now := time.Now()
	return jwt.Signed(s.signer).Claims(jwt.Claims{
		Subject:  user,
		IssuedAt: jwt.NewNumericDate(now),
		Expiry:   jwt.NewNumericDate(now.Add(deJWTLifetime)),
	}).Serialize()
}
