//go:build integration

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The demo with real models: its processes are killed while a model works, while
// nothing runs and while it deploys, and every run ends as it should.
//
//	ANTHROPIC_API_KEY=... OPENAI_API_KEY=... GEMINI_API_KEY=... \
//	  go -C sdk/examples/step-executor test -tags integration -run TestLive_Demo -v
func TestLive_Demo(t *testing.T) {
	for key, model := range map[string]string{
		"ANTHROPIC_API_KEY": "claude-haiku-5-5",
		"OPENAI_API_KEY":    "gpt-6-luna",
		"GEMINI_API_KEY":    "gemini-3.8-flash",
	} {
		t.Run(model, func(t *testing.T) {
			if os.Getenv(key) == "" {
				t.Skip(key + " is not set")
			}
			out, err := program{t, t.TempDir()}.run("-mock=false", "-model", model, "demo")
			require.NoError(t, err, out)
			t.Log(out)
			assert.Regexp(t, `w1: release-1/reviews\[\w+\]#1 was cut off when I was killed`, out)
			assert.Regexp(t, `w1: working on release-1/reviews\[\w+\]#2`, out)
			assert.Contains(t, out, "host: release-1 has ended: deployed 2.4.0, approved by sam")
			assert.Contains(t, out, `step "deploy": step attempt was interrupted`)
			assert.True(t, strings.HasSuffix(out, "release-1/deploy#1 2.4.0\nrelease-2/deploy#1 2.4.0\n"), out)
		})
	}
}
