package config

import (
	"fmt"
	"reflect"
	"slices"

	"gopkg.in/yaml.v3"
)

// savedSettingGroups are the settings that "gokin models use", /login, /logout
// and setup write from another process. A full save keeps each group together: a
// provider is useless with the model or the server address of a different one.
var savedSettingGroups = []struct {
	fields     [][2]string
	credential string // provider whose explicit key edits belong to the group
}{
	{fields: [][2]string{
		{"api", "active_provider"}, {"api", "backend"}, {"model", "provider"}, {"model", "name"}, {"model", "preset"},
		{"model", "custom_base_url"}, {"model", "max_output_tokens"}, {"model", "temperature"},
	}},
	{fields: [][2]string{{"api", "api_key"}}, credential: legacyCredential}, // compared with its owner
	{fields: [][2]string{{"context", "model_windows"}}},
	{fields: [][2]string{{"api", "glm_key"}}, credential: "glm"},
	{fields: [][2]string{{"api", "deepseek_key"}}, credential: "deepseek"},
	{fields: [][2]string{{"api", "kimi_key"}}, credential: "kimi"},
	{fields: [][2]string{{"api", "ollama_key"}, {"api", "ollama_base_url"}}, credential: "ollama"},
}

// savedSettings remembers what the config file held when this process last read
// or wrote it, and what a save would have written then. A group kept for another
// process stays recorded as foreign, or the next save would undo it. Clones share
// it, since staged copies are written and then published. configSaveMu guards it.
type savedSettings struct {
	disk, own []string
}

// readSavedSettings runs before the file is loaded. A write that lands between
// the two reads then counts as foreign, and is kept.
func readSavedSettings(path string) []string {
	data, _ := readConfigFile(path) // the loader reports a broken file
	return savedSettingValues(data)
}

func savedSettingValues(data []byte) []string {
	var root map[string]any
	_ = yaml.Unmarshal(data, &root)
	values := make([]string, len(savedSettingGroups))
	for i, group := range savedSettingGroups {
		for _, field := range group.fields {
			section, _ := root[field[0]].(map[string]any)
			value := section[field[1]]
			if value == nil {
				value = ""
			}
			values[i] += fmt.Sprintf("%q\n", fmt.Sprint(value))
		}
		if group.credential == legacyCredential {
			values[i] += savedKeyOwner(data)
		}
	}
	return values
}

// savedKeyOwner names the provider of the api_key in a config file.
func savedKeyOwner(data []byte) string {
	var file struct {
		API struct {
			Key     string `yaml:"api_key"`
			Owner   string `yaml:"legacy_key_provider"`
			Active  string `yaml:"active_provider"`
			Backend string `yaml:"backend"`
		} `yaml:"api"`
		Model struct {
			Provider string `yaml:"provider"`
			Name     string `yaml:"name"`
			Preset   string `yaml:"preset"`
		} `yaml:"model"`
	}
	_ = yaml.Unmarshal(data, &file)
	if file.API.Key == "" || file.API.Owner != "" {
		return file.API.Owner
	}
	cfg := Config{
		API:   APIConfig{ActiveProvider: file.API.Active, Backend: file.API.Backend},
		Model: ModelConfig{Provider: file.Model.Provider, Name: file.Model.Name, Preset: file.Model.Preset},
	}
	return cfg.LegacyKeyOwner()
}

// savedConfig returns the configuration without the values that belong to this
// run or to the current project.
func (c *Config) savedConfig() *Config {
	projectTimeout := c.modelRoundTimeoutProjectPath != "" && c.modelRoundTimeoutGlobalTracked
	if !projectTimeout && c.runPreferences == nil && c.projectOverlay == nil {
		return c
	}
	saved := c.Clone()
	saved.restoreUserKeys()
	saved.restoreRunPreferences()
	saved.restoreUserSettings()
	if projectTimeout {
		saved.Tools.ModelRoundTimeout = c.modelRoundTimeoutGlobalValue
	}
	return saved
}

// ownSettings describes what this process would save. Normalizing first keeps
// startup cleanup from looking like a choice the user made.
func (c *Config) ownSettings() []string {
	normal := c.savedConfig().Clone()
	_ = NormalizeConfig(normal)
	data, _ := yaml.Marshal(normal) // Save reports a failure to encode
	values := savedSettingValues(data)
	for i, group := range savedSettingGroups {
		if edits := c.API.keyEdits[group.credential]; edits > 0 {
			values[i] += fmt.Sprintf(" edit %d", edits)
		}
	}
	return values
}

// newerGroups lists the groups that another process changed on disk and this
// process did not. It needs configSaveMu.
func (c *Config) newerGroups(existing []byte, own []string) []int {
	disk := savedSettingValues(existing)
	var newer []int
	for i := range savedSettingGroups {
		if disk[i] != c.saved.disk[i] && own[i] == c.saved.own[i] {
			newer = append(newer, i)
		}
	}
	return newer
}

func (s *savedSettings) record(disk, own []string, kept []int) {
	for _, i := range kept {
		disk[i] = s.disk[i]
	}
	s.disk, s.own = disk, own
}

// keepGroups copies the given groups from the existing file into data.
func keepGroups(newer []int, data, existing []byte) ([]byte, error) {
	var from, to yaml.Node
	if err := yaml.Unmarshal(existing, &from); err != nil {
		return nil, err
	}
	if len(from.Content) == 0 || from.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("no saved settings to keep")
	}
	if err := yaml.Unmarshal(data, &to); err != nil {
		return nil, err
	}
	root, err := ensureYAMLMappingDocument(&to)
	if err != nil {
		return nil, err
	}
	owner := savedKeyOwner(data)
	for _, i := range newer {
		for _, field := range savedSettingGroups[i].fields {
			section, err := ensureYAMLMappingValue(root, field[0])
			if err != nil {
				return nil, err
			}
			removeYAMLKey(section, field[1])
			if value := yamlMappingValue(yamlMappingValue(from.Content[0], field[0]), field[1]); value != nil {
				section.Content = append(section.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: field[1]}, value)
			}
		}
		if savedSettingGroups[i].credential == legacyCredential {
			owner = savedKeyOwner(existing)
		}
	}
	// The key and the selection beside it may now come from different files.
	api := yamlMappingValue(root, "api")
	if api != nil {
		removeYAMLKey(api, "legacy_key_provider")
	}
	merged, err := yaml.Marshal(&to)
	if err != nil {
		return nil, err
	}
	// A needless label would mislead a later edit by hand.
	if implied := savedKeyOwner(merged); implied != "" && implied != owner {
		setYAMLScalar(api, "legacy_key_provider", owner)
		if merged, err = yaml.Marshal(&to); err != nil {
			return nil, err
		}
	}
	// Hand-written YAML can hold aliases that do not survive the copy.
	want, got := savedSettingValues(existing), savedSettingValues(merged)
	for _, i := range newer {
		if want[i] != got[i] {
			return nil, fmt.Errorf("saved settings cannot be copied")
		}
	}
	return merged, nil
}

// projectOverlay holds the user's settings that a project file replaced, and
// what it replaced them with.
type projectOverlay struct {
	saved, applied projectSettings
}

type projectSettings struct {
	config   *Config
	keys     map[string]string
	keyOwner string // provider of the api_key
}

func (c *Config) projectSettings() projectSettings {
	config := c.Clone()
	config.projectOverlay = nil
	owner := c.API.LegacyKeyProvider
	if owner == "" {
		owner = c.LegacyKeyOwner()
	}
	return projectSettings{config: config, keys: c.API.savedKeys(), keyOwner: owner}
}

// trackProjectOverlay is called before a project file is merged. The returned
// function records what the project replaced, so a save keeps the user's values.
// It also keeps the user's api_key with its provider: a project may choose a
// provider, never re-own that key.
func (c *Config) trackProjectOverlay() func() {
	// Each layer is migrated on its own. An obsolete name in the project must not
	// look like a choice the user made.
	migrateRemovedProviders(c)
	migrateLegacyKimiModel(c)
	finish := c.TrackRunOverrides()
	before := c.projectSettings()
	key, label := c.API.APIKey, c.API.LegacyKeyProvider
	c.API.LegacyKeyProvider = "" // describes the user's key only
	provider := c.ModelProvider()
	return func() {
		if origin, ok := c.API.environmentCredentials[legacyCredential]; ok && origin.provider == "" && c.ModelProvider() != provider {
			// The same goes for a GOKIN_API_KEY.
			origin.provider, origin.projectBound = provider, true
			c.API.environmentCredentials[legacyCredential] = origin
		}
		migrateRemovedProviders(c)
		migrateLegacyKimiModel(c)
		if c.API.APIKey == key {
			c.API.LegacyKeyProvider = label
			if c.LegacyKeyOwner() != before.keyOwner {
				c.API.bindLegacyKey(before.keyOwner)
			}
		}
		finish()
		saved := before
		if c.projectOverlay != nil {
			saved = c.projectOverlay.saved
		}
		applied := c.projectSettings()
		_ = NormalizeConfig(applied.config) // settings are saved after startup normalized them
		c.projectOverlay = &projectOverlay{saved: saved, applied: applied}
	}
}

// restoreUserKeys runs on a private save copy only. An explicit /login or
// /logout made since the project was loaded stays.
func (c *Config) restoreUserKeys() {
	if c.projectOverlay == nil {
		return
	}
	saved, applied := c.projectOverlay.saved, c.projectOverlay.applied
	for name, current := range c.API.savedKeys() {
		user := saved.keys[name]
		if applied.keys[name] == user {
			continue
		}
		if name == legacyCredential {
			// The field holds the project's key, so a /logout here could not
			// remove the user's own.
			if c.API.keyEdits[forgottenKey+saved.keyOwner] > 0 {
				user = ""
			}
			c.API.setSavedKey(name, user)
			c.API.LegacyKeyProvider = saved.keyOwner
		} else if current == applied.keys[name] && c.API.keyEdits[name] == 0 {
			c.API.setSavedKey(name, user)
		}
	}
}

// restoreUserSettings runs on a private save copy only. A setting changed since
// the project was loaded is an explicit choice and stays.
func (c *Config) restoreUserSettings() {
	if c.projectOverlay != nil {
		c.keepChangesSince(c.projectOverlay.applied.config, c.projectOverlay.saved.config)
	}
}

// recordUserChanges remembers what the user changed since previous. A setting
// switched away from the project's value and back is still the user's choice.
func (c *Config) recordUserChanges(previous *Config) {
	if c.projectOverlay == nil {
		return
	}
	saved := c.Clone()
	saved.projectOverlay = nil
	saved.keepChangesSince(previous, c.projectOverlay.saved.config)
	overlay := *c.projectOverlay // an unsuccessful update must not change its parent
	overlay.saved.config = saved
	c.projectOverlay = &overlay
}

// keepChangesSince replaces every setting which still equals base by its saved
// value. Lists are merged entry by entry.
func (c *Config) keepChangesSince(base, saved *Config) {
	base, saved = base.Clone(), saved.Clone()
	added := c.MCP.Enabled && slices.ContainsFunc(c.MCP.Servers, func(s MCPServerConfig) bool {
		return !slices.ContainsFunc(base.MCP.Servers, func(p MCPServerConfig) bool { return p.Name == s.Name })
	})
	if added {
		saved.MCP.Enabled = true // adding a server enables MCP
	}
	c.Tools.AllowedDirs = userList(c.Tools.AllowedDirs, base.Tools.AllowedDirs, saved.Tools.AllowedDirs)
	base.Tools.AllowedDirs, saved.Tools.AllowedDirs = c.Tools.AllowedDirs, c.Tools.AllowedDirs
	c.MCP.Servers = userMCPServers(c.MCP.Servers, base.MCP.Servers, saved.MCP.Servers)
	base.MCP.Servers, saved.MCP.Servers = c.MCP.Servers, c.MCP.Servers // merged above
	restoreUserValues(reflect.ValueOf(c).Elem(), reflect.ValueOf(base).Elem(), reflect.ValueOf(saved).Elem())
}

// Fields restored by restoreRunPreferences and restoreUserKeys.
var separatelyRestored = map[reflect.Type][]string{
	reflect.TypeFor[APIConfig]():     {"APIKey", "LegacyKeyProvider", "GLMKey", "DeepSeekKey", "KimiKey", "OllamaKey", "RemovedProviderKeys", "OllamaBaseURL", "ActiveProvider", "Backend"},
	reflect.TypeFor[ModelConfig]():   {"Provider", "Name", "Preset", "CustomBaseURL", "ReasoningEffort", "MaxOutputTokens", "Temperature"},
	reflect.TypeFor[SessionConfig](): {"Enabled", "AutoLoad"},
}

// restoreUserValues puts saved values back wherever current still holds what the
// project applied. Maps are compared by key.
func restoreUserValues(current, applied, saved reflect.Value) {
	switch current.Kind() {
	case reflect.Struct:
		for i := range current.NumField() {
			field := current.Type().Field(i)
			if field.IsExported() && field.Tag.Get("yaml") != "-" && !slices.Contains(separatelyRestored[current.Type()], field.Name) {
				restoreUserValues(current.Field(i), applied.Field(i), saved.Field(i))
			}
		}
	case reflect.Map:
		if reflect.DeepEqual(current.Interface(), applied.Interface()) {
			current.Set(saved)
			return
		}
		merged := reflect.MakeMap(current.Type())
		for _, key := range saved.MapKeys() {
			// A key the project had and this run removed stays removed.
			if !applied.MapIndex(key).IsValid() || current.MapIndex(key).IsValid() {
				merged.SetMapIndex(key, saved.MapIndex(key))
			}
		}
		for _, key := range current.MapKeys() {
			value, project := current.MapIndex(key), applied.MapIndex(key)
			if !project.IsValid() || !reflect.DeepEqual(value.Interface(), project.Interface()) {
				merged.SetMapIndex(key, value)
			}
		}
		current.Set(merged)
	default:
		if reflect.DeepEqual(current.Interface(), applied.Interface()) {
			current.Set(saved)
		}
	}
}

// userMCPServers carries the servers added, edited or removed in this run over
// to the user's own list.
func userMCPServers(current, applied, saved []MCPServerConfig) []MCPServerConfig {
	find := func(list []MCPServerConfig, name string) int {
		return slices.IndexFunc(list, func(s MCPServerConfig) bool { return s.Name == name })
	}
	servers := slices.Clone(saved)
	for _, server := range applied {
		if i := find(servers, server.Name); i >= 0 && find(current, server.Name) < 0 {
			servers = slices.Delete(servers, i, i+1)
		}
	}
	for _, server := range current {
		if i := find(applied, server.Name); i >= 0 && reflect.DeepEqual(applied[i], server) {
			continue
		}
		i, project := find(servers, server.Name), find(applied, server.Name)
		switch {
		case i >= 0 && project >= 0:
			restoreUserValues(reflect.ValueOf(&server).Elem(), reflect.ValueOf(&applied[project]).Elem(), reflect.ValueOf(&servers[i]).Elem())
			servers[i] = server
		case i >= 0:
			servers[i] = server
		case project < 0:
			servers = append(servers, server)
		}
	}
	return servers
}

// userList carries entries added or removed in this run over to the user's list.
func userList(current, applied, saved []string) []string {
	list := slices.DeleteFunc(slices.Clone(saved), func(v string) bool {
		return slices.Contains(applied, v) && !slices.Contains(current, v)
	})
	for _, v := range current {
		if !slices.Contains(applied, v) && !slices.Contains(list, v) {
			list = append(list, v)
		}
	}
	return list
}
