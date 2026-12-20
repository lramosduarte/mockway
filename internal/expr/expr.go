package expr

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	exprlib "github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

const maxCompiledCache = 4096

var (
	programCache     sync.Map // string -> *Program
	programCacheSize atomic.Int64
)

// Program is a compiled boolean `when` expression.
type Program struct {
	source string
	prog   *vm.Program
}

// Compile compiles and validates a boolean `when` expression.
// An empty source returns a nil Program that always evaluates to true.
func Compile(source string) (*Program, error) {
	s := strings.TrimSpace(source)
	if s == "" {
		return nil, nil
	}
	if cached, ok := programCache.Load(s); ok {
		return cached.(*Program), nil
	}
	p, err := exprlib.Compile(s, exprlib.AllowUndefinedVariables(), exprlib.AsBool())
	if err != nil {
		return nil, fmt.Errorf("invalid when expression %q: %w", s, err)
	}
	compiled := &Program{source: s, prog: p}
	if programCacheSize.Load() < maxCompiledCache {
		if _, loaded := programCache.LoadOrStore(s, compiled); !loaded {
			programCacheSize.Add(1)
		}
	}
	return compiled, nil
}

// Eval evaluates the compiled expression against env.
// Missing nested fields are handled safely without panicking.
func (p *Program) Eval(env map[string]any) (bool, error) {
	if p == nil || p.prog == nil {
		return true, nil
	}
	safeEnv := normalizeEnv(env)
	out, err := exprlib.Run(p.prog, safeEnv)
	if err != nil {
		// Treat missing nested map/field accesses (e.g. comparing nil > 10000) as false
		// rather than crashing request handling.
		if isMissingValueErr(err) {
			return false, nil
		}
		return false, err
	}
	b, ok := out.(bool)
	if !ok {
		return false, fmt.Errorf("when expression %q did not return bool (got %T)", p.source, out)
	}
	return b, nil
}

// EvalString compiles and evaluates an expression in one call.
func EvalString(source string, env map[string]any) (bool, error) {
	p, err := Compile(source)
	if err != nil {
		return false, err
	}
	return p.Eval(env)
}

var (
	emptyAnyMap = map[string]any{}
	emptyStrMap = map[string]string{}
	emptyReqMap = map[string]any{"body": emptyAnyMap, "headers": emptyStrMap, "query": emptyStrMap, "params": emptyStrMap}
	emptyResMap = map[string]any{"body": emptyAnyMap, "headers": emptyStrMap}
)

func normalizeEnv(env map[string]any) map[string]any {
	if env != nil {
		req, hasReq := env["req"]
		_, hasRes := env["res"]
		_, hasSteps := env["steps"]
		_, hasEnv := env["env"]
		if hasReq && hasRes && hasSteps && hasEnv {
			if reqMap, ok := req.(map[string]any); !ok || reqMap["body"] != nil {
				return env
			}
		}
	}
	out := make(map[string]any, len(env)+4)
	for k, v := range env {
		out[k] = v
	}
	if _, ok := out["req"]; !ok {
		out["req"] = emptyReqMap
	} else if reqMap, ok := out["req"].(map[string]any); ok {
		if reqMap["body"] == nil {
			reqMap["body"] = emptyAnyMap
		}
	}
	if _, ok := out["res"]; !ok {
		out["res"] = emptyResMap
	}
	if _, ok := out["steps"]; !ok {
		out["steps"] = emptyAnyMap
	}
	if _, ok := out["env"]; !ok {
		out["env"] = emptyStrMap
	}
	return out
}

func isMissingValueErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalid operation:") && strings.Contains(msg, "<nil>") ||
		strings.Contains(msg, "cannot fetch") ||
		strings.Contains(msg, "interface conversion: interface {} is nil")
}
