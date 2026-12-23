package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/tender-service/internal/config"
)

func TestReconcilerPoolsCarryTheReconcilerStatementTimeout(t *testing.T) {
	cfg, err := config.Load(config.Reconciler, env())
	require.NoError(t, err)
	require.Equal(t, 300*time.Second, cfg.Database.ReconcilerTimeout)

	assert.Equal(t, cfg.Database.ReconcilerTimeout, loopSpec(cfg).StatementTimeout)
	assert.Equal(t, cfg.Database.ReconcilerTimeout, purgeSpec(cfg).StatementTimeout)
	assert.Equal(t, cfg.Database.ReconcilerTimeout, systemSpec(cfg).StatementTimeout)
}

// The chart mounts a job's database credentials from tender.jobFacts, and the job fails on a pool whose secret its pod
// lacks (LLD §15.2, §17.7). The two are kept in step here.
func TestEveryJobOpensThePoolsOfTheCredentialsTheChartMounts(t *testing.T) {
	mounted := chartCredentials(t)
	opened := openedPools(t)
	for name, job := range jobs {
		t.Run(name, func(t *testing.T) {
			full := runtime.FuncForPC(reflect.ValueOf(job.Run).Pointer()).Name()
			assert.Equal(t, mounted(name), opened(full[strings.LastIndex(full, ".")+1:]))
		})
	}
}

// chartCredentials evaluates the chart's own tender.jobFacts template, with the three sprig functions it uses, and
// names the pool each mounted database credential is for.
func chartCredentials(t *testing.T) func(job string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "helm", "tender-service", "templates", "_helpers.tpl"))
	require.NoError(t, err)
	define := regexp.MustCompile(`(?s)\{\{- define "tender\.jobFacts" -\}\}.*?\{\{/\*`).Find(raw)
	require.NotNil(t, define, "the chart defines tender.jobFacts")
	tpl, err := template.New("helpers").Funcs(template.FuncMap{
		"list":   func(v ...any) []any { return v },
		"has":    func(v any, in []any) bool { return slices.Contains(in, v) },
		"toJson": func(v any) (string, error) { b, err := json.Marshal(v); return string(b), err },
	}).Parse(string(bytes.TrimSuffix(define, []byte("{{/*"))))
	require.NoError(t, err)
	pools := map[string]string{"loopDatabase": "loop", "purgeDatabase": "purge", "systemDatabase": "system"}
	return func(job string) []string {
		var out bytes.Buffer
		require.NoError(t, tpl.ExecuteTemplate(&out, "tender.jobFacts", job))
		var facts struct {
			Credentials []string `yaml:"credentials"`
		}
		require.NoError(t, yaml.Unmarshal(out.Bytes(), &facts))
		names := []string{}
		for _, c := range facts.Credentials {
			require.Contains(t, pools, c, "a database credential")
			names = append(names, pools[c])
		}
		sort.Strings(names)
		return names
	}
}

// openedPools reads this command's sources: every pool is one of the spec functions of pools.go, so the pools a job
// opens are the spec functions its function reaches.
func openedPools(t *testing.T) func(function string) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	calls := map[string][]string{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(n ast.Node) bool {
			if lit, ok := n.(*ast.CompositeLit); ok {
				if sel, ok := lit.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "PoolSpec" {
					assert.Equal(t, "pools.go", file, "a pool is specified in pools.go only")
				}
			}
			return true
		})
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			calls[fn.Name.Name] = []string{}
			ast.Inspect(fn, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok {
						calls[fn.Name.Name] = append(calls[fn.Name.Name], id.Name)
					}
				}
				return true
			})
		}
	}
	specs := map[string]string{"loopSpec": "loop", "purgeSpec": "purge", "systemSpec": "system"}
	return func(function string) []string {
		require.Contains(t, calls, function)
		seen, found := map[string]bool{}, []string{}
		var walk func(string)
		walk = func(name string) {
			if seen[name] {
				return
			}
			seen[name] = true
			if pool, ok := specs[name]; ok {
				found = append(found, pool)
				return
			}
			for _, called := range calls[name] {
				walk(called)
			}
		}
		walk(function)
		sort.Strings(found)
		return found
	}
}
