package plugins

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"gokin/internal/fileutil"
	"gokin/internal/pluginpolicy"
	"gokin/internal/securefs"
)

const sdkSettingsLimit = 4 << 20

var errSDKSettingsUnchanged = errors.New("SDK settings change already applied")

// UpdateSDKPreference shares the plugin management lock because plugin
// operations can also replace these settings files.
func (m *Manager) UpdateSDKPreference(ctx context.Context, scope, model, value string) error {
	return m.updateSDKSettings(ctx, scope, func(fields map[string]json.RawMessage) error {
		encoded, _ := json.Marshal(value)
		if scope == "local" {
			fields["outputStyle"] = encoded
			return nil
		}
		models, err := sdkSettingsObject(fields["modelSettings"])
		if err != nil {
			return fmt.Errorf("modelSettings: %w", err)
		}
		preferences, err := sdkSettingsObject(models[model])
		if err != nil {
			return fmt.Errorf("modelSettings entry: %w", err)
		}
		preferences["effortLevel"] = encoded
		models[model], _ = json.Marshal(preferences)
		fields["modelSettings"], _ = json.Marshal(models)
		return nil
	}, nil, true)
}

func (m *Manager) AppendSDKLocalPermission(ctx context.Context, rule string, current func() bool) error {
	return m.editSDKLocalAllows(ctx, func(allows []string) ([]string, bool) {
		if slices.Contains(allows, rule) {
			return allows, false
		}
		return append(allows, rule), true
	}, current, true)
}

func (m *Manager) RemoveSDKLocalPermissions(ctx context.Context, rules []string, current func() bool) error {
	return m.editSDKLocalAllows(ctx, func(allows []string) ([]string, bool) {
		updated := slices.DeleteFunc(allows, func(rule string) bool { return slices.Contains(rules, rule) })
		return updated, len(updated) != len(allows)
	}, current, false)
}

func (m *Manager) editSDKLocalAllows(ctx context.Context, edit func([]string) ([]string, bool), current func() bool, createLocal bool) error {
	return m.updateSDKSettings(ctx, "local", func(fields map[string]json.RawMessage) error {
		perms, err := sdkSettingsObject(fields["permissions"])
		if err != nil {
			return fmt.Errorf("permissions: %w", err)
		}
		var allows []string
		if raw := perms["allow"]; raw != nil {
			if err := json.Unmarshal(raw, &allows); err != nil {
				return fmt.Errorf("permissions.allow must contain strings")
			}
		}
		updated, changed := edit(allows)
		if !changed {
			return errSDKSettingsUnchanged
		}
		perms["allow"], _ = json.Marshal(updated)
		fields["permissions"], _ = json.Marshal(perms)
		return nil
	}, current, createLocal)
}

func (m *Manager) updateSDKSettings(ctx context.Context, scope string, edit func(map[string]json.RawMessage) error, current func() bool, createLocal bool) error {
	if (scope != "user" && scope != "local") || !m.opts.SettingSources.IncludesName(scope) {
		return fmt.Errorf("settings source %q is unavailable", scope)
	}
	release, err := m.managementLock(ctx)
	if err != nil {
		return err
	}
	defer release()

	path, err := m.settingsPath(scope)
	if err != nil {
		return err
	}
	dir, name := filepath.Dir(path), filepath.Base(path)
	if scope == "local" && createLocal {
		checkout, err := securefs.OpenCanonicalRoot(filepath.Dir(dir))
		if err != nil {
			return err
		}
		err = checkout.Mkdir(".claude", 0700)
		checkout.Close()
		if err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if scope == "local" && !createLocal {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	root, err := securefs.OpenCanonicalRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	old, info, err := readSDKSettings(root, name)
	if err != nil {
		return err
	}
	fields, err := sdkSettingsObject(old)
	if err != nil {
		return err
	}
	if err := edit(fields); err != nil {
		if errors.Is(err, errSDKSettingsUnchanged) {
			return nil
		}
		return err
	}
	next, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	next = append(next, '\n')
	if len(next) > sdkSettingsLimit {
		return fmt.Errorf("settings exceed 4 MiB")
	}
	mode := os.FileMode(0600)
	if info != nil {
		mode = info.Mode().Perm()
	}
	return fileutil.AtomicWriteInRoot(root, name, next, mode, func() error {
		opened, err := root.Stat(".")
		if err != nil {
			return err
		}
		directory, err := os.Lstat(dir)
		if err != nil || !os.SameFile(opened, directory) {
			return fmt.Errorf("settings directory changed during update")
		}
		actual, actualInfo, err := readSDKSettings(root, name)
		if err != nil {
			return err
		}
		if (info == nil) != (actualInfo == nil) || info != nil && (!os.SameFile(info, actualInfo) || info.Mode() != actualInfo.Mode()) || !bytes.Equal(old, actual) {
			return fmt.Errorf("settings changed during update")
		}
		if current != nil && !current() {
			return fmt.Errorf("permission approval changed before settings were saved")
		}
		return ctx.Err()
	})
}

func sdkSettingsObject(data []byte) (map[string]json.RawMessage, error) {
	if data == nil {
		return make(map[string]json.RawMessage), nil
	}
	if err := pluginpolicy.ValidateJSON(data); err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	return object, nil
}

func readSDKSettings(root *os.Root, name string) ([]byte, os.FileInfo, error) {
	file, err := securefs.OpenRegularAt(root, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, sdkSettingsLimit+1))
	if len(data) > sdkSettingsLimit {
		return nil, nil, fmt.Errorf("settings exceed 4 MiB")
	}
	return data, info, err
}
