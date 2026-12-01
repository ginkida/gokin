package mcpauth

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/zalando/go-keyring"
)

const keyringService = "gokin.mcp.oauth.v1"
const maxDocumentBytes = 128 << 10

// KeyringStore keeps tokens and client secrets in the OS credential service.
// Configuration files contain only public OAuth settings.
type KeyringStore struct{}

func (KeyringStore) Load(account string) (Credential, error) {
	text, err := keyring.Get(keyringService, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return Credential{}, ErrLoginRequired
	}
	if err != nil {
		return Credential{}, fmt.Errorf("%w; unlock the system credential store", errStoreUnavailable)
	}
	var value Credential
	if len(text) > maxDocumentBytes || json.Unmarshal([]byte(text), &value) != nil {
		return Credential{}, fmt.Errorf("invalid stored MCP OAuth credentials; sign in again")
	}
	return value, nil
}

func (KeyringStore) Save(account string, value Credential) error {
	data, err := json.Marshal(value)
	if err != nil || len(data) > maxDocumentBytes {
		return fmt.Errorf("MCP OAuth credentials exceed storage limits")
	}
	if err := keyring.Set(keyringService, account, string(data)); err != nil {
		return fmt.Errorf("%w; credentials were not saved to the keychain", errStoreUnavailable)
	}
	return nil
}

func (KeyringStore) Delete(account string) error {
	err := keyring.Delete(keyringService, account)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%w; keychain credentials could not be removed", errStoreUnavailable)
	}
	return nil
}
