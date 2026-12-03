package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"github.com/ghodss/yaml"
)

// LoadFromFile reads and validates a JSON or YAML hooks configuration.
func (h *Hooks) LoadFromFile(path string, asTemplate bool) error {
	_, err := h.LoadFromFileWithIncludes(path, asTemplate)
	return err
}

// LoadFromFileWithIncludes returns the files read or attempted, including the
// entry file. The receiver changes only after the whole configuration validates.
func (h *Hooks) LoadFromFileWithIncludes(path string, asTemplate bool) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	loader := configLoader{
		asTemplate: asTemplate,
		active:     make(map[string]bool),
		paths:      make(map[string]bool),
	}
	hooks, err := loader.loadHooks(path)
	if err == nil {
		*h = hooks
	}
	return slices.Sorted(maps.Keys(loader.paths)), err
}

type configLoader struct {
	asTemplate bool
	active     map[string]bool
	paths      map[string]bool
}

func (l *configLoader) read(path string, parse func([]byte) error) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	l.paths[abs] = true
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", path, err)
	}
	l.paths[canonical] = true
	if l.active[canonical] {
		return fmt.Errorf("configuration include cycle at %s", path)
	}
	l.active[canonical] = true
	defer delete(l.active, canonical)

	data, err := os.ReadFile(abs)
	if err == nil && l.asTemplate {
		data, err = renderConfig(data)
	}
	if err == nil {
		data, err = yaml.YAMLToJSON(data)
	}
	if err == nil {
		err = parse(data)
	}
	if err != nil {
		return fmt.Errorf("load %s: %w", path, err)
	}
	return nil
}

func renderConfig(data []byte) ([]byte, error) {
	tmpl, err := template.New("hooks").Funcs(template.FuncMap{
		"cat": cat, "credential": credential, "getenv": getenv,
	}).Parse(string(data))
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	if err := tmpl.Execute(&output, nil); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func (l *configLoader) loadHooks(path string) (Hooks, error) {
	var hooks Hooks
	err := l.read(path, func(data []byte) error {
		var entries []json.RawMessage
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(data, &envelope); err != nil {
				return err
			}
			includes, hasIncludes := envelope["include"]
			inline, hasHooks := envelope["hooks"]
			if !hasIncludes && !hasHooks {
				return fmt.Errorf("expected a hook list or a mapping with include or hooks")
			}
			paths, err := includePaths(path, includes)
			if err != nil {
				return err
			}
			for _, included := range paths {
				part, err := l.loadHooks(included)
				if err != nil {
					return err
				}
				hooks = append(hooks, part...)
			}
			if hasHooks {
				if err := json.Unmarshal(inline, &entries); err != nil {
					return fmt.Errorf("hooks must be a list: %w", err)
				}
			}
		} else if err := json.Unmarshal(data, &entries); err != nil {
			return err
		}

		for _, entry := range entries {
			var fields configFields
			if err := json.Unmarshal(entry, &fields); err != nil {
				return err
			}
			if fields["include"] != nil {
				resolved, err := l.resolveFields(path, fields)
				if err != nil {
					return err
				}
				entry, err = json.Marshal(resolved)
				if err != nil {
					return err
				}
			}
			var h Hook
			if err := yaml.Unmarshal(entry, &h); err != nil {
				return err
			}
			if err := h.validateAnsible(); err != nil {
				return fmt.Errorf("hook %q: %w", h.ID, err)
			}
			hooks = append(hooks, h)
		}
		return nil
	})
	return hooks, err
}

func includePaths(from string, value json.RawMessage) ([]string, error) {
	if len(value) == 0 || bytes.Equal(value, []byte("null")) {
		return nil, nil
	}
	var single string
	var paths []string
	if err := json.Unmarshal(value, &single); err == nil {
		paths = []string{single}
	} else if err := json.Unmarshal(value, &paths); err != nil {
		return nil, fmt.Errorf("include must be a path or a list of paths")
	}
	for i, path := range paths {
		if strings.TrimSpace(path) == "" {
			return nil, fmt.Errorf("include path is empty")
		}
		if !filepath.IsAbs(path) {
			paths[i] = filepath.Join(filepath.Dir(from), path)
		}
	}
	return paths, nil
}

type configFields map[string]json.RawMessage

func (l *configLoader) resolveFields(path string, fields configFields) (configFields, error) {
	paths, err := includePaths(path, fields["include"])
	if err != nil {
		return nil, err
	}
	delete(fields, "include")
	result := make(configFields)
	for _, included := range paths {
		err := l.read(included, func(data []byte) error {
			var fragment configFields
			if err := json.Unmarshal(data, &fragment); err != nil {
				return fmt.Errorf("expected a hook settings mapping: %w", err)
			}
			if fragment == nil || fragment["hooks"] != nil {
				return fmt.Errorf("expected a hook settings mapping")
			}
			resolved, err := l.resolveFields(included, fragment)
			if err != nil {
				return err
			}
			return result.overlay(resolved)
		})
		if err != nil {
			return nil, err
		}
	}
	return result, result.overlay(fields)
}

func (fields configFields) overlay(next configFields) error {
	for key, value := range next {
		previous := fields[key]
		// A rule is an expression tree. An override replaces the whole tree.
		if key == "trigger-rule" || !bytes.HasPrefix(previous, []byte("{")) || !bytes.HasPrefix(value, []byte("{")) {
			fields[key] = value
			continue
		}
		var left, right configFields
		if err := json.Unmarshal(previous, &left); err != nil {
			return err
		}
		if err := json.Unmarshal(value, &right); err != nil {
			return err
		}
		if err := left.overlay(right); err != nil {
			return err
		}
		merged, err := json.Marshal(left)
		if err != nil {
			return err
		}
		fields[key] = merged
	}
	return nil
}
