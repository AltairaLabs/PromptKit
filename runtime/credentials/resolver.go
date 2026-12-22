package credentials

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// Platform type constants.
const (
	platformBedrock = "bedrock"
	platformVertex  = "vertex"
	platformAzure   = "azure"
)

// Provider type keys of DefaultEnvVars and ProviderHeaderConfig.
const (
	providerClaude = "claude"
	providerOpenAI = "openai"
	providerGemini = "gemini"
	providerImagen = "imagen"
)

// Environment variables holding a Google AI API key.
//
//nolint:gosec // G101: these are environment variable names, not credentials
const (
	envGeminiAPIKey = "GEMINI_API_KEY"
	envGoogleAPIKey = "GOOGLE_API_KEY"
)

// headerAuthorization is the HTTP Authorization header name.
const headerAuthorization = "Authorization"

// bearerPrefix is the scheme prefix of a bearer-token Authorization value.
const bearerPrefix = "Bearer "

// DefaultEnvVars maps provider types to their default environment variable names.
// They are used only for a provider that declares neither a credential nor a
// base_url (ForBaseURL).
var DefaultEnvVars = map[string][]string{
	providerClaude: {"ANTHROPIC_API_KEY", "CLAUDE_API_KEY"},
	providerOpenAI: {"OPENAI_API_KEY", "OPENAI_TOKEN"},
	providerGemini: {envGeminiAPIKey, envGoogleAPIKey},
	// Imagen has always read GOOGLE_API_KEY first; its factory documents
	// the same order.
	providerImagen: {envGoogleAPIKey, envGeminiAPIKey},
	// classify backends authenticate the same way as LLM providers, so
	// they share this map. HF_TOKEN is canonical; HUGGING_FACE_HUB_TOKEN
	// is the legacy alias that some CI runners use.
	"huggingface": {"HF_TOKEN", "HUGGING_FACE_HUB_TOKEN"},
	"voyageai":    {"VOYAGE_API_KEY"},
	"cohere":      {"COHERE_API_KEY"},
}

// ProviderHeaderConfig maps provider types to their API key header configuration.
var ProviderHeaderConfig = map[string]struct {
	HeaderName string
	Prefix     string
}{
	providerClaude: {HeaderName: "X-API-Key", Prefix: ""},
	providerOpenAI: {HeaderName: headerAuthorization, Prefix: bearerPrefix},
	providerGemini: {HeaderName: "", Prefix: ""}, // Gemini uses query param, not header
	providerImagen: {HeaderName: "", Prefix: ""}, // Same as Gemini
}

// ResolverConfig holds configuration for credential resolution.
type ResolverConfig struct {
	// ProviderType is the provider type (claude, openai, gemini, etc.)
	ProviderType string

	// CredentialConfig is the explicit credential configuration from the provider.
	CredentialConfig *CredentialConfig

	// PlatformConfig is the platform configuration (bedrock, vertex, azure).
	PlatformConfig *PlatformConfig

	// ConfigDir is the base directory for resolving relative credential file paths.
	ConfigDir string
}

// Resolve resolves credentials according to the chain:
// 1. api_key (explicit value)
// 2. credential_file (read from file)
// 3. credential_env (read from environment variable)
// 4. default env vars for provider type
//
// For platform configurations (bedrock, vertex, azure), it returns the appropriate
// cloud credential type that uses the respective SDK's default credential chain.
func Resolve(ctx context.Context, cfg ResolverConfig) (Credential, error) {
	// Handle platform-specific credentials
	if cfg.PlatformConfig != nil && cfg.PlatformConfig.Type != "" {
		return resolvePlatformCredential(ctx, cfg)
	}

	// Handle API key credentials
	return resolveAPIKeyCredential(cfg)
}

// resolveAPIKeyCredential resolves API key credentials from various sources.
func resolveAPIKeyCredential(cfg ResolverConfig) (Credential, error) {
	apiKey, fromDefaultEnv, err := findAPIKey(cfg)
	if err != nil {
		return nil, err
	}

	// If no API key found, return a NoOp credential (some providers may not need auth)
	if apiKey == "" {
		return &NoOpCredential{}, nil
	}

	cred := createAPIKeyCredential(apiKey, cfg.ProviderType)
	cred.fromDefaultEnv = fromDefaultEnv
	return cred, nil
}

// findAPIKey searches for an API key in the resolution chain.
func findAPIKey(cfg ResolverConfig) (key string, fromDefaultEnv bool, err error) {
	// 1. Try explicit api_key
	if cfg.CredentialConfig != nil && cfg.CredentialConfig.APIKey != "" {
		logger.Debug("credential resolved via explicit api_key",
			"provider", cfg.ProviderType)
		return cfg.CredentialConfig.APIKey, false, nil
	}

	// 2. Try credential_file
	if cfg.CredentialConfig != nil && cfg.CredentialConfig.CredentialFile != "" {
		fileKey, err := readCredentialFile(cfg.CredentialConfig.CredentialFile, cfg.ConfigDir)
		if err != nil {
			return "", false, fmt.Errorf("failed to read credential file: %w", err)
		}
		if fileKey == "" {
			// As an unset credential_env: a secret that is declared but not
			// there is a mistake, not a provider that needs no key.
			return "", false, fmt.Errorf("credential file %s is empty", cfg.CredentialConfig.CredentialFile)
		}
		logger.Debug("credential resolved via credential_file",
			"provider", cfg.ProviderType)
		return fileKey, false, nil
	}

	// 3. Try credential_env
	if cfg.CredentialConfig != nil && cfg.CredentialConfig.CredentialEnv != "" {
		envKey := os.Getenv(cfg.CredentialConfig.CredentialEnv)
		if envKey == "" {
			return "", false, fmt.Errorf("environment variable %s is not set", cfg.CredentialConfig.CredentialEnv)
		}
		logger.Debug("credential resolved via credential_env",
			"provider", cfg.ProviderType, "env_var", cfg.CredentialConfig.CredentialEnv)
		return envKey, false, nil
	}

	// 4. Try default env vars for provider type
	key = findDefaultEnvKey(cfg.ProviderType)
	if key != "" {
		logger.Debug("credential resolved via default env var",
			"provider", cfg.ProviderType)
	} else {
		logger.Debug("no credential found, using NoOp",
			"provider", cfg.ProviderType)
	}
	return key, true, nil
}

// findDefaultEnvKey looks for API keys in default environment variables.
func findDefaultEnvKey(providerType string) string {
	defaultVars, ok := DefaultEnvVars[providerType]
	if !ok {
		return ""
	}
	for _, envVar := range defaultVars {
		if key := os.Getenv(envVar); key != "" {
			return key
		}
	}
	return ""
}

// createAPIKeyCredential creates an API key credential with provider-specific config.
func createAPIKeyCredential(apiKey, providerType string) *APIKeyCredential {
	headerCfg, ok := ProviderHeaderConfig[providerType]
	if !ok {
		// Default to Bearer token in Authorization header
		headerCfg = struct {
			HeaderName string
			Prefix     string
		}{HeaderName: headerAuthorization, Prefix: bearerPrefix}
	}

	opts := []APIKeyOption{WithHeaderName(headerCfg.HeaderName)}
	if headerCfg.Prefix != "" {
		opts = append(opts, WithPrefix(headerCfg.Prefix))
	} else {
		opts = append(opts, WithPrefix(""))
	}

	return NewAPIKeyCredential(apiKey, opts...)
}

// readCredentialFile reads an API key from a file.
func readCredentialFile(path, configDir string) (string, error) {
	// Handle relative paths
	if !filepath.IsAbs(path) && configDir != "" {
		path = filepath.Join(configDir, path)
	}

	// Resolve to absolute and clean the path to remove traversal sequences
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("failed to resolve credential file path: %w", err)
	}

	// If a configDir was provided, ensure the resolved path stays within it
	if configDir != "" {
		absConfigDir, absErr := filepath.Abs(filepath.Clean(configDir))
		if absErr != nil {
			return "", fmt.Errorf("failed to resolve config directory: %w", absErr)
		}
		if !strings.HasPrefix(absPath, absConfigDir+string(filepath.Separator)) && absPath != absConfigDir {
			return "", fmt.Errorf("credential file path %q resolves outside config directory", path)
		}
	}

	//nolint:gosec // G304: Path is validated above against traversal
	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", err
	}

	// Trim whitespace and newlines
	return strings.TrimSpace(string(data)), nil
}

// MustResolve resolves credentials and panics on error.
// Use this only in initialization code where errors are unrecoverable.
func MustResolve(ctx context.Context, cfg ResolverConfig) Credential {
	cred, err := Resolve(ctx, cfg)
	if err != nil {
		panic(fmt.Sprintf("failed to resolve credentials: %v", err))
	}
	return cred
}
