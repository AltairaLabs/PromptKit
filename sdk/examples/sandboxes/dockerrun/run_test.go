package dockerrun

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
)

// fakeDocker is a docker that logs its arguments and, for run, echoes its stdin.
func fakeDocker(t *testing.T) (path, log string) {
	t.Helper()
	path, log = filepath.Join(t.TempDir(), "docker"), filepath.Join(t.TempDir(), "log")
	script := "#!/bin/sh\necho \"$@\" >> '" + log + "'\n[ \"$1\" = run ] && cat\nexit 0\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path, log
}

// The container is removed by name after every run, one that failed or was
// canceled included.
func TestRun_RemovesItsContainer(t *testing.T) {
	broken := errors.New("broken")
	for _, want := range []error{nil, broken, context.Canceled} {
		docker, log := fakeDocker(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		got := make([]byte, 5)
		sb := New(Config{Image: "python:3", Network: "none", DockerPath: docker})
		resp, err := sb.Run(ctx, sandbox.Request{Command: "python3", Args: []string{"-u"}, Timeout: time.Minute},
			func(_ context.Context, stdin io.Writer, stdout io.Reader) error {
				_, _ = io.WriteString(stdin, "hello")
				_, err := io.ReadFull(stdout, got)
				require.NoError(t, err)
				if want == context.Canceled {
					cancel()
				}
				return want
			})
		require.NoError(t, err)
		require.ErrorIs(t, resp.Err, want)
		assert.Equal(t, "hello", string(got))

		raw, err := os.ReadFile(log)
		require.NoError(t, err)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		name := regexp.MustCompile(`promptkit-\w{20,}`).FindString(lines[0])
		require.NotEmpty(t, name)
		assert.Equal(t, []string{"run --name " + name + " --rm -i --network=none python:3 python3 -u", "rm --force " + name}, lines)
	}
}
