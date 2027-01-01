package faucet_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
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

// TestSourceSecretsStoredByAnEarlierBuildOpen pins the key derivation, the
// algorithms and what a secret is bound to. A change of any of them makes
// every stored secret unreadable, so never update these values to fit one.
func TestSourceSecretsStoredByAnEarlierBuildOpen(t *testing.T) {
	t.Parallel()
	const (
		pinnedPublic = "9c0d9983f11c377d14bc868dda05c686a2c12cffab9eed8de8efc715847bb070"
		pinnedSealed = "50124a821cd3600a1f366b7fe03f6bd8b0cd9cd4fdde8c844da816621f278f7a50a56eaaa3737023c1e59f9564f81e84" +
			"b3a3bb4183d2438e67b8cb78902e704f1f239a88da2bedce338e33864becde61c61b84bbb3f28fbc0ed6692006846de7" +
			"cc71"
	)
	key, public := sourceWebhookKey(t, 1)
	require.Equal(t, pinnedPublic, hex.EncodeToString(public))
	sealed, err := hex.DecodeString(pinnedSealed)
	require.NoError(t, err)
	opened, err := key.OpenSourceSecret(3, faucet.SealedSourceSecret{PublicKey: public, Sealed: sealed})
	require.NoError(t, err)
	require.Equal(t, sourceSecret(7), opened)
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
