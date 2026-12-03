// Package apispec embeds the service's published contracts: the OpenAPI and
// AsyncAPI files copied from the LLD folder of the design repository, and the
// release phase of every operation (LLD §1.3).
package apispec

import (
	_ "embed"
	"fmt"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var OpenAPI []byte

//go:embed asyncapi.yaml
var AsyncAPI []byte

//go:embed phases.yaml
var phasesYAML []byte

// Operation is one OpenAPI operation with its LLD endpoint card and phase.
type Operation struct {
	// Op is "METHOD /path" with OpenAPI {param} syntax.
	Op      string `yaml:"op"`
	ID      string `yaml:"id"`
	Section string `yaml:"section"`
	Phase   int    `yaml:"phase"`
	// Built marks an operation whose route this build registers.
	Built bool `yaml:"built"`
}

// Phases returns every operation of the OpenAPI file with its phase.
func Phases() ([]Operation, error) {
	var doc struct {
		Operations []Operation `yaml:"operations"`
	}
	if err := yaml.Unmarshal(phasesYAML, &doc); err != nil {
		return nil, fmt.Errorf("api/phases.yaml: %w", err)
	}
	return doc.Operations, nil
}
