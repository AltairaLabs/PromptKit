package tools

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// storagePackage is the package tools must not import: storage imports
// events, which imports tools (HostExtras). Storing mock output files is
// runtime/tools/mockmedia's.
const storagePackage = "github.com/AltairaLabs/PromptKit/runtime/v2/storage"

// tools imports storage neither directly nor through another package.
func TestTools_DoesNotImportStorage(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	require.NoError(t, err, string(out))

	deps := strings.Fields(string(out))
	require.Contains(t, deps, "github.com/AltairaLabs/PromptKit/runtime/v2/types", "go list lists the imports")
	require.NotContains(t, deps, storagePackage)
}
