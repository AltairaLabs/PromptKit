package credentials

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A declared credential file with nothing in it is an error, not a provider
// that needs no key, and the default environment variable does not stand in.
func TestResolve_EmptyCredentialFileIsAnError(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-env")
	path := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(path, []byte(" \n"), 0o600))
	_, err := Resolve(context.Background(), ResolverConfig{
		ProviderType: "openai", CredentialConfig: &CredentialConfig{CredentialFile: path},
	})
	require.EqualError(t, err, "credential file "+path+" is empty")
}
