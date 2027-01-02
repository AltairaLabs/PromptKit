---
title: Run models on Bedrock, Vertex AI or Azure
description: Host a provider on AWS Bedrock, Google Vertex AI or Azure with WithBedrock, WithVertex and WithAzure, and pick the credential each platform uses.
sidebar:
  order: 40
verified:
  commit: 1bf5ce0d2ad96fc951d14202df00a379d5f52065
  sources:
    - runtime/credentials/aws_integration.go
    - runtime/credentials/azure_integration.go
    - runtime/credentials/gcp_integration.go
    - sdk/options.go
    - sdk/platform_credential.go
    - sdk/sdk.go
---

Run a model through a cloud platform and authenticate with the platform's own credentials with no API key.

## Prerequisites

- Platform credentials available to the process: an AWS credential chain, Application Default Credentials, or an Azure identity.
- A pack and prompt to open (see [Open a conversation](/sdk/how-to/conversations/initialize/)).

## Steps

### 1. Pick the platform option

Each option takes the provider type that handles messages for the model, such as `claude`, `gemini` or `openai`, and the model name.

| Option | Signature | Default credential |
|---|---|---|
| `sdk.WithBedrock` | `(region, providerType, model string, opts ...PlatformOption)` | The AWS default chain: IRSA, instance profile, environment variables. |
| `sdk.WithVertex` | `(region, project, providerType, model string, opts ...PlatformOption)` | Application Default Credentials. |
| `sdk.WithAzure` | `(endpoint, providerType, model string, opts ...PlatformOption)` | The Azure default chain: managed identity, Azure CLI and others. |

```go
conv, err := sdk.Open("./chat.pack.json", "assistant",
	sdk.WithBedrock("us-west-2", "claude", "us.anthropic.claude-sonnet-5-5"),
)
if err != nil {
	return err
}
defer conv.Close()
```

On Bedrock, the model is a Bedrock model ID, or the ID of an inference profile, such as `us.anthropic.claude-sonnet-5-5`. Current Claude models need a profile. Anthropic's own name for a model is not a Bedrock ID.

On Vertex, the region has to be one that serves the model: many are in `global`, `us` and `eu` only. With the provider type `openai`, the model has its publisher in front, such as `google/gemini-3.5-flash` or `openai/gpt-oss-120b-maas`.

The Azure endpoint is your account host, such as `https://my-resource.openai.azure.com`, or a Microsoft Foundry project endpoint, such as `https://my-account.services.ai.azure.com/api/projects/my-project`. The model is the deployment name.

### 2. Override the credential

Pass a platform option as the last arguments when the default chain is not the credential you want.

| Platform | Option | Credential used |
|---|---|---|
| Bedrock | `sdk.WithAWSRoleARN(arn)` | STS role assumption. |
| Bedrock | `sdk.WithAWSProfile(profile)` | The named profile in `~/.aws/credentials` or `~/.aws/config`. |
| Vertex | `sdk.WithGCPServiceAccount(keyPath)` | The service account key file. |
| Azure | `sdk.WithAzureClientSecret(tenantID, clientID, secret)` | A service principal secret. |
| Azure | `sdk.WithAzureManagedIdentity(clientID)` | The user-assigned managed identity with that client ID. |

```go
sdk.WithBedrock("us-west-2", "claude", "us.anthropic.claude-sonnet-5-5",
	sdk.WithAWSRoleARN("arn:aws:iam::123456789012:role/BedrockAccess"),
)
```

When you set more than one override for a platform, one wins:

- Bedrock: the role ARN beats the profile.
- Azure: the client secret beats the managed identity.
- Azure: an empty `clientID` for `WithAzureManagedIdentity` selects nothing, so the default chain applies.

### 3. Adjust region, project or endpoint

`sdk.WithPlatformRegion`, `sdk.WithPlatformProject` and `sdk.WithPlatformEndpoint` set the same values the constructor takes. For Bedrock and Vertex, an endpoint replaces the derived base URL. For Azure, the endpoint stays the account host or project endpoint, and the `openai` provider builds the route under it.

## Verify

`Open` fails when the credential cannot be created. The error starts with `bedrock credentials:`, `vertex credentials:` or `azure credentials:`, followed by the cloud SDK's reason.

## Behavior to know

- On Bedrock, Claude 3 and 3.5 model names are replaced with their Bedrock model IDs. Any other name goes out as you give it.
- On Bedrock, `openai` models are called through Chat Completions. GPT-6 models take tools there only with their reasoning off: set `additional_config.reasoning_effort: none` on the provider in a [RuntimeConfig](/sdk/how-to/conversations/use-runtime-config/).
- On Bedrock and Vertex, hosted models have no built-in price unless the name is one PromptKit knows. Their cost is then 0, with a warning. Set `pricing` on the provider so that `MaxCostUSD` can hold.
- On Vertex, `openai` tools are not sent in strict mode, because Google's server for open models cuts replies short with it. `additional_config.strict_tools: true` turns it on.
- Vertex derives a different base URL for `claude`, `gemini` and `openai`. An `openai` provider calls the OpenAI-compatible endpoint.
- On Azure, the endpoint's path decides the token and the route. An endpoint whose path is `/api/projects/<project>` is a Foundry project: the token is for `https://ai.azure.com/.default`, requests go to `<project endpoint>/openai/v1/...` with the deployment as the request's `model`, and no `api-version` is sent unless the platform config sets `api_version`. Every other endpoint gets a token for `https://cognitiveservices.azure.com/.default`, the `/openai/deployments/<deployment>` route and an `api-version`.

## Related

- [Configure embedding providers declaratively](/sdk/how-to/providers/declarative-embedding-providers/)
- [Providers](/concepts/providers/)
