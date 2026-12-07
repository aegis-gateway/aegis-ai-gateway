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
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newWatchedLoader writes a minimal config directory whose policy bundle lives
// OUTSIDE it, the layout demos/05-custom-policies uses, starts Watch, and
// returns a channel that receives once per reload.
func newWatchedLoader(t *testing.T) (bundle string, reloads chan struct{}) {
	bundle, reloads, _ = newWatchedLoaderWith(t)
	return bundle, reloads
}

func newWatchedLoaderWith(t *testing.T) (bundle string, reloads chan struct{}, loader *Loader) {
	t.Helper()
	dir := t.TempDir()
	bundle = filepath.Join(t.TempDir(), "policies")
	if err := os.Mkdir(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, dir, "gateway.yaml", "filter:\n  policy:\n    enabled: true\n    bundle_path: \""+bundle+"\"\n")
	writeTestFile(t, dir, "models.yaml", "models: {}\n")
	writeTestFile(t, dir, "providers.yaml", "providers: {}\n")
	writeTestFile(t, dir, "pricing.yaml", "verified_at: \"2026-08-21\"\nproviders: {}\n")
	writeTestFile(t, bundle, "base.rego", "package aegis.policy\n")

	loader = NewLoader(dir, slog.Default())
	if err := loader.Load(); err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	reloads = make(chan struct{}, 64)
	loader.OnReload(func() { reloads <- struct{}{} })
	if err := loader.Watch(); err != nil {
		t.Fatalf("Watch() failed: %v", err)
	}
	return bundle, reloads, loader
}

func waitReload(t *testing.T, reloads chan struct{}, what string) {
	t.Helper()
	select {
	case <-reloads:
	case <-time.After(5 * time.Second):
		t.Fatalf("no reload after %s", what)
	}
}

func drain(reloads chan struct{}) {
	for {
		select {
		case <-reloads:
		case <-time.After(200 * time.Millisecond):
			return
		}
	}
}

// A .rego file written into a bundle directory outside the config directory
// must reload. Before this was watched, OPA_BUNDLE_PATH outside configs/ meant
// a policy change never reached the evaluator until restart.
func TestWatch_PolicyBundleOutsideConfigDirReloads(t *testing.T) {
	bundle, reloads := newWatchedLoader(t)
	writeTestFile(t, bundle, "deny.rego", "package aegis.policy\n")
	waitReload(t, reloads, "writing a .rego file in the bundle directory")
}

// Deleting a rule file must reload, so the bundle is recompiled without it.
func TestWatch_RemovingRegoFileReloads(t *testing.T) {
	bundle, reloads := newWatchedLoader(t)
	drain(reloads)
	if err := os.Remove(filepath.Join(bundle, "base.rego")); err != nil {
		t.Fatal(err)
	}
	waitReload(t, reloads, "removing a .rego file")
}

// Renaming a rule file away (how some editors and deploy tools replace files)
// must reload as well.
func TestWatch_RenamingRegoFileReloads(t *testing.T) {
	bundle, reloads := newWatchedLoader(t)
	drain(reloads)
	if err := os.Rename(filepath.Join(bundle, "base.rego"), filepath.Join(t.TempDir(), "base.rego")); err != nil {
		t.Fatal(err)
	}
	waitReload(t, reloads, "renaming a .rego file out of the bundle directory")
}

func isWatched(l *Loader, dir string) bool {
	for _, w := range l.fsw.WatchList() {
		if filepath.Clean(w) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}

// A deploy that deletes the bundle directory and creates a new one under the
// same name must leave the new directory watched. The kernel drops a deleted
// directory's watch; before this, the loader still counted the path as
// watched and never added the new directory, so later .rego edits did not
// reload until restart.
func TestWatch_RecreatedBundleDirIsWatchedAgain(t *testing.T) {
	bundle, reloads, loader := newWatchedLoaderWith(t)
	drain(reloads)

	if err := os.RemoveAll(bundle); err != nil {
		t.Fatal(err)
	}
	waitReload(t, reloads, "deleting the bundle directory")
	if err := os.Mkdir(bundle, 0o755); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !isWatched(loader, bundle) {
		if time.Now().After(deadline) {
			t.Fatal("recreated bundle directory was not watched again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	drain(reloads)

	writeTestFile(t, bundle, "deny.rego", "package aegis.policy\n")
	waitReload(t, reloads, "writing a .rego file in the recreated bundle directory")
}

// Watching the bundle's parent must not turn every change next to the bundle
// into a reload.
func TestWatch_UnrelatedFileBesideBundleDoesNotReload(t *testing.T) {
	bundle, reloads := newWatchedLoader(t)
	drain(reloads)
	writeTestFile(t, filepath.Dir(bundle), "unrelated.txt", "x")
	select {
	case <-reloads:
		t.Fatal("a file beside the bundle directory triggered a reload")
	case <-time.After(500 * time.Millisecond):
	}
}
