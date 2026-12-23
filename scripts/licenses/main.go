// Command licenses writes cmd/weftbase/licenses.txt: the licences of
// the Go code linked into the weftbase command, which `weftbase
// licenses` prints. It reads what the go command says is linked, on
// every platform the command runs on, and the licence files of those
// modules in the module cache.
//
//	go run ./scripts/licenses          # write the file (make licenses)
//	go run ./scripts/licenses -check   # fail when it is stale (make lint)
//
// It fails, naming the module, on a module without a licence file, on a
// licence it does not know and on one that is not permissive: each is
// for a person to decide. The Console's own list is the Bun build's
// (console/app/scripts/licenses.ts).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	command = "./cmd/weftbase"
	output  = "cmd/weftbase/licenses.txt"
	// ours is this repository: its modules are not third parties.
	ours = "github.com/weftbase/weftbase"
)

// platforms are the ones whose code is listed: the modules linked
// differ by system.
var platforms = []string{"linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"}

func main() {
	check := flag.Bool("check", false, "fail when "+output+" is not what would be written")
	flag.Parse()
	if err := run(*check); err != nil {
		fmt.Fprintln(os.Stderr, "licenses:", err)
		os.Exit(1)
	}
}

func run(check bool) error {
	mods, err := linked()
	if err != nil {
		return err
	}
	text, err := render(mods)
	if err != nil {
		return err
	}
	if !check {
		return os.WriteFile(output, text, 0o644)
	}
	have, err := os.ReadFile(output)
	if err != nil {
		return err
	}
	// A checkout may have turned the line ends.
	if !bytes.Equal(bytes.ReplaceAll(have, []byte("\r\n"), []byte("\n")), text) {
		return errors.New(output + " is stale: run 'make licenses' and commit")
	}
	return nil
}

// module is one linked module: where it is, and its linked packages.
type module struct {
	name string // path and version
	dir  string
	pkgs []string
}

// linked lists the modules linked into the command, as a release builds
// it (GOWORK=off), and Go itself.
func linked() ([]module, error) {
	root, err := goCommand(nil, "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	byName := map[string]*module{}
	for _, p := range platforms {
		goos, goarch, _ := strings.Cut(p, "/")
		out, err := goCommand([]string{"GOWORK=off", "CGO_ENABLED=0", "GOOS=" + goos, "GOARCH=" + goarch},
			"list", "-deps", "-json=Dir,Module", command)
		if err != nil {
			return nil, err
		}
		for dec := json.NewDecoder(bytes.NewReader(out)); ; {
			var pkg struct {
				Dir    string
				Module *struct{ Path, Version, Dir string }
			}
			if err := dec.Decode(&pkg); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				return nil, err
			}
			m := pkg.Module
			if m == nil || m.Path == ours || strings.HasPrefix(m.Path, ours+"/") {
				continue
			}
			name := m.Path + " " + m.Version
			if byName[name] == nil {
				byName[name] = &module{name: name, dir: m.Dir}
			}
			byName[name].pkgs = append(byName[name].pkgs, pkg.Dir)
		}
	}
	mods := []module{{name: "Go (runtime and standard library)", dir: strings.TrimSpace(string(root))}}
	for _, m := range byName {
		mods = append(mods, *m)
	}
	slices.SortFunc(mods, func(a, b module) int { return strings.Compare(a.name, b.name) })
	return mods, nil
}

func goCommand(env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

var (
	// legal names the files a module carries its terms in.
	legal = regexp.MustCompile(`(?i)^(licen[sc]e|copying|copyright|notice|patents)([-._].*)?$`)
	// own names the module's own licence among them.
	own = regexp.MustCompile(`(?i)^(licen[sc]e|copying)(\.(md|txt))?$`)
	// others names a module's list of other people's code. It covers its
	// tests and tools too, so its terms are shown and not judged: what is
	// linked is a module of its own here.
	others = regexp.MustCompile(`(?i)3rd[-_]?party|third[-_]?party`)
)

// files are the module's legal files: at its root and in every directory
// above a linked package (code taken from elsewhere has its own there).
func (m module) files() ([]string, error) {
	dirs := map[string]bool{m.dir: true}
	for _, d := range m.pkgs {
		for ; d != m.dir; d = filepath.Dir(d) {
			if rel, err := filepath.Rel(m.dir, d); err != nil || strings.HasPrefix(rel, "..") {
				return nil, fmt.Errorf("%s: package directory %s is outside the module", m.name, d)
			}
			dirs[d] = true
		}
	}
	var out []string
	for d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Type().IsRegular() && legal.MatchString(e.Name()) && filepath.Ext(e.Name()) != ".go" {
				rel, err := filepath.Rel(m.dir, filepath.Join(d, e.Name()))
				if err != nil {
					return nil, err
				}
				out = append(out, filepath.ToSlash(rel))
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// known are the licences the list may hold, by a sentence of their text.
var known = []struct{ kind, sentence string }{
	{"Apache-2.0", "Apache License Version 2.0"},
	{"BSD-3-Clause", "may be used to endorse or promote products"},
	{"BSD-2-Clause", "Redistribution and use in source and binary forms"},
	{"ISC", "Permission to use, copy, modify, and/or distribute this software"},
	{"MIT", "Permission is hereby granted, free of charge"},
}

var notPermissive = regexp.MustCompile(`(?i)GNU (affero |lesser |library )?general public licen[sc]e|mozilla public licen[sc]e|` +
	`eclipse public licen[sc]e|common development and distribution licen[sc]e|server side public licen[sc]e|business source licen[sc]e`)

// kinds names the licences in one text, or fails on one that is not
// permissive.
func kinds(text string) ([]string, error) {
	text = strings.Join(strings.Fields(text), " ")
	if m := notPermissive.FindString(text); m != "" {
		return nil, fmt.Errorf("%q is not a permissive licence: the owner decides", m)
	}
	var out []string
	for _, k := range known {
		if strings.Contains(text, k.sentence) && (k.kind != "BSD-2-Clause" || !slices.Contains(out, "BSD-3-Clause")) {
			out = append(out, k.kind)
		}
	}
	return out, nil
}

// render is the file: every module with its licence, then every text
// once, under the modules that carry it.
func render(mods []module) ([]byte, error) {
	var list, texts strings.Builder
	var order []string
	holders := map[string][]string{}
	var errs []error
	for _, m := range mods {
		files, err := m.files()
		if err != nil {
			return nil, err
		}
		var kind []string
		for _, f := range files {
			b, err := os.ReadFile(filepath.Join(m.dir, filepath.FromSlash(f)))
			if err != nil {
				return nil, err
			}
			text := strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n"))
			if !others.MatchString(f) {
				ks, err := kinds(text)
				if err != nil {
					errs = append(errs, fmt.Errorf("%s, %s: %w", m.name, f, err))
				}
				if own.MatchString(f) {
					kind = ks
				}
			}
			if holders[text] == nil {
				order = append(order, text)
			}
			holders[text] = append(holders[text], m.name+", "+f)
		}
		switch {
		case !slices.ContainsFunc(files, own.MatchString):
			errs = append(errs, fmt.Errorf("%s: no licence file in %s", m.name, m.dir))
		case len(kind) == 0:
			errs = append(errs, fmt.Errorf("%s: its licence is not one this command knows", m.name))
		}
		fmt.Fprintf(&list, "  %s: %s\n", m.name, strings.Join(kind, ", "))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	for _, text := range order {
		fmt.Fprintf(&texts, "\n%s\n%s\n\n%s\n", strings.Repeat("=", 78), strings.Join(holders[text], "\n"), text)
	}
	return []byte("The Go code of others in the weftbase command, and its licences.\n" +
		"Written by scripts/licenses (make licenses).\n\n" + list.String() + texts.String()), nil
}
