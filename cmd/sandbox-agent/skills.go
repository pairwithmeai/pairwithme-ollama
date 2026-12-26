package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// repositorySkillPaths selects regular SKILL.md files one directory below
// .pairwithmeai/skills. Let Pi parse the frontmatter and resolve collisions.
func repositorySkillPaths(repo string) ([]string, error) {
	root := repo
	for _, name := range []string{".pairwithmeai", "skills"} {
		root = filepath.Join(root, name)
		info, err := os.Lstat(root)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, nil // includes symlinks
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := os.Lstat(filepath.Join(root, entry.Name(), "SKILL.md"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			paths = append(paths, filepath.Join(".pairwithmeai", "skills", entry.Name(), "SKILL.md"))
		}
	}
	return paths, nil
}
