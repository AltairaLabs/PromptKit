package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A provider file's defaults.temperature: 0 is a setting: it loads as set
// and is written back as temperature: 0, in YAML and in JSON. A key that is
// absent stays absent (#3064). Before, 0 and absent decoded the same, so an
// explicit 0 was lost.
func TestProviderDefaults_ExplicitZeroSamplingRoundTrips(t *testing.T) {
	p, err := LoadProvider(writeManifest(t, providerHeader+"spec:\n  type: openai\n"+
		"  defaults:\n    temperature: 0\n    max_tokens: 64\n"))
	if err != nil {
		t.Fatalf("LoadProvider: %v", err)
	}
	want := ProviderDefaults{Temperature: 0, TemperatureSet: true, MaxTokens: 64}
	if p.Defaults != want {
		t.Fatalf("loaded defaults %+v, want %+v", p.Defaults, want)
	}

	out, err := yaml.Marshal(p.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "temperature: 0\nmax_tokens: 64\n" {
		t.Errorf("written YAML = %q, want temperature: 0 kept and top_p absent", got)
	}
	var back ProviderDefaults
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back != want {
		t.Errorf("YAML round trip %+v, want %+v", back, want)
	}

	js, err := json.Marshal(p.Defaults)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(js); got != `{"temperature":0,"max_tokens":64}` {
		t.Errorf("written JSON = %s, want temperature 0 kept and top_p absent", got)
	}
	back = ProviderDefaults{}
	if err := json.Unmarshal(js, &back); err != nil {
		t.Fatal(err)
	}
	if back != want {
		t.Errorf("JSON round trip %+v, want %+v", back, want)
	}
}

// A null value is the same as an absent key.
func TestProviderDefaults_NullIsUnset(t *testing.T) {
	var d ProviderDefaults
	if err := yaml.Unmarshal([]byte("temperature: null\ntop_p: 0.5\n"), &d); err != nil {
		t.Fatal(err)
	}
	if want := (ProviderDefaults{TopP: 0.5, TopPSet: true}); d != want {
		t.Errorf("YAML %+v, want %+v", d, want)
	}
	d = ProviderDefaults{}
	if err := json.Unmarshal([]byte(`{"temperature":null,"top_p":0.5}`), &d); err != nil {
		t.Fatal(err)
	}
	if want := (ProviderDefaults{TopP: 0.5, TopPSet: true}); d != want {
		t.Errorf("JSON %+v, want %+v", d, want)
	}
}

// The custom unmarshaler keeps strict decoding: an unknown key under defaults
// is still an error, with yaml.v3's message and the file's line.
func TestProviderDefaults_UnknownKeyStillRejected(t *testing.T) {
	path := writeManifest(t, providerHeader+"spec:\n  type: openai\n"+
		"  defaults:\n    temperature: 0\n    temprature: 0.2\n")
	_, err := LoadProvider(path)
	want := "invalid Provider file " + path +
		": yaml: unmarshal errors:\n  line 9: field temprature not found in type config.ProviderDefaults"
	if err == nil || err.Error() != want {
		t.Errorf("error =\n%v\nwant\n%s", err, want)
	}
}

// Defaults shared through an anchor and a merge key load as written, an
// explicit 0 included, and an unknown key in the merged mapping is still
// rejected, as yaml.v3 rejects one under a merge key without the custom
// decoder.
func TestProviderDefaults_MergeKeys(t *testing.T) {
	type doc struct {
		Base     map[string]any   `yaml:"base"`
		Defaults ProviderDefaults `yaml:"defaults"`
	}
	got, err := decodeStrict[doc]([]byte("base: &b\n  temperature: 0\n  max_tokens: 9\n" +
		"defaults:\n  <<: *b\n  top_p: 0.5\n"))
	if err != nil {
		t.Fatalf("merge key: %v", err)
	}
	want := ProviderDefaults{TemperatureSet: true, MaxTokens: 9, TopP: 0.5, TopPSet: true}
	if got.Defaults != want {
		t.Errorf("merged defaults %+v, want %+v", got.Defaults, want)
	}

	_, err = decodeStrict[doc]([]byte("base: &b\n  temprature: 0.2\n" +
		"defaults:\n  <<: [*b]\n  top_p: 0.5\n"))
	wantErr := "yaml: unmarshal errors:\n  line 2: field temprature not found in type config.ProviderDefaults"
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Errorf("unknown key in a merged mapping: error = %v, want it to contain %q", err, wantErr)
	}
}

// Decoding onto filled defaults sets only the keys the document names, as a
// stock decoder does.
func TestProviderDefaults_DecodeKeepsFieldsTheDocumentLeavesOut(t *testing.T) {
	off := false
	start := ProviderDefaults{Temperature: 0.3, MaxTokens: 7, PromptCaching: &off}
	y := start
	if err := yaml.Unmarshal([]byte("top_p: 0\n"), &y); err != nil {
		t.Fatal(err)
	}
	j := start
	if err := json.Unmarshal([]byte(`{"top_p":0}`), &j); err != nil {
		t.Fatal(err)
	}
	want := ProviderDefaults{Temperature: 0.3, MaxTokens: 7, PromptCaching: &off, TopPSet: true}
	for name, got := range map[string]ProviderDefaults{"yaml": y, "json": j} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	out, err := json.Marshal(ProviderDefaults{TopPSet: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"top_p":0}` {
		t.Errorf("an explicit top_p of 0 is written as %s, want {\"top_p\":0}", out)
	}
}

// providerDefaultsWire carries every config key of ProviderDefaults, under the
// same json and yaml names, or a key added to ProviderDefaults would be dropped
// on load and on write.
func TestProviderDefaultsWire_MatchesConfigKeys(t *testing.T) {
	keys := func(typ reflect.Type) map[string]string {
		out := map[string]string{}
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Tag.Get("yaml") == "-" {
				continue
			}
			out[strings.Split(f.Tag.Get("yaml"), ",")[0]] = f.Tag.Get("json")
		}
		return out
	}
	got := keys(reflect.TypeOf(providerDefaultsWire{}))
	want := keys(reflect.TypeOf(ProviderDefaults{}))
	if !reflect.DeepEqual(got, want) {
		t.Errorf("providerDefaultsWire keys %v\nProviderDefaults keys    %v", got, want)
	}
}
