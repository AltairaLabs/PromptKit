package integration

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// vllmVendorCase returns the vllm entry of vendorCases.
func vllmVendorCase(t *testing.T) vendorCase {
	t.Helper()
	for _, vc := range vendorCases {
		if vc.typ == "vllm" {
			return vc
		}
	}
	t.Fatal("no vllm vendor case")
	return vendorCase{}
}

// TestVLLMGuidedChoice_ReachesWireAsStructuredOutputs declares a vllm provider
// with additional_config.guided_choice, the key existing provider files use,
// on every way a caller declares a provider, and checks that a plain and a
// tool turn, sent and streamed, carry it as structured_outputs.choice. vLLM
// v0.12.0 ignores the old top-level guided_choice field (#3048).
func TestVLLMGuidedChoice_ReachesWireAsStructuredOutputs(t *testing.T) {
	ctx := context.Background()
	for _, path := range providerPaths {
		for _, shape := range turnShapes {
			t.Run(path.name+"/"+shape.name, func(t *testing.T) {
				vc := vllmVendorCase(t)
				extraSpec := "  additional_config:\n    guided_choice: [refund, exchange]\n"
				if path.name == "llm_provider_spec" {
					vc.extra = map[string]any{"guided_choice": []any{"refund", "exchange"}}
					extraSpec = ""
				}
				srv := newFakeVendorServer(t)
				conv := openHTTPConvWithPack(t, shape.pack,
					path.opt(t, vc, srv.URL, "", extraSpec, sdk.ProviderSpec{}))

				_, err := conv.Send(ctx, "one")
				require.NoError(t, err)
				for chunk := range conv.Stream(ctx, "two") {
					require.NoError(t, chunk.Error)
				}

				got := srv.got()
				require.Len(t, got, 2)
				for _, r := range got {
					body := requestBodyJSON(t, r)
					assert.Equal(t, map[string]any{"choice": []any{"refund", "exchange"}},
						body["structured_outputs"], "stream=%v", body["stream"])
					assert.NotContains(t, body, "guided_choice")
				}
			})
		}
	}
}

// TestVLLMUnsetTopP_IsNotSent declares a vllm provider without defaults.top_p
// or defaults.temperature, on every way a caller declares one, and checks no
// turn — plain or tool, sent or streamed — carries either. vLLM rejects top_p 0
// with a 400, so sending the zero of an unset top_p failed every request; an
// unset temperature sent as 0 forced greedy decoding (#3052).
func TestVLLMUnsetTopP_IsNotSent(t *testing.T) {
	ctx := context.Background()
	for _, path := range providerPaths {
		for _, shape := range turnShapes {
			t.Run(path.name+"/"+shape.name, func(t *testing.T) {
				srv := newFakeVendorServer(t)
				conv := openHTTPConvWithPack(t, shape.pack,
					path.opt(t, vllmVendorCase(t), srv.URL, "", "", sdk.ProviderSpec{}))

				_, err := conv.Send(ctx, "one")
				require.NoError(t, err)
				for chunk := range conv.Stream(ctx, "two") {
					require.NoError(t, chunk.Error)
				}

				got := srv.got()
				require.Len(t, got, 2)
				for _, r := range got {
					body := requestBodyJSON(t, r)
					assert.NotContains(t, body, "top_p", "stream=%v", body["stream"])
					assert.NotContains(t, body, "temperature", "stream=%v", body["stream"])
				}
			})
		}
	}
}

// TestVLLMDefaultsTopP_IsSent — a provider file's defaults.top_p and
// defaults.temperature are sent as those values.
func TestVLLMDefaultsTopP_IsSent(t *testing.T) {
	srv := newFakeVendorServer(t)
	conv := openHTTPConv(t, sdk.WithProviderFile(writeProviderFile(t, vllmVendorCase(t), srv.URL, "",
		"  defaults:\n    top_p: 0.5\n    temperature: 0.25\n")))

	_, err := conv.Send(context.Background(), "one")
	require.NoError(t, err)

	got := srv.got()
	require.Len(t, got, 1)
	body := requestBodyJSON(t, got[0])
	assert.Equal(t, 0.5, body["top_p"])
	assert.Equal(t, 0.25, body["temperature"])
}

// TestVLLMResponseFormat_ReachesWireAsStructuredOutputsJSON — a schema set
// with sdk.WithResponseFormat constrains a vllm provider's decoding: it is sent
// as structured_outputs.json.
func TestVLLMResponseFormat_ReachesWireAsStructuredOutputsJSON(t *testing.T) {
	const schema = `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`
	var want any
	require.NoError(t, json.Unmarshal([]byte(schema), &want))

	srv := newFakeVendorServer(t)
	vc := vllmVendorCase(t)
	conv := openHTTPConv(t, sdk.WithProviderFile(writeProviderFile(t, vc, srv.URL, "", "")),
		sdk.WithResponseFormat(&providers.ResponseFormat{
			Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(schema), SchemaName: "answer",
		}))

	ctx := context.Background()
	_, err := conv.Send(ctx, "one")
	require.NoError(t, err)
	for chunk := range conv.Stream(ctx, "two") {
		require.NoError(t, chunk.Error)
	}

	got := srv.got()
	require.Len(t, got, 2)
	for _, r := range got {
		body := requestBodyJSON(t, r)
		assert.Equal(t, map[string]any{"json": want}, body["structured_outputs"], "stream=%v", body["stream"])
	}
}
