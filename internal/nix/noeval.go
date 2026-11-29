package nix

import (
	"context"
	"errors"
)

// ErrNoLocalEval means the caller has no evaluator; agents evaluate their own builds.
var ErrNoLocalEval = errors.New("no local evaluator; agents evaluate their own builds")

// NoEval is the Runner for a coordinator-less deploy. Only evaluation is ever called on it.
type NoEval struct{ Runner }

func (NoEval) EvalToplevel(context.Context, string, string) (EvalResult, error) {
	return EvalResult{}, ErrNoLocalEval
}

func (NoEval) DryRunBuild(context.Context, string, string) ([]string, error) {
	return nil, ErrNoLocalEval
}
