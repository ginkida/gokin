package commands

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type exitCommandApp struct {
	AppInterface
	requests int
}

func (a *exitCommandApp) RequestInteractiveExit() error {
	a.requests++
	return nil
}

func TestExitCommand(t *testing.T) {
	handler := NewHandler()
	name, args, ok := handler.Parse(" /exit ")
	if !ok || name != "exit" || len(args) != 0 {
		t.Fatalf("parse /exit: %q %v %t", name, args, ok)
	}
	app := &exitCommandApp{}
	command, _ := handler.GetCommand(name)
	if _, err := command.Execute(t.Context(), []string{"unexpected"}, app); err == nil || !strings.Contains(err.Error(), "usage: /exit") {
		t.Fatalf("unexpected arguments: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := command.Execute(cancelled, nil, app); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled exit: %v", err)
	}
	if app.requests != 0 {
		t.Fatalf("invalid or cancelled command requested exit %d times", app.requests)
	}
	if _, err := command.Execute(t.Context(), nil, nil); err == nil {
		t.Fatal("exit accepted without an interactive application")
	}
	if result, err := handler.Execute(t.Context(), name, args, app); err != nil || result != "" || app.requests != 1 {
		t.Fatalf("execute /exit: %q, %v, %d requests", result, err, app.requests)
	}
}
