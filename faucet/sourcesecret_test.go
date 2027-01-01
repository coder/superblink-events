package faucet_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/superblink-events/faucet"
)

func sourceSecret(b byte) string {
	return "whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32))
}

func sourceWebhookKey(t *testing.T, b byte) (faucet.WebhookKey, []byte) {
	t.Helper()
	key, err := faucet.NewWebhookKey(bytes.Repeat([]byte{b}, 32))
	require.NoError(t, err)
	public, err := key.SourcePublicKey()
	require.NoError(t, err)
	return key, public
}

func TestOnlyTheServersKeyOpensTheSecretOfASource(t *testing.T) {
	t.Parallel()
	key, public := sourceWebhookKey(t, 1)
	_, again := sourceWebhookKey(t, 1)
	require.Equal(t, public, again, "every instance of a server publishes one key")
	otherKey, otherPublic := sourceWebhookKey(t, 2)
	require.NotEqual(t, public, otherPublic)

	secret := sourceSecret(7)
	sealed, err := faucet.SealSourceSecret(public, 3, secret)
	require.NoError(t, err)
	require.NoError(t, sealed.Validate())
	require.True(t, sealed.SealedTo(public))
	require.False(t, sealed.SealedTo(otherPublic))
	require.NotContains(t, string(sealed.Sealed), secret)
	opened, err := key.OpenSourceSecret(3, sealed)
	require.NoError(t, err)
	require.Equal(t, secret, opened)

	_, err = key.OpenSourceSecret(4, sealed)
	require.Error(t, err, "a secret copied to another source")
	_, err = otherKey.OpenSourceSecret(3, sealed)
	require.Error(t, err, "a secret sealed before the key changed")
	_, err = key.OpenSourceSecret(3, faucet.SealedSourceSecret{PublicKey: public, Sealed: sealed.Sealed[:10]})
	require.Error(t, err)
}

func TestSealSourceSecretRefusesWhatNoSenderSignsWith(t *testing.T) {
	t.Parallel()
	_, public := sourceWebhookKey(t, 1)
	for name, secret := range map[string]string{
		"empty":         "",
		"no prefix":     base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		"too short":     "whsec_" + base64.StdEncoding.EncodeToString([]byte("short")),
		"not base64":    "whsec_not-base64-but-long-enough-to-be-one-of-them",
		"a line ending": sourceSecret(7) + "\n",
	} {
		_, err := faucet.SealSourceSecret(public, 1, secret)
		require.ErrorContains(t, err, "a webhook secret is whsec_", name)
		if secret != "" {
			require.NotContains(t, err.Error(), secret, name)
		}
	}
	_, err := faucet.SealSourceSecret([]byte("no key"), 1, sourceSecret(7))
	require.ErrorContains(t, err, "public key")
}
