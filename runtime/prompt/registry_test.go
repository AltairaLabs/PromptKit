package prompt

import (
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockRepository is a simple in-memory repository for testing
type mockRepository struct {
	prompts   map[string]*Config
	fragments map[string]*Fragment
}

func newMockRepository() *mockRepository {
	return &mockRepository{
		prompts:   make(map[string]*Config),
		fragments: make(map[string]*Fragment),
	}
}

func (m *mockRepository) LoadPrompt(taskType string) (*Config, error) {
	if prompt, ok := m.prompts[taskType]; ok {
		return prompt, nil
	}
	return nil, fmt.Errorf("prompt not found: %s", taskType)
}

func (m *mockRepository) LoadFragment(name string, relativePath string, baseDir string) (*Fragment, error) {
	if fragment, ok := m.fragments[name]; ok {
		return fragment, nil
	}
	// A miss satisfies fs.ErrNotExist, as the repository contract requires.
	return nil, fmt.Errorf("fragment not found: %s: %w", name, fs.ErrNotExist)
}

func (m *mockRepository) ListPrompts() ([]string, error) {
	prompts := make([]string, 0, len(m.prompts))
	for taskType := range m.prompts {
		prompts = append(prompts, taskType)
	}
	return prompts, nil
}

func (m *mockRepository) SavePrompt(config *Config) error {
	m.prompts[config.Spec.TaskType] = config
	return nil
}

// createTestRegistry creates a registry with no repository for testing
// This allows direct manipulation of cache fields for unit tests
func createTestRegistry() *Registry {
	return &Registry{
		promptCache:      make(map[string]*Config),
		fragmentResolver: &FragmentResolver{fragmentCache: make(map[string]*Fragment)},
	}
}

// createTestRegistryWithRepo creates a registry with a mock repository for testing
func createTestRegistryWithRepo() *Registry {
	return NewRegistryWithRepository(newMockRepository())
}

func TestRegistry_GetAvailableTaskTypes(t *testing.T) {
	t.Run("returns task types from cache", func(t *testing.T) {
		reg := createTestRegistry()
		reg.promptCache["task1"] = &Config{
			Spec: Spec{TaskType: "task1"},
		}
		reg.promptCache["task2"] = &Config{
			Spec: Spec{TaskType: "task2"},
		}

		taskTypes := reg.GetAvailableTaskTypes()
		assert.Len(t, taskTypes, 2)
		assert.Contains(t, taskTypes, "task1")
		assert.Contains(t, taskTypes, "task2")
	})

	// Test removed: configMappings field was deleted in config-first refactoring

	t.Run("handles empty registry", func(t *testing.T) {
		reg := createTestRegistry()
		taskTypes := reg.GetAvailableTaskTypes()
		assert.Empty(t, taskTypes)
	})
}

func TestRegistry_GetAvailableRegions(t *testing.T) {
	t.Run("detects US region", func(t *testing.T) {
		reg := createTestRegistry()
		reg.fragmentResolver.fragmentCache["name:persona_support_us"] = &Fragment{Content: "test"}

		regions := reg.GetAvailableRegions()
		assert.Len(t, regions, 1)
		assert.Contains(t, regions, "us")
	})

	t.Run("detects multiple regions", func(t *testing.T) {
		reg := createTestRegistry()
		reg.fragmentResolver.fragmentCache["name:persona_support_us"] = &Fragment{Content: "test"}
		reg.fragmentResolver.fragmentCache["name:persona_assistant_uk"] = &Fragment{Content: "test"}
		reg.fragmentResolver.fragmentCache["name:persona_agent_au"] = &Fragment{Content: "test"}

		regions := reg.GetAvailableRegions()
		assert.Len(t, regions, 3)
		assert.Contains(t, regions, "us")
		assert.Contains(t, regions, "uk")
		assert.Contains(t, regions, "au")
	})

	t.Run("matches a region suffix on the fragment name, not a substring", func(t *testing.T) {
		reg := createTestRegistry()
		reg.fragmentResolver.fragmentCache["name:tone_for_users"] = &Fragment{Content: "test"}
		reg.fragmentResolver.fragmentCache["path:/packs/my_users/fragments/persona_uk.yaml"] = &Fragment{Content: "test"}
		reg.fragmentResolver.fragmentCache["name:by_author"] = &Fragment{Content: "test"}

		assert.Equal(t, []string{"uk"}, reg.GetAvailableRegions())
	})

	t.Run("returns empty for no region-specific fragments", func(t *testing.T) {
		reg := createTestRegistry()
		reg.fragmentResolver.fragmentCache["name:persona_generic"] = &Fragment{Content: "test"}

		regions := reg.GetAvailableRegions()
		assert.Empty(t, regions)
	})
}

func TestRegistry_GetLoadedPrompts(t *testing.T) {
	t.Run("returns loaded prompts", func(t *testing.T) {
		reg := createTestRegistry()
		reg.promptCache["prompt1"] = &Config{Spec: Spec{TaskType: "prompt1"}}
		reg.promptCache["prompt2"] = &Config{Spec: Spec{TaskType: "prompt2"}}

		prompts := reg.GetLoadedPrompts()
		assert.Len(t, prompts, 2)
		assert.Contains(t, prompts, "prompt1")
		assert.Contains(t, prompts, "prompt2")
	})

	t.Run("returns empty for no loaded prompts", func(t *testing.T) {
		reg := createTestRegistry()
		prompts := reg.GetLoadedPrompts()
		assert.Empty(t, prompts)
	})
}

func TestRegistry_GetLoadedFragments(t *testing.T) {
	t.Run("returns loaded fragment paths", func(t *testing.T) {
		reg := createTestRegistry()
		reg.fragmentResolver.fragmentCache["path:path/to/fragment1"] = &Fragment{Content: "test"}
		reg.fragmentResolver.fragmentCache["path:path/to/fragment2"] = &Fragment{Content: "test"}

		fragments := reg.GetLoadedFragments()
		assert.Len(t, fragments, 2)
		assert.Contains(t, fragments, "path:path/to/fragment1")
		assert.Contains(t, fragments, "path:path/to/fragment2")
	})

	t.Run("returns empty for no fragments", func(t *testing.T) {
		reg := createTestRegistry()
		fragments := reg.GetLoadedFragments()
		assert.Empty(t, fragments)
	})
}

// A registry made without a repository serves only what RegisterConfig puts in
// it: RegisterConfig documents the repository as optional, so a registered
// prompt must load and render, and an unregistered one must not.
func TestNewRegistryWithRepository_NilRepositoryServesRegisteredConfigs(t *testing.T) {
	reg := NewRegistryWithRepository(nil)
	require.NoError(t, reg.RegisterConfig("greet", &Config{Spec: Spec{
		SystemTemplate: "Hello {{name}}.",
		Variables:      []VariableMetadata{{Name: "name", Required: true}},
	}}))

	got := reg.LoadWithVars("greet", map[string]string{"name": "Ada"}, "")
	require.NotNil(t, got, "a registered prompt must load without a repository")
	assert.Equal(t, "Hello Ada.", got.SystemPrompt)

	assert.Nil(t, reg.Load("missing"))
}

// Test removed: NewRegistryWithMappings relied on configMappings field that was deleted in config-first refactoring

// Test removed: SetConfigPath method was deleted in config-first refactoring

func TestRegistry_RegisterConfig(t *testing.T) {
	reg := createTestRegistry()

	config := &Config{
		Spec: Spec{
			TaskType: "my_task",
		},
	}

	err := reg.RegisterConfig("my_task", config)

	assert.NoError(t, err)
	// Verify it was registered by checking if it shows up in ListTaskTypes
	tasks := reg.ListTaskTypes()
	assert.Contains(t, tasks, "my_task")
}

func TestRegistry_ListTaskTypes(t *testing.T) {
	reg := createTestRegistry()

	t.Run("returns registered configs from cache", func(t *testing.T) {
		// Use RegisterConfig to add to the promptCache
		cfg1 := &Config{Spec: Spec{TaskType: "task1"}}
		cfg2 := &Config{Spec: Spec{TaskType: "task2"}}

		_ = reg.RegisterConfig("task1", cfg1)
		_ = reg.RegisterConfig("task2", cfg2)

		tasks := reg.ListTaskTypes()
		assert.Len(t, tasks, 2)
		assert.Contains(t, tasks, "task1")
		assert.Contains(t, tasks, "task2")
	})

	t.Run("returns empty for no registered configs", func(t *testing.T) {
		reg := createTestRegistry()
		tasks := reg.ListTaskTypes()
		assert.Empty(t, tasks)
	})
}

func TestRegistry_GetPromptInfo(t *testing.T) {
	t.Run("returns prompt info for valid task", func(t *testing.T) {
		reg := createTestRegistryWithRepo()

		// Register a config
		cfg := &Config{
			Spec: Spec{
				TaskType:    "test-task",
				Version:     "1.0.0",
				Description: "Test prompt",
				Fragments: []FragmentRef{
					{Name: "fragment1", Required: true},
					{Name: "fragment2", Required: false},
				},
				Variables: []VariableMetadata{
					{Name: "var1", Required: true, Type: "string"},
					{Name: "var2", Required: true, Type: "string"},
					{Name: "opt1", Required: false, Type: "string", Default: "default1"},
					{Name: "opt2", Required: false, Type: "string", Default: "default2"},
				},
				AllowedTools: []string{"tool1", "tool2"},
				ModelOverrides: map[string]ModelOverride{
					"override1": {},
					"override2": {},
				},
			},
		}
		_ = reg.RegisterConfig("test-task", cfg)

		info, err := reg.GetInfo("test-task")

		require.NoError(t, err)
		assert.Equal(t, "test-task", info.TaskType)
		assert.Equal(t, "1.0.0", info.Version)
		assert.Equal(t, "Test prompt", info.Description)
		assert.Equal(t, 2, info.FragmentCount)
		assert.Equal(t, []string{"var1", "var2"}, info.RequiredVars)
		assert.ElementsMatch(t, []string{"opt1", "opt2"}, info.OptionalVars)
		assert.Equal(t, []string{"tool1", "tool2"}, info.ToolAllowlist)
		assert.ElementsMatch(t, []string{"override1", "override2"}, info.ModelOverrides)
	})

	t.Run("returns error for non-existent task", func(t *testing.T) {
		reg := createTestRegistryWithRepo()

		info, err := reg.GetInfo("non-existent-task")

		assert.Error(t, err)
		assert.Nil(t, info)
		assert.Contains(t, err.Error(), "failed to get prompt info")
	})
}

// Tests for refactored helper methods

// TestRegistry_LoadTemplate_VariableValidation covers required-var validation and
// default merging on LoadTemplate, the live path that validates and merges vars.
func TestRegistry_LoadTemplate_VariableValidation(t *testing.T) {

	tests := []struct {
		name        string
		config      *Config
		vars        map[string]string
		wantErr     bool
		expectedLen int
	}{
		{
			name: "valid required and optional vars",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{
						{Name: "var1", Required: true, Type: "string"},
						{Name: "var2", Required: true, Type: "string"},
						{Name: "opt1", Required: false, Type: "string", Default: "default1"},
						{Name: "opt2", Required: false, Type: "string", Default: "default2"},
					},
				},
			},
			vars: map[string]string{
				"var1": "value1",
				"var2": "value2",
			},
			wantErr:     false,
			expectedLen: 4, // 2 required + 2 optional
		},
		{
			name: "override optional vars",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{
						{Name: "var1", Required: true, Type: "string"},
						{Name: "opt1", Required: false, Type: "string", Default: "default1"},
					},
				},
			},
			vars: map[string]string{
				"var1": "value1",
				"opt1": "override1",
			},
			wantErr:     false,
			expectedLen: 2, // 1 required + 1 optional (overridden)
		},
		{
			name: "missing required var",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{
						{Name: "var1", Required: true, Type: "string"},
						{Name: "var2", Required: true, Type: "string"},
					},
				},
			},
			vars: map[string]string{
				"var1": "value1",
				// var2 missing
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newMockRepository()
			reg := NewRegistryWithRepository(repo)
			tt.config.Spec.TaskType = "test-task"
			tt.config.Spec.SystemTemplate = "template"
			repo.prompts["test-task"] = tt.config

			tmpl, err := reg.LoadTemplate("test-task", tt.vars, "")

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, tmpl)
				return
			}

			require.NoError(t, err)
			assert.Len(t, tmpl.DefaultVars, tt.expectedLen)
			for k, v := range tt.vars {
				assert.Equal(t, v, tmpl.DefaultVars[k], "caller value for %q must win over default", k)
			}
		})
	}
}

func TestRegistry_ApplyModelOverrides(t *testing.T) {
	reg := createTestRegistry()

	tests := []struct {
		name           string
		config         *Config
		model          string
		expectedResult string
	}{
		{
			name: "no model specified",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
				},
			},
			model:          "",
			expectedResult: "base template",
		},
		{
			name: "model with template override",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{
						"gpt-4": {
							SystemTemplate: "gpt-4 template",
						},
					},
				},
			},
			model:          "gpt-4",
			expectedResult: "gpt-4 template",
		},
		{
			name: "overrides for other models only",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{"claude-3-opus": {SystemTemplate: "opus"}},
				},
			},
			model:          "claude-3-opus-20240229",
			expectedResult: "base template",
		},
		{
			name: "model with prefix override",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{
						"gpt-4": {SystemTemplatePrefix: "<thinking>\n"},
					},
				},
			},
			model:          "gpt-4",
			expectedResult: "<thinking>\nbase template",
		},
		{
			name: "model with prefix, replacement and suffix",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{
						"gpt-4": {SystemTemplatePrefix: "[", SystemTemplate: "gpt-4 template", SystemTemplateSuffix: "]"},
					},
				},
			},
			model:          "gpt-4",
			expectedResult: "[gpt-4 template]",
		},
		{
			name: "model with suffix override",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{
						"gpt-4": {
							SystemTemplateSuffix: " additional instructions",
						},
					},
				},
			},
			model:          "gpt-4",
			expectedResult: "base template additional instructions",
		},
		{
			name: "model with both template and suffix",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{
						"gpt-4": {
							SystemTemplate:       "gpt-4 template",
							SystemTemplateSuffix: " with suffix",
						},
					},
				},
			},
			model:          "gpt-4",
			expectedResult: "gpt-4 template with suffix",
		},
		{
			name: "model without override uses base",
			config: &Config{
				Spec: Spec{
					SystemTemplate: "base template",
					ModelOverrides: map[string]ModelOverride{
						"gpt-4": {
							SystemTemplate: "gpt-4 template",
						},
					},
				},
			},
			model:          "claude-3",
			expectedResult: "base template",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reg.applyModelOverrides(tt.config, tt.model)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestRegistry_LoadTemplate(t *testing.T) {
	t.Run("returns raw template without rendering", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "Hello {{name}}, you are {{role}}.",
				Variables: []VariableMetadata{
					{Name: "name", Required: true, Type: "string"},
					{Name: "role", Required: false, Type: "string", Default: "assistant"},
				},
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{"name": "Alice"}, "")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		// Raw template must contain placeholders — not rendered
		assert.Equal(t, "Hello {{name}}, you are {{role}}.", tmpl.RawTemplate)
		assert.Equal(t, "test-task", tmpl.TaskType)
		// Default vars should be merged into DefaultVars
		assert.Equal(t, "Alice", tmpl.DefaultVars["name"])
		assert.Equal(t, "assistant", tmpl.DefaultVars["role"])
	})

	t.Run("applies model overrides to raw template", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "base template {{var}}",
				Variables: []VariableMetadata{
					{Name: "var", Required: false, Type: "string", Default: "x"},
				},
				ModelOverrides: map[string]ModelOverride{
					"gpt-4": {SystemTemplate: "gpt-4 template {{var}}"},
				},
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{}, "gpt-4")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		assert.Equal(t, "gpt-4 template {{var}}", tmpl.RawTemplate)
		assert.Equal(t, "gpt-4", tmpl.ModelOverride)
	})

	t.Run("returns empty ModelOverride when no override applied", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "base template",
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{}, "")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		assert.Equal(t, "base template", tmpl.RawTemplate)
		assert.Equal(t, "", tmpl.ModelOverride)
	})

	t.Run("returns error for missing config", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		tmpl, err := reg.LoadTemplate("nonexistent", map[string]string{}, "")

		assert.Error(t, err)
		assert.Nil(t, tmpl)
	})

	t.Run("includes fragment variables in DefaultVars", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		repo.fragments["my-fragment"] = &Fragment{
			Content: "fragment content here",
		}

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "{{my-fragment}} and {{var}}",
				Fragments: []FragmentRef{
					{Name: "my-fragment", Required: true},
				},
				Variables: []VariableMetadata{
					{Name: "var", Required: false, Type: "string", Default: "val"},
				},
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{}, "")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		// Fragment vars should be present
		assert.NotEmpty(t, tmpl.FragmentVars)
		assert.Equal(t, "fragment content here", tmpl.FragmentVars["my-fragment"])
	})

	t.Run("includes required vars from config", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "Hello {{name}}",
				Variables: []VariableMetadata{
					{Name: "name", Required: true, Type: "string"},
					{Name: "opt", Required: false, Type: "string", Default: "default"},
				},
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{"name": "Bob"}, "")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		assert.Equal(t, []string{"name"}, tmpl.RequiredVars)
	})

	t.Run("includes validators", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		enabled := true
		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "template",
				Validators: []ValidatorConfig{
					{Type: "content_safety", Params: map[string]interface{}{"level": "strict"}, Enabled: &enabled},
				},
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{}, "")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		require.Len(t, tmpl.Validators, 1)
		assert.Equal(t, "content_safety", tmpl.Validators[0].Type)
	})

	t.Run("includes allowed tools", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "template",
				AllowedTools:   []string{"tool_a", "tool_b"},
			},
		}
		repo.prompts["test-task"] = cfg

		tmpl, err := reg.LoadTemplate("test-task", map[string]string{}, "")

		require.NoError(t, err)
		require.NotNil(t, tmpl)
		assert.Equal(t, []string{"tool_a", "tool_b"}, tmpl.AllowedTools)
	})
}

func TestRegistry_LoadWithVars_UsesLoadTemplate(t *testing.T) {
	t.Run("LoadWithVars still renders template correctly after refactor", func(t *testing.T) {
		repo := newMockRepository()
		reg := NewRegistryWithRepository(repo)

		cfg := &Config{
			Spec: Spec{
				TaskType:       "test-task",
				SystemTemplate: "Hello {{name}}!",
				Variables: []VariableMetadata{
					{Name: "name", Required: true, Type: "string"},
				},
			},
		}
		repo.prompts["test-task"] = cfg

		assembled := reg.LoadWithVars("test-task", map[string]string{"name": "World"}, "")

		require.NotNil(t, assembled)
		assert.Equal(t, "Hello World!", assembled.SystemPrompt)
		assert.Equal(t, "test-task", assembled.TaskType)
	})
}

func TestRegistry_MergeVars(t *testing.T) {
	reg := createTestRegistry()

	tests := []struct {
		name     string
		config   *Config
		vars     map[string]string
		expected map[string]string
	}{
		{
			name: "no optional vars",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{},
				},
			},
			vars: map[string]string{
				"var1": "value1",
			},
			expected: map[string]string{
				"var1": "value1",
			},
		},
		{
			name: "optional vars with no overrides",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{
						{Name: "opt1", Required: false, Type: "string", Default: "default1"},
						{Name: "opt2", Required: false, Type: "string", Default: "default2"},
					},
				},
			},
			vars: map[string]string{
				"var1": "value1",
			},
			expected: map[string]string{
				"opt1": "default1",
				"opt2": "default2",
				"var1": "value1",
			},
		},
		{
			name: "override optional vars",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{
						{Name: "opt1", Required: false, Type: "string", Default: "default1"},
						{Name: "opt2", Required: false, Type: "string", Default: "default2"},
					},
				},
			},
			vars: map[string]string{
				"opt1": "override1", // Override default
				"var1": "value1",
			},
			expected: map[string]string{
				"opt1": "override1",
				"opt2": "default2",
				"var1": "value1",
			},
		},
		{
			// Issue #1292: an optional var with an explicit empty-string
			// default must register (as empty), so a {{var}} reference renders
			// to "" instead of the renderer hard-erroring on an unresolved
			// placeholder. A var with no default at all (nil) still doesn't
			// register.
			name: "optional var with empty-string default registers as empty",
			config: &Config{
				Spec: Spec{
					Variables: []VariableMetadata{
						{Name: "opt_empty", Required: false, Type: "string", Default: ""},
						{Name: "opt_nodefault", Required: false, Type: "string"},
						{Name: "opt_set", Required: false, Type: "string", Default: "x"},
					},
				},
			},
			vars: map[string]string{},
			expected: map[string]string{
				"opt_empty": "",
				"opt_set":   "x",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := reg.mergeVars(tt.config, tt.vars)

			assert.Len(t, result, len(tt.expected))
			for key, expectedVal := range tt.expected {
				assert.Equal(t, expectedVal, result[key], "Variable %s mismatch", key)
			}
		})
	}
}

func TestRegistry_CallParameters(t *testing.T) {
	maxTokens, temp, overrideTemp, topP, freq, zeroTopP := 300, 0.8, 0.0, 0.9, 0.3, 0.0
	topK, overrideTopK := 40, 5
	repo := newMockRepository()
	require.NoError(t, repo.SavePrompt(&Config{Spec: Spec{
		TaskType: "p", SystemTemplate: "x",
		Parameters: &ParametersPack{MaxTokens: &maxTokens, Temperature: &temp, TopP: &topP, TopK: &topK},
		ModelOverrides: map[string]ModelOverride{
			"m1": {Parameters: &ParametersPack{Temperature: &overrideTemp, FrequencyPenalty: &freq, TopK: &overrideTopK}},
			"m2": {Parameters: &ParametersPack{TopP: &zeroTopP}},
		},
	}}))
	reg := NewRegistryWithRepository(repo)

	got := reg.CallParameters("p", "m1")
	assert.Equal(t, 300, got.MaxTokens, "the prompt's, where the override sets none")
	assert.Zero(t, got.Temperature, "the override's explicit zero")
	assert.True(t, got.TemperatureSet, "a zero the override set is set, not unset")
	assert.InDelta(t, 0.9, got.TopP, 1e-6)
	require.NotNil(t, got.FrequencyPenalty)
	assert.InDelta(t, 0.3, *got.FrequencyPenalty, 1e-6)
	assert.Nil(t, got.PresencePenalty)
	require.NotNil(t, got.TopK)
	assert.Equal(t, 5, *got.TopK, "the override's top_k")

	got = reg.CallParameters("p", "m2")
	assert.Zero(t, got.TopP, "the override's explicit zero")
	assert.True(t, got.TopPSet, "a zero top_p the override set is set, not unset (#3064)")

	got = reg.CallParameters("p", "other")
	assert.Equal(t, 300, got.MaxTokens)
	assert.InDelta(t, 0.8, got.Temperature, 1e-6)
	assert.Nil(t, got.FrequencyPenalty)
	assert.True(t, got.TopPSet, "the prompt's top_p")
	require.NotNil(t, got.TopK)
	assert.Equal(t, 40, *got.TopK, "the prompt's top_k")

	assert.Equal(t, CallParams{}, reg.CallParameters("missing", "m1"))
	assert.Equal(t, CallParams{}, reg.CallParameters("", "m1"))
}
