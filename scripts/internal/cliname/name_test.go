package cliname

import (
	"go/token"
	"go/types"
	"testing"
)

func TestHyphenateCommandNaming(t *testing.T) {
	for _, tc := range []struct{ method, command string }{
		{"", ""},
		{"GrabFullHash", "grab-full-hash"},
		{"FindWindow", "find-window"},
		{"HTTPGet", "http-get"},
		{"URLValue", "url-value"},
		{"ID", "id"},
		{"List", "list"},
		{"ÉtagePlan", "étage-plan"},
	} {
		if got := Hyphenate(tc.method); got != tc.command {
			t.Errorf("Hyphenate(%q) = %q; want %q", tc.method, got, tc.command)
		}
	}
}

func TestExportedMethodsUsesPointerMethodSet(t *testing.T) {
	pkg := types.NewPackage("example.com/test", "test")
	obj := types.NewTypeName(token.NoPos, pkg, "Fixture", nil)
	named := types.NewNamed(obj, types.NewStruct(nil, nil), nil)
	if duplicate := pkg.Scope().Insert(obj); duplicate != nil {
		t.Fatalf("duplicate type %v", duplicate)
	}
	receiver := types.NewVar(token.NoPos, pkg, "recv", types.NewPointer(named))
	signature := types.NewSignatureType(receiver, nil, nil, types.NewTuple(), types.NewTuple(), false)
	named.AddMethod(types.NewFunc(token.NoPos, pkg, "Open", signature))
	named.AddMethod(types.NewFunc(token.NoPos, pkg, "private", signature))
	valueReceiver := types.NewVar(token.NoPos, pkg, "recv", named)
	valueSignature := types.NewSignatureType(valueReceiver, nil, nil, types.NewTuple(), types.NewTuple(), false)
	named.AddMethod(types.NewFunc(token.NoPos, pkg, "Info", valueSignature))
	got, err := ExportedMethods(pkg, "Fixture")
	if err != nil || len(got) != 2 || got[0].Name() != "Info" || got[1].Name() != "Open" {
		t.Fatalf("exported methods=%v error=%v", got, err)
	}
	if _, err := ExportedMethods(pkg, "Missing"); err == nil {
		t.Fatal("missing named type was accepted")
	}
	notNamed := types.NewVar(token.NoPos, pkg, "Var", types.Typ[types.Int])
	pkg.Scope().Insert(notNamed)
	if _, err := ExportedMethods(pkg, "Var"); err == nil {
		t.Fatal("non-named variable was accepted")
	}
}
