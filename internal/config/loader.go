// Copyright 2026 Atlantic Frontier Corporations LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"
)

var envVarPattern = regexp.MustCompile(`\$\{([^}:]+)(?::([^}]*))?\}`)

// expandEnvVars replaces ${VAR} and ${VAR:default} patterns in a string.
func expandEnvVars(s string) string {
	return envVarPattern.ReplaceAllStringFunc(s, func(match string) string {
		submatch := envVarPattern.FindStringSubmatch(match)
		if len(submatch) < 2 {
			return match
		}
		varName := submatch[1]
		defaultVal := ""
		if len(submatch) >= 3 {
			defaultVal = submatch[2]
		}
		if val, ok := os.LookupEnv(varName); ok {
			return val
		}
		return defaultVal
	})
}

// LoadFile reads a YAML file, expands env vars, and unmarshals into dest.
func LoadFile(path string, dest interface{}) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config file %s: %w", path, err)
	}
	expanded := expandEnvVars(string(data))
	if err := yaml.Unmarshal([]byte(expanded), dest); err != nil {
		return fmt.Errorf("parse config file %s: %w", path, err)
	}
	return nil
}

// Loader manages configuration loading and hot-reload via fsnotify.
type Loader struct {
	configDir string
	mu        sync.RWMutex
	cfg       *Config
	models    *ModelsConfig
	pricing   *PricingConfig
	providers *ProvidersConfig
	watchers  []func()
	logger    *slog.Logger

	// fsw is set by Watch. direct holds the directories watched for their own
	// contents. bundleParent is the parent of a policy bundle directory that
	// is watched only so the bundle directory being recreated is noticed;
	// events there about anything other than the bundle are ignored. Both
	// are touched only by Watch and the goroutine it starts.
	fsw          *fsnotify.Watcher
	direct       map[string]bool
	bundleParent string
}

func NewLoader(configDir string, logger *slog.Logger) *Loader {
	return &Loader{
		configDir: configDir,
		logger:    logger,
	}
}

func (l *Loader) Load() error {
	cfg := DefaultConfig()
	if err := LoadFile(l.configDir+"/gateway.yaml", cfg); err != nil {
		return fmt.Errorf("load gateway config: %w", err)
	}

	models := &ModelsConfig{}
	if err := LoadFile(l.configDir+"/models.yaml", models); err != nil {
		return fmt.Errorf("load models config: %w", err)
	}

	pricing := &PricingConfig{}
	if err := LoadFile(l.configDir+"/pricing.yaml", pricing); err != nil {
		return fmt.Errorf("load pricing config: %w", err)
	}

	providers := &ProvidersConfig{}
	if err := LoadFile(l.configDir+"/providers.yaml", providers); err != nil {
		return fmt.Errorf("load providers config: %w", err)
	}

	l.mu.Lock()
	l.cfg = cfg
	l.models = models
	l.pricing = pricing
	l.providers = providers
	l.mu.Unlock()

	l.logger.Info("configuration loaded", "dir", l.configDir)
	return nil
}

func (l *Loader) Config() *Config {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.cfg
}

func (l *Loader) Models() *ModelsConfig {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.models
}

func (l *Loader) Pricing() *PricingConfig {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.pricing
}

func (l *Loader) Providers() *ProvidersConfig {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.providers
}

// OnReload registers a callback that fires after config is reloaded.
func (l *Loader) OnReload(fn func()) {
	l.watchers = append(l.watchers, fn)
}

// Watch starts watching the config directory for changes and reloads on modification.
//
// Three kinds of directory are watched: the config directory, each directory
// directly inside it, and filter.policy.bundle_path wherever it points. The
// bundle path is watched in its own right because OPA_BUNDLE_PATH can put it
// outside the config directory (demos/05-custom-policies mounts it at
// /etc/aegis/custom-policies), and a .rego change there would otherwise never
// reach the policy evaluator.
//
// Removals and renames reload too. Deleting a .rego file has to recompile the
// bundle without it; reacting only to writes and creates left a deleted rule
// in force until some unrelated file changed.
func (l *Loader) Watch() error {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("create fsnotify watcher: %w", err)
	}
	l.fsw = watcher
	l.direct = make(map[string]bool)
	if err := l.addWatch(l.configDir); err != nil {
		_ = watcher.Close()
		return fmt.Errorf("watch config dir %s: %w", l.configDir, err)
	}

	// Also watch subdirectories (e.g. policies/) so .rego file changes trigger reload.
	entries, _ := os.ReadDir(l.configDir)
	for _, entry := range entries {
		if entry.IsDir() {
			subdir := filepath.Join(l.configDir, entry.Name())
			if err := l.addWatch(subdir); err != nil {
				l.logger.Warn("failed to watch config subdirectory", "path", subdir, "error", err)
			}
		}
	}
	l.watchPolicyBundle()

	go func() {
		defer func() { _ = watcher.Close() }()
		for {
			select {
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				if l.ignoreEvent(event.Name) {
					continue
				}
				if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) ||
					event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
					l.logger.Info("config file changed, reloading", "file", event.Name, "op", event.Op.String())
					if err := l.Load(); err != nil {
						l.logger.Error("failed to reload config", "error", err)
						continue
					}
					// bundle_path can change on reload; watch the new one.
					l.watchPolicyBundle()
					for _, fn := range l.watchers {
						fn()
					}
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				l.logger.Error("fsnotify error", "error", err)
			}
		}
	}()

	return nil
}

// addWatch adds dir to the watcher for its own contents.
//
// It asks the watcher, not a cache, whether dir is already watched. When a
// watched directory is deleted the kernel drops its watch and fsnotify drops
// it from WatchList, so a directory deleted and recreated under the same name
// is added again on the next reload instead of being taken as still watched.
func (l *Loader) addWatch(dir string) error {
	clean := filepath.Clean(dir)
	l.direct[clean] = true
	return l.ensureWatched(clean)
}

func (l *Loader) ensureWatched(clean string) error {
	for _, w := range l.fsw.WatchList() {
		if filepath.Clean(w) == clean {
			return nil
		}
	}
	return l.fsw.Add(clean)
}

// ignoreEvent reports whether an event comes from the bundle's parent
// directory and is about something other than the bundle directory itself.
func (l *Loader) ignoreEvent(name string) bool {
	if l.bundleParent == "" {
		return false
	}
	clean := filepath.Clean(name)
	parent := filepath.Dir(clean)
	if parent != l.bundleParent || l.direct[parent] {
		return false
	}
	bundle := ""
	if cfg := l.Config(); cfg != nil {
		bundle = filepath.Clean(cfg.Filter.Policy.BundlePath)
	}
	return clean != bundle
}

// watchPolicyBundle adds the configured policy bundle directory to the
// watcher, and its parent directory so that the bundle directory being
// deleted and recreated (a deploy that replaces the directory rather than
// the files in it) triggers a reload, which watches the new directory. A
// bundle path that does not exist is logged, not fatal: the policy evaluator
// already refuses every request until a bundle loads.
func (l *Loader) watchPolicyBundle() {
	cfg := l.Config()
	if cfg == nil || cfg.Filter.Policy.BundlePath == "" {
		return
	}
	path := filepath.Clean(cfg.Filter.Policy.BundlePath)
	parent := filepath.Dir(path)
	if parent != path {
		if err := l.ensureWatched(parent); err != nil {
			l.logger.Warn("failed to watch policy bundle parent directory; a recreated bundle directory will not reload until restart",
				"path", parent, "error", err)
		} else {
			l.bundleParent = parent
		}
	}
	if err := l.addWatch(path); err != nil {
		l.logger.Warn("failed to watch policy bundle directory; .rego changes there will not reload until it is recreated or the gateway restarts",
			"path", path, "error", err)
	}
}
