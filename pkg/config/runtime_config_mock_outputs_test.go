package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

const mockOutputsRuntimeConfig = `
apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: RuntimeConfig
spec:
  tools:
    plot:
      description: Plot an order's rows
      mode: mock
      input_schema: {type: object}
      output_schema: {type: object}
      mock_result: {rows: 3}
      mock_outputs:
        - id: out-1
          filename: chart.png
          mime_type: image/png
          size_bytes: 2048
        - id: out-2
          filename: summary.pdf
        - file: charts/q3.png
          filename: q3.png
`

// A tool's mock_outputs decode with every field, file included.
func TestLoadRuntimeConfig_DecodesMockOutputs(t *testing.T) {
	rc, err := LoadRuntimeConfig(writeTemp(t, "rc.yaml", mockOutputsRuntimeConfig))
	if err != nil {
		t.Fatalf("LoadRuntimeConfig: %v", err)
	}

	want := []tools.MockOutput{
		{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048},
		{ID: "out-2", Filename: "summary.pdf"},
		{File: "charts/q3.png", Filename: "q3.png"},
	}
	if got := rc.Spec.Tools["plot"].MockOutputs; !reflect.DeepEqual(got, want) {
		t.Fatalf("MockOutputs = %+v, want %+v", got, want)
	}
}

// A mock output that sets neither id nor file, or both, fails the load,
// naming the tool and the output: the first, in tool name order.
func TestLoadRuntimeConfig_RefusesAMockOutputWithoutExactlyOneOfIDAndFile(t *testing.T) {
	cases := map[string]string{
		"neither":    "        - id: \" \"\n          filename: chart.png\n",
		"both":       "        - id: c-2\n          file: chart.png\n",
		"blank file": "        - file: \" \"\n",
		"mimeonly":   "        - mime_type: image/png\n",
	}
	for name, second := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := mockOutputsRuntimeConfig + `
    chart:
      description: Chart
      input_schema: {type: object}
      output_schema: {type: object}
      mock_outputs:
        - id: c-1
` + second + `
    zeta:
      description: Zeta
      input_schema: {type: object}
      output_schema: {type: object}
      mock_outputs:
        - filename: zeta.png
`
			_, err := LoadRuntimeConfig(writeTemp(t, "rc.yaml", cfg))
			if err == nil {
				t.Fatal("a mock output without exactly one of id and file must fail the load")
			}

			const tail = `: config validation error: tools.chart.mock_outputs[1]: must set exactly one of id and file`
			if got := err.Error(); !strings.HasPrefix(got, "validating runtime config ") ||
				!strings.HasSuffix(got, tail) {
				t.Fatalf("error = %q, want a runtime config validation error ending with %q", got, tail)
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || ve.Field != "tools.chart.mock_outputs[1]" {
				t.Fatalf("error = %#v, want a *ValidationError for tools.chart.mock_outputs[1]", err)
			}
		})
	}
}
