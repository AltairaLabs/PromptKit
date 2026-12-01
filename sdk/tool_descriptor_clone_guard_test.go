package sdk

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// fillValue sets v, and everything reachable from it, to non-zero values, so a
// clone that drops a field or shares one with its source shows up.
func fillValue(v reflect.Value, depth int) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("s")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.Pointer:
		if depth > 6 {
			return
		}
		v.Set(reflect.New(v.Type().Elem()))
		fillValue(v.Elem(), depth+1)
	case reflect.Slice:
		if depth > 6 {
			return
		}
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		for i := 0; i < 2; i++ {
			fillValue(v.Index(i), depth+1)
		}
	case reflect.Map:
		if depth > 6 {
			return
		}
		v.Set(reflect.MakeMap(v.Type()))
		k := reflect.New(v.Type().Key()).Elem()
		fillValue(k, depth+1)
		e := reflect.New(v.Type().Elem()).Elem()
		fillValue(e, depth+1)
		v.SetMapIndex(k, e)
	case reflect.Interface:
		// any: a nested document, like a decoded JSON value.
		v.Set(reflect.ValueOf(map[string]any{"k": []any{"v", map[string]any{"n": 1}}}))
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillValue(v.Field(i), depth+1)
			}
		}
	}
}

// aliases walks a and b in step and reports every pointer, non-empty slice,
// map or interface-held reference that both hold at the same address.
func aliases(path string, a, b reflect.Value, out *[]string) {
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return
		}
		if a.Pointer() == b.Pointer() {
			*out = append(*out, path)
			return
		}
		aliases(path, a.Elem(), b.Elem(), out)
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return
		}
		aliases(path, a.Elem(), b.Elem(), out)
	case reflect.Slice:
		if a.Len() == 0 || b.Len() == 0 {
			return
		}
		if a.Pointer() == b.Pointer() {
			*out = append(*out, path)
			return
		}
		for i := 0; i < a.Len() && i < b.Len(); i++ {
			aliases(fmt.Sprintf("%s[%d]", path, i), a.Index(i), b.Index(i), out)
		}
	case reflect.Map:
		if a.Len() == 0 || b.Len() == 0 {
			return
		}
		if a.Pointer() == b.Pointer() {
			*out = append(*out, path)
			return
		}
		iter := a.MapRange()
		for iter.Next() {
			bv := b.MapIndex(iter.Key())
			if bv.IsValid() {
				aliases(fmt.Sprintf("%s[%v]", path, iter.Key()), iter.Value(), bv, out)
			}
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if a.Type().Field(i).IsExported() {
				aliases(path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i), out)
			}
		}
	}
}

func filledDescriptor() *tools.ToolDescriptor {
	d := &tools.ToolDescriptor{}
	fillValue(reflect.ValueOf(d).Elem(), 0)
	return d
}

// cloneToolDescriptor must copy every field of a descriptor, at every depth,
// and share no pointer, slice or map with the original: a Fork or a patch
// function working on the copy must not reach the parent's descriptor. The
// descriptor is filled by reflection, so a field added later is covered.
func TestCloneToolDescriptor_CopiesEveryFieldAndSharesNothing(t *testing.T) {
	src := filledDescriptor()
	require.NotNil(t, src.HTTPConfig.Request, "the fill reaches nested structs")
	require.NotEmpty(t, src.MockParts)

	got := cloneToolDescriptor(src)

	assert.Equal(t, src, got, "every field is copied")
	var shared []string
	aliases("ToolDescriptor", reflect.ValueOf(src), reflect.ValueOf(got), &shared)
	assert.Empty(t, shared, "the clone shares no reference with its source")
}
