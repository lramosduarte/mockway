package expr

import (
	"fmt"
	"strings"

	exprlib "github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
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
	p, err := exprlib.Compile(s, exprlib.AllowUndefinedVariables(), exprlib.AsBool())
	if err != nil {
		return nil, fmt.Errorf("invalid when expression %q: %w", s, err)
	}
	return &Program{source: s, prog: p}, nil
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

func normalizeEnv(env map[string]any) map[string]any {
	out := make(map[string]any, len(env)+4)
	for k, v := range env {
		out[k] = v
	}
	if _, ok := out["req"]; !ok {
		out["req"] = map[string]any{"body": map[string]any{}, "headers": map[string]string{}, "query": map[string]string{}, "params": map[string]string{}}
	} else if reqMap, ok := out["req"].(map[string]any); ok {
		if reqMap["body"] == nil {
			reqMap["body"] = map[string]any{}
		}
	}
	if _, ok := out["res"]; !ok {
		out["res"] = map[string]any{"body": map[string]any{}, "headers": map[string]string{}}
	}
	if _, ok := out["steps"]; !ok {
		out["steps"] = map[string]any{}
	}
	if _, ok := out["env"]; !ok {
		out["env"] = map[string]string{}
	}
	return out
}

func isMissingValueErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "invalid operation:") && strings.Contains(msg, "<nil>") ||
		strings.Contains(msg, "cannot fetch") ||
		strings.Contains(msg, "interface conversion: interface {} is nil")
}
