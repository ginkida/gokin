package config

import "maps"

type environmentCredential struct {
	runtime, saved string
	provider       string // source of a provider-specific environment alias
	projectBound   bool   // provider only keeps the key from the project's choice
}

const (
	legacyCredential = "legacy"
	ollamaServer     = "ollama_base_url" // saved next to the keys
	forgottenKey     = "forgotten:"      // prefix of a provider in keyEdits
)

func (c *APIConfig) environmentKey(provider, value string) {
	previous := c.APIKey
	if p := GetProvider(provider); p != nil {
		previous = p.GetKey(c)
	}
	if c.environmentCredentials == nil {
		c.environmentCredentials = make(map[string]environmentCredential)
	}
	if prior, ok := c.environmentCredentials[provider]; ok && previous == prior.runtime {
		previous = prior.saved
	}
	c.environmentCredentials[provider] = environmentCredential{runtime: value, saved: previous}
	if provider == legacyCredential {
		c.APIKey = value
	} else if p := GetProvider(provider); p != nil {
		p.SetKey(c, value)
	}
}

// LegacyKeyFor keeps the old api_key usable on its original backend. A GLM
// environment alias is never a DeepSeek credential. An explicit GOKIN_API_KEY
// is scoped to the active backend and never shared with a fallback.
func (c *APIConfig) LegacyKeyFor(provider string) string {
	if p := GetProvider(provider); p == nil || !p.UsesLegacyKey {
		return ""
	}
	value, owner := c.APIKey, c.LegacyKeyProvider
	if origin, ok := c.environmentCredentials[legacyCredential]; ok && value == origin.runtime {
		switch origin.provider {
		case "":
			owner = c.GetActiveProvider()
		case provider:
			return value
		default:
			value = origin.saved
		}
	}
	if owner == "" {
		owner = c.GetActiveProvider()
	}
	if owner != provider {
		return ""
	}
	return value
}

func (c *APIConfig) bindLegacyKey(previous string) {
	key := c.APIKey
	if origin, ok := c.environmentCredentials[legacyCredential]; ok && key == origin.runtime {
		key = origin.saved
	}
	if c.LegacyKeyProvider == "" && key != "" {
		c.LegacyKeyProvider = previous
	}
}

// releaseProjectKey gives GOKIN_API_KEY its usual meaning back, the active
// provider's key, once the user selects a provider.
func (c *APIConfig) releaseProjectKey() {
	if origin, ok := c.environmentCredentials[legacyCredential]; ok && origin.projectBound {
		c.environmentCredentials = maps.Clone(c.environmentCredentials)
		origin.provider, origin.projectBound = "", false
		c.environmentCredentials[legacyCredential] = origin
	}
}

func (c *APIConfig) markKeyEdit(key string) {
	edits := maps.Clone(c.keyEdits) // configuration copies share the map
	if edits == nil {
		edits = make(map[string]int)
	}
	edits[key]++
	c.keyEdits = edits
}

// ForgetProviderKey removes a provider's key and an api_key that belongs to it,
// including one that the environment placed over another provider's api_key.
func (c *APIConfig) ForgetProviderKey(provider string) {
	active := c.GetActiveProvider() == provider
	c.SetProviderKey(provider, "")
	// A project's api_key may cover the user's here. The save needs to know whose
	// key was removed, see restoreUserKeys.
	c.markKeyEdit(forgottenKey + provider)
	origin, covered := c.environmentCredentials[legacyCredential]
	covered = covered && c.APIKey == origin.runtime
	if covered && (origin.provider == provider || origin.provider == "" && active) {
		c.APIKey, covered = origin.saved, false
		delete(c.environmentCredentials, legacyCredential) // SetProviderKey cloned the map
	}
	switch {
	case c.LegacyKeyProvider != provider && !(c.LegacyKeyProvider == "" && active):
		return
	case covered:
		// The environment value authenticates another provider and stays.
		origin.saved = ""
		c.environmentCredentials[legacyCredential] = origin
	default:
		c.APIKey = ""
	}
	c.LegacyKeyProvider = ""
	c.markKeyEdit(legacyCredential)
}

// ForgetAllKeys removes every saved credential.
func (c *APIConfig) ForgetAllKeys() {
	for _, p := range Providers {
		c.ForgetProviderKey(p.Name)
	}
	c.APIKey, c.LegacyKeyProvider = "", ""
	c.markKeyEdit(legacyCredential)
}

// savedKeys returns the credentials a save would write, by provider.
func (c *APIConfig) savedKeys() map[string]string {
	keys := map[string]string{legacyCredential: c.APIKey, ollamaServer: c.OllamaBaseURL}
	for _, p := range Providers {
		keys[p.Name] = p.GetKey(c)
	}
	for name, origin := range c.environmentCredentials {
		if keys[name] == origin.runtime {
			keys[name] = origin.saved
		}
	}
	return keys
}

// setSavedKey is for a private save copy: an environment value no longer covers
// the field afterwards.
func (c *APIConfig) setSavedKey(name, value string) {
	delete(c.environmentCredentials, name)
	switch p := GetProvider(name); {
	case name == legacyCredential:
		c.APIKey = value
	case name == ollamaServer:
		c.OllamaBaseURL = value
	case p != nil:
		p.SetKey(c, value)
	}
}

// MarshalYAML writes only credentials owned by the saved configuration. The
// live API fields retain their environment values; an explicit /login uses
// SetProviderKey to promote that provider's chosen value to persisted config.
func (c APIConfig) MarshalYAML() (any, error) {
	type persistedAPI APIConfig
	for provider, origin := range c.environmentCredentials {
		if provider == legacyCredential {
			if c.APIKey == origin.runtime {
				c.APIKey = origin.saved
			}
		} else if p := GetProvider(provider); p != nil && p.GetKey(&c) == origin.runtime {
			p.SetKey(&c, origin.saved)
		}
	}
	if c.APIKey == "" || c.LegacyKeyProvider == c.GetActiveProvider() {
		c.LegacyKeyProvider = ""
	}
	return persistedAPI(c), nil
}
