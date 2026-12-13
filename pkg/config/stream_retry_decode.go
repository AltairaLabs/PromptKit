package config

import (
	"bytes"
	"encoding/json"
	"strings"
)

// streamRetryFields has StreamRetryConfig's fields without its decode
// methods, so decoding into it does not recurse.
type streamRetryFields StreamRetryConfig

// UnmarshalYAML decodes a stream_retry block, reading an explicit
// max_attempts below 1 as 1 (no retry) so it is not mistaken for an absent
// key, which keeps the default.
//
// It takes the yaml.v2-style unmarshal callback on purpose: yaml.v3 then
// decodes the block with the calling decoder, so a strict (KnownFields)
// decode still rejects an unknown key here, with its line in the file.
func (c *StreamRetryConfig) UnmarshalYAML(unmarshal func(any) error) error {
	if err := unmarshal((*streamRetryFields)(c)); err != nil {
		return err
	}
	var keys map[string]any
	if err := unmarshal(&keys); err != nil {
		return err
	}
	c.readExplicitMaxAttempts(keys["max_attempts"] != nil)
	return nil
}

// UnmarshalJSON decodes a stream_retry object, reading an explicit
// max_attempts below 1 as 1 (no retry), as UnmarshalYAML does.
//
// An unknown key in the object is an error. encoding/json does not pass a
// caller's DisallowUnknownFields into a custom Unmarshaler, so this method
// cannot tell a strict decode from a lenient one; it is always strict, as
// PromptKit's own loaders are.
func (c *StreamRetryConfig) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode((*streamRetryFields)(c)); err != nil {
		return err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	present := false
	for k, v := range keys {
		// encoding/json matches keys to fields case-insensitively.
		if strings.EqualFold(k, "max_attempts") && string(v) != "null" {
			present = true
		}
	}
	c.readExplicitMaxAttempts(present)
	return nil
}

func (c *StreamRetryConfig) readExplicitMaxAttempts(present bool) {
	if present && c.MaxAttempts < 1 {
		c.MaxAttempts = 1
	}
}
