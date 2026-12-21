// Package membership reads a GitHub organization's members, including private
// members, through a GitHub App installation. Only account IDs go to the store.
package membership

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/go-jose/go-jose/v4"
	"golang.org/x/xerrors"

	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet/internal/githubapi"
)

// Config pins the organization by ID because a login can change hands.
// PrivateKey is the App's RSA private key in PEM. Client is optional.
type Config struct {
	BaseURL, AppID, Login string
	OrgID                 int64
	PrivateKey            []byte `json:"-"`
	Client                *http.Client
	Clock                 quartz.Clock
}

// Format keeps the private key out of every fmt verb.
func (Config) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprint(f, "membership.Config{}")
}

// Store replaces an organization's members in one write. It must not let a
// sync with an earlier checkedAt replace a newer one.
type Store interface {
	SaveMembers(ctx context.Context, orgID int64, checkedAt time.Time, ids []int64) error
}

// Syncer reads one organization. Each Sync gets its own installation token.
type Syncer struct {
	base         *url.URL
	appID, login string
	orgID        int64
	signer       jose.Signer
	client       *http.Client
	clock        quartz.Clock
}

// New checks the App and organization settings without calling GitHub.
func New(c Config) (*Syncer, error) {
	base, err := githubapi.ParseBaseURL(c.BaseURL)
	if err != nil {
		return nil, err
	}
	appID, err := strconv.ParseInt(c.AppID, 10, 64)
	switch {
	case err != nil || appID <= 0 || strconv.FormatInt(appID, 10) != c.AppID:
		return nil, xerrors.New("GitHub App ID must be a positive decimal number")
	case !githubapi.ValidOwner(c.Login):
		return nil, xerrors.New("invalid GitHub organization login")
	case c.OrgID <= 0:
		return nil, xerrors.New("GitHub organization ID must be positive")
	case c.Clock == nil:
		return nil, xerrors.New("membership needs a clock")
	}
	key := rsaKey(c.PrivateKey)
	if key == nil || key.N.BitLen() < 2048 {
		return nil, xerrors.New("GitHub App needs a PEM-encoded RSA private key of at least 2048 bits")
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return nil, xerrors.New("cannot sign for the GitHub App")
	}
	client := http.Client{Timeout: 10 * time.Second}
	if c.Client != nil {
		client = *c.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Syncer{
		base: base, appID: c.AppID, login: c.Login, orgID: c.OrgID,
		signer: signer, client: &client, clock: c.Clock,
	}, nil
}

func rsaKey(raw []byte) *rsa.PrivateKey {
	raw = bytes.TrimSpace(raw)
	block, rest := pem.Decode(raw)
	if block == nil || len(rest) > 0 || len(block.Headers) > 0 || !bytes.HasPrefix(raw, []byte("-----BEGIN ")) {
		return nil
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, _ := x509.ParsePKCS1PrivateKey(block.Bytes)
		return key
	case "PRIVATE KEY":
		parsed, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ := parsed.(*rsa.PrivateKey)
		return key
	default:
		return nil
	}
}
