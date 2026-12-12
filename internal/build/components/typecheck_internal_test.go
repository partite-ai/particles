package components

import (
	"reflect"
	"testing"
)

func TestStripNpmPrefix(t *testing.T) {
	for in, want := range map[string]string{
		"npm:lodash":             "lodash",
		"npm:lodash@^4.17.0":     "lodash",
		"npm:lodash@^4.17.0/get": "lodash/get",
		"npm:lodash/get":         "lodash/get",
		"npm:@scope/pkg":         "@scope/pkg",
		"npm:@scope/pkg@1":       "@scope/pkg",
		"npm:@scope/pkg@1/sub/x": "@scope/pkg/sub/x",
		"npm:@scope/pkg/sub":     "@scope/pkg/sub",
	} {
		if got := stripNpmPrefix(in); got != want {
			t.Errorf("stripNpmPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRewriteFileAndMapBack(t *testing.T) {
	src := "import a from \"npm:lodash@^4.17.0\"; import b from 'npm:@s/p@2/x'; const n: number = \"x\";\n" +
		"import \"./local\";\n"
	got, edits := rewriteFile([]byte(src))
	wantSrc := "import a from \"lodash\"; import b from '@s/p/x'; const n: number = \"x\";\n" +
		"import \"./local\";\n"
	if string(got) != wantSrc {
		t.Fatalf("rewritten:\n%s\nwant:\n%s", got, wantSrc)
	}
	want := []npmEdit{
		{Line: 1, Col: 16, Old: "npm:lodash@^4.17.0", New: "lodash"},
		{Line: 1, Col: 40, Old: "npm:@s/p@2/x", New: "@s/p/x"},
	}
	if !reflect.DeepEqual(edits, want) {
		t.Fatalf("edits = %+v, want %+v", edits, want)
	}

	all := npmEdits{"src/a.ts": edits}
	// `n` is at column 55 in the rewritten line and 73 as written.
	d, keep := all.mapBack(Diagnostic{File: "src/a.ts", Line: 1, Column: 55, Code: 2322})
	if !keep || d.Column != 73 {
		t.Errorf("past both edits: got column %d keep %v, want 73 true", d.Column, keep)
	}
	// An error at the second specifier (its opening quote, column 39)
	// names it as written, and moves by the first edit only.
	d, keep = all.mapBack(Diagnostic{File: "src/a.ts", Line: 1, Column: 39, Code: 2307,
		Message: "Cannot find module '@s/p/x' or its corresponding type declarations."})
	if !keep || d.Column != 51 || d.Message != "Cannot find module 'npm:@s/p@2/x' or its corresponding type declarations." {
		t.Errorf("at second edit: got %+v keep %v", d, keep)
	}
	// An untyped npm package isn't reported.
	if _, keep := all.mapBack(Diagnostic{File: "src/a.ts", Line: 1, Column: 15, Code: 7016}); keep {
		t.Error("TS7016 at an npm: specifier was kept")
	}
	// Other lines and files are untouched.
	if d, _ := all.mapBack(Diagnostic{File: "src/a.ts", Line: 2, Column: 8}); d.Column != 8 {
		t.Errorf("line 2 column moved to %d", d.Column)
	}
}

func TestParseTSCOutput(t *testing.T) {
	out := "src/a.ts(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n" +
		"src/b.ts(3,1): error TS2345: Argument of type '{ x: string; }' is not assignable to parameter of type 'P'.\n" +
		"  Types of property 'x' are incompatible.\n" +
		"    Type 'string' is not assignable to type 'number'.\n" +
		"error TS5023: Unknown compiler option 'bogus'.\n"
	got := parseTSCOutput([]byte(out))
	want := []Diagnostic{
		{File: "src/a.ts", Line: 1, Column: 7, Severity: SeverityError, Code: 2322,
			Message: "Type 'string' is not assignable to type 'number'."},
		{File: "src/b.ts", Line: 3, Column: 1, Severity: SeverityError, Code: 2345,
			Message: "Argument of type '{ x: string; }' is not assignable to parameter of type 'P'.\n" +
				"  Types of property 'x' are incompatible.\n" +
				"    Type 'string' is not assignable to type 'number'."},
		{Severity: SeverityError, Code: 5023, Message: "Unknown compiler option 'bogus'."},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}
