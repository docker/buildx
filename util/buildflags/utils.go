package buildflags

import (
	"slices"

	"github.com/zclconf/go-cty/cty"
	"github.com/zclconf/go-cty/cty/gocty"
)

type comparable[E any] interface {
	Equal(other E) bool
}

// removeDupes keeps the first occurrence of each entry in declaration order.
// Clip the result so sibling targets can append without overwriting each other.
func removeDupes[E comparable[E]](s []E) []E {
	for i, entry := range s {
		if !slices.ContainsFunc(s[:i], entry.Equal) {
			continue
		}

		// Copy the unique prefix only when we find the first duplicate.
		unique := make([]E, i, len(s)-1)
		copy(unique, s[:i])
		for _, next := range s[i+1:] {
			if !slices.ContainsFunc(unique, next.Equal) {
				unique = append(unique, next)
			}
		}
		return slices.Clip(unique)
	}
	return slices.Clip(s)
}

func getAndDelete(m map[string]cty.Value, attr string, gv any) error {
	if v, ok := m[attr]; ok && v.IsKnown() {
		delete(m, attr)
		return gocty.FromCtyValue(v, gv)
	}
	return nil
}

func asMap(m map[string]cty.Value) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		if v.IsKnown() {
			out[k] = v.AsString()
		}
	}
	return out
}

func isEmptyOrUnknown(v cty.Value) bool {
	return !v.IsKnown() || (v.Type() == cty.String && v.AsString() == "")
}

// Seq is a temporary definition of iter.Seq until we are able to migrate
// to using go1.23 as our minimum version. This can be removed when go1.24
// is released and usages can be changed to use rangefunc.
type Seq[V any] func(yield func(V) bool)

func eachElement(in cty.Value) Seq[cty.Value] {
	return func(yield func(v cty.Value) bool) {
		for elem := in.ElementIterator(); elem.Next(); {
			_, value := elem.Element()
			if isEmptyOrUnknown(value) {
				continue
			}

			if !yield(value) {
				return
			}
		}
	}
}
