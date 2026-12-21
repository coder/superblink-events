package membership_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/quartz"
	"github.com/coder/superblink-events/faucet/membership"
)

var testKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

func config(t *testing.T) membership.Config {
	t.Helper()
	key, err := testKey()
	require.NoError(t, err)
	return membership.Config{
		BaseURL: "https://example.invalid", AppID: "13", Login: "coder", OrgID: 42,
		PrivateKey: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		Clock:      quartz.NewMock(t),
	}
}

func TestMembershipConfig(t *testing.T) {
	t.Parallel()
	valid := config(t)
	_, err := membership.New(valid)
	require.NoError(t, err)

	key, err := testKey()
	require.NoError(t, err)
	pkcs8 := func(key any) []byte {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		require.NoError(t, err)
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	}
	valid.PrivateKey = pkcs8(key)
	_, err = membership.New(valid)
	require.NoError(t, err)
	_, other, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	notRSA := pkcs8(other)

	for name, change := range map[string]func(*membership.Config){
		"cleartext":      func(c *membership.Config) { c.BaseURL = "http://example.invalid" },
		"query":          func(c *membership.Config) { c.BaseURL += "?hidden-config" },
		"zero app":       func(c *membership.Config) { c.AppID = "0" },
		"negative app":   func(c *membership.Config) { c.AppID = "-13" },
		"nondecimal app": func(c *membership.Config) { c.AppID = "hidden-config" },
		"invalid login":  func(c *membership.Config) { c.Login = "../hidden-config" },
		"zero org":       func(c *membership.Config) { c.OrgID = 0 },
		"no clock":       func(c *membership.Config) { c.Clock = nil },
		"invalid key":    func(c *membership.Config) { c.PrivateKey = []byte("hidden-config") },
		"not RSA":        func(c *membership.Config) { c.PrivateKey = notRSA },
		"extra key":      func(c *membership.Config) { c.PrivateKey = append(c.PrivateKey, c.PrivateKey...) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := valid
			change(&c)
			_, err := membership.New(c)
			require.Error(t, err)
			require.False(t, strings.Contains(err.Error(), "hidden-config"))
		})
	}
}

func TestMembershipConfigDoesNotPrintTheKey(t *testing.T) {
	t.Parallel()
	c := membership.Config{PrivateKey: []byte("hidden-config")}
	for _, verb := range []string{"%s", "%+v", "%#v", "%x"} {
		require.False(t, strings.Contains(fmt.Sprintf(verb, c), fmt.Sprintf(verb, c.PrivateKey)), verb)
	}
}
