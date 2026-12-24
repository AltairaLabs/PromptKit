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

// fakeDocker is a docker that logs its arguments and DOCKER_HOST and, for run,
// echoes its stdin. rm says what onRm does.
func fakeDocker(t *testing.T, onRm string) (path string, calls func() []string) {
	t.Helper()
	path, log := filepath.Join(t.TempDir(), "docker"), filepath.Join(t.TempDir(), "log")
	script := "#!/bin/sh\necho \"$DOCKER_HOST $@\" >> '" + log + "'\nif [ \"$1\" = run ]; then cat; else " + onRm + "; fi\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path, func() []string {
		raw, err := os.ReadFile(log)
		require.NoError(t, err)
		name := regexp.MustCompile(`promptkit-\w{20,}`).FindString(string(raw))
		require.NotEmpty(t, name)
		return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(raw), name, "NAME")), "\n")
	}
}

// echo says hello and gets it back, then returns err.
func echo(t *testing.T, done func() error) sandbox.Talk {
	return func(_ context.Context, stdin io.Writer, stdout io.Reader) error {
		_, _ = io.WriteString(stdin, "hello")
		got := make([]byte, 5)
		_, err := io.ReadFull(stdout, got)
		require.NoError(t, err)
		assert.Equal(t, "hello", string(got))
		return done()
	}
}

// The container is removed by its name, from the daemon it was started on, after
// every run, one that failed or was canceled included.
func TestRun_RemovesItsContainer(t *testing.T) {
	broken := errors.New("broken")
	for _, want := range []error{nil, broken, context.Canceled} {
		docker, calls := fakeDocker(t, "true")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sb := New(Config{Image: "python:3", Network: "none", DockerPath: docker, ExtraArgs: []string{"--name=mine"}})
		resp, err := sb.Run(ctx, sandbox.Request{Command: "python3", Args: []string{"-u"}, Env: []string{"DOCKER_HOST=far", "TOKEN=secret"}, Timeout: time.Minute},
			echo(t, func() error {
				if want == context.Canceled {
					cancel()
				}
				return want
			}))
		require.NoError(t, err)
		require.ErrorIs(t, resp.Err, want)
		assert.Equal(t, []string{
			"far run --rm -i --network=none -e DOCKER_HOST -e TOKEN --name=mine --name NAME python:3 python3 -u",
			"far rm --force --volumes NAME",
		}, calls())
	}
}

func TestRun_ContainerThatIsNotRemoved(t *testing.T) {
	for name, tc := range map[string]struct {
		onRm   string
		cancel bool
		tries  int
		fails  bool
	}{
		"gone already":         {"echo No such container >&2; exit 1", false, 1, false},
		"being removed":        {"echo removal is already in progress >&2; exit 1", false, 1, false},
		"not there, cut short": {"echo No such container >&2; exit 1", true, removeTries, false},
		"daemon error":         {"echo daemon is busy >&2; exit 1", false, 1, true},
	} {
		docker, calls := fakeDocker(t, tc.onRm)
		ctx, cancel := context.WithCancel(t.Context())
		resp, err := New(Config{Image: "i", DockerPath: docker}).Run(ctx, sandbox.Request{Command: "c", Timeout: time.Minute}, echo(t, func() error {
			if tc.cancel {
				cancel()
			}
			return nil
		}))
		cancel()
		require.NoError(t, err, name)
		assert.Len(t, calls(), 1+tc.tries, name)
		if tc.fails {
			assert.ErrorContains(t, resp.Err, "may still be running", name)
			assert.ErrorContains(t, resp.Err, "daemon is busy", name)
		} else if !tc.cancel {
			assert.NoError(t, resp.Err, name)
		}
	}
}
