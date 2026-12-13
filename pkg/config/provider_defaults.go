package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// providerDefaultsWire is ProviderDefaults as a config file writes it, with
// temperature and top_p as pointers so a key that is present, even as 0, can
// be told from a key that is absent. Its keys must match ProviderDefaults'
// (TestProviderDefaultsWire_MatchesConfigKeys).
type providerDefaultsWire struct {
	Temperature   *float32 `json:"temperature,omitempty" yaml:"temperature,omitempty"`
	TopP          *float32 `json:"top_p,omitempty" yaml:"top_p,omitempty"`
	MaxTokens     int      `json:"max_tokens,omitempty" yaml:"max_tokens,omitempty"`
	PromptCaching *bool    `json:"prompt_caching,omitempty" yaml:"prompt_caching,omitempty"`
}

// providerDefaultsTypeName is how yaml.v3 names ProviderDefaults in an
// unknown-key error, which UnmarshalYAML reproduces.
var providerDefaultsTypeName = reflect.TypeOf(ProviderDefaults{}).String()

// wire returns d as written: temperature and top_p when set, explicitly or by
// a non-zero value.
func (d *ProviderDefaults) wire() providerDefaultsWire {
	w := providerDefaultsWire{MaxTokens: d.MaxTokens, PromptCaching: d.PromptCaching}
	if d.TemperatureSet || d.Temperature != 0 {
		v := d.Temperature
		w.Temperature = &v
	}
	if d.TopPSet || d.TopP != 0 {
		v := d.TopP
		w.TopP = &v
	}
	return w
}

// fromWire sets the fields of d that w names, as a stock decoder does, marking
// temperature and top_p set when present. A field w does not name keeps its
// value: decoding prefills w's MaxTokens and PromptCaching from d.
func (d *ProviderDefaults) fromWire(w *providerDefaultsWire) {
	d.MaxTokens, d.PromptCaching = w.MaxTokens, w.PromptCaching
	if w.Temperature != nil {
		d.Temperature, d.TemperatureSet = *w.Temperature, true
	}
	if w.TopP != nil {
		d.TopP, d.TopPSet = *w.TopP, true
	}
}

// prefilledWire returns the wire form decoding starts from: d's MaxTokens and
// PromptCaching, so a document that leaves them out keeps them, and no
// temperature or top_p, so their presence in the document can be seen.
func (d *ProviderDefaults) prefilledWire() providerDefaultsWire {
	return providerDefaultsWire{MaxTokens: d.MaxTokens, PromptCaching: d.PromptCaching}
}

// MarshalYAML writes d, including a temperature or top_p of 0 that is set.
func (d ProviderDefaults) MarshalYAML() (any, error) {
	return d.wire(), nil
}

// MarshalJSON writes d, including a temperature or top_p of 0 that is set.
func (d ProviderDefaults) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.wire())
}

// UnmarshalYAML reads d, marking temperature and top_p set when the config
// names them. An unknown key is an error, as everywhere in a strictly decoded
// config: yaml.v3 does not carry KnownFields into a custom unmarshaler, so the
// keys are checked here, with yaml.v3's message.
func (d *ProviderDefaults) UnmarshalYAML(value *yaml.Node) error {
	if err := checkKnownYAMLKeys(value, reflect.TypeOf(providerDefaultsWire{}), providerDefaultsTypeName); err != nil {
		return err
	}
	w := d.prefilledWire()
	if err := value.Decode(&w); err != nil {
		return err
	}
	d.fromWire(&w)
	return nil
}

// UnmarshalJSON reads d, marking temperature and top_p set when the document
// names them.
func (d *ProviderDefaults) UnmarshalJSON(data []byte) error {
	w := d.prefilledWire()
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	d.fromWire(&w)
	return nil
}

// checkKnownYAMLKeys returns a *yaml.TypeError naming each key of node, a
// mapping, that is not a yaml field of typ, worded as yaml.v3's KnownFields
// error. It follows aliases and merge keys (<<), so a key merged in from an
// anchored mapping is checked too. A node that is not a mapping has no keys to
// check; decoding reports its type.
func checkKnownYAMLKeys(node *yaml.Node, typ reflect.Type, typeName string) error {
	known := make(map[string]bool, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		known[strings.Split(typ.Field(i).Tag.Get("yaml"), ",")[0]] = true
	}
	var unknown []string
	collectUnknownYAMLKeys(node, known, typeName, &unknown, 0)
	if len(unknown) == 0 {
		return nil
	}
	return &yaml.TypeError{Errors: unknown}
}

// maxYAMLMergeDepth bounds how deep merge keys are followed, against a
// document whose aliases form a cycle.
const maxYAMLMergeDepth = 32

func collectUnknownYAMLKeys(node *yaml.Node, known map[string]bool, typeName string, unknown *[]string, depth int) {
	if depth > maxYAMLMergeDepth {
		return
	}
	if node.Kind == yaml.AliasNode && node.Alias != nil {
		collectUnknownYAMLKeys(node.Alias, known, typeName, unknown, depth+1)
		return
	}
	if node.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 { // a mapping node holds key, value pairs
		key, value := node.Content[i], node.Content[i+1]
		if key.ShortTag() == "!!merge" {
			for _, m := range mergedYAMLNodes(value) {
				collectUnknownYAMLKeys(m, known, typeName, unknown, depth+1)
			}
			continue
		}
		if !known[key.Value] {
			*unknown = append(*unknown,
				fmt.Sprintf("line %d: field %s not found in type %s", key.Line, key.Value, typeName))
		}
	}
}

// mergedYAMLNodes returns the mappings a merge key's value names: one alias or
// mapping, or a sequence of them.
func mergedYAMLNodes(value *yaml.Node) []*yaml.Node {
	if value.Kind == yaml.SequenceNode {
		return value.Content
	}
	return []*yaml.Node{value}
}
