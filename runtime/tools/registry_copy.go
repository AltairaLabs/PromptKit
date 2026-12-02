package tools

import "reflect"

// DetachedCopy returns [Registry.Detached] holding a deep copy of every
// descriptor visible from r: r's own and, for a registry made with
// [Registry.Child], its parent chain's, the nearest winning. It holds no
// executor beyond the defaults every registry has; an owner registers its own
// and then takes r's with [Registry.AdoptExecutors], so its own keep their
// place without one replacing another. What is registered on the copy stays
// on it, and a change to a descriptor it holds changes none of r's, so one
// owner's hooks and executors cannot change what the other's see (RFC 0016).
//
// It differs from [Registry.Fork], which copies only r's own maps (no parent
// chain), shares the descriptors themselves, and takes r's executors with
// them.
func (r *Registry) DetachedCopy() *Registry {
	cp := r.Detached()
	if r == nil {
		return cp
	}
	for name, d := range r.visibleTools() {
		cp.tools[name] = cloneDescriptor(d)
	}
	return cp
}

// Clone returns a copy of d that shares no mutable state with it, at any
// depth: a change to the copy, its schemas, labels or bindings included,
// changes nothing of d's. A nil d returns nil.
func (d *ToolDescriptor) Clone() *ToolDescriptor { return cloneDescriptor(d) }

// cloneDescriptor returns a copy of d that shares no mutable state with
// it: every pointer, slice, map and interface value is copied recursively, so
// a field added to ToolDescriptor is cloned without a change here. A hook,
// executor or patch function working on the copy cannot change what the
// original's hooks and executors see (RFC 0016).
func cloneDescriptor(d *ToolDescriptor) *ToolDescriptor {
	if d == nil {
		return nil
	}
	out := reflect.New(reflect.TypeOf(*d)).Elem()
	deepCopyValue(out, reflect.ValueOf(*d))
	cp := out.Interface().(ToolDescriptor)
	return &cp
}

// deepCopyValue copies src into dst, which must be settable and of src's type.
// Unexported fields are copied as they are: the descriptor types have none.
func deepCopyValue(dst, src reflect.Value) {
	kind := src.Kind()
	if kind == reflect.Struct {
		dst.Set(src) // unexported fields and plain values
		for i := 0; i < src.NumField(); i++ {
			if src.Type().Field(i).IsExported() {
				deepCopyValue(dst.Field(i), src.Field(i))
			}
		}
		return
	}
	if kind == reflect.Map {
		deepCopyMap(dst, src)
		return
	}
	if kind == reflect.Slice || kind == reflect.Pointer || kind == reflect.Interface {
		deepCopyRef(dst, src)
		return
	}
	dst.Set(src)
}

// deepCopyRef copies a pointer, interface or slice value.
func deepCopyRef(dst, src reflect.Value) {
	if src.IsNil() {
		return
	}
	switch src.Kind() { //nolint:exhaustive // the caller passes only these three kinds
	case reflect.Pointer:
		dst.Set(reflect.New(src.Type().Elem()))
		deepCopyValue(dst.Elem(), src.Elem())
	case reflect.Interface:
		inner := reflect.New(src.Elem().Type()).Elem()
		deepCopyValue(inner, src.Elem())
		dst.Set(inner)
	default: // slice
		dst.Set(reflect.MakeSlice(src.Type(), src.Len(), src.Len()))
		for i := 0; i < src.Len(); i++ {
			deepCopyValue(dst.Index(i), src.Index(i))
		}
	}
}

func deepCopyMap(dst, src reflect.Value) {
	if src.IsNil() {
		return
	}
	dst.Set(reflect.MakeMapWithSize(src.Type(), src.Len()))
	iter := src.MapRange()
	for iter.Next() {
		k := reflect.New(src.Type().Key()).Elem()
		deepCopyValue(k, iter.Key())
		v := reflect.New(src.Type().Elem()).Elem()
		deepCopyValue(v, iter.Value())
		dst.SetMapIndex(k, v)
	}
}
