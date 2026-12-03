package site

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/asenawritescode/kora/internal/doctype"
)

// dirScripts reads the scripts/ folder of config directories with the package
// path's rules: packScriptSnapshot names, binds and owns each file, and
// packScriptRule checks the bindings across the directories of one import.
type dirScripts struct {
	rule    *packScriptRule
	scripts []*doctype.ScriptSnapshot
	bodies  map[string]string // script body by hash, as parseConfigPack returns it
}

func newDirScripts() *dirScripts {
	return &dirScripts{rule: newPackScriptRule(), bodies: map[string]string{}}
}

// ParseConfigDirScripts reads dir/scripts as one pack whose DocTypes are docTypes
// and returns its script snapshots and their bodies by hash. A directory without
// scripts/ returns none.
func ParseConfigDirScripts(dir string, docTypes []*doctype.DocType) ([]*doctype.ScriptSnapshot, map[string]string, error) {
	set := newDirScripts()
	if err := set.add(dir, docTypes); err != nil {
		return nil, nil, err
	}
	if err := set.check(); err != nil {
		return nil, nil, err
	}
	return set.scripts, set.bodies, nil
}

// add reads dir/scripts in path order. The owning pack is the pack.yaml name,
// which must equal the directory name, or the directory name without pack.yaml:
// the package id a package built from the directory carries.
func (s *dirScripts) add(dir string, docTypes []*doctype.DocType) error {
	manifest, ok, err := ParsePackFile(dir)
	if err != nil {
		return err
	}
	pack := filepath.Base(filepath.Clean(dir))
	if ok {
		pack = manifest.Name
	}
	s.rule.addPack(pack, docTypes, manifest.Requires)
	root := filepath.Join(dir, "scripts")
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return fmt.Errorf("script file %q: %w", path, err)
		}
		rel = filepath.ToSlash(rel)
		if ext := strings.ToLower(filepath.Ext(rel)); ext != ".js" {
			return fmt.Errorf("pack file %q: script files must be .js, got %q", rel, ext)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read script %q: %w", rel, err)
		}
		sc := packScriptSnapshot(pack, rel, body)
		s.scripts = append(s.scripts, sc)
		s.bodies[sc.ScriptHash] = string(body)
		return nil
	})
}

// check applies the package path's binding and name-length rule to every script read.
func (s *dirScripts) check() error {
	return s.rule.check(s.scripts)
}
