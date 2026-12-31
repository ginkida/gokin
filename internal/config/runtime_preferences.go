package config

// Keep the original and applied values of invocation-only preferences. This
// snapshot holds no credentials and is immutable across configuration clones.
type runtimePreferences struct {
	saved, applied launchPreferences
}

type launchPreferences struct {
	provider, model, preset, endpoint, effort string
	session, autoLoad                         bool
	maxOutput                                 int32
	temperature                               float32
}

func (c *Config) launchPreferences() launchPreferences {
	provider, model := c.ModelProvider(), c.Model.Name
	if p := GetProvider(provider); p != nil && (model == "" || model == DefaultGLMModel && !c.Model.nameExplicit) {
		model = p.DefaultModel
	}
	return launchPreferences{
		provider: provider, model: model, preset: c.Model.Preset,
		endpoint: c.Model.CustomBaseURL, effort: c.Model.ReasoningEffort,
		session: c.Session.Enabled, autoLoad: c.Session.AutoLoad,
		maxOutput: c.Model.MaxOutputTokens, temperature: c.Model.Temperature,
	}
}

// normalizedPreferences compares equal before and after startup, which expands a
// preset into its model.
func (c *Config) normalizedPreferences() launchPreferences {
	normal := c.Clone()
	_ = NormalizeConfig(normal) // startup reports an invalid value
	return normal.launchPreferences()
}

// TrackRunOverrides returns a function that records the settings after loading
// an environment or CLI overlay. Multiple overlays retain the on-disk origin.
func (c *Config) TrackRunOverrides() func() {
	saved := c.launchPreferences()
	if c.runPreferences != nil {
		saved = c.runPreferences.saved
	}
	return func() {
		applied := c.launchPreferences()
		if saved == applied {
			c.runPreferences = nil
			return
		}
		c.runPreferences = &runtimePreferences{saved: saved, applied: c.normalizedPreferences()}
	}
}

// CommitPreferenceChanges makes an explicit TUI choice durable even if the
// user switches away from, then back to, the original command-line value.
// Copy the metadata so an unsuccessful staged update cannot change its parent.
func (c *Config) CommitPreferenceChanges(previous *Config) {
	if previous == nil {
		return
	}
	c.recordUserChanges(previous)
	if c.runPreferences == nil {
		return
	}
	before, after := previous.launchPreferences(), c.launchPreferences()
	prefs := *c.runPreferences
	if after.provider != before.provider || after.model != before.model || after.preset != before.preset {
		if prefs.saved.provider != after.provider {
			prefs.saved.endpoint = ""
		}
		prefs.saved.provider, prefs.saved.model, prefs.saved.preset = after.provider, after.model, after.preset
	}
	if after.maxOutput != before.maxOutput {
		prefs.saved.maxOutput = after.maxOutput
	}
	if after.temperature != before.temperature {
		prefs.saved.temperature = after.temperature
	}
	if after.effort != before.effort {
		prefs.saved.effort = after.effort
	}
	if after.session != before.session {
		prefs.saved.session = after.session
	}
	c.runPreferences = &prefs
}

// restoreRunPreferences runs on a private save copy only. An explicit change
// made later in the TUI takes precedence over the original launch selection.
func (c *Config) restoreRunPreferences() {
	if c.runPreferences == nil {
		return
	}
	saved, applied := c.runPreferences.saved, c.runPreferences.applied
	current := c.normalizedPreferences()
	if current.provider == applied.provider && current.model == applied.model && current.preset == applied.preset {
		if owner := c.LegacyKeyOwner(); owner != saved.provider {
			c.API.bindLegacyKey(owner)
		}
		c.API.Backend, c.API.ActiveProvider = saved.provider, saved.provider
		c.Model.Provider, c.Model.Name, c.Model.Preset = saved.provider, saved.model, saved.preset
	}
	if current.maxOutput == applied.maxOutput {
		c.Model.MaxOutputTokens = saved.maxOutput
	}
	if current.temperature == applied.temperature {
		c.Model.Temperature = saved.temperature
	}
	// Even when /model persisted a different model, never promote --base-url
	// to a permanent gateway or attach it to another provider's key.
	if current.endpoint == applied.endpoint {
		switch c.ModelProvider() {
		case saved.provider:
			c.Model.CustomBaseURL = saved.endpoint
		default:
			c.Model.CustomBaseURL = ""
		}
	}
	if current.effort == applied.effort {
		c.Model.ReasoningEffort = saved.effort
	}
	if current.session == applied.session {
		c.Session.Enabled = saved.session
	}
	if current.autoLoad == applied.autoLoad {
		c.Session.AutoLoad = saved.autoLoad
	}
}
