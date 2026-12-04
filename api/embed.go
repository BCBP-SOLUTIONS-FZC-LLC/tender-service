// Package apispec embeds the service's published contracts: the OpenAPI and
// AsyncAPI files copied from the LLD folder of the design repository.
package apispec

import (
	_ "embed"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var OpenAPI []byte

//go:embed asyncapi.yaml
var AsyncAPI []byte

var methods = map[string]bool{
	"get": true, "put": true, "post": true, "delete": true, "patch": true, "head": true, "options": true,
}

func Operations() (map[string]bool, error) {
	return operations(OpenAPI)
}

func operations(doc []byte) (map[string]bool, error) {
	var spec struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(doc, &spec); err != nil {
		return nil, fmt.Errorf("api/openapi.yaml: %w", err)
	}
	out := map[string]bool{}
	for path, item := range spec.Paths {
		for m := range item {
			if methods[m] {
				out[strings.ToUpper(m)+" "+path] = true
			}
		}
	}
	return out, nil
}

// Messages lists the message names of the AsyncAPI file's components.
func Messages() (map[string]bool, error) {
	return messages(AsyncAPI)
}

func messages(doc []byte) (map[string]bool, error) {
	var spec struct {
		Components struct {
			Messages map[string]yaml.Node `yaml:"messages"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(doc, &spec); err != nil {
		return nil, fmt.Errorf("api/asyncapi.yaml: %w", err)
	}
	out := make(map[string]bool, len(spec.Components.Messages))
	for name := range spec.Components.Messages {
		out[name] = true
	}
	return out, nil
}
