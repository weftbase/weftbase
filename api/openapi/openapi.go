// Package openapi is the /v1 contract (v1.yaml) as the server reads it.
package openapi

import (
	_ "embed"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"
)

// V1 is v1.yaml.
//
//go:embed v1.yaml
var V1 []byte

type parameter struct {
	Ref  string `yaml:"$ref"`
	Name string `yaml:"name"`
	In   string `yaml:"in"`
}

// queries are the query parameters of each operation, by "GET /v1/runs".
var queries = sync.OnceValue(func() map[string][]string {
	var doc struct {
		Paths      map[string]map[string]yaml.Node `yaml:"paths"`
		Components struct {
			Parameters map[string]parameter `yaml:"parameters"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(V1, &doc); err != nil {
		panic("openapi: v1.yaml: " + err.Error())
	}
	names := func(ps []parameter) (out []string) {
		for _, p := range ps {
			if name, ok := strings.CutPrefix(p.Ref, "#/components/parameters/"); ok {
				p = doc.Components.Parameters[name]
			}
			if p.In == "query" {
				out = append(out, p.Name)
			}
		}
		return out
	}
	out := map[string][]string{}
	for path, item := range doc.Paths {
		var shared []parameter
		if n, ok := item["parameters"]; ok {
			if err := n.Decode(&shared); err != nil {
				panic("openapi: v1.yaml: " + path + ": " + err.Error())
			}
		}
		for _, method := range []string{"get", "post", "delete"} {
			n, ok := item[method]
			if !ok {
				continue
			}
			var op struct {
				Parameters []parameter `yaml:"parameters"`
			}
			if err := n.Decode(&op); err != nil {
				panic("openapi: v1.yaml: " + method + " " + path + ": " + err.Error())
			}
			out[strings.ToUpper(method)+" "+path] = slices.Concat(names(shared), names(op.Parameters))
		}
	}
	return out
})

// CheckQuery refuses the parameters of q the operation does not declare:
// a misspelled filter is an error, never an answer to another question.
// A declared name ending in ".{key}" admits every name of its prefix.
func CheckQuery(method, path string, q url.Values) error {
	declared := queries()[method+" "+path]
	var unknown []string
	for name := range maps.Keys(q) {
		if !slices.ContainsFunc(declared, func(d string) bool {
			prefix, any := strings.CutSuffix(d, "{key}")
			return d == name || any && len(name) > len(prefix) && strings.HasPrefix(name, prefix)
		}) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	takes := "none"
	if len(declared) > 0 {
		takes = strings.Join(slices.Sorted(slices.Values(declared)), ", ")
	}
	return fmt.Errorf("unknown query parameter %s: %s %s takes %s", strings.Join(unknown, ", "), method, path, takes)
}
