package converter

import (
	"crypto/sha256"
	"testing"

	assertions "github.com/stretchr/testify/assert"

	core "k8s.io/client-go/applyconfigurations/core/v1"
)

func createSecret(name string, data map[string]string) *core.SecretApplyConfiguration {
	return core.Secret(name, "").WithStringData(data)
}

func TestHashSecrets_DifferentContentProducesDifferentHash(t *testing.T) {
	assert := assertions.New(t)
	secretA := createSecret("A", map[string]string{
		"a": "1",
		"b": "2",
	})

	secretB := createSecret("B", map[string]string{
		"c": "3",
		"d": "4",
	})

	hash1 := sha256.New()
	hashSecrets([]*core.SecretApplyConfiguration{secretA}, hash1)

	hash2 := sha256.New()
	hashSecrets([]*core.SecretApplyConfiguration{secretB}, hash2)

	assert.NotEqual(hash1.Sum(nil), hash2.Sum(nil), "different secret contents should produce different hashes")
}

func TestHashSecrets_UsingSameSecretTwiceChangesHash(t *testing.T) {
	assert := assertions.New(t)
	secretA := createSecret("A", map[string]string{
		"a": "1",
		"b": "2",
	})

	hash1 := sha256.New()
	hashSecrets([]*core.SecretApplyConfiguration{secretA}, hash1)

	hash2 := sha256.New()
	hashSecrets([]*core.SecretApplyConfiguration{secretA, secretA}, hash2)

	assert.NotEqual(hash1.Sum(nil), hash2.Sum(nil), "multiple uses of the same secret should change the hash")
}

func TestHashSecrets_UsingSameSecretTwiceIsNotEmptyString(t *testing.T) {
	assert := assertions.New(t)
	secretA := createSecret("A", map[string]string{
		"a": "1",
		"b": "2",
	})

	hash1 := sha256.New()
	hashSecrets([]*core.SecretApplyConfiguration{secretA, secretA}, hash1)
	hash2 := sha256.New()
	assert.NotEqual(hash1.Sum(nil), hash2.Sum(nil), "if the same secret is used twice, it should not result in a hash of an empty string")
}
