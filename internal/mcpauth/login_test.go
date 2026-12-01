package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func fixtureCallback(f *oauthFixture, address, redirect string) string {
	u, _ := url.Parse(address)
	f.challenge.Store(u.Query().Get("code_challenge"))
	return redirect + "?" + url.Values{"state": {u.Query().Get("state")}, "code": {"fixture-code"}}.Encode()
}

func TestLoginLoopbackRejectsBadStateAndClosesListener(t *testing.T) {
	f := newOAuthFixture(t)
	var redirect string
	err := f.client.Login(t.Context(), LoginOptions{Announce: func(address, callback string) error {
		redirect = callback
		valid := fixtureCallback(f, address, callback)
		for i, request := range []string{strings.Replace(valid, "state=", "state=wrong", 1), valid} {
			resp, err := http.Get(request)
			if err != nil {
				return err
			}
			resp.Body.Close()
			want := []int{400, 200}[i]
			if resp.StatusCode != want {
				return fmt.Errorf("callback status = %d, want %d", resp.StatusCode, want)
			}
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if f.exchange.Load() != 1 {
		t.Fatal("invalid callback consumed an authorization code")
	}
	u, _ := url.Parse(redirect)
	listener, err := net.Listen("tcp", "127.0.0.1:"+u.Port())
	if err != nil {
		t.Fatalf("callback listener was not released: %v", err)
	}
	listener.Close()
}

func TestLoginManualCallbackForSSH(t *testing.T) {
	f := newOAuthFixture(t)
	input, writer := io.Pipe()
	defer input.Close()
	defer writer.Close()
	err := f.client.Login(t.Context(), LoginOptions{Input: input, Announce: func(address, redirect string) error {
		callback := fixtureCallback(f, address, redirect)
		go func() { fmt.Fprintln(writer, callback); writer.Close() }()
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !f.client.HasCredentials() || f.exchange.Load() != 1 {
		t.Fatal("manual consent was not persisted")
	}
}

func TestLoginDeclineAndCancellation(t *testing.T) {
	for _, decline := range []bool{true, false} {
		t.Run(fmt.Sprint(decline), func(t *testing.T) {
			f := newOAuthFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err := f.client.Login(ctx, LoginOptions{Announce: func(address, redirect string) error {
				if !decline {
					cancel()
					return nil
				}
				u, _ := url.Parse(address)
				resp, err := http.Get(redirect + "?" + url.Values{"state": {u.Query().Get("state")}, "error": {"access_denied"}}.Encode())
				if err == nil {
					resp.Body.Close()
				}
				return err
			}})
			want := error(context.Canceled)
			if decline {
				want = ErrAuthorizationDeclined
			}
			if !errors.Is(err, want) || f.exchange.Load() != 0 || f.client.HasCredentials() {
				t.Fatalf("denied/canceled login result = %v", err)
			}
		})
	}
}

func TestRefreshRevokedDuringRequestDoesNotPublishToken(t *testing.T) {
	f := newOAuthFixture(t)
	flow, callback := f.begin(t)
	if err := flow.Complete(t.Context(), callback); err != nil {
		t.Fatal(err)
	}
	old, _ := f.client.store().Load(f.client.Account())
	old.Expiry = time.Now().Add(-time.Minute)
	if err := f.client.store().Save(f.client.Account(), old); err != nil {
		t.Fatal(err)
	}
	guardCalls := 0
	revoked := errors.New("plugin disabled")
	f.client.Guard = func(context.Context) error {
		guardCalls++
		if guardCalls >= 3 { // AccessToken, token request, then post-request validation
			return revoked
		}
		return nil
	}
	if _, err := f.client.AccessToken(t.Context()); !errors.Is(err, revoked) {
		t.Fatalf("revoked plugin received a refreshed token: %v", err)
	}
	stored, _ := f.client.store().Load(f.client.Account())
	if stored.AccessToken != old.AccessToken {
		t.Fatal("revoked credentials were published")
	}
}

func TestOAuthRejectsUnboundClientSecretBeforeDiscovery(t *testing.T) {
	client := &Client{Resource: "https://example.com/mcp", ClientSecret: "private-client-secret"}
	if err := client.Validate(); err == nil || strings.Contains(err.Error(), client.ClientSecret) {
		t.Fatal("client secret without a preregistered identity was accepted or disclosed")
	}
	client.Config.ClientID = "registered"
	if err := client.Validate(); err != nil {
		t.Fatal(err)
	}
}
