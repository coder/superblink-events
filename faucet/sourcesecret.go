package faucet

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"

	"golang.org/x/xerrors"
)

// SealedSourceSecret is the signing secret of a source, encrypted to the
// public key of a server. Only the server's WebhookKey opens it.
type SealedSourceSecret struct {
	// PublicKey is the key that Sealed is encrypted to.
	PublicKey []byte
	Sealed    []byte
}

// Validate reports whether a store may keep s.
func (s SealedSourceSecret) Validate() error {
	if len(s.PublicKey) == 0 || len(s.Sealed) == 0 {
		return xerrors.New("a sealed secret needs the key that it is sealed to and its bytes")
	}
	return nil
}

// SealedTo reports whether s is encrypted to publicKey.
func (s SealedSourceSecret) SealedTo(publicKey []byte) bool {
	return bytes.Equal(s.PublicKey, publicKey)
}

// SourceKey is a SourcePublicKey that a server published.
type SourceKey struct {
	PublicKey   []byte
	PublishedAt time.Time
}

// Fingerprint names the key for an operator.
func (k SourceKey) Fingerprint() string {
	sum := sha256.Sum256(k.PublicKey)
	return hex.EncodeToString(sum[:8])
}

// SourceSecret is a secret that a source may sign with.
type SourceSecret struct {
	SealedSourceSecret
	AddedAt time.Time
	// ExpiresAt is when a secret that a rotation replaced stops counting, and
	// zero for the current one.
	ExpiresAt time.Time
}

var (
	// ErrUnknownSourceKey means that no server published the key.
	ErrUnknownSourceKey = xerrors.New("no server has published this key for the secrets of webhook sources")

	errSourceSecretUnreadable = xerrors.New("the sealed secret of the source does not open under this key")
)

// ValidateSourceSecret accepts the Standard Webhooks form, as a subscriber's
// secret has it. The error names the rule and never the value.
func ValidateSourceSecret(secret string) error {
	if _, ok := decodeSecret(secret); !ok {
		return xerrors.Errorf("a webhook secret is %s followed by the base64 of %d to %d bytes", secretPrefix, minSubscriberSecretBytes, maxSubscriberSecretBytes)
	}
	return nil
}

// sourceKeyPair is derived under a label of its own, apart from the keys that
// seal and name what subscribers get.
func (k WebhookKey) sourceKeyPair() (hpke.PrivateKey, error) {
	pair, err := hpke.DHKEM(ecdh.X25519()).DeriveKeyPair(k.derive("faucet source secrets v1"))
	if err != nil {
		return nil, xerrors.Errorf("derive the key pair of source secrets: %w", err)
	}
	return pair, nil
}

// SourcePublicKey is the key that SealSourceSecret takes. It opens nothing.
func (k WebhookKey) SourcePublicKey() ([]byte, error) {
	pair, err := k.sourceKeyPair()
	if err != nil {
		return nil, err
	}
	return pair.PublicKey().Bytes(), nil
}

// sourceSecretInfo binds a sealed secret to its source, so that one copied to
// another source does not open there.
func sourceSecretInfo(sourceID int64) []byte {
	return []byte("faucet source secret v1:" + strconv.FormatInt(sourceID, 10))
}

// SealSourceSecret encrypts the secret of the source to publicKey, the
// SourcePublicKey of the server that is to open it. It calls
// ValidateSourceSecret.
func SealSourceSecret(publicKey []byte, sourceID int64, secret string) (SealedSourceSecret, error) {
	if err := ValidateSourceSecret(secret); err != nil {
		return SealedSourceSecret{}, err
	}
	public, err := hpke.DHKEM(ecdh.X25519()).NewPublicKey(publicKey)
	if err != nil {
		return SealedSourceSecret{}, xerrors.Errorf("read the public key of source secrets: %w", err)
	}
	sealed, err := hpke.Seal(public, hpke.HKDFSHA256(), hpke.AES256GCM(), sourceSecretInfo(sourceID), []byte(secret))
	if err != nil {
		return SealedSourceSecret{}, xerrors.Errorf("seal the secret of the source: %w", err)
	}
	return SealedSourceSecret{PublicKey: bytes.Clone(publicKey), Sealed: sealed}, nil
}

// OpenSourceSecret reverses SealSourceSecret. Its error never contains the
// bytes.
func (k WebhookKey) OpenSourceSecret(sourceID int64, s SealedSourceSecret) (string, error) {
	pair, err := k.sourceKeyPair()
	if err != nil {
		return "", err
	}
	secret, err := hpke.Open(pair, hpke.HKDFSHA256(), hpke.AES256GCM(), sourceSecretInfo(sourceID), s.Sealed)
	if err != nil {
		return "", errSourceSecretUnreadable
	}
	return string(secret), nil
}
