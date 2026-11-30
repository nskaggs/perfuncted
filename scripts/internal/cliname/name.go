// Package cliname owns the CLI generator and API verifier's shared rules
// for selecting Go methods and mapping their names to commands.
package cliname

import (
	"fmt"
	"go/types"
	"slices"
	"strings"
	"unicode"
)

// Hyphenate converts a Go method name to its command spelling.
func Hyphenate(s string) string {
	if s == "" {
		return ""
	}
	var words []string
	var buf []rune
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		ch := r[i]
		if i > 0 && unicode.IsUpper(ch) && (unicode.IsLower(r[i-1]) || (i+1 < len(r) && unicode.IsLower(r[i+1]))) {
			if len(buf) > 0 {
				words = append(words, string(buf))
				buf = []rune{}
			}
		}
		buf = append(buf, unicode.ToLower(ch))
	}
	if len(buf) > 0 {
		words = append(words, string(buf))
	}
	return strings.Join(words, "-")
}

// ExportedMethods returns the exported pointer and value methods of a named type.
func ExportedMethods(pkg *types.Package, typeName string) ([]*types.Func, error) {
	obj := pkg.Scope().Lookup(typeName)
	if obj == nil {
		return nil, fmt.Errorf("type %s not found in package %s", typeName, pkg.Path())
	}
	named, ok := obj.Type().(*types.Named)
	if !ok {
		return nil, fmt.Errorf("%s is not a named type", typeName)
	}
	ms := types.NewMethodSet(types.NewPointer(named))
	out := make([]*types.Func, 0, ms.Len())
	for i := 0; i < ms.Len(); i++ {
		if method, ok := ms.At(i).Obj().(*types.Func); ok && method.Exported() {
			out = append(out, method)
		}
	}
	slices.SortFunc(out, func(a, b *types.Func) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return out, nil
}
