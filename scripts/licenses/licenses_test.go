package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mit = "Copyright (c) someone\n\nPermission is hereby granted, free of\ncharge, to any person obtaining a copy"

// mod writes a module's files and returns it, its package in p/q.
func mod(t *testing.T, name string, files map[string]string) module {
	t.Helper()
	dir := t.TempDir()
	pkg := filepath.Join(dir, "p", "q")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, text := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return module{name: name, dir: dir, pkgs: []string{pkg}}
}

// TestRender: each module with its licence, one text once under every
// module that carries it, and the licence of code taken into a package.
func TestRender(t *testing.T) {
	got, err := render([]module{
		mod(t, "example.com/a v1.0.0", map[string]string{"LICENSE": mit, "p/LICENSE.txt": "Apache License\n  Version 2.0"}),
		mod(t, "example.com/b v1.0.0", map[string]string{"LICENSE.md": mit + "\r\n", "NOTICE": "b by b", "license.go": "package b"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  example.com/a v1.0.0: MIT\n",
		"\nexample.com/a v1.0.0, LICENSE\nexample.com/b v1.0.0, LICENSE.md\n\nCopyright (c) someone",
		"\nexample.com/a v1.0.0, p/LICENSE.txt\n\nApache License",
		"\nexample.com/b v1.0.0, NOTICE\n\nb by b\n",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if n := strings.Count(string(got), "Permission is hereby"); n != 1 {
		t.Errorf("the shared text is there %d times", n)
	}
	if strings.Contains(string(got), "package b") {
		t.Error("a Go file is in the list")
	}
}

// TestRenderRefuses: what a person has to decide fails, with the
// module's name.
func TestRenderRefuses(t *testing.T) {
	for want, files := range map[string]map[string]string{
		"no licence file":                     {"README": "MIT"},
		"not one this command knows":          {"LICENSE": "Do as I say."},
		`"GNU GENERAL PUBLIC LICENSE" is not`: {"LICENSE": mit, "p/COPYING": "GNU GENERAL\nPUBLIC LICENSE"},
	} {
		_, err := render([]module{mod(t, "example.com/x v1.0.0", files)})
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "example.com/x v1.0.0") {
			t.Errorf("%v: %v, want the module and %q", files, err, want)
		}
	}
}
