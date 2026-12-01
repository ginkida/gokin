package mcpauth

import (
	"context"
	"strings"
	"testing"
)

func TestTaskLoginBindingAllowsTokenRotationAndRejectsAnotherSignIn(t *testing.T) {
	store := FileStore{Root: t.TempDir()}
	client := &Client{Name: "tasks", Resource: "https://example.com/mcp", Store: store}
	account := client.Account()
	if err := store.StartLogin(account, "first-login"); err != nil {
		t.Fatal(err)
	}
	value := Credential{Resource: client.Resource, AccessToken: "first-token"}
	if err := store.Save(account, value); err != nil {
		t.Fatal(err)
	}
	binding, err := client.LoginBinding(t.Context())
	if err != nil || len(binding) != 64 {
		t.Fatalf("binding: %q %v", binding, err)
	}
	value.AccessToken = "rotated-token"
	if err := store.Save(account, value); err != nil {
		t.Fatal(err)
	}
	if token, err := client.AccessTokenForLogin(t.Context(), binding); err != nil || token != "rotated-token" {
		t.Fatalf("token rotation broke ownership: %q %v", token, err)
	}
	if err := store.StartLogin(account, "second-login"); err != nil {
		t.Fatal(err)
	}
	value.AccessToken = "another-principal-token"
	if err := store.Save(account, value); err != nil {
		t.Fatal(err)
	}
	if token, err := client.AccessTokenForLogin(t.Context(), binding); err == nil || token != "" || !strings.Contains(err.Error(), "changed") {
		t.Fatal("another sign-in supplied credentials for an old task")
	}
	newBinding, err := client.LoginBinding(t.Context())
	if err != nil || newBinding == binding {
		t.Fatal("sign-in did not change task binding")
	}
	if err := store.Delete(account); err != nil {
		t.Fatal(err)
	}
	if token, err := client.AccessTokenForLogin(context.Background(), newBinding); err == nil || token != "" {
		t.Fatal("logout preserved an active task identity")
	}
}
