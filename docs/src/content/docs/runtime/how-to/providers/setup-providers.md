---
title: Setup Providers
description: Connect the runtime to OpenAI, Claude, Gemini, Azure OpenAI, Ollama, vLLM and the mock provider.
sidebar:
  order: 2
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/credentials/azure.go
    - runtime/credentials/azure_integration.go
    - runtime/credentials/credential.go
    - runtime/providers/base/llmpricing.go
    - runtime/providers/base/platform_transport.go
    - runtime/providers/claude/claude.go
    - runtime/providers/claude/claude_tools.go
    - runtime/providers/claude/pricing_table.go
    - runtime/providers/extra_body.go
    - runtime/providers/gemini/gemini.go
    - runtime/providers/gemini/pricing_table.go
    - runtime/providers/mock/mock.go
    - runtime/providers/mock/mock_repository.go
    - runtime/providers/ollama/ollama.go
    - runtime/providers/ollama/ollama_tools.go
    - runtime/providers/openai/openai.go
    - runtime/providers/openai/openai_tools.go
    - runtime/providers/openai/pricing_table.go
    - runtime/providers/provider.go
    - runtime/providers/vllm/structured_outputs.go
    - runtime/providers/vllm/structured_outputs_test.go
    - runtime/providers/vllm/vllm.go
    - runtime/providers/vllm/vllm_tools.go
    - runtime/types/message.go
    - sdk/options.go
---
Create runtime providers for OpenAI, Claude, Gemini, Azure OpenAI, Ollama and vLLM, and swap in the mock provider for tests.

## Prerequisites

Set the API key for each hosted provider. Each provider reads the first variable it finds in its list.

| Provider | Environment variables |
|----------|-----------------------|
| `openai` | `OPENAI_API_KEY`, `OPENAI_TOKEN` |
| `claude` | `ANTHROPIC_API_KEY`, `CLAUDE_API_KEY` |
| `gemini` | `GEMINI_API_KEY`, `GOOGLE_API_KEY` |

Ollama needs no key. vLLM takes an optional `api_key` in `additional_config`.

The variables above are used only for a provider that sets neither `credential` nor `base_url`. When you set `base_url`, name the key that goes there:

```yaml
spec:
  type: openai
  base_url: https://gateway.example.com/v1
  credential:
    credential_env: OPENAI_API_KEY
```

Without a `credential`, a provider with a `base_url` sends no key, which suits a model you serve yourself. This holds for every role and for any address, the vendor's own included. If a default variable is set but not used for this reason, a warning names it.

OpenAI Realtime and Gemini Live connect to the vendor whatever `base_url` is, so they still use the default variable. They also send the vendor a key you name with `credential`, so give chat behind a gateway and realtime sessions separate providers when their keys differ. Gemini's `additional_config.live_url` moves Live to a server you name, and follows the same rule as `base_url`.

A Go constructor that takes no key, such as `openai.NewProvider`, reads the variable whatever base URL you pass. Use the `WithCredential` form, such as `openai.NewProviderWithCredential`, to choose the key.

A credential in the provider's `credential` block (`ProviderSpec.Credential`) takes precedence for these providers too:

- vLLM sends it instead of `additional_config.api_key`.
- Ollama sends it, for a proxy in front of Ollama.
- Imagen sends an API key credential in `x-goog-api-key`, ahead of `GOOGLE_API_KEY` and then `GEMINI_API_KEY`. It applies any other credential as it is.

A provider's key is fixed when the provider is built.

A credential never follows a redirect to another host. On a redirect off the provider's scheme and host, the request loses every credential header (`Authorization`, API-key headers, the SigV4 `X-Amz-*` headers) and every custom header, with or without a rate limit. This holds for an HTTP client you pass in, too. The provider uses a copy of your client that runs your own `CheckRedirect` after its own, and your client is never modified.

## Create a hosted provider

Every constructor takes an ID, a model, a base URL (empty selects the provider's default), a `providers.ProviderDefaults`, and an `includeRawOutput` flag.

```go
import (
    "github.com/AltairaLabs/PromptKit/runtime/v2/providers"
    "github.com/AltairaLabs/PromptKit/runtime/v2/providers/claude"
    "github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"
    "github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
)

defaults := providers.ProviderDefaults{Temperature: 0.7, MaxTokens: 2000}

oa := openai.NewProvider("openai", "gpt-5-mini", "", defaults, false)
defer oa.Close()

cl := claude.NewProvider("claude", "claude-sonnet-5-5", "", defaults, false)
defer cl.Close()

gm := gemini.NewProvider("gemini", "gemini-3.7-flash", "", defaults, false)
defer gm.Close()
```

To choose another model, pass its ID. The pricing tables recognize these models:

| Provider | Models |
|----------|--------|
| OpenAI | `gpt-6.2-sol`, `gpt-6-luna`, `gpt-5.5`, `gpt-5.4-mini`, `gpt-5` |
| Claude | `claude-haiku-5-5`, `claude-sonnet-5-5`, `claude-opus-5-5` |
| Gemini | `gemini-3.5-flash-lite`, `gemini-3.7-flash`, `gemini-3.1-pro` |

To set rates yourself, fill `ProviderDefaults.Pricing` with cost per 1,000 tokens. The rates take precedence over the built-in tables when both are positive:

```go
priced := providers.ProviderDefaults{
    Temperature: 0.8,
    TopP:        0.95,
    MaxTokens:   2000,
    Pricing: providers.Pricing{
        InputCostPer1K:  inputRate,
        OutputCostPer1K: outputRate,
    },
}
```

## Limit output tokens

`ProviderDefaults.MaxTokens` caps output tokens. A request's own `MaxTokens` overrides it. Leave `MaxTokens` at zero, or set it to `providers.MaxTokensUnlimited`, to send no limit and let the model's own maximum apply. Claude requires a limit: it sends 4096 when none is set, and `CreateProviderFromSpec` rejects `MaxTokensUnlimited` for it.

## Turn on Claude extended thinking

Set `thinking_budget` in the `claude` provider's `additional_config` to turn on extended thinking. Leave it out, or set it to `0`, to keep thinking off.

| Key | Type | Effect |
|-----|------|--------|
| `thinking_budget` | int | Turns on extended thinking. `0` keeps it off, and a negative value fails provider construction. With the `budget` shape it caps reasoning tokens, must be at least 1024 (the API's minimum; a smaller value fails provider construction), and `max_tokens` is raised above it when it leaves no room for an answer. The `adaptive` shape takes no budget. |
| `thinking_mode` | `adaptive` or `budget` | The thinking shape the model takes: `adaptive`, or `budget` (`type: enabled` with `budget_tokens`). Any other value fails provider construction. |

Claude models take one of two request shapes for thinking, and the API rejects the wrong one with a 400. Models up to 4.5 take only `budget`, models from 4.7 take only `adaptive`, and 4.6 takes both.

With `thinking_mode` set, the provider always sends that shape and never switches. Without it, the provider guesses from the model name: Anthropic API names of 4.5 and older models get `budget`, every other name gets `adaptive`. When the API rejects the guess, the provider retries the request once with the other shape and keeps that shape for later requests. Set `thinking_mode` when the model string is not an Anthropic API name, such as a Bedrock model ID, an inference profile, an ARN or an Azure deployment name, to skip the rejected first request.

```yaml
id: claude-bedrock
type: claude
model: us.anthropic.claude-sonnet-4-5-20250929-v1:0
platform:
  type: bedrock
  region: us-east-1
additional_config:
  thinking_budget: 4096
  thinking_mode: budget
```

With extended thinking on, the provider does not send `temperature`, `top_p` or `top_k`, because the API rejects them alongside thinking. Without thinking, Claude 4 and later models reject `temperature` and `top_p` together, so when both are set the provider sends `temperature` and logs a warning that `top_p` is not sent.

## Keep the prompt cache longer

Providers cache the start of a prompt, such as the system prompt, the tools and the conversation so far, and charge less to read it again. PromptKit turns this on for Claude, and OpenAI does it by itself. The cache expires when it has not been used for a while, and the next request pays to write it again.

Choose the longer lifetime when users or jobs often pause for longer than the short one. Keep the default when requests follow each other closely: every use renews the cache at no charge, and a longer lifetime costs more to write.

| Provider | Default | Longer | Setting in `additional_config` |
|---|---|---|---|
| Claude | 5 minutes, 1.25 times the input price to write | 1 hour, 2 times | `prompt_cache_ttl: 1h` |
| OpenAI GPT-5.6 and later, on the Responses API | 30 minutes, 1.25 times | 12 hours, 2.5 times | `extra_body: {prompt_cache_options: {ttl: 12h}}` |

```yaml
id: assistant
type: claude
model: claude-sonnet-5-5
additional_config:
  prompt_cache_ttl: 1h
```

`prompt_cache_ttl` takes `5m` or `1h`. Any other value fails provider construction. The cost PromptKit reports uses the price of the lifetime you chose. To turn Claude's caching off, set `prompt_caching: false` under `defaults`.

## Fall back across providers

Try each provider in order and return the first success:

```go
func predictWithFallback(
    ctx context.Context, chain []providers.Provider, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
    var lastErr error
    for _, p := range chain {
        resp, err := p.Predict(ctx, req)
        if err == nil {
            return resp, nil
        }
        lastErr = err
        log.Printf("provider %s failed: %v", p.ID(), err)
    }
    return providers.PredictionResponse{}, fmt.Errorf("all providers failed: %w", lastErr)
}
```

## Use Azure OpenAI

Use `NewProviderWithCredential` with the `azure` platform and an `AzureCredential`:

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/credentials"

cred, err := credentials.NewAzureCredential(ctx, "https://your-resource.openai.azure.com")
if err != nil {
    log.Fatal(err)
}

provider := openai.NewProviderWithCredential(
    "azure-openai",
    "gpt-5",
    "",  // derived from the endpoint and model
    defaults,
    false,
    cred,
    "azure",
    &providers.PlatformConfig{
        Type:     "azure",
        Endpoint: "https://your-resource.openai.azure.com",
    },
)
```

The provider derives the deployment URL (`{endpoint}/openai/deployments/{model}`) and appends `?api-version=...` to requests. `AzureCredential` handles Microsoft Entra ID authentication (managed identity, Azure CLI, environment variables) with a token for `https://cognitiveservices.azure.com/.default`.

A Microsoft Foundry project endpoint (`https://<account>.services.ai.azure.com/api/projects/<project>`) works the same way: pass it to both `NewAzureCredential` and `PlatformConfig.Endpoint`. `AzureCredential` then asks for a token for `https://ai.azure.com/.default`, the only audience a project accepts, and the provider sends requests to `{endpoint}/openai/v1/chat/completions` with the deployment as `model` and no `api-version`.

For API key authentication, pass an API key credential instead:

```go
provider := openai.NewProviderWithCredential(
    "azure-openai",
    "gpt-5",
    credentials.AzureOpenAIEndpoint("https://your-resource.openai.azure.com", "gpt-5"),
    defaults,
    false,
    credentials.NewAPIKeyCredential(
        os.Getenv("AZURE_OPENAI_API_KEY"),
        credentials.WithHeaderName("api-key"),
        credentials.WithPrefix(""),
    ),
    "azure",
    nil,
)
```

### Use an Azure realtime deployment

A realtime session opens only for a model the provider takes to be a realtime model. Without a declaration, that is a model whose name contains `realtime`. A deployment name is chosen by whoever created it, so declare it with `additional_config.realtime`:

```yaml
id: azure-voice
type: openai
model: voice-prod
platform:
  type: azure
  endpoint: https://your-resource.openai.azure.com
additional_config:
  realtime: true
```

`realtime: true` makes `SupportsStreamInput` report audio, and `realtime: false` withholds it from a name that contains `realtime`. A value that is not a boolean is ignored with a warning, and the name decides. The declaration does not add a platform: a provider on Bedrock or Vertex reports no stream input whatever it declares, because realtime sessions open only against OpenAI (no platform) and Azure.

## Give each provider its own cloud identity

`NewAWSCredential`, `NewAzureCredential` and `NewGCPCredential` read the process environment through each cloud SDK's default chain, so every provider built with them authenticates as the same identity. To give each provider its own, build the credential source yourself and pass it in:

| Constructor | Takes | Authenticates with |
|---|---|---|
| `credentials.NewAWSCredentialFromProvider(region, p)` | an `aws.CredentialsProvider` | SigV4, with the credentials `p` retrieves, cached until they expire |
| `credentials.NewAzureCredentialFromTokenCredential(endpoint, c)` | an `azcore.TokenCredential` | a bearer token from `c`, for the scope the endpoint takes |
| `credentials.NewGCPCredentialFromTokenSource(project, region, ts)` | an `oauth2.TokenSource` for the `cloud-platform` scope | a bearer token from `ts`, reused while it is valid |

Each returns `credentials.ErrNoCredentialSource` for a nil source. The AWS credential signs for the region you give it, so give it the region in `PlatformConfig.Region`. Pass the credential as `ProviderSpec.Credential`, or to `NewProviderWithCredential`:

```go
import (
    "github.com/aws/aws-sdk-go-v2/credentials/stscreds"
    "github.com/aws/aws-sdk-go-v2/service/sts"
)

// One web-identity role per tenant, each from its own token file.
source := stscreds.NewWebIdentityRoleProvider(sts.NewFromConfig(awsCfg),
    tenant.RoleARN, stscreds.IdentityTokenFile(tenant.TokenFile))
cred, err := credentials.NewAWSCredentialFromProvider("eu-west-2", source)
if err != nil {
    log.Fatal(err)
}

provider, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
    ID:             "judge-" + tenant.ID,
    Type:           "claude",
    Model:          "anthropic.claude-sonnet-4-20250514-v1:0",
    Credential:     cred,
    Platform:       "bedrock",
    PlatformConfig: &providers.PlatformConfig{Type: "bedrock", Region: "eu-west-2"},
})
```

On Azure, `azidentity.NewWorkloadIdentityCredential` takes a client ID and token file per tenant. On Google Cloud, the `TokenSource` of `google.CredentialsFromJSON` serves an external-account or service-account file per tenant.

## Use an OpenAI-compatible endpoint

Pass the endpoint as the base URL:

```go
provider := openai.NewProvider("local-llm", "model-name", "http://localhost:8080/v1", defaults, false)
```

Against any host other than `api.openai.com`, the provider sends requests to Chat Completions, unless the model name ends in `-pro`, which sends them to the Responses API. `additional_config.api_mode` (`completions` or `responses`) chooses the API and is always followed.

Without `api_mode`, a model the host serves only on the Responses API is still reached. When Chat Completions answers 404 with OpenAI's message for such a model, such as "This model is only supported in v1/responses", the provider sends the request again to the Responses API. When that resend succeeds, every later request goes to the Responses API. When it fails too, the request returns Chat Completions' error, with the Responses error after it, and later requests start on Chat Completions again. Set `api_mode: responses` to skip that first request. Azure, Bedrock and Vertex providers always use Chat Completions and never switch.

## Use Ollama

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/providers/ollama"

provider := ollama.NewProvider(
    "ollama",
    "llama3.2:1b",
    "http://localhost:11434",
    providers.ProviderDefaults{Temperature: 0.7, MaxTokens: 2048},
    false,
    map[string]interface{}{
        "keep_alive": "5m",  // keep the model loaded
    },
)
defer provider.Close()
```

`keep_alive` sets how long Ollama keeps the model loaded after a request. It takes a duration string such as `"5m"`, or a number of seconds: `0` unloads the model at once, and a negative number keeps it loaded. The provider sends it as given. A value of any other type is not sent, and the provider logs a warning. Leave it out for Ollama's default, 5 minutes.

Start the server and pull the model first:

```bash
ollama serve
ollama pull llama3.2:1b
```

## Use vLLM

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/providers/vllm"

provider := vllm.NewProvider(
    "vllm",
    "meta-llama/Llama-3.2-3B-Instruct",
    "http://localhost:8000",
    providers.ProviderDefaults{Temperature: 0.7, MaxTokens: 2048},
    false,
    map[string]interface{}{
        "use_beam_search":    false,
        "structured_outputs": map[string]interface{}{"json": jsonSchema}, // force structured output
    },
)
defer provider.Close()
```

Start a server with the model:

```bash
docker run --rm --gpus all \
  -p 8000:8000 \
  vllm/vllm-openai:latest \
  --model meta-llama/Llama-3.2-3B-Instruct \
  --dtype half \
  --max-model-len 4096
```

### vLLM `additional_config` keys

All vLLM-specific settings go in `additional_config`. The provider reads these keys and ignores any other. To send a server parameter that has no key here, put it in `extra_body`.

| Key | Type | Effect |
|-----|------|--------|
| `api_key` | string | Bearer token for a vLLM server started with `--api-key`. Read once at construction. |
| `use_beam_search` | bool | Beam search instead of sampling. Higher quality, higher latency. |
| `best_of` | int | Generate *n* candidates server-side and return the best. Costs *n*× the compute. |
| `ignore_eos` | bool | Keep generating past the EOS token, up to `max_tokens`. |
| `skip_special_tokens` | bool | Strip special tokens from the returned text. vLLM's default is `true`; set `false` to keep them. Sent only when set. |
| `structured_outputs` | object | Decoding constraint, sent as written in vLLM's `structured_outputs` request field. Set one of `json` (JSON Schema), `regex`, `choice` (string list) or `grammar`. Other members, such as `disable_any_whitespace`, pass through with the constraint; a block with no constraint is not sent. |
| `guided_json` | object or string | Alias for `structured_outputs.json`. |
| `guided_regex` | string | Alias for `structured_outputs.regex`. |
| `guided_grammar` | string | Alias for `structured_outputs.grammar`. |
| `guided_choice` | string[] | Alias for `structured_outputs.choice`. |
| `extra_body` | object | Extra request fields, merged into every request. See [Send server parameters with `extra_body`](#send-server-parameters-with-extra_body). |

The server enforces the constraint, so the model cannot ignore it the way it can ignore a prompt instruction. vLLM applies one constraint kind per request and rejects a request that sets two with a `400` error. The provider sends every constraint you set, so a conflicting config fails on the first request. A member set in `structured_outputs` wins over its `guided_*` alias.

```yaml
id: local-llama
type: vllm
model: meta-llama/Llama-3.2-3B-Instruct
base_url: http://localhost:8000
additional_config:
  structured_outputs:
    choice: [refund, exchange, escalate]
  best_of: 4
```

A response format set on the request (`sdk.WithResponseFormat` or `sdk.WithJSONMode`) is sent as `structured_outputs.json`, or as `structured_outputs.json_object` when it carries no schema. It applies only when the provider config sets no constraint: a constraint in the config wins.

The `structured_outputs` request field needs vLLM 0.11.0 or later. vLLM 0.12.0 and later ignore the top-level `guided_json`, `guided_regex`, `guided_choice` and `guided_grammar` request fields, and the provider does not send them. For a server older than 0.11.0, put those fields in `extra_body` instead. A `structured_outputs` block in `extra_body` is sent as written: the provider then builds none from the keys above or from a response format.

A value of the wrong type in one of the keys above is ignored rather than rejected, so check a key that has no effect against the table before suspecting the server. Two keys accept the shapes a config decoder produces: `best_of` accepts a JSON number (an integer literal decodes to a float such as `4.0`) but refuses a fractional one, and `guided_choice` accepts the untyped sequence that YAML and JSON produce. A `guided_choice` list containing a non-string is refused whole, because a silently shortened list changes what the model may answer. The `structured_outputs` block is sent as written, and vLLM validates it.

### Send server parameters with `extra_body`

The `openai`, `vllm` and `ollama` providers merge `additional_config.extra_body` into the body of every chat request, on the streaming and tool-calling paths too. Use it for a request parameter the server accepts and PromptKit has no key for. To turn off Qwen3's reasoning on vLLM:

```yaml
id: qwen3
type: vllm
model: Qwen/Qwen3-8B
base_url: http://localhost:8000
additional_config:
  extra_body:
    chat_template_kwargs:
      enable_thinking: false
```

A field the provider sets itself, such as `model`, `messages`, `tools` or `stream`, always wins. The provider drops the colliding `extra_body` field and logs a warning naming it. An `extra_body` that is not a map is ignored with a warning.

## Choose whether OpenAI stores calls

OpenAI and Azure keep each Responses API call and its answer for 30 days unless the request says otherwise. The `openai` provider sends `store: false`, so they do not. To look at the calls in OpenAI's dashboard, or to fetch them by id, turn storing on:

```yaml
id: assistant
type: openai
model: gpt-6-luna
additional_config:
  extra_body:
    store: true
```

On Chat Completions the provider sends nothing, and the logging setting of your OpenAI project decides. Neither changes the logs OpenAI keeps for up to 30 days to detect abuse: those depend on your organization's data controls.

## Test with the mock provider

Back the mock provider with an in-memory repository, and set the response per scenario and turn:

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"

repo := mock.NewInMemoryMockRepository("Default reply")
repo.SetResponse("greeting", 1, "Hi there!")

provider := mock.NewProviderWithRepository("mock", "test-model", false, repo)
defer provider.Close()

resp, err := provider.Predict(ctx, providers.PredictionRequest{})
```

`mock.NewProvider("mock", "test-model", false)` returns a fixed response naming the provider and model.

## Verify

Check the cost the provider reports after a call:

```go
if resp.CostInfo != nil {
    log.Printf("Cost: $%.6f", resp.CostInfo.TotalCost)
}
```

## Troubleshoot

**API key not found.** Check that one of the variables in the prerequisites table is set in the process that runs your program:

```go
if os.Getenv("OPENAI_API_KEY") == "" {
    log.Fatal("OPENAI_API_KEY is not set")
}
```

**Requests time out.** Pass a context with a longer deadline:

```go
ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
defer cancel()
```

## Related

- [Configure Pipeline](/runtime/how-to/pipeline/configure-pipeline/)
- [Monitor Costs](/runtime/how-to/observability/monitor-costs/)
- [Provider Reference](/runtime/reference/providers/)
- [First Pipeline tutorial](/runtime/tutorials/01-first-pipeline/)
