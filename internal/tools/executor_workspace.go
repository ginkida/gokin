package tools

import (
	"context"
	"fmt"
	"strings"

	"gokin/internal/hooks"
	"gokin/internal/security"
)

// ExecutorWorkspace binds a registry to the directory and directory-access
// callbacks that authorize its calls. The owner prepares the components before
// publishing them at a tool boundary.
type ExecutorWorkspace struct {
	Registry        ToolRegistry
	WorkDir         string
	SandboxPolicy   *security.SandboxPolicy
	PathRules       PathRuleLookup
	ContextEnricher *ContextEnricher
	AllowsPath      func(path string) bool
	RequestAccess   func(ctx context.Context, toolName, path string) (bool, error)
	generation      uint64
	schemaSource    ToolRegistry
}

type executorWorkspaceKey struct{}
type executorWorkspaceTransitionKey struct{}

type executorWorkspaceTransition struct {
	owner   *Executor
	control *WorkspaceControlTool
}

type executorWorkspaceContext struct {
	owner   *Executor
	binding *ExecutorWorkspace
}

// BindWorkspace publishes the prepared binding at a tool boundary. The
// previous workspace's cached results, grants and retry ledger are retired
// before subsequent calls can resolve against the new registry.
func (e *Executor) BindWorkspace(binding ExecutorWorkspace) error {
	return e.bindWorkspace(nil, binding)
}

// BindRestoredWorkspace restores tool execution while retaining the launch
// schema catalog for deferred calls in the resumed session.
func (e *Executor) BindRestoredWorkspace(binding ExecutorWorkspace) error {
	binding.schemaSource = e.currentWorkspace().Registry
	return e.BindWorkspace(binding)
}

func (e *Executor) WorkspaceBinding() ExecutorWorkspace {
	return *e.currentWorkspace()
}

func (w ExecutorWorkspace) ShellWorkingDirectory() string {
	if w.Registry != nil {
		tool, _ := w.Registry.Get("bash")
		if shell, ok := tool.(*BashTool); ok {
			return shell.WorkingDirectory()
		}
	}
	return w.WorkDir
}

// BindToolWorkspace only accepts a transition held by the executing control.
func (e *Executor) BindToolWorkspace(ctx context.Context, binding ExecutorWorkspace) error {
	return e.BindToolWorkspaceAfter(ctx, binding, nil)
}

// BindToolWorkspaceAfter runs a successful transition's commit step while the
// conversation fence is held. Once the step succeeds, the prepared binding
// is published even if the tool's context has just been cancelled.
func (e *Executor) BindToolWorkspaceAfter(ctx context.Context, binding ExecutorWorkspace, before func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	transition := e.transitionFrom(ctx)
	if transition == nil {
		return fmt.Errorf("workspace control is not running in this executor")
	}
	if strings.TrimSpace(binding.WorkDir) == "" || binding.Registry == nil {
		return fmt.Errorf("workspace requires a directory and a tool registry")
	}
	err := fmt.Errorf("workspace transition was not published for this conversation")
	hooks.CommitShellState(ctx, func() (string, string) {
		if err = ctx.Err(); err != nil {
			return "", ""
		}
		oldCwd := e.currentWorkspace().ShellWorkingDirectory()
		if before != nil {
			if err = before(); err != nil {
				return "", ""
			}
		}
		if err = e.bindWorkspace(transition, binding); err != nil {
			return "", ""
		}
		return oldCwd, binding.ShellWorkingDirectory()
	})
	return err
}

func (e *Executor) transitionFrom(ctx context.Context) *executorWorkspaceTransition {
	transition, _ := ctx.Value(executorWorkspaceTransitionKey{}).(*executorWorkspaceTransition)
	if transition != nil && transition.owner == e {
		return transition
	}
	return nil
}

func (e *Executor) bindWorkspace(transition *executorWorkspaceTransition, binding ExecutorWorkspace) error {
	binding.WorkDir = strings.TrimSpace(binding.WorkDir)
	if binding.WorkDir == "" || binding.Registry == nil {
		return fmt.Errorf("workspace requires a directory and a tool registry")
	}
	e.workspaceMu.Lock()
	defer e.workspaceMu.Unlock()
	if e.workspaceTransition != transition || (transition == nil && e.workspaceCalls != 0) {
		return fmt.Errorf("workspace has active tool calls")
	}
	old := e.currentWorkspace()
	binding.generation = old.generation + 1
	if transition != nil && old.Registry != binding.Registry {
		// Foreground controls preserve the advertised schema for the current
		// request while rebinding its tool instances.
		if old.schemaSource != nil {
			binding.schemaSource = old.schemaSource
		} else {
			binding.schemaSource = old.Registry
		}
		if binding.schemaSource == binding.Registry {
			binding.schemaSource = nil
		}
	}
	e.ResetSession()
	e.ResetSideEffectLedger()
	if e.toolCache != nil {
		e.toolCache.Clear()
	}
	if e.searchCache != nil {
		e.searchCache.Clear()
	}
	e.workspace.Store(&binding)
	return nil
}

func (e *Executor) beginWorkspaceTransition(ctx context.Context, control *WorkspaceControlTool) (context.Context, func(), error) {
	e.workspaceMu.Lock()
	defer e.workspaceMu.Unlock()
	if e.workspaceTransition != nil || e.workspaceCalls != 0 {
		return ctx, nil, fmt.Errorf("workspace has active tool calls")
	}
	transition := &executorWorkspaceTransition{owner: e, control: control}
	e.workspaceTransition = transition
	return context.WithValue(ctx, executorWorkspaceTransitionKey{}, transition), func() {
		e.workspaceMu.Lock()
		e.workspaceTransition = nil
		e.workspaceMu.Unlock()
	}, nil
}

func (e *Executor) currentWorkspace() *ExecutorWorkspace {
	if bound := e.workspace.Load(); bound != nil {
		return bound
	}
	return &ExecutorWorkspace{Registry: e.registry}
}

func (e *Executor) workspaceFor(ctx context.Context) *ExecutorWorkspace {
	if bound, _ := ctx.Value(executorWorkspaceKey{}).(executorWorkspaceContext); bound.owner == e {
		return bound.binding
	}
	return e.currentWorkspace()
}

func (e *Executor) beginWorkspaceCall(ctx context.Context) (context.Context, func(), error) {
	e.workspaceMu.Lock()
	current := e.currentWorkspace()
	if e.workspaceTransition != e.transitionFrom(ctx) {
		e.workspaceMu.Unlock()
		return ctx, nil, fmt.Errorf("workspace has an active directory switch")
	}
	if bound, _ := ctx.Value(executorWorkspaceKey{}).(executorWorkspaceContext); bound.owner == e {
		if bound.binding.generation != current.generation {
			e.workspaceMu.Unlock()
			return ctx, nil, fmt.Errorf("workspace changed before the tool could run")
		}
	} else {
		ctx = context.WithValue(ctx, executorWorkspaceKey{}, executorWorkspaceContext{owner: e, binding: current})
	}
	e.workspaceCalls++
	e.workspaceMu.Unlock()
	return ctx, func() {
		e.workspaceMu.Lock()
		e.workspaceCalls--
		e.workspaceMu.Unlock()
	}, nil
}

func (e *Executor) updateWorkspace(update func(*ExecutorWorkspace)) {
	e.workspaceMu.Lock()
	defer e.workspaceMu.Unlock()
	next := *e.currentWorkspace()
	update(&next)
	e.workspace.Store(&next)
}
