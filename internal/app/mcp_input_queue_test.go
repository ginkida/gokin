package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/ui"
)

type observedMCPInputContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (ctx *observedMCPInputContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

func TestMCPElicitationQueuesWholeWizardAndCancellationDoesNotOpenAnother(t *testing.T) {
	program, model := newCapturingProgram(t)
	a := &App{program: program, session: chat.NewSession()}
	first, stopFirst := context.WithCancel(t.Context())
	defer stopFirst()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		_, _ = a.handleMCPElicitation(first, "first-server", appElicitationForm(t))
	}()
	deadline := time.After(3 * time.Second)
	for {
		model.mu.Lock()
		found := false
		for _, message := range model.msgs {
			if _, ok := message.(ui.QuestionRequestMsg); ok {
				found = true
				break
			}
		}
		model.mu.Unlock()
		if found {
			break
		}
		select {
		case <-deadline:
			t.Fatal("first wizard did not open")
		case <-time.After(time.Millisecond):
		}
	}
	second, stopSecond := context.WithCancel(t.Context())
	defer stopSecond()
	observed := &observedMCPInputContext{Context: second, entered: make(chan struct{})}
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		_, _ = a.handleMCPElicitation(observed, "second-server", appElicitationForm(t))
	}()
	select {
	case <-observed.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("second interaction did not reach queue")
	}
	// Send a fence through the event loop before inspecting its received
	// questions. A producer cannot hide a previously-sent clobbering prompt
	// behind scheduling of the capturing model's mutex.
	program.Send(struct{ Fence bool }{true})
	model.mu.Lock()
	questions := 0
	for _, message := range model.msgs {
		if _, ok := message.(ui.QuestionRequestMsg); ok {
			questions++
		}
	}
	model.mu.Unlock()
	if questions != 1 {
		t.Fatalf("second wizard interrupted the first (%d visible requests)", questions)
	}
	stopSecond()
	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("queued interaction ignored cancellation")
	}
	stopFirst()
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("visible interaction ignored cancellation")
	}
	if len(a.session.GetHistory()) != 0 {
		t.Fatal("human input queue polluted provider history")
	}
}
