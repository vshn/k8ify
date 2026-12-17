package internal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
)

func TestWriteManifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.yaml")
	secret := (&coreapply.SecretApplyConfiguration{}).WithName("example").WithKind("Secret").WithAPIVersion("v1")
	require.NoError(t, writeManifest(secret, path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "kind: Secret")
	require.NotContains(t, string(data), "status:")

	require.Error(t, writeManifest(&unstructured.Unstructured{}, path))
}
