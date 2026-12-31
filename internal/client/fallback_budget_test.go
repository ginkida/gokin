package client

import (
	"errors"
	"strings"
	"testing"
)

func budgetFallbackChain(t *testing.T, first *fakeFallbackClientStub, unpriced *fakeFallbackClientStub) *FallbackClient {
	t.Helper()
	first.model, unpriced.model = "priced-model", "free-model"
	chain, err := NewFallbackClient([]Client{first, unpriced}, []string{t.Name() + "-priced", t.Name() + "-unpriced"})
	if err != nil {
		t.Fatal(err)
	}
	return chain
}

func pricedModelOnly(_, model string) bool { return model == "priced-model" }

func collectFallback(stream *StreamingResponse, err error) (string, error) {
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for chunk := range stream.Chunks {
		text.WriteString(chunk.Text)
		if chunk.Error != nil {
			return text.String(), chunk.Error
		}
	}
	return text.String(), nil
}

func TestFallbackSkipsUnpricedProviderUnderDollarBudget(t *testing.T) {
	outage := &HTTPError{StatusCode: 503, Message: "service unavailable"}
	for _, streamed := range []bool{false, true} {
		for _, budgeted := range []bool{false, true} {
			name := map[bool]string{false: "before-stream", true: "in-stream"}[streamed] +
				map[bool]string{false: "/no-budget", true: "/budget"}[budgeted]
			t.Run(name, func(t *testing.T) {
				first := &fakeFallbackClientStub{sendErr: outage}
				if streamed {
					first = &fakeFallbackClientStub{sendResp: fallbackTestStream(ResponseChunk{Error: outage})}
				}
				second := &fakeFallbackClientStub{sendResp: fallbackTestStream(ResponseChunk{Text: "served", Done: true})}
				ctx := t.Context()
				if budgeted {
					ctx = ContextWithPricedFallbacks(ctx, pricedModelOnly)
				}
				text, err := collectFallback(budgetFallbackChain(t, first, second).SendMessageWithHistory(ctx, nil, "hello"))
				if !budgeted {
					if err != nil || text != "served" || second.sendCalls != 1 {
						t.Fatalf("ordinary fallback stopped working: text=%q calls=%d err=%v", text, second.sendCalls, err)
					}
					return
				}
				if second.sendCalls != 0 {
					t.Fatal("a dollar budget let a request reach a provider without a tariff")
				}
				if !errors.Is(err, outage) || !strings.Contains(err.Error(), "free-model") || !strings.Contains(err.Error(), "price is unknown") {
					t.Fatalf("error must keep the provider failure and explain the skip: %v", err)
				}
				if !IsRetryableError(err) || IsOverloadError(err) != IsOverloadError(outage) {
					t.Fatalf("the skip note changed the error class: %v", err)
				}
			})
		}
	}
}

func TestFallbackWithoutAnyPricedProviderSendsNothing(t *testing.T) {
	first, second := &fakeFallbackClientStub{}, &fakeFallbackClientStub{}
	chain := budgetFallbackChain(t, first, second)
	ctx := ContextWithPricedFallbacks(t.Context(), func(string, string) bool { return false })
	if _, err := chain.SendMessage(ctx, "hello"); err == nil || !strings.Contains(err.Error(), "no request was sent") {
		t.Fatalf("error = %v", err)
	}
	if first.sendCalls+second.sendCalls != 0 {
		t.Fatal("an unpriced provider received a request")
	}
}
