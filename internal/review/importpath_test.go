package review

import (
	"slices"
	"testing"
)

func TestShortestImportsPriority(t *testing.T) {
	t.Parallel()
	graph := map[string]importPackage{
		"a.example/tool":             {module: "a.example/tool", imports: []string{"example.org/shared", "example.org/toolonly"}, tool: true},
		"z.example/app/cmd/t":        {module: "z.example/app", imports: []string{"example.org/localtool", "z.example/app/cmd/t [test]"}, main: true, tool: true},
		"z.example/app/cmd/t [test]": {imports: []string{"example.org/tooltestonly"}},
		"z.example/app":              {module: "z.example/app", imports: []string{"example.org/mid", "z.example/app [test]"}, main: true},
		"example.org/mid":            {module: "example.org/mid", imports: []string{"example.org/shared"}},
		"z.example/app [test]":       {imports: []string{"example.org/shared", "example.org/testonly"}},
		"example.org/shared":         {module: "example.org/shared"},
		"example.org/testonly":       {module: "example.org/testonly"},
		"example.org/toolonly":       {module: "example.org/toolonly"},
		"example.org/localtool":      {module: "example.org/localtool"},
		"example.org/tooltestonly":   {module: "example.org/tooltestonly"},
	}
	paths := shortestImports(graph)

	shared := paths["example.org/shared"]
	wantShared := []string{"z.example/app", "example.org/mid", "example.org/shared"}
	if shared.Tool || !slices.Equal(shared.Packages, wantShared) {
		t.Errorf("shared path = %+v, want production chain %v", shared, wantShared)
	}
	testOnly := paths["example.org/testonly"]
	wantTest := []string{"z.example/app", "z.example/app [test]", "example.org/testonly"}
	if testOnly.Tool || !slices.Equal(testOnly.Packages, wantTest) {
		t.Errorf("testonly path = %+v, want %v", testOnly, wantTest)
	}
	toolOnly := paths["example.org/toolonly"]
	wantTool := []string{"a.example/tool", "example.org/toolonly"}
	if !toolOnly.Tool || !slices.Equal(toolOnly.Packages, wantTool) {
		t.Errorf("toolonly path = %+v, want tool chain %v", toolOnly, wantTool)
	}
	localTool := paths["example.org/localtool"]
	wantLocalTool := []string{"z.example/app/cmd/t", "example.org/localtool"}
	if !localTool.Tool || !slices.Equal(localTool.Packages, wantLocalTool) {
		t.Errorf("localtool path = %+v, want tool chain %v", localTool, wantLocalTool)
	}
	toolTestOnly := paths["example.org/tooltestonly"]
	wantToolTest := []string{"z.example/app/cmd/t", "z.example/app/cmd/t [test]", "example.org/tooltestonly"}
	if !toolTestOnly.Tool || !slices.Equal(toolTestOnly.Packages, wantToolTest) {
		t.Errorf("tooltestonly path = %+v, want tool test chain %v", toolTestOnly, wantToolTest)
	}
}

func TestRequirementLinesReplaceWithParens(t *testing.T) {
	t.Parallel()
	data := []byte("module example.org/app\n\nreplace example.org/dep => \"./folder (copy)\"\n\nrequire example.org/a v1.0.0\nrequire (\n\texample.org/b v1.0.0\n)\n")
	lines := requirementLines(data)
	if lines["example.org/a"] != 5 || lines["example.org/b"] != 7 {
		t.Fatalf("requirementLines = %v, want a:5 b:7", lines)
	}
}
