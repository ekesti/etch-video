package etchvideo_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modulePrefix = "ekesti.dev/etch-video/"

// TestLayerImportDAG enforces the strict bottom-up package boundaries of etch-video:
//   - media: Go stdlib only (zero ekesti.dev/* or third-party imports)
//   - engine: media + public ekesti.dev/etch/* (never etch/internal/*, never etch/ui)
//   - view: media, engine + public ekesti.dev/etch/* (never etch/internal/*)
//   - examples/*: media, engine, view + public ekesti.dev/etch/* (never etch/internal/*)
func TestLayerImportDAG(t *testing.T) {
	t.Parallel()

	allowed := map[string][]string{
		"media":    {},
		"engine":   {"media"},
		"view":     {"media", "engine"},
		"examples": {"media", "engine", "view"},
	}
	allowEtch := map[string]bool{
		"engine":   true,
		"view":     true,
		"examples": true,
	}

	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		isTest := strings.HasSuffix(path, "_test.go")
		parts := strings.Split(filepath.ToSlash(path), "/")
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("parse %s: %v", path, err)
			return nil
		}
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if strings.HasPrefix(impPath, "ekesti.dev/etch/internal/") {
				t.Errorf("%s imports forbidden Etch internal package %q", path, impPath)
			}
			if isTest || len(parts) < 2 {
				continue
			}
			layer := parts[0]
			if layer == "media" && strings.Contains(strings.Split(impPath, "/")[0], ".") {
				t.Errorf("%s (layer %q) must stay Go stdlib-only and not import %q", path, layer, impPath)
			}
			if (impPath == "ekesti.dev/etch" || strings.HasPrefix(impPath, "ekesti.dev/etch/")) && !allowEtch[layer] {
				t.Errorf("%s (layer %q) must not import Etch package %q", path, layer, impPath)
			}
			if layer == "engine" && (impPath == "ekesti.dev/etch/ui" || strings.HasPrefix(impPath, "ekesti.dev/etch/ui/")) {
				t.Errorf("%s (layer %q) must stay UI-agnostic and not import %q", path, layer, impPath)
			}
			if strings.HasPrefix(impPath, modulePrefix) {
				target := strings.Split(strings.TrimPrefix(impPath, modulePrefix), "/")[0]
				if target == layer {
					continue
				}
				if rules, ok := allowed[layer]; ok && !slices.Contains(rules, target) {
					t.Errorf("%s (layer %q) imports disallowed sibling/higher layer %q (%q)", path, layer, target, impPath)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
}
