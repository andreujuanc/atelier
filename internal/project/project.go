// Package project loads project definitions: named groups of repos with
// their environment and task image, from ConfigDir/projects/<name>.toml.
package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/model"
)

// RepoSpec is one repo of a project with its default mode (rw if omitted).
type RepoSpec struct {
	Name string     `toml:"name"`
	Mode model.Mode `toml:"mode"`
}

// Project is a parsed project file.
type Project struct {
	Name  string            `toml:"-"`
	Repos []RepoSpec        `toml:"repos"`
	Env   map[string]string `toml:"env"`
	Image string            `toml:"image"` // task container image when tasks are sandboxed ("" → the workspace default)
}

// ignoredKeys are the keys of a project file that older atl versions read
// (the setup and teardown scripts): they still parse, and do nothing.
var ignoredKeys = []string{"setup", "teardown"}

// Load reads and validates the project called name. An unknown name yields
// an error listing the available projects.
func Load(p config.Paths, name string) (*Project, error) {
	if err := validName(name); err != nil {
		return nil, fmt.Errorf("project %q: %w", name, err)
	}
	path := p.ProjectFile(name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		names, lerr := List(p)
		if lerr != nil {
			return nil, fmt.Errorf("project %q not found (%s): listing projects: %w", name, path, lerr)
		}
		avail := "none"
		if len(names) > 0 {
			avail = strings.Join(names, ", ")
		}
		return nil, fmt.Errorf("project %q not found (no %s); available: %s", name, path, avail)
	}
	if err != nil {
		return nil, fmt.Errorf("project %q: %w", name, err)
	}
	var pr Project
	md, err := toml.Decode(string(data), &pr)
	if err != nil {
		return nil, fmt.Errorf("project %q: parse %s: %w", name, path, err)
	}
	var unknown []string
	for _, k := range md.Undecoded() {
		if !slices.Contains(ignoredKeys, k.String()) {
			unknown = append(unknown, k.String())
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("project %q: %s: unknown keys: %s", name, path, strings.Join(unknown, ", "))
	}
	pr.Name = name
	seen := map[string]bool{}
	for i := range pr.Repos {
		r := &pr.Repos[i]
		r.Name = strings.TrimSpace(r.Name)
		// The task dir keeps some names for itself (gen.CheckRepoName):
		// reject them here, with the project in the error, rather than only
		// when a task is made from it.
		if err := gen.CheckRepoName(r.Name); err != nil {
			return nil, fmt.Errorf("project %q: repo #%d: %w", name, i+1, err)
		}
		if r.Mode == "" {
			r.Mode = model.ModeRW
		}
		if !r.Mode.Valid() {
			return nil, fmt.Errorf("project %q: repo %q: invalid mode %q (want rw or ro)", name, r.Name, r.Mode)
		}
		if seen[r.Name] {
			return nil, fmt.Errorf("project %q: repo %q listed twice", name, r.Name)
		}
		seen[r.Name] = true
	}
	for k, v := range pr.Env {
		// "A=B" = "v" would reach a process as A with value "B=v",
		// overriding what atl puts after the project's env.
		if k == "" || strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("project %q: env %q: invalid variable (empty name, or '=' in the name, or a NUL byte)", name, k)
		}
	}
	return &pr, nil
}

// validName checks a project name: non-empty, a single path
// component.
func validName(n string) error {
	switch {
	case n == "":
		return errors.New("empty name")
	case strings.ContainsAny(n, `/\`) || n == "." || n == "..":
		return fmt.Errorf("invalid name %q (must not contain path separators)", n)
	}
	return nil
}

// List returns the sorted names of all projects (*.toml files in
// ConfigDir/projects). A missing directory yields an empty list.
func List(p config.Paths) ([]string, error) {
	dir := filepath.Join(p.ConfigDir, "projects")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		if n := strings.TrimSuffix(e.Name(), ".toml"); n != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names, nil
}
