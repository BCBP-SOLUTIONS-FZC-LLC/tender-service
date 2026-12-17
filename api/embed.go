// Package apispec embeds the service's published contracts: the OpenAPI and
// AsyncAPI files.
package apispec

import (
	_ "embed"
	"fmt"
	"maps"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var OpenAPI []byte

//go:embed asyncapi.yaml
var AsyncAPI []byte

var methods = map[string]bool{
	"get": true, "put": true, "post": true, "delete": true, "patch": true, "head": true, "options": true,
}

// The embedded files never change, so each is parsed once; every router built in a test would otherwise parse the
// whole OpenAPI file again. Callers get their own copy.
var (
	parsedOperations = sync.OnceValues(func() (map[string]bool, error) { return operations(OpenAPI) })
	parsedMessages   = sync.OnceValues(func() (map[string]bool, error) { return messages(AsyncAPI) })
)

func Operations() (map[string]bool, error) {
	ops, err := parsedOperations()
	return maps.Clone(ops), err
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
	msgs, err := parsedMessages()
	return maps.Clone(msgs), err
}

// Produced lists, in file order, the messages of the tender/events channel: the event types the service publishes.
func Produced() ([]string, error) {
	return produced(AsyncAPI)
}

func produced(doc []byte) ([]string, error) {
	var spec struct {
		Channels map[string]struct {
			Messages yaml.Node `yaml:"messages"`
		} `yaml:"channels"`
	}
	if err := yaml.Unmarshal(doc, &spec); err != nil {
		return nil, fmt.Errorf("api/asyncapi.yaml: %w", err)
	}
	channel, ok := spec.Channels["tender/events"]
	if !ok || len(channel.Messages.Content) == 0 {
		return nil, fmt.Errorf("api/asyncapi.yaml: no messages in the tender/events channel")
	}
	var out []string
	for i := 0; i < len(channel.Messages.Content); i += 2 {
		out = append(out, channel.Messages.Content[i].Value)
	}
	return out, nil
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
